package main

import (
	"archive/zip"
	"bufio"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

const jaVersion = "0.3.0"

type stringSliceFlag []string

func (s *stringSliceFlag) String() string { return strings.Join(*s, " ") }
func (s *stringSliceFlag) Set(v string) error {
	*s = append(*s, v)
	return nil
}

func main() {
	os.Exit(runCLI(os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}

func runCLI(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		printUsage(stderr)
		return 2
	}

	switch args[0] {
	case "run":
		return cmdRun(args[1:], stdin, stdout, stderr)
	case "build":
		return cmdBuild(args[1:], stdout, stderr)
	case "test":
		return cmdTest(args[1:], stdin, stdout, stderr)
	case "lint":
		return cmdLint(args[1:], stdout, stderr)
	case "init":
		return cmdInit(args[1:], stdout, stderr)
	case "add":
		return cmdAdd(args[1:], stdout, stderr)
	case "sync":
		return cmdSync(args[1:], stdout, stderr)
	case "deps":
		return cmdDeps(args[1:], stdout, stderr)
	case "daemon":
		return cmdDaemon(args[1:], stdout, stderr)
	case "clean":
		return cmdClean(args[1:], stdout, stderr)
	case "version", "-v", "--version":
		return cmdVersion(stdout)
	case "help", "-h", "--help":
		printUsage(stdout)
		return 0
	default:
		fmt.Fprintf(stderr, "ja: unknown command %q\n\n", args[0])
		printUsage(stderr)
		return 2
	}
}

func printUsage(w io.Writer) {
	fmt.Fprint(w, `ja - fast Java build and run tool

Usage:
  ja run [flags] [file.java|dir] [args...]
  ja build [flags] [file.java|dir]
  ja test [flags] [dir]
  ja lint [flags] [dir]
  ja init [flags] [name]
  ja add [--processor|--test] [--name <alias>] <path|repo@ref|group:artifact:version>
  ja sync
  ja deps [--json]
  ja daemon <start|stop|status>
  ja clean [--all]
  ja version

Flags for run:
  --release <ver>     Target Java release version
  --enable-preview    Enable preview Java language features
  --main <class>      Main class name to execute
  --jvm-arg <arg>     Extra argument passed to java (repeatable)
  --no-cache          Recompile even if cached classes exist
  --no-daemon         Run javac directly instead of persistent worker
  --timing            Print compile and run timings to stderr

Flags for build:
  -o <path>           Output path (.jar creates a self-contained fat JAR, otherwise .class directory)
  --release <ver>     Target Java release version
  --enable-preview    Enable preview Java language features
  --main <class>      Main-Class entry for JAR manifest
  --no-cache          Recompile even if cached classes exist
  --no-daemon         Run javac directly instead of persistent worker
  --timing            Print compile and output timings to stderr

Flags for test:
  --filter <pattern>  Run only tests matching substring (Class, method, or Class#method)
  --json              Emit test results as JSON
  --release <ver>     Target Java release version
  --enable-preview    Enable preview Java language features
  --jvm-arg <arg>     Extra argument passed to java (repeatable)
  --no-cache          Recompile even if cached classes exist
  --no-daemon         Run javac directly instead of persistent worker
  --timing            Print compile and run timings to stderr

Flags for lint:
  --file <file.java>  Lint a single Java file (uses enclosing project classpath if inside one)
  --json              Emit diagnostics as a JSON array
  --strict            Treat rules set to "warn" as blocking errors
  --release <ver>     Target Java release version
  --enable-preview    Enable preview Java language features
  --no-daemon         Run javac directly instead of persistent worker
  --timing            Print lint timing to stderr
`)
}

func cmdRun(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	totalStart := time.Now()
	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	fs.SetOutput(stderr)

	var opts CompileOptions
	var explicitMain string
	var showTiming bool
	var jvmArgs stringSliceFlag

	fs.StringVar(&opts.Release, "release", "", "target Java release")
	fs.BoolVar(&opts.EnablePreview, "enable-preview", false, "enable preview features")
	fs.StringVar(&explicitMain, "main", "", "main class name")
	fs.Var(&jvmArgs, "jvm-arg", "extra JVM argument")
	fs.BoolVar(&opts.NoCache, "no-cache", false, "bypass build cache")
	fs.BoolVar(&opts.NoDaemon, "no-daemon", false, "disable persistent compiler worker")
	fs.BoolVar(&showTiming, "timing", false, "print timings")

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}

	rest := fs.Args()
	targetPath := "."
	var progArgs []string
	if len(rest) > 0 {
		if strings.HasPrefix(rest[0], "-") {
			progArgs = rest
		} else {
			targetPath = rest[0]
			progArgs = rest[1:]
		}
	}

	cacheDir, err := resolveCacheDir()
	if err != nil {
		fmt.Fprintf(stderr, "ja run: %v\n", err)
		return 1
	}
	jdk, err := detectJDK(cacheDir)
	if err != nil {
		fmt.Fprintf(stderr, "ja run: %v\n", err)
		return 1
	}

	var deps ResolvedDeps
	var depsDur time.Duration
	if isExistingDir(targetPath) {
		manifest, hasManifest, err := loadManifest(targetPath)
		if err != nil {
			fmt.Fprintf(stderr, "ja run: %v\n", err)
			return 1
		}
		if hasManifest {
			if opts.Release == "" && manifest.Java > 0 {
				opts.Release = strconv.Itoa(manifest.Java)
			}
			if explicitMain == "" && manifest.Main != "" {
				explicitMain = manifest.Main
			}
			depsStart := time.Now()
			deps, err = resolveProjectDeps(jdk, cacheDir, targetPath, manifest, opts, false)
			depsDur = time.Since(depsStart)
			if err != nil {
				printCompileError(stderr, "run", err)
				return 1
			}
		}
	}

	res, err := compileTargetWithInputs(jdk, cacheDir, targetPath, opts, deps.BuildInputs())
	if err != nil {
		printCompileError(stderr, "run", err)
		return 1
	}
	if strings.TrimSpace(res.Diagnostics) != "" {
		fmt.Fprint(stderr, res.Diagnostics)
	}

	absTarget, _ := filepath.Abs(targetPath)
	mainClass, err := selectMainClass(res.MainClasses, filepath.Base(absTarget), explicitMain)
	if err != nil {
		fmt.Fprintf(stderr, "ja run: %v\n", err)
		return 1
	}

	runCP := []string{res.ClassesDir}
	if mainResDir := projectResourcesDir(targetPath, "main"); mainResDir != "" {
		runCP = append(runCP, mainResDir)
	}
	runCP = append(runCP, deps.Classpaths()...)
	javaArgs := make([]string, 0, len(jvmArgs)+len(progArgs)+4)
	if opts.EnablePreview {
		javaArgs = append(javaArgs, "--enable-preview")
	}
	javaArgs = append(javaArgs, jvmArgs...)
	javaArgs = append(javaArgs, "-cp", strings.Join(runCP, string(os.PathListSeparator)), mainClass)
	javaArgs = append(javaArgs, progArgs...)

	runStart := time.Now()
	exitCode, err := execJava(jdk.Java, javaArgs, stdin, stdout, stderr)
	runDur := time.Since(runStart)

	if showTiming {
		if len(deps.AllEntries()) > 0 {
			fmt.Fprintf(stderr, "ja: deps %s (%d), compile %s (%s), run %s, total %s\n",
				formatDuration(depsDur),
				len(deps.AllEntries()),
				formatDuration(res.Duration),
				compileModeLabel(res),
				formatDuration(runDur),
				formatDuration(time.Since(totalStart)),
			)
		} else {
			fmt.Fprintf(stderr, "ja: compile %s (%s), run %s, total %s\n",
				formatDuration(res.Duration),
				compileModeLabel(res),
				formatDuration(runDur),
				formatDuration(time.Since(totalStart)),
			)
		}
	}

	if err != nil {
		fmt.Fprintf(stderr, "ja run: %v\n", err)
		return 1
	}
	return exitCode
}

func cmdBuild(args []string, stdout, stderr io.Writer) int {
	totalStart := time.Now()
	reordered := reorderBuildArgs(args)

	fs := flag.NewFlagSet("build", flag.ContinueOnError)
	fs.SetOutput(stderr)

	var opts CompileOptions
	var outPath string
	var explicitMain string
	var showTiming bool

	fs.StringVar(&outPath, "o", "", "output .jar file or directory")
	fs.StringVar(&opts.Release, "release", "", "target Java release")
	fs.BoolVar(&opts.EnablePreview, "enable-preview", false, "enable preview features")
	fs.StringVar(&explicitMain, "main", "", "Main-Class for JAR manifest")
	fs.BoolVar(&opts.NoCache, "no-cache", false, "bypass build cache")
	fs.BoolVar(&opts.NoDaemon, "no-daemon", false, "disable persistent compiler worker")
	fs.BoolVar(&showTiming, "timing", false, "print timings")

	if err := fs.Parse(reordered); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}

	rest := fs.Args()
	if len(rest) > 1 {
		fmt.Fprintln(stderr, "ja build: expected a single <file.java|dir>")
		return 2
	}
	targetPath := "."
	if len(rest) == 1 {
		targetPath = rest[0]
	}

	cacheDir, err := resolveCacheDir()
	if err != nil {
		fmt.Fprintf(stderr, "ja build: %v\n", err)
		return 1
	}
	jdk, err := detectJDK(cacheDir)
	if err != nil {
		fmt.Fprintf(stderr, "ja build: %v\n", err)
		return 1
	}

	var manifest *Manifest
	var deps ResolvedDeps
	var depsDur time.Duration
	if isExistingDir(targetPath) {
		m, hasManifest, err := loadManifest(targetPath)
		if err != nil {
			fmt.Fprintf(stderr, "ja build: %v\n", err)
			return 1
		}
		if hasManifest {
			manifest = m
			if opts.Release == "" && m.Java > 0 {
				opts.Release = strconv.Itoa(m.Java)
			}
			if explicitMain == "" && m.Main != "" {
				explicitMain = m.Main
			}
			depsStart := time.Now()
			deps, err = resolveProjectDeps(jdk, cacheDir, targetPath, m, opts, false)
			depsDur = time.Since(depsStart)
			if err != nil {
				printCompileError(stderr, "build", err)
				return 1
			}
		}
	}

	res, err := compileTargetWithInputs(jdk, cacheDir, targetPath, opts, deps.BuildInputs())
	if err != nil {
		printCompileError(stderr, "build", err)
		return 1
	}
	if strings.TrimSpace(res.Diagnostics) != "" {
		fmt.Fprint(stderr, res.Diagnostics)
	}

	absTarget, _ := filepath.Abs(targetPath)
	targetLabel := filepath.Base(absTarget)
	if outPath == "" {
		base := strings.TrimSuffix(targetLabel, ".java")
		if manifest != nil && manifest.Name != "" {
			base = manifest.Name
		}
		outPath = base + ".jar"
	}

	mainResDir := projectResourcesDir(targetPath, "main")

	packStart := time.Now()
	if strings.HasSuffix(outPath, ".jar") {
		mainClass := explicitMain
		if mainClass == "" {
			if detected, err := selectMainClass(res.MainClasses, targetLabel, ""); err == nil {
				mainClass = detected
			}
		}
		if err := writeFatJar(outPath, res.ClassesDir, mainResDir, deps.Classpaths(), mainClass); err != nil {
			fmt.Fprintf(stderr, "ja build: write jar %s: %v\n", outPath, err)
			return 1
		}
	} else {
		if err := copyClassesDir(res.ClassesDir, outPath); err != nil {
			fmt.Fprintf(stderr, "ja build: write classes to %s: %v\n", outPath, err)
			return 1
		}
		if mainResDir != "" {
			if err := copyClassesDir(mainResDir, outPath); err != nil {
				fmt.Fprintf(stderr, "ja build: write resources to %s: %v\n", outPath, err)
				return 1
			}
		}
	}
	packDur := time.Since(packStart)

	if showTiming {
		if len(deps.AllEntries()) > 0 {
			fmt.Fprintf(stderr, "ja: deps %s (%d), compile %s (%s), output %s, total %s\n",
				formatDuration(depsDur),
				len(deps.AllEntries()),
				formatDuration(res.Duration),
				compileModeLabel(res),
				formatDuration(packDur),
				formatDuration(time.Since(totalStart)),
			)
		} else {
			fmt.Fprintf(stderr, "ja: compile %s (%s), output %s, total %s\n",
				formatDuration(res.Duration),
				compileModeLabel(res),
				formatDuration(packDur),
				formatDuration(time.Since(totalStart)),
			)
		}
	}

	_ = stdout
	return 0
}

