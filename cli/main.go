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

func (values *stringSliceFlag) String() string { return strings.Join(*values, " ") }
func (values *stringSliceFlag) Set(value string) error {
	*values = append(*values, value)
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

func printUsage(writer io.Writer) {
	fmt.Fprint(writer, `ja - fast Java build and run tool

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
	flagSet := flag.NewFlagSet("run", flag.ContinueOnError)
	flagSet.SetOutput(stderr)

	var options CompileOptions
	var explicitMain string
	var showTiming bool
	var jvmArgs stringSliceFlag

	flagSet.StringVar(&options.Release, "release", "", "target Java release")
	flagSet.BoolVar(&options.EnablePreview, "enable-preview", false, "enable preview features")
	flagSet.StringVar(&explicitMain, "main", "", "main class name")
	flagSet.Var(&jvmArgs, "jvm-arg", "extra JVM argument")
	flagSet.BoolVar(&options.NoCache, "no-cache", false, "bypass build cache")
	flagSet.BoolVar(&options.NoDaemon, "no-daemon", false, "disable persistent compiler worker")
	flagSet.BoolVar(&showTiming, "timing", false, "print timings")

	if err := flagSet.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}

	remainingArgs := flagSet.Args()
	targetPath := "."
	var programArgs []string
	if len(remainingArgs) > 0 {
		if strings.HasPrefix(remainingArgs[0], "-") {
			programArgs = remainingArgs
		} else {
			targetPath = remainingArgs[0]
			programArgs = remainingArgs[1:]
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
	var depsDuration time.Duration
	if isExistingDir(targetPath) {
		manifest, hasManifest, err := loadManifest(targetPath)
		if err != nil {
			fmt.Fprintf(stderr, "ja run: %v\n", err)
			return 1
		}
		if hasManifest {
			if options.Release == "" && manifest.Java > 0 {
				options.Release = strconv.Itoa(manifest.Java)
			}
			if explicitMain == "" && manifest.Main != "" {
				explicitMain = manifest.Main
			}
			depsStart := time.Now()
			deps, err = resolveProjectDeps(jdk, cacheDir, targetPath, manifest, options, false)
			depsDuration = time.Since(depsStart)
			if err != nil {
				printCompileError(stderr, "run", err)
				return 1
			}
		}
	}

	compileResult, err := compileTargetWithInputs(jdk, cacheDir, targetPath, options, deps.BuildInputs())
	if err != nil {
		printCompileError(stderr, "run", err)
		return 1
	}
	if strings.TrimSpace(compileResult.Diagnostics) != "" {
		fmt.Fprint(stderr, compileResult.Diagnostics)
	}

	absTarget, _ := filepath.Abs(targetPath)
	mainClass, err := selectMainClass(compileResult.MainClasses, filepath.Base(absTarget), explicitMain)
	if err != nil {
		fmt.Fprintf(stderr, "ja run: %v\n", err)
		return 1
	}

	runClasspath := []string{compileResult.ClassesDir}
	if mainResourcesDir := projectResourcesDir(targetPath, "main"); mainResourcesDir != "" {
		runClasspath = append(runClasspath, mainResourcesDir)
	}
	runClasspath = append(runClasspath, deps.Classpaths()...)
	javaArgs := make([]string, 0, len(jvmArgs)+len(programArgs)+4)
	if options.EnablePreview {
		javaArgs = append(javaArgs, "--enable-preview")
	}
	javaArgs = append(javaArgs, jvmArgs...)
	javaArgs = append(javaArgs, "-cp", strings.Join(runClasspath, string(os.PathListSeparator)), mainClass)
	javaArgs = append(javaArgs, programArgs...)

	runStart := time.Now()
	exitCode, err := execJava(jdk.Java, javaArgs, stdin, stdout, stderr)
	runDuration := time.Since(runStart)

	if showTiming {
		if len(deps.AllEntries()) > 0 {
			fmt.Fprintf(stderr, "ja: deps %s (%d), compile %s (%s), run %s, total %s\n",
				formatDuration(depsDuration),
				len(deps.AllEntries()),
				formatDuration(compileResult.Duration),
				compileModeLabel(compileResult),
				formatDuration(runDuration),
				formatDuration(time.Since(totalStart)),
			)
		} else {
			fmt.Fprintf(stderr, "ja: compile %s (%s), run %s, total %s\n",
				formatDuration(compileResult.Duration),
				compileModeLabel(compileResult),
				formatDuration(runDuration),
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
	reorderedArgs := reorderBuildArgs(args)

	flagSet := flag.NewFlagSet("build", flag.ContinueOnError)
	flagSet.SetOutput(stderr)

	var options CompileOptions
	var outputPath string
	var explicitMain string
	var showTiming bool

	flagSet.StringVar(&outputPath, "o", "", "output .jar file or directory")
	flagSet.StringVar(&options.Release, "release", "", "target Java release")
	flagSet.BoolVar(&options.EnablePreview, "enable-preview", false, "enable preview features")
	flagSet.StringVar(&explicitMain, "main", "", "Main-Class for JAR manifest")
	flagSet.BoolVar(&options.NoCache, "no-cache", false, "bypass build cache")
	flagSet.BoolVar(&options.NoDaemon, "no-daemon", false, "disable persistent compiler worker")
	flagSet.BoolVar(&showTiming, "timing", false, "print timings")

	if err := flagSet.Parse(reorderedArgs); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}

	positionalArgs := flagSet.Args()
	if len(positionalArgs) > 1 {
		fmt.Fprintln(stderr, "ja build: expected a single <file.java|dir>")
		return 2
	}
	targetPath := "."
	if len(positionalArgs) == 1 {
		targetPath = positionalArgs[0]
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
	var depsDuration time.Duration
	if isExistingDir(targetPath) {
		loadedManifest, hasManifest, err := loadManifest(targetPath)
		if err != nil {
			fmt.Fprintf(stderr, "ja build: %v\n", err)
			return 1
		}
		if hasManifest {
			manifest = loadedManifest
			if options.Release == "" && loadedManifest.Java > 0 {
				options.Release = strconv.Itoa(loadedManifest.Java)
			}
			if explicitMain == "" && loadedManifest.Main != "" {
				explicitMain = loadedManifest.Main
			}
			depsStart := time.Now()
			deps, err = resolveProjectDeps(jdk, cacheDir, targetPath, loadedManifest, options, false)
			depsDuration = time.Since(depsStart)
			if err != nil {
				printCompileError(stderr, "build", err)
				return 1
			}
		}
	}

	compileResult, err := compileTargetWithInputs(jdk, cacheDir, targetPath, options, deps.BuildInputs())
	if err != nil {
		printCompileError(stderr, "build", err)
		return 1
	}
	if strings.TrimSpace(compileResult.Diagnostics) != "" {
		fmt.Fprint(stderr, compileResult.Diagnostics)
	}

	absTarget, _ := filepath.Abs(targetPath)
	targetLabel := filepath.Base(absTarget)
	if outputPath == "" {
		baseName := strings.TrimSuffix(targetLabel, ".java")
		if manifest != nil && manifest.Name != "" {
			baseName = manifest.Name
		}
		outputPath = baseName + ".jar"
	}

	mainResourcesDir := projectResourcesDir(targetPath, "main")

	packStart := time.Now()
	if strings.HasSuffix(outputPath, ".jar") {
		mainClass := explicitMain
		if mainClass == "" {
			if detected, err := selectMainClass(compileResult.MainClasses, targetLabel, ""); err == nil {
				mainClass = detected
			}
		}
		if err := writeFatJar(outputPath, compileResult.ClassesDir, mainResourcesDir, deps.Classpaths(), mainClass); err != nil {
			fmt.Fprintf(stderr, "ja build: write jar %s: %v\n", outputPath, err)
			return 1
		}
	} else {
		if err := copyClassesDir(compileResult.ClassesDir, outputPath); err != nil {
			fmt.Fprintf(stderr, "ja build: write classes to %s: %v\n", outputPath, err)
			return 1
		}
		if mainResourcesDir != "" {
			if err := copyClassesDir(mainResourcesDir, outputPath); err != nil {
				fmt.Fprintf(stderr, "ja build: write resources to %s: %v\n", outputPath, err)
				return 1
			}
		}
	}
	packDuration := time.Since(packStart)

	if showTiming {
		if len(deps.AllEntries()) > 0 {
			fmt.Fprintf(stderr, "ja: deps %s (%d), compile %s (%s), output %s, total %s\n",
				formatDuration(depsDuration),
				len(deps.AllEntries()),
				formatDuration(compileResult.Duration),
				compileModeLabel(compileResult),
				formatDuration(packDuration),
				formatDuration(time.Since(totalStart)),
			)
		} else {
			fmt.Fprintf(stderr, "ja: compile %s (%s), output %s, total %s\n",
				formatDuration(compileResult.Duration),
				compileModeLabel(compileResult),
				formatDuration(packDuration),
				formatDuration(time.Since(totalStart)),
			)
		}
	}

	_ = stdout
	return 0
}

func cmdLint(args []string, stdout, stderr io.Writer) int {
	reorderedArgs := reorderLintArgs(args)
	flagSet := flag.NewFlagSet("lint", flag.ContinueOnError)
	flagSet.SetOutput(stderr)

	var options LintOptions
	var asJSON bool
	var strict bool
	var showTiming bool

	flagSet.StringVar(&options.File, "file", "", "single .java file to lint")
	flagSet.BoolVar(&asJSON, "json", false, "output diagnostics as JSON")
	flagSet.BoolVar(&strict, "strict", false, "treat warn rules as blocking errors")
	flagSet.StringVar(&options.Release, "release", "", "target Java release")
	flagSet.BoolVar(&options.EnablePreview, "enable-preview", false, "enable preview features")
	flagSet.BoolVar(&options.NoDaemon, "no-daemon", false, "disable persistent compiler worker")
	flagSet.BoolVar(&showTiming, "timing", false, "print timings")

	if err := flagSet.Parse(reorderedArgs); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}

	positionalArgs := flagSet.Args()
	if len(positionalArgs) > 1 {
		fmt.Fprintln(stderr, "ja lint: expected at most one directory or file")
		return 2
	}

	projectDir := "."
	if len(positionalArgs) == 1 {
		if strings.HasSuffix(positionalArgs[0], ".java") && options.File == "" {
			options.File = positionalArgs[0]
		} else {
			projectDir = positionalArgs[0]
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

	lintResult, err := runLint(jdk, cacheDir, projectDir, options)
	if err != nil {
		fmt.Fprintf(stderr, "ja lint: %v\n", err)
		return 1
	}

	workingDir, _ := os.Getwd()
	if asJSON {
		outputDiagnostics := make([]LintDiagnostic, len(lintResult.Diagnostics))
		for i, diagnostic := range lintResult.Diagnostics {
			diagnostic.File = displayLintPath(diagnostic.File, workingDir)
			outputDiagnostics[i] = diagnostic
		}
		encoded, err := json.MarshalIndent(outputDiagnostics, "", "  ")
		if err != nil {
			fmt.Fprintf(stderr, "ja lint: encode json: %v\n", err)
			return 1
		}
		fmt.Fprintln(stdout, string(encoded))
	} else {
		for _, diagnostic := range lintResult.Diagnostics {
			displayPath := displayLintPath(diagnostic.File, workingDir)
			if diagnostic.Column > 0 {
				fmt.Fprintf(stdout, "%s:%d:%d %s [%s] %s\n", displayPath, diagnostic.Line, diagnostic.Column, diagnostic.Severity, diagnostic.Rule, diagnostic.Message)
			} else {
				fmt.Fprintf(stdout, "%s:%d %s [%s] %s\n", displayPath, diagnostic.Line, diagnostic.Severity, diagnostic.Rule, diagnostic.Message)
			}
		}
	}

	if showTiming {
		mode := "direct"
		if lintResult.UsedWorker {
			mode = "worker"
		}
		fmt.Fprintf(stderr, "ja: lint %s (%s, %d files, %d findings)\n",
			formatDuration(lintResult.Duration),
			mode,
			lintResult.FileCount,
			len(lintResult.Diagnostics),
		)
	}

	if hasBlockingLintFindings(lintResult.Diagnostics, lintResult.Manifest, strict) {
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

func cmdInit(args []string, stdout, stderr io.Writer) int {
	flagSet := flag.NewFlagSet("init", flag.ContinueOnError)
	flagSet.SetOutput(stderr)

	var org string
	var javaVersion int
	flagSet.StringVar(&org, "org", "", "organization identifier (e.g. com.xavi)")
	flagSet.IntVar(&javaVersion, "java", 0, "target Java major version")

	if err := flagSet.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}

	workingDir, err := os.Getwd()
	if err != nil {
		fmt.Fprintf(stderr, "ja init: %v\n", err)
		return 1
	}

	if _, exists, err := loadManifest(workingDir); err != nil {
		fmt.Fprintf(stderr, "ja init: %v\n", err)
		return 1
	} else if exists {
		fmt.Fprintln(stderr, "ja init: ja.toml already exists")
		return 1
	}

	name := filepath.Base(workingDir)
	if flagSet.NArg() == 1 {
		name = flagSet.Arg(0)
	} else if flagSet.NArg() > 1 {
		fmt.Fprintln(stderr, "ja init: expected at most one project name")
		return 2
	}

	if javaVersion == 0 {
		cacheDir, _ := resolveCacheDir()
		if jdk, err := detectJDK(cacheDir); err == nil && jdk.MajorVersion > 0 {
			javaVersion = jdk.MajorVersion
		} else {
			javaVersion = 21
		}
	}

	manifest := &Manifest{
		Org:  org,
		Name: name,
		Java: javaVersion,
		Main: "Main",
	}
	if err := saveManifest(workingDir, manifest); err != nil {
		fmt.Fprintf(stderr, "ja init: %v\n", err)
		return 1
	}

	mainDir := filepath.Join(workingDir, "src", "main")
	testDir := filepath.Join(workingDir, "src", "test")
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

	fmt.Fprintf(stdout, "initialized %s (java %d)\n", name, javaVersion)
	return 0
}

func cmdAdd(args []string, stdout, stderr io.Writer) int {
	reorderedArgs := reorderAddArgs(args)
	flagSet := flag.NewFlagSet("add", flag.ContinueOnError)
	flagSet.SetOutput(stderr)

	var alias string
	var asProcessor bool
	var asTest bool
	flagSet.StringVar(&alias, "name", "", "local dependency alias name")
	flagSet.BoolVar(&asProcessor, "processor", false, "add as a compile-time JSR-269 annotation processor")
	flagSet.BoolVar(&asTest, "test", false, "add as a test-only source or JAR dependency")

	if err := flagSet.Parse(reorderedArgs); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if asProcessor && asTest {
		fmt.Fprintln(stderr, "ja add: cannot combine --processor and --test")
		return 2
	}
	if flagSet.NArg() != 1 {
		fmt.Fprintln(stderr, "ja add: expected a dependency spec (<path>, <repo>@<ref>, or <group>:<artifact>:<version>)")
		return 2
	}
	spec := strings.TrimSpace(flagSet.Arg(0))

	workingDir, err := os.Getwd()
	if err != nil {
		fmt.Fprintf(stderr, "ja add: %v\n", err)
		return 1
	}
	manifest, exists, err := loadManifest(workingDir)
	if err != nil {
		fmt.Fprintf(stderr, "ja add: %v\n", err)
		return 1
	}
	if !exists {
		fmt.Fprintln(stderr, "ja add: no ja.toml found; run `ja init` first")
		return 1
	}

	originalManifest, _ := os.ReadFile(filepath.Join(workingDir, manifestFileName))
	restore := func() {
		if len(originalManifest) > 0 {
			_ = writeFileAtomic(filepath.Join(workingDir, manifestFileName), originalManifest)
		}
	}

	var section, entryKey, entryValue, addedLabel string
	switch {
	case asProcessor:
		if manifest.Processors == nil {
			manifest.Processors = make(map[string]string)
		}
		if isLocalDepSpec(workingDir, spec) {
			localPath := resolveLocalPath(workingDir, spec)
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
			manifest.Processors[alias] = spec
			section, entryKey, entryValue = "processors", alias, spec
			addedLabel = "processor " + alias + " -> " + spec
		} else {
			mavenCoord, err := parseMavenCoord(spec)
			if err != nil {
				fmt.Fprintf(stderr, "ja add: %v\n", err)
				return 1
			}
			if err := checkProcessorSupported(mavenCoord); err != nil {
				fmt.Fprintf(stderr, "ja add: %v\n", err)
				return 1
			}
			manifest.Processors[mavenCoord.GA()] = mavenCoord.Version
			section, entryKey, entryValue = "processors", mavenCoord.GA(), mavenCoord.Version
			addedLabel = "processor " + mavenCoord.String()
		}

	case asTest:
		if manifest.Test.Dependencies == nil {
			manifest.Test.Dependencies = make(map[string]string)
		}
		if isLocalDepSpec(workingDir, spec) {
			localPath := resolveLocalPath(workingDir, spec)
			if _, err := os.Stat(localPath); err != nil {
				fmt.Fprintf(stderr, "ja add: %v\n", err)
				return 1
			}
			if alias == "" {
				if isExistingDir(localPath) {
					if subManifest, ok, _ := loadManifest(localPath); ok && subManifest.Name != "" {
						alias = subManifest.Name
					}
				}
				if alias == "" {
					alias = strings.TrimSuffix(filepath.Base(localPath), ".jar")
				}
			}
			manifest.Test.Dependencies[alias] = spec
			section, entryKey, entryValue = "test.dependencies", alias, spec
			addedLabel = "test " + alias + " -> " + spec
		} else if looksLikeMavenSpec(spec) {
			fmt.Fprintln(stderr, "ja add: --test Maven dependencies are not yet supported; pass a local folder, local .jar, or Git repo@ref")
			return 1
		} else {
			gitSpec, err := parseGitSpec(spec)
			if err != nil {
				fmt.Fprintf(stderr, "ja add: %v\n", err)
				return 1
			}
			if alias == "" {
				alias = strings.TrimSuffix(filepath.Base(normalizeGitRepoKey(gitSpec.URL)), ".git")
			}
			manifest.Test.Dependencies[alias] = spec
			section, entryKey, entryValue = "test.dependencies", alias, spec
			addedLabel = "test " + alias + " -> " + spec
		}

	case isLocalDepSpec(workingDir, spec):
		localPath := resolveLocalPath(workingDir, spec)
		if _, err := os.Stat(localPath); err != nil {
			fmt.Fprintf(stderr, "ja add: %v\n", err)
			return 1
		}
		if alias == "" {
			if isExistingDir(localPath) {
				if subManifest, ok, _ := loadManifest(localPath); ok && subManifest.Name != "" {
					alias = subManifest.Name
				}
			}
			if alias == "" {
				alias = strings.TrimSuffix(filepath.Base(localPath), ".jar")
			}
		}
		if manifest.Dependencies == nil {
			manifest.Dependencies = make(map[string]string)
		}
		manifest.Dependencies[alias] = spec
		section, entryKey, entryValue = "dependencies", alias, spec
		addedLabel = alias + " -> " + spec

	case looksLikeMavenSpec(spec):
		mavenCoord, err := parseMavenCoord(spec)
		if err != nil {
			fmt.Fprintf(stderr, "ja add: %v\n", err)
			return 1
		}
		if manifest.Maven == nil {
			manifest.Maven = make(map[string]string)
		}
		manifest.Maven[mavenCoord.GA()] = mavenCoord.Version
		section, entryKey, entryValue = "maven", mavenCoord.GA(), mavenCoord.Version
		addedLabel = mavenCoord.String()

	default:
		gitSpec, err := parseGitSpec(spec)
		if err != nil {
			fmt.Fprintf(stderr, "ja add: %v\n", err)
			return 1
		}
		if alias == "" {
			alias = strings.TrimSuffix(filepath.Base(normalizeGitRepoKey(gitSpec.URL)), ".git")
		}
		if manifest.Dependencies == nil {
			manifest.Dependencies = make(map[string]string)
		}
		manifest.Dependencies[alias] = spec
		section, entryKey, entryValue = "dependencies", alias, spec
		addedLabel = alias + " -> " + spec
	}

	if err := upsertManifestEntry(workingDir, section, entryKey, entryValue); err != nil {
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

	var options CompileOptions
	if manifest.Java > 0 {
		options.Release = strconv.Itoa(manifest.Java)
	}
	deps, err := resolveProjectDeps(jdk, cacheDir, workingDir, manifest, options, true)
	if err != nil {
		restore()
		fmt.Fprintf(stderr, "ja add: %v\n", err)
		return 1
	}

	allDeps := deps.AllEntries()
	reflectionCount := 0
	for _, entry := range allDeps {
		if entry.UsesReflection {
			reflectionCount++
		}
	}
	fmt.Fprintf(stdout, "added %s (%d resolved dependencies, %d using java.lang.reflect)\n", addedLabel, len(allDeps), reflectionCount)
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
	var flags, positional []string
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			positional = append(positional, args[i+1:]...)
			break
		}
		if strings.HasPrefix(arg, "-") && arg != "-" {
			flags = append(flags, arg)
			if !strings.Contains(arg, "=") && (arg == "-name" || arg == "--name") && i+1 < len(args) {
				i++
				flags = append(flags, args[i])
			}
		} else {
			positional = append(positional, arg)
		}
	}
	return append(flags, positional...)
}

func cmdSync(args []string, stdout, stderr io.Writer) int {
	if len(args) > 1 {
		fmt.Fprintln(stderr, "ja sync: expected at most one directory")
		return 2
	}
	projectDir := "."
	if len(args) == 1 {
		projectDir = args[0]
	}

	manifest, exists, err := loadManifest(projectDir)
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

	var options CompileOptions
	if manifest.Java > 0 {
		options.Release = strconv.Itoa(manifest.Java)
	}
	deps, err := resolveProjectDeps(jdk, cacheDir, projectDir, manifest, options, true)
	if err != nil {
		fmt.Fprintf(stderr, "ja sync: %v\n", err)
		return 1
	}

	allDeps := deps.AllEntries()
	reflectionCount := 0
	for _, entry := range allDeps {
		if entry.UsesReflection {
			reflectionCount++
		}
	}
	fmt.Fprintf(stdout, "synced %d dependencies (%d using java.lang.reflect)\n", len(allDeps), reflectionCount)
	return 0
}

func cmdDeps(args []string, stdout, stderr io.Writer) int {
	flagSet := flag.NewFlagSet("deps", flag.ContinueOnError)
	flagSet.SetOutput(stderr)
	var asJSON bool
	flagSet.BoolVar(&asJSON, "json", false, "output dependencies as JSON")

	var flags, positional []string
	for _, arg := range args {
		if strings.HasPrefix(arg, "-") && arg != "-" {
			flags = append(flags, arg)
		} else {
			positional = append(positional, arg)
		}
	}
	if err := flagSet.Parse(append(flags, positional...)); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if flagSet.NArg() > 1 {
		fmt.Fprintln(stderr, "ja deps: expected at most one directory")
		return 2
	}
	projectDir := "."
	if flagSet.NArg() == 1 {
		projectDir = flagSet.Arg(0)
	}

	manifest, exists, err := loadManifest(projectDir)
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

	var options CompileOptions
	if manifest.Java > 0 {
		options.Release = strconv.Itoa(manifest.Java)
	}
	deps, err := resolveProjectDeps(jdk, cacheDir, projectDir, manifest, options, false)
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
		for i, entry := range allDeps {
			items[i] = depJSON{
				Kind:           entry.Kind,
				Name:           entry.Name,
				Spec:           entry.Spec,
				UsesReflection: entry.UsesReflection,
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

	for _, entry := range allDeps {
		reflectionLabel := "no"
		if entry.UsesReflection {
			reflectionLabel = "yes"
		}
		fmt.Fprintf(stdout, "%-10s %-40s reflection=%-3s %s\n", entry.Kind, entry.Name, reflectionLabel, entry.Spec)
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
		status := getDaemonStatus(jdk, cacheDir)
		if status.Running {
			fmt.Fprintf(stdout, "running (pid=%d, jdk=%s, socket=%s)\n", status.PID, status.JDKVersion, status.SocketPath)
		} else {
			fmt.Fprintf(stdout, "stopped (jdk=%s, socket=%s)\n", status.JDKVersion, status.SocketPath)
		}
		return 0
	case "start":
		socketPath, err := ensureDaemonRunning(jdk, cacheDir)
		if err != nil {
			fmt.Fprintf(stderr, "ja daemon start: %v\n", err)
			return 1
		}
		status := getDaemonStatus(jdk, cacheDir)
		fmt.Fprintf(stdout, "started (pid=%d, jdk=%s, socket=%s)\n", status.PID, status.JDKVersion, socketPath)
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
	flagSet := flag.NewFlagSet("clean", flag.ContinueOnError)
	flagSet.SetOutput(stderr)
	var cleanAll bool
	flagSet.BoolVar(&cleanAll, "all", false, "also remove cached downloaded dependencies")
	if err := flagSet.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if flagSet.NArg() != 0 {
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
	subdirs := []string{"builds", "incremental", "worker", "tmp"}
	if cleanAll {
		subdirs = append(subdirs, "deps")
	}
	for _, subdir := range subdirs {
		if err := os.RemoveAll(filepath.Join(cacheDir, subdir)); err != nil {
			fmt.Fprintf(stderr, "ja clean: remove %s: %v\n", subdir, err)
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

	signalCh := make(chan os.Signal, 2)
	signal.Notify(signalCh, syscall.SIGINT, syscall.SIGTERM)
	done := make(chan struct{})
	go func() {
		for {
			select {
			case receivedSignal := <-signalCh:
				if cmd.Process != nil {
					_ = cmd.Process.Signal(receivedSignal)
				}
			case <-done:
				return
			}
		}
	}()

	err := cmd.Wait()
	close(done)
	signal.Stop(signalCh)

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
			for _, prop := range parseJavaProperties(data) {
				if commaSeen[name][prop.Key] == nil {
					commaSeen[name][prop.Key] = make(map[string]bool)
				}
				for _, part := range strings.Split(prop.Value, ",") {
					value := strings.TrimSpace(part)
					if value == "" || commaSeen[name][prop.Key][value] {
						continue
					}
					commaSeen[name][prop.Key][value] = true
					commaProps[name][prop.Key] = append(commaProps[name][prop.Key], value)
				}
			}
			return true
		}
		if isPlainMergedProperties(name) {
			if plainProps[name] == nil {
				plainProps[name] = make(map[string]string)
			}
			for _, prop := range parseJavaProperties(data) {
				if _, exists := plainProps[name][prop.Key]; !exists {
					plainProps[name][prop.Key] = prop.Value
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
		return filepath.WalkDir(dir, func(path string, entry fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if entry.IsDir() {
				return nil
			}
			relPath, err := filepath.Rel(dir, path)
			if err != nil {
				return err
			}
			name := filepath.ToSlash(relPath)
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
		zipReader, err := zip.OpenReader(path)
		if err != nil {
			return err
		}
		defer zipReader.Close()
		for _, zipFile := range zipReader.File {
			if zipFile.FileInfo().IsDir() {
				continue
			}
			name := filepath.ToSlash(strings.TrimPrefix(zipFile.Name, "./"))
			if name == "" || strings.HasSuffix(name, "/") || isIgnoredJarEntry(name, true) {
				continue
			}
			if strings.HasPrefix(name, "META-INF/versions/") {
				hasMultiRelease = true
			}
			if !isMergedMetadata(name) {
				continue
			}
			readCloser, err := zipFile.Open()
			if err != nil {
				return err
			}
			raw, err := io.ReadAll(readCloser)
			_ = readCloser.Close()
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
	for _, classpath := range depClasspaths {
		statInfo, err := os.Stat(classpath)
		if err != nil {
			return err
		}
		if statInfo.IsDir() {
			if err := addDir(classpath, true); err != nil {
				return err
			}
		} else if strings.HasSuffix(classpath, ".jar") {
			depJars = append(depJars, classpath)
			if err := scanDepJarMetadata(classpath); err != nil {
				return err
			}
		}
	}

	mergedMeta := make(map[string][]byte)
	for metaName, lines := range lineLists {
		mergedMeta[metaName] = []byte(strings.Join(lines, "\n") + "\n")
	}
	for metaName, propsMap := range commaProps {
		keys := make([]string, 0, len(propsMap))
		for key := range propsMap {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		var builder strings.Builder
		for _, key := range keys {
			builder.WriteString(key)
			builder.WriteByte('=')
			builder.WriteString(strings.Join(propsMap[key], ","))
			builder.WriteByte('\n')
		}
		mergedMeta[metaName] = []byte(builder.String())
	}
	for metaName, propsMap := range plainProps {
		keys := make([]string, 0, len(propsMap))
		for key := range propsMap {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		var builder strings.Builder
		for _, key := range keys {
			builder.WriteString(key)
			builder.WriteByte('=')
			builder.WriteString(propsMap[key])
			builder.WriteByte('\n')
		}
		mergedMeta[metaName] = []byte(builder.String())
	}

	tempFile, err := os.CreateTemp(filepath.Dir(jarPath), ".ja-jar-*.tmp")
	if err != nil {
		return err
	}
	tempPath := tempFile.Name()
	success := false
	defer func() {
		if !success {
			_ = tempFile.Close()
			_ = os.Remove(tempPath)
		}
	}()

	bufWriter := bufio.NewWriterSize(tempFile, 256*1024)
	zipWriter := zip.NewWriter(bufWriter)
	writtenDirs := make(map[string]bool)
	writtenFiles := make(map[string]bool)

	ensureParentDirs := func(entryName string) error {
		for offset := 0; ; {
			slashIndex := strings.IndexByte(entryName[offset:], '/')
			if slashIndex < 0 {
				return nil
			}
			dirName := entryName[:offset+slashIndex+1]
			offset += slashIndex + 1
			if dirName == "/" || writtenDirs[dirName] {
				continue
			}
			writtenDirs[dirName] = true
			dirHeader := &zip.FileHeader{
				Name:   dirName,
				Method: zip.Store,
			}
			dirHeader.SetMode(0o755 | os.ModeDir)
			if _, err := zipWriter.CreateHeader(dirHeader); err != nil {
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
		entryWriter, err := zipWriter.CreateHeader(header)
		if err != nil {
			return err
		}
		_, err = entryWriter.Write(data)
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
			zipReader, err := zip.OpenReader(depJar)
			if err != nil {
				return err
			}
			defer zipReader.Close()
			for _, zipFile := range zipReader.File {
				if zipFile.FileInfo().IsDir() {
					continue
				}
				name := filepath.ToSlash(strings.TrimPrefix(zipFile.Name, "./"))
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
				if zipFile.Name == name {
					if err := zipWriter.Copy(zipFile); err != nil {
						return err
					}
					continue
				}
				readCloser, err := zipFile.Open()
				if err != nil {
					return err
				}
				raw, err := io.ReadAll(readCloser)
				_ = readCloser.Close()
				if err != nil {
					return err
				}
				header := &zip.FileHeader{
					Name:   name,
					Method: zip.Deflate,
				}
				entryWriter, err := zipWriter.CreateHeader(header)
				if err != nil {
					return err
				}
				if _, err := entryWriter.Write(raw); err != nil {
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

	if err := zipWriter.Close(); err != nil {
		return err
	}
	if err := bufWriter.Flush(); err != nil {
		return err
	}
	if err := tempFile.Close(); err != nil {
		return err
	}
	if err := os.Rename(tempPath, jarPath); err != nil {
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
	var logicalLines []string
	var currentLine strings.Builder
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
			currentLine.WriteString(line[:len(line)-1])
			continuing = true
			continue
		}
		currentLine.WriteString(line)
		logicalLines = append(logicalLines, currentLine.String())
		currentLine.Reset()
		continuing = false
	}
	if currentLine.Len() > 0 {
		logicalLines = append(logicalLines, currentLine.String())
	}

	entries := make([]propEntry, 0, len(logicalLines))
	for _, line := range logicalLines {
		separatorIndex := findPropSeparator(line)
		if separatorIndex < 0 {
			key := strings.TrimSpace(line)
			if key != "" {
				entries = append(entries, propEntry{Key: key})
			}
			continue
		}
		key := strings.TrimSpace(line[:separatorIndex])
		value := strings.TrimSpace(line[separatorIndex+1:])
		if key != "" {
			entries = append(entries, propEntry{Key: key, Value: value})
		}
	}
	return entries
}

func hasTrailingOddBackslashes(line string) bool {
	count := 0
	for i := len(line) - 1; i >= 0 && line[i] == '\\'; i-- {
		count++
	}
	return count%2 == 1
}

func findPropSeparator(line string) int {
	for i := 0; i < len(line); i++ {
		if line[i] == '\\' {
			i++
			continue
		}
		if line[i] == '=' || line[i] == ':' {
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
	var builder strings.Builder
	builder.WriteString(line[:72])
	builder.WriteString("\r\n")
	remaining := line[72:]
	for len(remaining) > 71 {
		builder.WriteByte(' ')
		builder.WriteString(remaining[:71])
		builder.WriteString("\r\n")
		remaining = remaining[71:]
	}
	if len(remaining) > 0 {
		builder.WriteByte(' ')
		builder.WriteString(remaining)
		builder.WriteString("\r\n")
	}
	return builder.String()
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
	err := filepath.WalkDir(srcDir, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		relPath, err := filepath.Rel(srcDir, path)
		if err != nil {
			return err
		}
		if relPath == "." {
			return nil
		}
		target := filepath.Join(dstDir, relPath)
		if entry.IsDir() {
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
	jobsCh := make(chan copyJob, len(jobs))
	for _, job := range jobs {
		jobsCh <- job
	}
	close(jobsCh)

	var (
		waitGroup sync.WaitGroup
		errMutex  sync.Mutex
		firstErr  error
	)
	for i := 0; i < workers; i++ {
		waitGroup.Add(1)
		go func() {
			defer waitGroup.Done()
			for job := range jobsCh {
				errMutex.Lock()
				failed := firstErr != nil
				errMutex.Unlock()
				if failed {
					return
				}
				if err := copySingleFile(job.src, job.dst); err != nil {
					errMutex.Lock()
					if firstErr == nil {
						firstErr = err
					}
					errMutex.Unlock()
					return
				}
			}
		}()
	}
	waitGroup.Wait()
	return firstErr
}

func printCompileError(stderr io.Writer, subcommand string, err error) {
	var compileErr *CompileError
	if errors.As(err, &compileErr) {
		fmt.Fprintln(stderr, compileErr.Error())
		return
	}
	fmt.Fprintf(stderr, "ja %s: %v\n", subcommand, err)
}

func compileModeLabel(result CompileResult) string {
	mode := "direct"
	if result.CacheHit {
		mode = "cached"
	} else if result.UsedWorker {
		mode = "worker"
	}
	if result.Incremental && result.FileCount > 1 {
		return fmt.Sprintf("%s-inc, %d/%d files", mode, result.CompiledFiles, result.FileCount)
	}
	if result.FileCount > 1 {
		return fmt.Sprintf("%s, %d files", mode, result.FileCount)
	}
	return mode
}

func formatDuration(duration time.Duration) string {
	if duration < time.Millisecond {
		return fmt.Sprintf("%.2fms", float64(duration.Microseconds())/1000.0)
	}
	return fmt.Sprintf("%.1fms", float64(duration.Microseconds())/1000.0)
}
