package main

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

type CompileOptions struct {
	Release       string
	EnablePreview bool
	NoCache       bool
	NoDaemon      bool
}

type BuildInputs struct {
	Classpath       []string
	ClasspathTokens []string
	ProcessorPath   []string
	ProcessorTokens []string
}

type CompileResult struct {
	BuildKey      string
	ClassesDir    string
	MainClasses   []MainCandidate
	FileCount     int
	CompiledFiles int
	Incremental   bool
	CacheHit      bool
	UsedWorker    bool
	Diagnostics   string
	Duration      time.Duration
}

type CompileError struct {
	Diagnostics string
}

func (e *CompileError) Error() string {
	if strings.TrimSpace(e.Diagnostics) != "" {
		return strings.TrimRight(e.Diagnostics, "\n")
	}
	return "compilation failed"
}

func collectSources(targetPath string) (sources []sourceFile, label string, isDir bool, err error) {
	info, err := os.Stat(targetPath)
	if err != nil {
		return nil, "", false, err
	}
	absTarget, err := filepath.Abs(targetPath)
	if err != nil {
		return nil, "", false, err
	}

	if !info.IsDir() {
		if !strings.HasSuffix(targetPath, ".java") {
			return nil, "", false, fmt.Errorf("%s is not a .java file", targetPath)
		}
		raw, err := os.ReadFile(absTarget)
		if err != nil {
			return nil, "", false, err
		}
		name := filepath.Base(absTarget)
		return []sourceFile{{AbsPath: absTarget, RelPath: name, Bytes: raw}}, name, false, nil
	}

	scanRoot := absTarget
	var skipTopLevel map[string]bool
	var skipExact string
	if stdMain := filepath.Join(absTarget, "src", "main"); isExistingDir(stdMain) {
		scanRoot = stdMain
		skipTopLevel = map[string]bool{"resources": true}
	} else {
		skipTopLevel = flatRootSkipDirs()
		skipExact = filepath.Join(absTarget, "src", "test")
	}

	collected, err := collectJavaFilesInDir(scanRoot, skipTopLevel, skipExact)
	if err != nil {
		return nil, "", true, err
	}
	if len(collected) == 0 {
		return nil, "", true, fmt.Errorf("no .java files found in %s", targetPath)
	}

	return collected, filepath.Base(absTarget), true, nil
}

func collectMainSourcesIfPresent(projectDir string) ([]sourceFile, string, bool, error) {
	absTarget, err := filepath.Abs(projectDir)
	if err != nil {
		return nil, "", false, err
	}
	label := filepath.Base(absTarget)

	scanRoot := absTarget
	var skipTopLevel map[string]bool
	var skipExact string
	if stdMain := filepath.Join(absTarget, "src", "main"); isExistingDir(stdMain) {
		scanRoot = stdMain
		skipTopLevel = map[string]bool{"resources": true}
	} else {
		skipTopLevel = flatRootSkipDirs()
		skipExact = filepath.Join(absTarget, "src", "test")
	}

	collected, err := collectJavaFilesInDir(scanRoot, skipTopLevel, skipExact)
	if err != nil {
		return nil, "", false, err
	}
	if len(collected) == 0 {
		return nil, label, false, nil
	}
	return collected, label, true, nil
}

func collectTestSources(projectDir string) ([]sourceFile, bool, error) {
	absTarget, err := filepath.Abs(projectDir)
	if err != nil {
		return nil, false, err
	}
	testRoot := filepath.Join(absTarget, "src", "test")
	if !isExistingDir(testRoot) {
		return nil, false, nil
	}

	collected, err := collectJavaFilesInDir(testRoot, map[string]bool{"resources": true}, "")
	if err != nil {
		return nil, false, err
	}
	if len(collected) == 0 {
		return nil, false, nil
	}
	return collected, true, nil
}

func flatRootSkipDirs() map[string]bool {
	return map[string]bool{
		"build":        true,
		"target":       true,
		"out":          true,
		"node_modules": true,
		"test":         true,
	}
}

