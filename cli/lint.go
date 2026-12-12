package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

type LintDiagnostic struct {
	File     string `json:"file"`
	Line     int    `json:"line"`
	Column   int    `json:"column,omitempty"`
	Severity string `json:"severity"`
	Rule     string `json:"rule"`
	Message  string `json:"message"`
}

type LintOptions struct {
	File          string
	Release       string
	EnablePreview bool
	NoDaemon      bool
}

type LintResult struct {
	Diagnostics []LintDiagnostic
	Manifest    *Manifest
	FileCount   int
	UsedWorker  bool
	Duration    time.Duration
}

var builtinWorkerLintRules = []string{
	"unused-import",
	"wildcard-import",
}

func runLint(jdk JDK, cacheDir, projectDir string, options LintOptions) (LintResult, error) {
	start := time.Now()

	var targetFileAbs string
	var manifest *Manifest
	var resolvedDir string
	var filesToCompile []string

	if options.File != "" {
		fileInfo, err := os.Stat(options.File)
		if err != nil {
			return LintResult{}, err
		}
		if fileInfo.IsDir() {
			return LintResult{}, fmt.Errorf("%s is a directory; pass a single .java file to --file", options.File)
		}
		if !strings.HasSuffix(options.File, ".java") {
			return LintResult{}, fmt.Errorf("%s is not a .java file", options.File)
		}
		absFile, err := filepath.Abs(options.File)
		if err != nil {
			return LintResult{}, err
		}
		targetFileAbs = absFile

		if projectRoot, foundManifest := findEnclosingProject(absFile, projectDir); projectRoot != "" {
			resolvedDir = projectRoot
			manifest = foundManifest
			sources, _, _, err := collectSources(projectRoot)
			if err == nil && containsSourceAbs(sources, absFile) {
				filesToCompile = make([]string, len(sources))
				for i, source := range sources {
					filesToCompile[i] = source.AbsPath
				}
			}
		}
		if len(filesToCompile) == 0 {
			filesToCompile = []string{absFile}
		}
	} else {
		absDir, err := filepath.Abs(projectDir)
		if err != nil {
			return LintResult{}, err
		}
		resolvedDir = absDir
		loadedManifest, hasManifest, err := loadManifest(absDir)
		if err != nil {
			return LintResult{}, err
		}
		if hasManifest {
			manifest = loadedManifest
		}
		sources, _, _, err := collectSources(absDir)
		if err != nil {
			return LintResult{}, err
		}
		filesToCompile = make([]string, len(sources))
		for i, source := range sources {
			filesToCompile[i] = source.AbsPath
		}
	}

	effectiveRelease := options.Release
	if effectiveRelease == "" && manifest != nil && manifest.Java > 0 {
		effectiveRelease = strconv.Itoa(manifest.Java)
	}
	if options.EnablePreview && effectiveRelease == "" && jdk.MajorVersion > 0 {
		effectiveRelease = strconv.Itoa(jdk.MajorVersion)
	}

	var classpaths []string
	var processorPaths []string
	if manifest != nil && resolvedDir != "" {
		compileOptions := CompileOptions{
			Release:       effectiveRelease,
			EnablePreview: options.EnablePreview,
			NoDaemon:      options.NoDaemon,
		}
		deps, err := resolveProjectDeps(jdk, cacheDir, resolvedDir, manifest, compileOptions, false)
		if err != nil {
			return LintResult{}, err
		}
		classpaths = deps.Classpaths()
		processorPaths = deps.ProcessorPaths()
	}

	xlintFlag := buildXLintFlag(manifest)
	javacOptions := []string{"-encoding", "UTF-8", "-parameters", xlintFlag}
	if len(classpaths) > 0 {
		javacOptions = append(javacOptions, "-cp", strings.Join(classpaths, string(os.PathListSeparator)))
	}
	if len(processorPaths) > 0 {
		tempRoot := filepath.Join(cacheDir, "tmp")
		if err := os.MkdirAll(tempRoot, 0o755); err != nil {
			return LintResult{}, err
		}
		tempDir, err := os.MkdirTemp(tempRoot, "lint-*")
		if err != nil {
			return LintResult{}, err
		}
		defer os.RemoveAll(tempDir)
		generatedDir := filepath.Join(tempDir, "generated")
		if err := os.MkdirAll(generatedDir, 0o755); err != nil {
			return LintResult{}, err
		}
		javacOptions = append(javacOptions,
			"-d", tempDir,
			"-proc:full",
			"-processorpath", strings.Join(processorPaths, string(os.PathListSeparator)),
			"-s", generatedDir,
		)
	} else {
		javacOptions = append(javacOptions, "-proc:none")
	}
	if effectiveRelease != "" {
		javacOptions = append(javacOptions, "--release", effectiveRelease)
	}
	if options.EnablePreview {
		javacOptions = append(javacOptions, "--enable-preview")
	}

	activeRules := activeWorkerLintRules(manifest)
	var response workerResponse
	usedWorker := false

	if !options.NoDaemon {
		daemonResponse, err := lintViaDaemon(jdk, cacheDir, javacOptions, activeRules, filesToCompile)
		if err == nil {
			response = daemonResponse
			usedWorker = true
		} else {
			var unavailableErr daemonUnavailableError
			if !errors.As(err, &unavailableErr) {
				return LintResult{}, err
			}
		}
	}

	if !usedWorker {
		stdioResponse, err := lintViaStdio(jdk, cacheDir, javacOptions, activeRules, filesToCompile)
		if err != nil {
			return LintResult{}, err
		}
		response = stdioResponse
	}

	var diagnostics []LintDiagnostic
	if err := json.Unmarshal([]byte(response.Diagnostics), &diagnostics); err != nil {
		if !response.OK && strings.TrimSpace(response.Diagnostics) != "" {
			return LintResult{}, errors.New(strings.TrimSpace(response.Diagnostics))
		}
		return LintResult{}, fmt.Errorf("decode worker lint diagnostics: %w", err)
	}
	if !response.OK && len(diagnostics) == 0 {
		return LintResult{}, errors.New("javac lint failed")
	}

	if targetFileAbs != "" {
		diagnostics = filterDiagnosticsForFile(diagnostics, targetFileAbs)
	}
	diagnostics = applyLintLevels(diagnostics, manifest)
	sort.Slice(diagnostics, func(i, j int) bool {
		if diagnostics[i].File != diagnostics[j].File {
			return diagnostics[i].File < diagnostics[j].File
		}
		if diagnostics[i].Line != diagnostics[j].Line {
			return diagnostics[i].Line < diagnostics[j].Line
		}
		if diagnostics[i].Column != diagnostics[j].Column {
			return diagnostics[i].Column < diagnostics[j].Column
		}
		return diagnostics[i].Rule < diagnostics[j].Rule
	})

	return LintResult{
		Diagnostics: diagnostics,
		Manifest:    manifest,
		FileCount:   len(filesToCompile),
		UsedWorker:  usedWorker,
		Duration:    time.Since(start),
	}, nil
}