func cmdLint(args []string, stdout, stderr io.Writer) int {
	reordered := reorderLintArgs(args)
	fs := flag.NewFlagSet("lint", flag.ContinueOnError)
	fs.SetOutput(stderr)

	var opts LintOptions
	var asJSON bool
	var strict bool
	var showTiming bool

	fs.StringVar(&opts.File, "file", "", "single .java file to lint")
	fs.BoolVar(&asJSON, "json", false, "output diagnostics as JSON")
	fs.BoolVar(&strict, "strict", false, "treat warn rules as blocking errors")
	fs.StringVar(&opts.Release, "release", "", "target Java release")
	fs.BoolVar(&opts.EnablePreview, "enable-preview", false, "enable preview features")
	fs.BoolVar(&opts.NoDaemon, "no-daemon", false, "disable persistent compiler worker")
	fs.BoolVar(&showTiming, "timing", false, "print timings")

	if err := fs.Parse(reordered); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}

	rest := fs.Args()
	if len(rest) > 1 {
		fmt.Fprintln(stderr, "ja lint: expected at most one directory or file")
		return 2
	}

	projectDir := "."
	if len(rest) == 1 {
		if strings.HasSuffix(rest[0], ".java") && opts.File == "" {
			opts.File = rest[0]
		} else {
			projectDir = rest[0]
		}
	}

	cacheDir, err := resolveCacheDir()
	if err != nil {
		fmt.Fprintf(stderr, "ja lint: %v\n", err)
		return 1
	}
	jdk, err := detectJDK(cacheDir)
	if err != nil {
		fmt.Fprintf(stderr, "ja lint: %v\n", err)
		return 1
	}

	res, err := runLint(jdk, cacheDir, projectDir, opts)
	if err != nil {
		fmt.Fprintf(stderr, "ja lint: %v\n", err)
		return 1
	}

	cwd, _ := os.Getwd()
	if asJSON {
		outDiags := make([]LintDiagnostic, len(res.Diagnostics))
		for i, d := range res.Diagnostics {
			d.File = displayLintPath(d.File, cwd)
			outDiags[i] = d
		}
		encoded, err := json.MarshalIndent(outDiags, "", "  ")
		if err != nil {
			fmt.Fprintf(stderr, "ja lint: encode json: %v\n", err)
			return 1
		}
		fmt.Fprintln(stdout, string(encoded))
	} else {
		for _, d := range res.Diagnostics {
			path := displayLintPath(d.File, cwd)
			if d.Column > 0 {
				fmt.Fprintf(stdout, "%s:%d:%d %s [%s] %s\n", path, d.Line, d.Column, d.Severity, d.Rule, d.Message)
			} else {
				fmt.Fprintf(stdout, "%s:%d %s [%s] %s\n", path, d.Line, d.Severity, d.Rule, d.Message)
			}
		}
	}

	if showTiming {
		mode := "direct"
		if res.UsedWorker {
			mode = "worker"
		}
		fmt.Fprintf(stderr, "ja: lint %s (%s, %d files, %d findings)\n",
			formatDuration(res.Duration),
			mode,
			res.FileCount,
			len(res.Diagnostics),
		)
	}

	if hasBlockingLintFindings(res.Diagnostics, res.Manifest, strict) {
		return 1
	}
	return 0
}