func projectResourcesDir(projectDir, scope string) string {
	if !isExistingDir(projectDir) {
		return ""
	}
	absDir, err := filepath.Abs(projectDir)
	if err != nil {
		return ""
	}
	resDir := filepath.Join(absDir, "src", scope, "resources")
	if isExistingDir(resDir) {
		return resDir
	}
	return ""
}

func collectJavaFilesInDir(scanRoot string, skipTopLevel map[string]bool, skipExactDir string) ([]sourceFile, error) {
	var collected []sourceFile
	err := filepath.WalkDir(scanRoot, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			if path == scanRoot {
				return nil
			}
			if skipExactDir != "" && path == skipExactDir {
				return filepath.SkipDir
			}
			name := d.Name()
			if strings.HasPrefix(name, ".") {
				return filepath.SkipDir
			}
			if filepath.Dir(path) == scanRoot && skipTopLevel[name] {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(d.Name(), ".java") {
			return nil
		}
		rel, err := filepath.Rel(scanRoot, path)
		if err != nil {
			return err
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		collected = append(collected, sourceFile{
			AbsPath: path,
			RelPath: filepath.ToSlash(rel),
			Bytes:   raw,
		})
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Slice(collected, func(i, j int) bool {
		return collected[i].RelPath < collected[j].RelPath
	})
	return collected, nil
}

func isExistingDir(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}

func compileTarget(jdk JDK, cacheDir, targetPath string, opts CompileOptions) (CompileResult, error) {
	return compileTargetWithInputs(jdk, cacheDir, targetPath, opts, BuildInputs{})
}

func compileTargetWithInputs(jdk JDK, cacheDir, targetPath string, opts CompileOptions, inputs BuildInputs) (CompileResult, error) {
	sources, label, _, err := collectSources(targetPath)
	if err != nil {
		return CompileResult{}, err
	}
	return compileSourcesWithInputs(jdk, cacheDir, label, sources, opts, inputs, true)
}

func compileSourcesWithInputs(jdk JDK, cacheDir, label string, sources []sourceFile, opts CompileOptions, inputs BuildInputs, inspectMain bool) (CompileResult, error) {
	start := time.Now()

	effectiveOpts := opts
	if effectiveOpts.EnablePreview && effectiveOpts.Release == "" && jdk.MajorVersion > 0 {
		effectiveOpts.Release = strconv.Itoa(jdk.MajorVersion)
	}

	allTokens := make([]string, 0, len(inputs.ClasspathTokens)+len(inputs.ProcessorTokens))
	allTokens = append(allTokens, inputs.ClasspathTokens...)
	allTokens = append(allTokens, inputs.ProcessorTokens...)

	key := computeBuildKey(jdk, sources, effectiveOpts, allTokens...)
	entryDir := buildCacheEntryDir(cacheDir, key)

	if !effectiveOpts.NoCache {
		if meta, classesDir, ok := loadCacheEntry(entryDir); ok {
			return CompileResult{
				BuildKey:    key,
				ClassesDir:  classesDir,
				MainClasses: meta.MainClasses,
				FileCount:   len(sources),
				CacheHit:    true,
				Duration:    time.Since(start),
			}, nil
		}
	}

	scopeKey := computeIncrementalScopeKey(jdk, label, sources, effectiveOpts, allTokens)
	if incRes, handled, err := tryIncrementalCompile(jdk, cacheDir, scopeKey, key, entryDir, label, sources, effectiveOpts, inputs, inspectMain, start); err != nil {
		return CompileResult{}, err
	} else if handled {
		return incRes, nil
	}

	tmpRoot := filepath.Join(cacheDir, "tmp")
	if err := os.MkdirAll(tmpRoot, 0o755); err != nil {
		return CompileResult{}, err
	}
	tmpDir, err := os.MkdirTemp(tmpRoot, "build-*")
	if err != nil {
		return CompileResult{}, err
	}
	defer os.RemoveAll(tmpDir)

	tmpClasses := filepath.Join(tmpDir, "classes")
	if err := os.MkdirAll(tmpClasses, 0o755); err != nil {
		return CompileResult{}, err
	}

	var genSrcDir string
	filePaths := make([]string, len(sources))
	for i, src := range sources {
		if src.AbsPath != "" {
			filePaths[i] = src.AbsPath
			continue
		}
		if genSrcDir == "" {
			genSrcDir, err = os.MkdirTemp(tmpRoot, "gensrc-*")
			if err != nil {
				return CompileResult{}, err
			}
			defer os.RemoveAll(genSrcDir)
		}
		dest := filepath.Join(genSrcDir, filepath.FromSlash(src.RelPath))
		if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
			return CompileResult{}, err
		}
		if err := os.WriteFile(dest, src.Bytes, 0o644); err != nil {
			return CompileResult{}, err
		}
		filePaths[i] = dest
	}

	javacOpts := []string{"-d", tmpClasses, "-encoding", "UTF-8", "-parameters"}
	if len(inputs.Classpath) > 0 {
		javacOpts = append(javacOpts, "-cp", strings.Join(inputs.Classpath, string(os.PathListSeparator)))
	}
	if len(inputs.ProcessorPath) > 0 {
		tmpGen := filepath.Join(tmpDir, "generated")
		if err := os.MkdirAll(tmpGen, 0o755); err != nil {
			return CompileResult{}, err
		}
		javacOpts = append(javacOpts,
			"-proc:full",
			"-processorpath", strings.Join(inputs.ProcessorPath, string(os.PathListSeparator)),
			"-s", tmpGen,
		)
	} else {
		javacOpts = append(javacOpts, "-proc:none")
	}
	if effectiveOpts.Release != "" {
		javacOpts = append(javacOpts, "--release", effectiveOpts.Release)
	}
	if effectiveOpts.EnablePreview {
		javacOpts = append(javacOpts, "--enable-preview")
	}

	var diag string
	usedWorker := false

	if !effectiveOpts.NoDaemon {
		resp, err := compileViaDaemon(jdk, cacheDir, javacOpts, filePaths)
		if err == nil {
			usedWorker = true
			diag = resp.Diagnostics
			if !resp.OK {
				return CompileResult{}, &CompileError{Diagnostics: diag}
			}
		} else {
			var unavail daemonUnavailableError
			if !errors.As(err, &unavail) {
				return CompileResult{}, err
			}
		}
	}

	if !usedWorker {
		out, err := compileDirect(jdk, javacOpts, filePaths)
		diag = out
		if err != nil {
			return CompileResult{}, &CompileError{Diagnostics: diag}
		}
	}

	var mainClasses []MainCandidate
	if inspectMain {
		mainClasses, err = findMainClasses(tmpClasses)
		if err != nil {
			return CompileResult{}, fmt.Errorf("inspect compiled classes: %w", err)
		}
	}

	meta := CacheMeta{
		SourceName:  label,
		MainClasses: mainClasses,
	}
	if err := commitCacheEntry(cacheDir, tmpDir, entryDir, meta, effectiveOpts.NoCache); err != nil {
		return CompileResult{}, err
	}

	classesDir := filepath.Join(entryDir, "classes")
	if !effectiveOpts.NoCache && scopeKey != "" && len(sources) >= 2 {
		if st, err := buildFullIncState(key, classesDir, sources); err == nil {
			_ = saveIncState(cacheDir, scopeKey, st)
		}
	}

	return CompileResult{
		BuildKey:      key,
		ClassesDir:    classesDir,
		MainClasses:   mainClasses,
		FileCount:     len(sources),
		CompiledFiles: len(sources),
		CacheHit:      false,
		UsedWorker:    usedWorker,
		Diagnostics:   diag,
		Duration:      time.Since(start),
	}, nil
}

func compileDirect(jdk JDK, options, filePaths []string) (string, error) {
	args := make([]string, 0, len(options)+len(filePaths))
	args = append(args, options...)
	args = append(args, filePaths...)
	cmd := exec.Command(jdk.Javac, args...)
	out, err := cmd.CombinedOutput()
	return string(out), err
}