func buildXLintFlag(manifest *Manifest) string {
	parts := []string{"all", "-processing"}
	if manifest != nil && len(manifest.Lint) > 0 {
		rules := make([]string, 0, len(manifest.Lint))
		for rule := range manifest.Lint {
			rules = append(rules, rule)
		}
		sort.Strings(rules)
		for _, rule := range rules {
			level, _ := manifestLintLevel(manifest, rule)
			if level == "off" && !isWorkerLintRule(rule) {
				parts = append(parts, "-"+strings.TrimPrefix(rule, "-"))
			}
		}
	}
	return "-Xlint:" + strings.Join(parts, ",")
}

func isWorkerLintRule(name string) bool {
	for _, rule := range builtinWorkerLintRules {
		if rule == name {
			return true
		}
	}
	return false
}

func activeWorkerLintRules(manifest *Manifest) []string {
	var active []string
	for _, rule := range builtinWorkerLintRules {
		if !isLintRuleDisabled(manifest, rule) {
			active = append(active, rule)
		}
	}
	return active
}

func isLintRuleDisabled(manifest *Manifest, rule string) bool {
	level, configured := manifestLintLevel(manifest, rule)
	return configured && level == "off"
}

func applyLintLevels(diagnostics []LintDiagnostic, manifest *Manifest) []LintDiagnostic {
	if manifest == nil || len(manifest.Lint) == 0 {
		return diagnostics
	}
	filtered := make([]LintDiagnostic, 0, len(diagnostics))
	for _, diagnostic := range diagnostics {
		if diagnostic.Rule == "compile" {
			filtered = append(filtered, diagnostic)
			continue
		}
		level, configured := manifestLintLevel(manifest, diagnostic.Rule)
		if configured {
			if level == "off" {
				continue
			}
			if level == "warn" {
				diagnostic.Severity = "warning"
			} else if level == "error" {
				diagnostic.Severity = "error"
			}
		}
		filtered = append(filtered, diagnostic)
	}
	return filtered
}