func reorderLintArgs(args []string) []string {
	valueFlags := map[string]bool{
		"-file":     true,
		"--file":    true,
		"-release":  true,
		"--release": true,
	}
	var flags, pos []string
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			pos = append(pos, args[i+1:]...)
			break
		}
		if strings.HasPrefix(arg, "-") && arg != "-" {
			flags = append(flags, arg)
			if !strings.Contains(arg, "=") && valueFlags[arg] && i+1 < len(args) {
				i++
				flags = append(flags, args[i])
			}
		} else {
			pos = append(pos, arg)
		}
	}
	return append(flags, pos...)
}

func cmdInit(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("init", flag.ContinueOnError)
	fs.SetOutput(stderr)

	var org string
	var javaVer int
	fs.StringVar(&org, "org", "", "organization identifier (e.g. com.xavi)")
	fs.IntVar(&javaVer, "java", 0, "target Java major version")

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}

	cwd, err := os.Getwd()
	if err != nil {
		fmt.Fprintf(stderr, "ja init: %v\n", err)
		return 1
	}

	if _, exists, err := loadManifest(cwd); err != nil {
		fmt.Fprintf(stderr, "ja init: %v\n", err)
		return 1
	} else if exists {
		fmt.Fprintln(stderr, "ja init: ja.toml already exists")
		return 1
	}

	name := filepath.Base(cwd)
	if fs.NArg() == 1 {
		name = fs.Arg(0)
	} else if fs.NArg() > 1 {
		fmt.Fprintln(stderr, "ja init: expected at most one project name")
		return 2
	}

	if javaVer == 0 {
		cacheDir, _ := resolveCacheDir()
		if jdk, err := detectJDK(cacheDir); err == nil && jdk.MajorVersion > 0 {
			javaVer = jdk.MajorVersion
		} else {
			javaVer = 21
		}
	}

	m := &Manifest{
		Org:  org,
		Name: name,
		Java: javaVer,
		Main: "Main",
	}
	if err := saveManifest(cwd, m); err != nil {
		fmt.Fprintf(stderr, "ja init: %v\n", err)
		return 1
	}

	mainDir := filepath.Join(cwd, "src", "main")
	testDir := filepath.Join(cwd, "src", "test")
	if err := os.MkdirAll(mainDir, 0o755); err != nil {
		fmt.Fprintf(stderr, "ja init: %v\n", err)
		return 1
	}
	if err := os.MkdirAll(testDir, 0o755); err != nil {
		fmt.Fprintf(stderr, "ja init: %v\n", err)
		return 1
	}

	mainFile := filepath.Join(mainDir, "Main.java")
	if _, err := os.Stat(mainFile); os.IsNotExist(err) {
		starter := fmt.Sprintf("public class Main {\n    public static void main(String[] args) {\n        System.out.println(\"Hello from %s!\");\n    }\n}\n", name)
		if err := os.WriteFile(mainFile, []byte(starter), 0o644); err != nil {
			fmt.Fprintf(stderr, "ja init: %v\n", err)
			return 1
		}
	}

	fmt.Fprintf(stdout, "initialized %s (java %d)\n", name, javaVer)
	return 0
}

