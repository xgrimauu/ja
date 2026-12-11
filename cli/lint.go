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

func runLint(jdk JDK, cacheDir, projectDir string, opts LintOptions) (LintResult, error) {
	start := time.Now()

	var targetFileAbs string
	var manifest *Manifest
	var resolvedDir string
	var filesToCompile []string

	if opts.File != "" {
		st, err := os.Stat(opts.File)
		if err != nil {
			return LintResult{}, err
		}
		if st.IsDir() {
			return LintResult{}, fmt.Errorf("%s is a directory; pass a single .java file to --file", opts.File)
		}
		if !strings.HasSuffix(opts.File, ".java") {
			return LintResult{}, fmt.Errorf("%s is not a .java file", opts.File)
		}
		absFile, err := filepath.Abs(opts.File)
		if err != nil {
			return LintResult{}, err
		}
		targetFileAbs = absFile

		if projRoot, m := findEnclosingProject(absFile, projectDir); projRoot != "" {
			resolvedDir = projRoot
			manifest = m
			sources, _, _, err := collectSources(projRoot)
			if err == nil && containsSourceAbs(sources, absFile) {
				filesToCompile = make([]string, len(sources))
				for i, s := range sources {
					filesToCompile[i] = s.AbsPath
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
		m, hasManifest, err := loadManifest(absDir)
		if err != nil {
			return LintResult{}, err
		}
		if hasManifest {
			manifest = m
		}
		sources, _, _, err := collectSources(absDir)
		if err != nil {
			return LintResult{}, err
		}
		filesToCompile = make([]string, len(sources))
		for i, s := range sources {
			filesToCompile[i] = s.AbsPath
		}
	}

	effectiveRelease := opts.Release
	if effectiveRelease == "" && manifest != nil && manifest.Java > 0 {
		effectiveRelease = strconv.Itoa(manifest.Java)
	}
	if opts.EnablePreview && effectiveRelease == "" && jdk.MajorVersion > 0 {
		effectiveRelease = strconv.Itoa(jdk.MajorVersion)
	}

	var classpaths []string
	var processorPaths []string
	if manifest != nil && resolvedDir != "" {
		compileOpts := CompileOptions{
			Release:       effectiveRelease,
			EnablePreview: opts.EnablePreview,
			NoDaemon:      opts.NoDaemon,
		}
		deps, err := resolveProjectDeps(jdk, cacheDir, resolvedDir, manifest, compileOpts, false)
		if err != nil {
			return LintResult{}, err
		}
		classpaths = deps.Classpaths()
		processorPaths = deps.ProcessorPaths()
	}

	xlintFlag := buildXLintFlag(manifest)
	javacOpts := []string{"-encoding", "UTF-8", "-parameters", xlintFlag}
	if len(classpaths) > 0 {
		javacOpts = append(javacOpts, "-cp", strings.Join(classpaths, string(os.PathListSeparator)))
	}
	if len(processorPaths) > 0 {
		tmpRoot := filepath.Join(cacheDir, "tmp")
		if err := os.MkdirAll(tmpRoot, 0o755); err != nil {
			return LintResult{}, err
		}
		tmpDir, err := os.MkdirTemp(tmpRoot, "lint-*")
		if err != nil {
			return LintResult{}, err
		}
		defer os.RemoveAll(tmpDir)
		tmpGen := filepath.Join(tmpDir, "generated")
		if err := os.MkdirAll(tmpGen, 0o755); err != nil {
			return LintResult{}, err
		}
		javacOpts = append(javacOpts,
			"-d", tmpDir,
			"-proc:full",
			"-processorpath", strings.Join(processorPaths, string(os.PathListSeparator)),
			"-s", tmpGen,
		)
	} else {
		javacOpts = append(javacOpts, "-proc:none")
	}
	if effectiveRelease != "" {
		javacOpts = append(javacOpts, "--release", effectiveRelease)
	}
	if opts.EnablePreview {
		javacOpts = append(javacOpts, "--enable-preview")
	}

	activeRules := activeWorkerLintRules(manifest)
	var resp workerResponse
	usedWorker := false

	if !opts.NoDaemon {
		r, err := lintViaDaemon(jdk, cacheDir, javacOpts, activeRules, filesToCompile)
		if err == nil {
			resp = r
			usedWorker = true
		} else {
			var unavail daemonUnavailableError
			if !errors.As(err, &unavail) {
				return LintResult{}, err
			}
		}
	}

	if !usedWorker {
		r, err := lintViaStdio(jdk, cacheDir, javacOpts, activeRules, filesToCompile)
		if err != nil {
			return LintResult{}, err
		}
		resp = r
	}

	var diags []LintDiagnostic
	if err := json.Unmarshal([]byte(resp.Diagnostics), &diags); err != nil {
		if !resp.OK && strings.TrimSpace(resp.Diagnostics) != "" {
			return LintResult{}, errors.New(strings.TrimSpace(resp.Diagnostics))
		}
		return LintResult{}, fmt.Errorf("decode worker lint diagnostics: %w", err)
	}
	if !resp.OK && len(diags) == 0 {
		return LintResult{}, errors.New("javac lint failed")
	}

	if targetFileAbs != "" {
		diags = filterDiagnosticsForFile(diags, targetFileAbs)
	}
	diags = applyLintLevels(diags, manifest)
	sort.Slice(diags, func(i, j int) bool {
		if diags[i].File != diags[j].File {
			return diags[i].File < diags[j].File
		}
		if diags[i].Line != diags[j].Line {
			return diags[i].Line < diags[j].Line
		}
		if diags[i].Column != diags[j].Column {
			return diags[i].Column < diags[j].Column
		}
		return diags[i].Rule < diags[j].Rule
	})

	return LintResult{
		Diagnostics: diags,
		Manifest:    manifest,
		FileCount:   len(filesToCompile),
		UsedWorker:  usedWorker,
		Duration:    time.Since(start),
	}, nil
}

func buildXLintFlag(m *Manifest) string {
	parts := []string{"all", "-processing"}
	if m != nil && len(m.Lint) > 0 {
		rules := make([]string, 0, len(m.Lint))
		for rule := range m.Lint {
			rules = append(rules, rule)
		}
		sort.Strings(rules)
		for _, rule := range rules {
			lvl, _ := manifestLintLevel(m, rule)
			if lvl == "off" && !isWorkerLintRule(rule) {
				parts = append(parts, "-"+strings.TrimPrefix(rule, "-"))
			}
		}
	}
	return "-Xlint:" + strings.Join(parts, ",")
}

func isWorkerLintRule(name string) bool {
	for _, r := range builtinWorkerLintRules {
		if r == name {
			return true
		}
	}
	return false
}

func activeWorkerLintRules(m *Manifest) []string {
	var active []string
	for _, r := range builtinWorkerLintRules {
		if !isLintRuleDisabled(m, r) {
			active = append(active, r)
		}
	}
	return active
}

func isLintRuleDisabled(m *Manifest, rule string) bool {
	lvl, configured := manifestLintLevel(m, rule)
	return configured && lvl == "off"
}

func applyLintLevels(diags []LintDiagnostic, m *Manifest) []LintDiagnostic {
	if m == nil || len(m.Lint) == 0 {
		return diags
	}
	out := make([]LintDiagnostic, 0, len(diags))
	for _, d := range diags {
		if d.Rule == "compile" {
			out = append(out, d)
			continue
		}
		lvl, configured := manifestLintLevel(m, d.Rule)
		if configured {
			if lvl == "off" {
				continue
			}
			if lvl == "warn" {
				d.Severity = "warning"
			} else if lvl == "error" {
				d.Severity = "error"
			}
		}
		out = append(out, d)
	}
	return out
}

func hasBlockingLintFindings(diags []LintDiagnostic, m *Manifest, strict bool) bool {
	for _, d := range diags {
		if d.Severity == "error" || strict {
			return true
		}
		lvl, configured := manifestLintLevel(m, d.Rule)
		if !configured || lvl != "warn" {
			return true
		}
	}
	return false
}

func findEnclosingProject(absFile, hintDir string) (string, *Manifest) {
	if hintDir != "" {
		if absHint, err := filepath.Abs(hintDir); err == nil {
			if isPathWithin(absFile, absHint) {
				if m, ok, err := loadManifest(absHint); err == nil && ok {
					return absHint, m
				}
			}
		}
	}
	dir := filepath.Dir(absFile)
	for {
		if m, ok, err := loadManifest(dir); err == nil && ok {
			return dir, m
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", nil
		}
		dir = parent
	}
}

func isPathWithin(path, root string) bool {
	rel, err := filepath.Rel(root, path)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator))
}

func containsSourceAbs(sources []sourceFile, absPath string) bool {
	clean := filepath.Clean(absPath)
	for _, s := range sources {
		if filepath.Clean(s.AbsPath) == clean {
			return true
		}
	}
	return false
}

func filterDiagnosticsForFile(diags []LintDiagnostic, targetAbs string) []LintDiagnostic {
	targetClean := filepath.Clean(targetAbs)
	targetEval, _ := filepath.EvalSymlinks(targetClean)
	var out []LintDiagnostic
	for _, d := range diags {
		if d.File == "" {
			out = append(out, d)
			continue
		}
		clean := filepath.Clean(d.File)
		if clean == targetClean {
			out = append(out, d)
			continue
		}
		if targetEval != "" {
			if eval, err := filepath.EvalSymlinks(clean); err == nil && eval == targetEval {
				out = append(out, d)
			}
		}
	}
	return out
}

func displayLintPath(file, cwd string) string {
	if file == "" || cwd == "" {
		return file
	}
	if rel, err := filepath.Rel(cwd, file); err == nil && !strings.HasPrefix(rel, "..") {
		return filepath.ToSlash(rel)
	}
	if evalCwd, err := filepath.EvalSymlinks(cwd); err == nil {
		if evalFile, err := filepath.EvalSymlinks(file); err == nil {
			if rel, err := filepath.Rel(evalCwd, evalFile); err == nil && !strings.HasPrefix(rel, "..") {
				return filepath.ToSlash(rel)
			}
		}
	}
	return file
}