func hasBlockingLintFindings(diagnostics []LintDiagnostic, manifest *Manifest, strict bool) bool {
	for _, diagnostic := range diagnostics {
		if diagnostic.Severity == "error" || strict {
			return true
		}
		level, configured := manifestLintLevel(manifest, diagnostic.Rule)
		if !configured || level != "warn" {
			return true
		}
	}
	return false
}

func findEnclosingProject(absFile, hintDir string) (string, *Manifest) {
	if hintDir != "" {
		if absHint, err := filepath.Abs(hintDir); err == nil {
			if isPathWithin(absFile, absHint) {
				if manifest, found, err := loadManifest(absHint); err == nil && found {
					return absHint, manifest
				}
			}
		}
	}
	dir := filepath.Dir(absFile)
	for {
		if manifest, found, err := loadManifest(dir); err == nil && found {
			return dir, manifest
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", nil
		}
		dir = parent
	}
}

func isPathWithin(path, root string) bool {
	relativePath, err := filepath.Rel(root, path)
	if err != nil {
		return false
	}
	return relativePath != ".." && !strings.HasPrefix(relativePath, ".."+string(os.PathSeparator))
}

func containsSourceAbs(sources []sourceFile, absPath string) bool {
	cleanTarget := filepath.Clean(absPath)
	for _, source := range sources {
		if filepath.Clean(source.AbsPath) == cleanTarget {
			return true
		}
	}
	return false
}

func filterDiagnosticsForFile(diagnostics []LintDiagnostic, targetAbs string) []LintDiagnostic {
	targetClean := filepath.Clean(targetAbs)
	resolvedTarget, _ := filepath.EvalSymlinks(targetClean)
	var filtered []LintDiagnostic
	for _, diagnostic := range diagnostics {
		if diagnostic.File == "" {
			filtered = append(filtered, diagnostic)
			continue
		}
		cleanFile := filepath.Clean(diagnostic.File)
		if cleanFile == targetClean {
			filtered = append(filtered, diagnostic)
			continue
		}
		if resolvedTarget != "" {
			if resolvedFile, err := filepath.EvalSymlinks(cleanFile); err == nil && resolvedFile == resolvedTarget {
				filtered = append(filtered, diagnostic)
			}
		}
	}
	return filtered
}

func displayLintPath(file, cwd string) string {
	if file == "" || cwd == "" {
		return file
	}
	if relativePath, err := filepath.Rel(cwd, file); err == nil && !strings.HasPrefix(relativePath, "..") {
		return filepath.ToSlash(relativePath)
	}
	if resolvedCwd, err := filepath.EvalSymlinks(cwd); err == nil {
		if resolvedFile, err := filepath.EvalSymlinks(file); err == nil {
			if relativePath, err := filepath.Rel(resolvedCwd, resolvedFile); err == nil && !strings.HasPrefix(relativePath, "..") {
				return filepath.ToSlash(relativePath)
			}
		}
	}
	return file
}