func cmdAdd(args []string, stdout, stderr io.Writer) int {
	reordered := reorderAddArgs(args)
	fs := flag.NewFlagSet("add", flag.ContinueOnError)
	fs.SetOutput(stderr)

	var alias string
	var asProcessor bool
	var asTest bool
	fs.StringVar(&alias, "name", "", "local dependency alias name")
	fs.BoolVar(&asProcessor, "processor", false, "add as a compile-time JSR-269 annotation processor")
	fs.BoolVar(&asTest, "test", false, "add as a test-only source or JAR dependency")

	if err := fs.Parse(reordered); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if asProcessor && asTest {
		fmt.Fprintln(stderr, "ja add: cannot combine --processor and --test")
		return 2
	}
	if fs.NArg() != 1 {
		fmt.Fprintln(stderr, "ja add: expected a dependency spec (<path>, <repo>@<ref>, or <group>:<artifact>:<version>)")
		return 2
	}
	spec := strings.TrimSpace(fs.Arg(0))

	cwd, err := os.Getwd()
	if err != nil {
		fmt.Fprintf(stderr, "ja add: %v\n", err)
		return 1
	}
	m, exists, err := loadManifest(cwd)
	if err != nil {
		fmt.Fprintf(stderr, "ja add: %v\n", err)
		return 1
	}
	if !exists {
		fmt.Fprintln(stderr, "ja add: no ja.toml found; run `ja init` first")
		return 1
	}

	origRaw, _ := os.ReadFile(filepath.Join(cwd, manifestFileName))
	restore := func() {
		if len(origRaw) > 0 {
			_ = writeFileAtomic(filepath.Join(cwd, manifestFileName), origRaw)
		}
	}

	var section, entryKey, entryVal, addedLabel string
	switch {
	case asProcessor:
		if m.Processors == nil {
			m.Processors = make(map[string]string)
		}
		if isLocalDepSpec(cwd, spec) {
			localPath := resolveLocalPath(cwd, spec)
			if !strings.HasSuffix(localPath, ".jar") {
				fmt.Fprintf(stderr, "ja add: local processor %s must be a .jar file\n", spec)
				return 1
			}
			if _, err := os.Stat(localPath); err != nil {
				fmt.Fprintf(stderr, "ja add: %v\n", err)
				return 1
			}
			if alias == "" {
				alias = strings.TrimSuffix(filepath.Base(localPath), ".jar")
			}
			m.Processors[alias] = spec
			section, entryKey, entryVal = "processors", alias, spec
			addedLabel = "processor " + alias + " -> " + spec
		} else {
			coord, err := parseMavenCoord(spec)
			if err != nil {
				fmt.Fprintf(stderr, "ja add: %v\n", err)
				return 1
			}
			if err := checkProcessorSupported(coord); err != nil {
				fmt.Fprintf(stderr, "ja add: %v\n", err)
				return 1
			}
			m.Processors[coord.GA()] = coord.Version
			section, entryKey, entryVal = "processors", coord.GA(), coord.Version
			addedLabel = "processor " + coord.String()
		}

	case asTest:
		if m.Test.Dependencies == nil {
			m.Test.Dependencies = make(map[string]string)
		}
		if isLocalDepSpec(cwd, spec) {
			localPath := resolveLocalPath(cwd, spec)
			if _, err := os.Stat(localPath); err != nil {
				fmt.Fprintf(stderr, "ja add: %v\n", err)
				return 1
			}
			if alias == "" {
				if isExistingDir(localPath) {
					if sub, ok, _ := loadManifest(localPath); ok && sub.Name != "" {
						alias = sub.Name
					}
				}
				if alias == "" {
					alias = strings.TrimSuffix(filepath.Base(localPath), ".jar")
				}
			}
			m.Test.Dependencies[alias] = spec
			section, entryKey, entryVal = "test.dependencies", alias, spec
			addedLabel = "test " + alias + " -> " + spec
		} else if looksLikeMavenSpec(spec) {
			fmt.Fprintln(stderr, "ja add: --test Maven dependencies are not yet supported; pass a local folder, local .jar, or Git repo@ref")
			return 1
		} else {
			gs, err := parseGitSpec(spec)
			if err != nil {
				fmt.Fprintf(stderr, "ja add: %v\n", err)
				return 1
			}
			if alias == "" {
				alias = strings.TrimSuffix(filepath.Base(normalizeGitRepoKey(gs.URL)), ".git")
			}
			m.Test.Dependencies[alias] = spec
			section, entryKey, entryVal = "test.dependencies", alias, spec
			addedLabel = "test " + alias + " -> " + spec
		}

	case isLocalDepSpec(cwd, spec):
		localPath := resolveLocalPath(cwd, spec)
		if _, err := os.Stat(localPath); err != nil {
			fmt.Fprintf(stderr, "ja add: %v\n", err)
			return 1
		}
		if alias == "" {
			if isExistingDir(localPath) {
				if sub, ok, _ := loadManifest(localPath); ok && sub.Name != "" {
					alias = sub.Name
				}
			}
			if alias == "" {
				alias = strings.TrimSuffix(filepath.Base(localPath), ".jar")
			}
		}
		if m.Dependencies == nil {
			m.Dependencies = make(map[string]string)
		}
		m.Dependencies[alias] = spec
		section, entryKey, entryVal = "dependencies", alias, spec
		addedLabel = alias + " -> " + spec

	case looksLikeMavenSpec(spec):
		coord, err := parseMavenCoord(spec)
		if err != nil {
			fmt.Fprintf(stderr, "ja add: %v\n", err)
			return 1
		}
		if m.Maven == nil {
			m.Maven = make(map[string]string)
		}
		m.Maven[coord.GA()] = coord.Version
		section, entryKey, entryVal = "maven", coord.GA(), coord.Version
		addedLabel = coord.String()

	default:
		gs, err := parseGitSpec(spec)
		if err != nil {
			fmt.Fprintf(stderr, "ja add: %v\n", err)
			return 1
		}
		if alias == "" {
			alias = strings.TrimSuffix(filepath.Base(normalizeGitRepoKey(gs.URL)), ".git")
		}
		if m.Dependencies == nil {
			m.Dependencies = make(map[string]string)
		}
		m.Dependencies[alias] = spec
		section, entryKey, entryVal = "dependencies", alias, spec
		addedLabel = alias + " -> " + spec
	}

	if err := upsertManifestEntry(cwd, section, entryKey, entryVal); err != nil {
		fmt.Fprintf(stderr, "ja add: %v\n", err)
		return 1
	}

	cacheDir, err := resolveCacheDir()
	if err != nil {
		restore()
		fmt.Fprintf(stderr, "ja add: %v\n", err)
		return 1
	}
	jdk, err := detectJDK(cacheDir)
	if err != nil {
		restore()
		fmt.Fprintf(stderr, "ja add: %v\n", err)
		return 1
	}

	var opts CompileOptions
	if m.Java > 0 {
		opts.Release = strconv.Itoa(m.Java)
	}
	deps, err := resolveProjectDeps(jdk, cacheDir, cwd, m, opts, true)
	if err != nil {
		restore()
		fmt.Fprintf(stderr, "ja add: %v\n", err)
		return 1
	}

	allDeps := deps.AllEntries()
	reflCount := 0
	for _, e := range allDeps {
		if e.UsesReflection {
			reflCount++
		}
	}
	fmt.Fprintf(stdout, "added %s (%d resolved dependencies, %d using java.lang.reflect)\n", addedLabel, len(allDeps), reflCount)
	return 0
}

func looksLikeMavenSpec(spec string) bool {
	if strings.HasPrefix(spec, "maven:") {
		return true
	}
	if strings.Contains(spec, "://") || strings.Contains(spec, "@") || strings.Contains(spec, "/") {
		return false
	}
	return strings.Count(spec, ":") == 2
}

func reorderAddArgs(args []string) []string {
	var flags, pos []string
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			pos = append(pos, args[i+1:]...)
			break
		}
		if strings.HasPrefix(arg, "-") && arg != "-" {
			flags = append(flags, arg)
			if !strings.Contains(arg, "=") && (arg == "-name" || arg == "--name") && i+1 < len(args) {
				i++
				flags = append(flags, args[i])
			}
		} else {
			pos = append(pos, arg)
		}
	}
	return append(flags, pos...)
}

func cmdSync(args []string, stdout, stderr io.Writer) int {
	if len(args) > 1 {
		fmt.Fprintln(stderr, "ja sync: expected at most one directory")
		return 2
	}
	dir := "."
	if len(args) == 1 {
		dir = args[0]
	}

	m, exists, err := loadManifest(dir)
	if err != nil {
		fmt.Fprintf(stderr, "ja sync: %v\n", err)
		return 1
	}
	if !exists {
		fmt.Fprintln(stderr, "ja sync: no ja.toml found")
		return 1
	}

	cacheDir, err := resolveCacheDir()
	if err != nil {
		fmt.Fprintf(stderr, "ja sync: %v\n", err)
		return 1
	}
	jdk, err := detectJDK(cacheDir)
	if err != nil {
		fmt.Fprintf(stderr, "ja sync: %v\n", err)
		return 1
	}

	var opts CompileOptions
	if m.Java > 0 {
		opts.Release = strconv.Itoa(m.Java)
	}
	deps, err := resolveProjectDeps(jdk, cacheDir, dir, m, opts, true)
	if err != nil {
		fmt.Fprintf(stderr, "ja sync: %v\n", err)
		return 1
	}

	allDeps := deps.AllEntries()
	reflCount := 0
	for _, e := range allDeps {
		if e.UsesReflection {
			reflCount++
		}
	}
	fmt.Fprintf(stdout, "synced %d dependencies (%d using java.lang.reflect)\n", len(allDeps), reflCount)
	return 0
}

func cmdDeps(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("deps", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var asJSON bool
	fs.BoolVar(&asJSON, "json", false, "output dependencies as JSON")

	var flags, pos []string
	for _, arg := range args {
		if strings.HasPrefix(arg, "-") && arg != "-" {
			flags = append(flags, arg)
		} else {
			pos = append(pos, arg)
		}
	}
	if err := fs.Parse(append(flags, pos...)); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if fs.NArg() > 1 {
		fmt.Fprintln(stderr, "ja deps: expected at most one directory")
		return 2
	}
	dir := "."
	if fs.NArg() == 1 {
		dir = fs.Arg(0)
	}

	m, exists, err := loadManifest(dir)
	if err != nil {
		fmt.Fprintf(stderr, "ja deps: %v\n", err)
		return 1
	}
	if !exists {
		fmt.Fprintln(stderr, "ja deps: no ja.toml found")
		return 1
	}

	cacheDir, err := resolveCacheDir()
	if err != nil {
		fmt.Fprintf(stderr, "ja deps: %v\n", err)
		return 1
	}
	jdk, err := detectJDK(cacheDir)
	if err != nil {
		fmt.Fprintf(stderr, "ja deps: %v\n", err)
		return 1
	}

	var opts CompileOptions
	if m.Java > 0 {
		opts.Release = strconv.Itoa(m.Java)
	}
	deps, err := resolveProjectDeps(jdk, cacheDir, dir, m, opts, false)
	if err != nil {
		fmt.Fprintf(stderr, "ja deps: %v\n", err)
		return 1
	}

	allDeps := deps.AllEntries()
	if asJSON {
		type depJSON struct {
			Kind           string `json:"kind"`
			Name           string `json:"name"`
			Spec           string `json:"spec"`
			UsesReflection bool   `json:"uses_reflection"`
		}
		items := make([]depJSON, len(allDeps))
		for i, e := range allDeps {
			items[i] = depJSON{
				Kind:           e.Kind,
				Name:           e.Name,
				Spec:           e.Spec,
				UsesReflection: e.UsesReflection,
			}
		}
		encoded, err := json.MarshalIndent(items, "", "  ")
		if err != nil {
			fmt.Fprintf(stderr, "ja deps: encode json: %v\n", err)
			return 1
		}
		fmt.Fprintln(stdout, string(encoded))
		return 0
	}

	if len(allDeps) == 0 {
		fmt.Fprintln(stdout, "no dependencies")
		return 0
	}

	for _, e := range allDeps {
		refl := "no"
		if e.UsesReflection {
			refl = "yes"
		}
		fmt.Fprintf(stdout, "%-10s %-40s reflection=%-3s %s\n", e.Kind, e.Name, refl, e.Spec)
	}
	return 0
}

func cmdDaemon(args []string, stdout, stderr io.Writer) int {
	if len(args) != 1 {
		fmt.Fprintln(stderr, "ja daemon: expected start, stop, or status")
		return 2
	}

	cacheDir, err := resolveCacheDir()
	if err != nil {
		fmt.Fprintf(stderr, "ja daemon: %v\n", err)
		return 1
	}
	jdk, err := detectJDK(cacheDir)
	if err != nil {
		fmt.Fprintf(stderr, "ja daemon: %v\n", err)
		return 1
	}

	switch args[0] {
	case "status":
		st := getDaemonStatus(jdk, cacheDir)
		if st.Running {
			fmt.Fprintf(stdout, "running (pid=%d, jdk=%s, socket=%s)\n", st.PID, st.JDKVersion, st.SocketPath)
		} else {
			fmt.Fprintf(stdout, "stopped (jdk=%s, socket=%s)\n", st.JDKVersion, st.SocketPath)
		}
		return 0
	case "start":
		sock, err := ensureDaemonRunning(jdk, cacheDir)
		if err != nil {
			fmt.Fprintf(stderr, "ja daemon start: %v\n", err)
			return 1
		}
		st := getDaemonStatus(jdk, cacheDir)
		fmt.Fprintf(stdout, "started (pid=%d, jdk=%s, socket=%s)\n", st.PID, st.JDKVersion, sock)
		return 0
	case "stop":
		stopped, err := stopDaemon(jdk, cacheDir)
		if err != nil {
			fmt.Fprintf(stderr, "ja daemon stop: %v\n", err)
			return 1
		}
		if stopped {
			fmt.Fprintln(stdout, "stopped")
		} else {
			fmt.Fprintln(stdout, "not running")
		}
		return 0
	default:
		fmt.Fprintf(stderr, "ja daemon: unknown action %q (expected start, stop, or status)\n", args[0])
		return 2
	}
}

func cmdClean(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("clean", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var cleanAll bool
	fs.BoolVar(&cleanAll, "all", false, "also remove cached downloaded dependencies")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if fs.NArg() != 0 {
		fmt.Fprintln(stderr, "ja clean: unexpected arguments")
		return 2
	}
	cacheDir, err := resolveCacheDir()
	if err != nil {
		fmt.Fprintf(stderr, "ja clean: %v\n", err)
		return 1
	}
	if jdk, err := detectJDK(cacheDir); err == nil {
		_, _ = stopDaemon(jdk, cacheDir)
	}
	subs := []string{"builds", "incremental", "worker", "tmp"}
	if cleanAll {
		subs = append(subs, "deps")
	}
	for _, sub := range subs {
		if err := os.RemoveAll(filepath.Join(cacheDir, sub)); err != nil {
			fmt.Fprintf(stderr, "ja clean: remove %s: %v\n", sub, err)
			return 1
		}
	}
	fmt.Fprintf(stdout, "cleaned %s\n", cacheDir)
	return 0
}

func cmdVersion(stdout io.Writer) int {
	cacheDir, _ := resolveCacheDir()
	jdk, err := detectJDK(cacheDir)
	if err != nil {
		fmt.Fprintf(stdout, "ja %s (no JDK detected)\n", jaVersion)
		return 0
	}
	fmt.Fprintf(stdout, "ja %s (jdk %s at %s)\n", jaVersion, jdk.Version, jdk.Home)
	return 0
}

func execJava(javaBin string, args []string, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
	cmd := exec.Command(javaBin, args...)
	cmd.Stdin = stdin
	cmd.Stdout = stdout
	cmd.Stderr = stderr

	if err := cmd.Start(); err != nil {
		return 1, err
	}

	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	done := make(chan struct{})
	go func() {
		for {
			select {
			case sig := <-sigCh:
				if cmd.Process != nil {
					_ = cmd.Process.Signal(sig)
				}
			case <-done:
				return
			}
		}
	}()

	err := cmd.Wait()
	close(done)
	signal.Stop(sigCh)

	if err == nil {
		return 0, nil
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return exitErr.ExitCode(), nil
	}
	return 1, err
}

func reorderBuildArgs(args []string) []string {
	valueFlags := map[string]bool{
		"-o":        true,
		"--o":       true,
		"-release":  true,
		"--release": true,
		"-main":     true,
		"--main":    true,
	}
	var flags, positional []string
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			positional = append(positional, args[i+1:]...)
			break
		}
		if strings.HasPrefix(arg, "-") && arg != "-" {
			flags = append(flags, arg)
			if !strings.Contains(arg, "=") && valueFlags[arg] && i+1 < len(args) {
				i++
				flags = append(flags, args[i])
			}
		} else {
			positional = append(positional, arg)
		}
	}
	return append(flags, positional...)
}

func writeFatJar(jarPath, classesDir, resourcesDir string, depClasspaths []string, mainClass string) error {
	if err := os.MkdirAll(filepath.Dir(jarPath), 0o755); err != nil {
		return err
	}

	appEntries := make(map[string][]byte)
	lineLists := make(map[string][]string)
	lineSeen := make(map[string]map[string]bool)
	commaProps := make(map[string]map[string][]string)
	commaSeen := make(map[string]map[string]map[string]bool)
	plainProps := make(map[string]map[string]string)
	hasMultiRelease := false

	recordMetadata := func(name string, data []byte) bool {
		if isLineMergedMetadata(name) {
			if lineSeen[name] == nil {
				lineSeen[name] = make(map[string]bool)
			}
			for _, line := range strings.Split(string(data), "\n") {
				line = strings.TrimSpace(strings.TrimSuffix(line, "\r"))
				if line == "" || strings.HasPrefix(line, "#") {
					continue
				}
				if !lineSeen[name][line] {
					lineSeen[name][line] = true
					lineLists[name] = append(lineLists[name], line)
				}
			}
			return true
		}
		if isCommaMergedProperties(name) {
			if commaProps[name] == nil {
				commaProps[name] = make(map[string][]string)
				commaSeen[name] = make(map[string]map[string]bool)
			}
			for _, kv := range parseJavaProperties(data) {
				if commaSeen[name][kv.Key] == nil {
					commaSeen[name][kv.Key] = make(map[string]bool)
				}
				for _, part := range strings.Split(kv.Value, ",") {
					val := strings.TrimSpace(part)
					if val == "" || commaSeen[name][kv.Key][val] {
						continue
					}
					commaSeen[name][kv.Key][val] = true
					commaProps[name][kv.Key] = append(commaProps[name][kv.Key], val)
				}
			}
			return true
		}
		if isPlainMergedProperties(name) {
			if plainProps[name] == nil {
				plainProps[name] = make(map[string]string)
			}
			for _, kv := range parseJavaProperties(data) {
				if _, exists := plainProps[name][kv.Key]; !exists {
					plainProps[name][kv.Key] = kv.Value
				}
			}
			return true
		}
		return false
	}

	isMergedMetadata := func(name string) bool {
		return isLineMergedMetadata(name) || isCommaMergedProperties(name) || isPlainMergedProperties(name)
	}

	addDir := func(dir string, isDep bool) error {
		return filepath.WalkDir(dir, func(path string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if d.IsDir() {
				return nil
			}
			rel, err := filepath.Rel(dir, path)
			if err != nil {
				return err
			}
			name := filepath.ToSlash(rel)
			if name == "" || strings.HasSuffix(name, "/") || isIgnoredJarEntry(name, isDep) {
				return nil
			}
			raw, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			if recordMetadata(name, raw) {
				return nil
			}
			if strings.HasPrefix(name, "META-INF/versions/") {
				hasMultiRelease = true
			}
			if _, exists := appEntries[name]; !exists {
				appEntries[name] = raw
			}
			return nil
		})
	}

	scanDepJarMetadata := func(path string) error {
		zr, err := zip.OpenReader(path)
		if err != nil {
			return err
		}
		defer zr.Close()
		for _, f := range zr.File {
			if f.FileInfo().IsDir() {
				continue
			}
			name := filepath.ToSlash(strings.TrimPrefix(f.Name, "./"))
			if name == "" || strings.HasSuffix(name, "/") || isIgnoredJarEntry(name, true) {
				continue
			}
			if strings.HasPrefix(name, "META-INF/versions/") {
				hasMultiRelease = true
			}
			if !isMergedMetadata(name) {
				continue
			}
			rc, err := f.Open()
			if err != nil {
				return err
			}
			raw, err := io.ReadAll(rc)
			_ = rc.Close()
			if err != nil {
				return err
			}
			recordMetadata(name, raw)
		}
		return nil
	}

	if err := addDir(classesDir, false); err != nil {
		return err
	}
	if resourcesDir != "" {
		if err := addDir(resourcesDir, false); err != nil {
			return err
		}
	}

	var depJars []string
	for _, cp := range depClasspaths {
		st, err := os.Stat(cp)
		if err != nil {
			return err
		}
		if st.IsDir() {
			if err := addDir(cp, true); err != nil {
				return err
			}
		} else if strings.HasSuffix(cp, ".jar") {
			depJars = append(depJars, cp)
			if err := scanDepJarMetadata(cp); err != nil {
				return err
			}
		}
	}

	mergedMeta := make(map[string][]byte)
	for metaName, lines := range lineLists {
		mergedMeta[metaName] = []byte(strings.Join(lines, "\n") + "\n")
	}
	for metaName, kvMap := range commaProps {
		keys := make([]string, 0, len(kvMap))
		for k := range kvMap {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		var b strings.Builder
		for _, k := range keys {
			b.WriteString(k)
			b.WriteByte('=')
			b.WriteString(strings.Join(kvMap[k], ","))
			b.WriteByte('\n')
		}
		mergedMeta[metaName] = []byte(b.String())
	}
	for metaName, kvMap := range plainProps {
		keys := make([]string, 0, len(kvMap))
		for k := range kvMap {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		var b strings.Builder
		for _, k := range keys {
			b.WriteString(k)
			b.WriteByte('=')
			b.WriteString(kvMap[k])
			b.WriteByte('\n')
		}
		mergedMeta[metaName] = []byte(b.String())
	}

	tmpFile, err := os.CreateTemp(filepath.Dir(jarPath), ".ja-jar-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmpFile.Name()
	success := false
	defer func() {
		if !success {
			_ = tmpFile.Close()
			_ = os.Remove(tmpPath)
		}
	}()

	bw := bufio.NewWriterSize(tmpFile, 256*1024)
	zw := zip.NewWriter(bw)
	writtenDirs := make(map[string]bool)
	writtenFiles := make(map[string]bool)

	ensureParentDirs := func(entryName string) error {
		for idx := 0; ; {
			slash := strings.IndexByte(entryName[idx:], '/')
			if slash < 0 {
				return nil
			}
			dirName := entryName[:idx+slash+1]
			idx += slash + 1
			if dirName == "/" || writtenDirs[dirName] {
				continue
			}
			writtenDirs[dirName] = true
			dirHeader := &zip.FileHeader{
				Name:   dirName,
				Method: zip.Store,
			}
			dirHeader.SetMode(0o755 | os.ModeDir)
			if _, err := zw.CreateHeader(dirHeader); err != nil {
				return err
			}
		}
	}

	writeStoredFile := func(name string, data []byte) error {
		if writtenFiles[name] {
			return nil
		}
		writtenFiles[name] = true
		if err := ensureParentDirs(name); err != nil {
			return err
		}
		header := &zip.FileHeader{
			Name:   name,
			Method: zip.Store,
		}
		w, err := zw.CreateHeader(header)
		if err != nil {
			return err
		}
		_, err = w.Write(data)
		return err
	}

	var manifest strings.Builder
	manifest.WriteString("Manifest-Version: 1.0\r\n")
	manifest.WriteString("Created-By: ja " + jaVersion + "\r\n")
	if hasMultiRelease {
		manifest.WriteString("Multi-Release: true\r\n")
	}
	if mainClass != "" {
		manifest.WriteString(formatManifestAttr("Main-Class", mainClass))
	}
	manifest.WriteString("\r\n")
	if err := writeStoredFile("META-INF/MANIFEST.MF", []byte(manifest.String())); err != nil {
		return err
	}

	appNames := make([]string, 0, len(appEntries))
	for name := range appEntries {
		appNames = append(appNames, name)
	}
	sort.Strings(appNames)
	for _, name := range appNames {
		if err := writeStoredFile(name, appEntries[name]); err != nil {
			return err
		}
	}

	for _, depJar := range depJars {
		err := func() error {
			zr, err := zip.OpenReader(depJar)
			if err != nil {
				return err
			}
			defer zr.Close()
			for _, f := range zr.File {
				if f.FileInfo().IsDir() {
					continue
				}
				name := filepath.ToSlash(strings.TrimPrefix(f.Name, "./"))
				if name == "" || strings.HasSuffix(name, "/") || isIgnoredJarEntry(name, true) || isMergedMetadata(name) {
					continue
				}
				if writtenFiles[name] {
					continue
				}
				writtenFiles[name] = true
				if err := ensureParentDirs(name); err != nil {
					return err
				}
				if f.Name == name {
					if err := zw.Copy(f); err != nil {
						return err
					}
					continue
				}
				rc, err := f.Open()
				if err != nil {
					return err
				}
				raw, err := io.ReadAll(rc)
				_ = rc.Close()
				if err != nil {
					return err
				}
				header := &zip.FileHeader{
					Name:   name,
					Method: zip.Deflate,
				}
				w, err := zw.CreateHeader(header)
				if err != nil {
					return err
				}
				if _, err := w.Write(raw); err != nil {
					return err
				}
			}
			return nil
		}()
		if err != nil {
			return err
		}
	}

	metaNames := make([]string, 0, len(mergedMeta))
	for name := range mergedMeta {
		metaNames = append(metaNames, name)
	}
	sort.Strings(metaNames)
	for _, name := range metaNames {
		if err := writeStoredFile(name, mergedMeta[name]); err != nil {
			return err
		}
	}

	if err := zw.Close(); err != nil {
		return err
	}
	if err := bw.Flush(); err != nil {
		return err
	}
	if err := tmpFile.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, jarPath); err != nil {
		return err
	}
	success = true
	return nil
}

func isLineMergedMetadata(name string) bool {
	if strings.HasPrefix(name, "META-INF/services/") && len(name) > len("META-INF/services/") {
		return true
	}
	if strings.HasPrefix(name, "META-INF/spring/") && strings.HasSuffix(name, ".imports") {
		return true
	}
	return false
}

func isCommaMergedProperties(name string) bool {
	return name == "META-INF/spring.factories" || name == "META-INF/spring/aot.factories"
}

func isPlainMergedProperties(name string) bool {
	if name == "META-INF/spring.handlers" || name == "META-INF/spring.schemas" || name == "META-INF/spring.tooling" {
		return true
	}
	return strings.HasPrefix(name, "META-INF/spring/") && strings.HasSuffix(name, ".replacements")
}

type propEntry struct {
	Key   string
	Value string
}

func parseJavaProperties(data []byte) []propEntry {
	rawLines := strings.Split(strings.ReplaceAll(string(data), "\r\n", "\n"), "\n")
	var logical []string
	var cur strings.Builder
	continuing := false
	for _, line := range rawLines {
		if continuing {
			line = strings.TrimLeft(line, " \t\f")
		} else {
			trimmed := strings.TrimLeft(line, " \t\f")
			if trimmed == "" || strings.HasPrefix(trimmed, "#") || strings.HasPrefix(trimmed, "!") {
				continue
			}
			line = trimmed
		}
		if hasTrailingOddBackslashes(line) {
			cur.WriteString(line[:len(line)-1])
			continuing = true
			continue
		}
		cur.WriteString(line)
		logical = append(logical, cur.String())
		cur.Reset()
		continuing = false
	}
	if cur.Len() > 0 {
		logical = append(logical, cur.String())
	}

	entries := make([]propEntry, 0, len(logical))
	for _, line := range logical {
		sep := findPropSeparator(line)
		if sep < 0 {
			k := strings.TrimSpace(line)
			if k != "" {
				entries = append(entries, propEntry{Key: k})
			}
			continue
		}
		k := strings.TrimSpace(line[:sep])
		v := strings.TrimSpace(line[sep+1:])
		if k != "" {
			entries = append(entries, propEntry{Key: k, Value: v})
		}
	}
	return entries
}

func hasTrailingOddBackslashes(s string) bool {
	count := 0
	for i := len(s) - 1; i >= 0 && s[i] == '\\'; i-- {
		count++
	}
	return count%2 == 1
}

func findPropSeparator(s string) int {
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' {
			i++
			continue
		}
		if s[i] == '=' || s[i] == ':' {
			return i
		}
	}
	return -1
}

func isIgnoredJarEntry(name string, isDep bool) bool {
	upper := strings.ToUpper(name)
	if upper == "META-INF/MANIFEST.MF" || upper == "META-INF/INDEX.LIST" {
		return true
	}
	if strings.HasPrefix(upper, "META-INF/") {
		if strings.HasSuffix(upper, ".SF") || strings.HasSuffix(upper, ".DSA") || strings.HasSuffix(upper, ".RSA") || strings.HasSuffix(upper, ".EC") {
			return true
		}
	}
	if isDep && (name == "module-info.class" || (strings.HasPrefix(name, "META-INF/versions/") && strings.HasSuffix(name, "/module-info.class"))) {
		return true
	}
	return false
}

func formatManifestAttr(key, value string) string {
	line := key + ": " + value
	if len(line) <= 72 {
		return line + "\r\n"
	}
	var b strings.Builder
	b.WriteString(line[:72])
	b.WriteString("\r\n")
	rest := line[72:]
	for len(rest) > 71 {
		b.WriteByte(' ')
		b.WriteString(rest[:71])
		b.WriteString("\r\n")
		rest = rest[71:]
	}
	if len(rest) > 0 {
		b.WriteByte(' ')
		b.WriteString(rest)
		b.WriteString("\r\n")
	}
	return b.String()
}

func copyClassesDir(srcDir, dstDir string) error {
	if err := os.MkdirAll(dstDir, 0o755); err != nil {
		return err
	}
	type copyJob struct {
		src string
		dst string
	}
	var jobs []copyJob
	err := filepath.WalkDir(srcDir, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(srcDir, path)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		target := filepath.Join(dstDir, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		jobs = append(jobs, copyJob{src: path, dst: target})
		return nil
	})
	if err != nil || len(jobs) == 0 {
		return err
	}

	workers := 8
	if len(jobs) < workers {
		workers = len(jobs)
	}
	ch := make(chan copyJob, len(jobs))
	for _, j := range jobs {
		ch <- j
	}
	close(ch)

	var (
		wg       sync.WaitGroup
		errMu    sync.Mutex
		firstErr error
	)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := range ch {
				errMu.Lock()
				failed := firstErr != nil
				errMu.Unlock()
				if failed {
					return
				}
				if err := copySingleFile(j.src, j.dst); err != nil {
					errMu.Lock()
					if firstErr == nil {
						firstErr = err
					}
					errMu.Unlock()
					return
				}
			}
		}()
	}
	wg.Wait()
	return firstErr
}

func printCompileError(stderr io.Writer, subcmd string, err error) {
	var ce *CompileError
	if errors.As(err, &ce) {
		fmt.Fprintln(stderr, ce.Error())
		return
	}
	fmt.Fprintf(stderr, "ja %s: %v\n", subcmd, err)
}

func compileModeLabel(res CompileResult) string {
	mode := "direct"
	if res.CacheHit {
		mode = "cached"
	} else if res.UsedWorker {
		mode = "worker"
	}
	if res.Incremental && res.FileCount > 1 {
		return fmt.Sprintf("%s-inc, %d/%d files", mode, res.CompiledFiles, res.FileCount)
	}
	if res.FileCount > 1 {
		return fmt.Sprintf("%s, %d files", mode, res.FileCount)
	}
	return mode
}

func formatDuration(d time.Duration) string {
	if d < time.Millisecond {
		return fmt.Sprintf("%.2fms", float64(d.Microseconds())/1000.0)
	}
	return fmt.Sprintf("%.1fms", float64(d.Microseconds())/1000.0)
}
