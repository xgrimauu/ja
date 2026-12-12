package main

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

type DepInfo struct {
	Name           string
	Kind           string // "local-dir", "local-jar", "git", "maven", "processor", "local-proc"
	Spec           string
	ClasspathEntry string
	ResourcesDir   string
	CacheToken     string
	UsesReflection bool
}

type ResolvedDeps struct {
	Lockfile         *Lockfile
	Entries          []DepInfo
	ProcessorEntries []DepInfo
	TestEntries      []DepInfo
}

func (deps ResolvedDeps) Classpaths() []string {
	return uniquePaths(deps.Entries)
}

func (deps ResolvedDeps) CacheTokens() []string {
	return collectTokens(deps.Entries)
}

func (deps ResolvedDeps) ProcessorPaths() []string {
	return uniquePaths(deps.ProcessorEntries)
}

func (deps ResolvedDeps) ProcessorTokens() []string {
	return collectTokens(deps.ProcessorEntries)
}

func (deps ResolvedDeps) TestClasspaths() []string {
	return uniquePaths(deps.TestEntries)
}

func (deps ResolvedDeps) TestCacheTokens() []string {
	return collectTokens(deps.TestEntries)
}

func (deps ResolvedDeps) BuildInputs() BuildInputs {
	return BuildInputs{
		Classpath:       deps.Classpaths(),
		ClasspathTokens: deps.CacheTokens(),
		ProcessorPath:   deps.ProcessorPaths(),
		ProcessorTokens: deps.ProcessorTokens(),
	}
}

func (deps ResolvedDeps) AllEntries() []DepInfo {
	allEntries := make([]DepInfo, 0, len(deps.Entries)+len(deps.ProcessorEntries)+len(deps.TestEntries))
	allEntries = append(allEntries, deps.Entries...)
	allEntries = append(allEntries, deps.ProcessorEntries...)
	allEntries = append(allEntries, deps.TestEntries...)
	return allEntries
}

func uniquePaths(entries []DepInfo) []string {
	seen := make(map[string]bool, len(entries))
	paths := make([]string, 0, len(entries))
	for _, entry := range entries {
		for _, path := range []string{entry.ClasspathEntry, entry.ResourcesDir} {
			if path == "" || seen[path] {
				continue
			}
			seen[path] = true
			paths = append(paths, path)
		}
	}
	return paths
}

func collectTokens(entries []DepInfo) []string {
	tokens := make([]string, 0, len(entries))
	for _, entry := range entries {
		if entry.CacheToken != "" {
			tokens = append(tokens, entry.CacheToken)
		}
	}
	return tokens
}

func checkProcessorSupported(coord mavenCoord) error {
	if strings.EqualFold(coord.Group, "org.projectlombok") && strings.EqualFold(coord.Artifact, "lombok") {
		return fmt.Errorf("org.projectlombok:lombok mutates javac internals and is unsupported in ja; use standard JSR-269 processors or Java records")
	}
	return nil
}

type gitDepSpec struct {
	URL string
	Ref string
}

func parseGitSpec(spec string) (gitDepSpec, error) {
	spec = strings.TrimSpace(spec)
	atIndex := strings.LastIndexByte(spec, '@')
	if atIndex <= 0 || atIndex == len(spec)-1 {
		return gitDepSpec{}, fmt.Errorf("invalid git dependency %q (expected <repo>@<tag-or-commit>)", spec)
	}
	rawURL := spec[:atIndex]
	ref := spec[atIndex+1:]
	if !strings.Contains(rawURL, "://") && !strings.HasPrefix(rawURL, "git@") {
		rawURL = "https://" + rawURL
		if !strings.HasSuffix(rawURL, ".git") {
			rawURL += ".git"
		}
	}
	return gitDepSpec{URL: rawURL, Ref: ref}, nil
}

func normalizeGitRepoKey(rawURL string) string {
	normalized := strings.TrimSpace(rawURL)
	normalized = strings.TrimSuffix(normalized, ".git")
	normalized = strings.TrimSuffix(normalized, "/")
	return normalized
}

func gitCachedSourceDir(cacheDir, commit string) string {
	return filepath.Join(cacheDir, "deps", "git", commit)
}

func fetchGitSource(cacheDir, url, ref, expectedCommit, expectedSHA string) (commit, shaHex, dir string, err error) {
	if expectedCommit != "" {
		existingDir := gitCachedSourceDir(cacheDir, expectedCommit)
		if isExistingDir(existingDir) {
			if expectedSHA != "" {
				actualSHA, hashErr := hashSourceTree(existingDir)
				if hashErr != nil {
					return "", "", "", hashErr
				}
				if actualSHA != expectedSHA {
					return "", "", "", fmt.Errorf("cached git source %s (%s) sha256 mismatch: expected %s, got %s", url, expectedCommit, expectedSHA, actualSHA)
				}
				return expectedCommit, actualSHA, existingDir, nil
			}
			actualSHA, hashErr := hashSourceTree(existingDir)
			if hashErr != nil {
				return "", "", "", hashErr
			}
			return expectedCommit, actualSHA, existingDir, nil
		}
	}

	tmpRoot := filepath.Join(cacheDir, "tmp")
	if err := os.MkdirAll(tmpRoot, 0o755); err != nil {
		return "", "", "", err
	}
	tmpDir, err := os.MkdirTemp(tmpRoot, "git-fetch-*")
	if err != nil {
		return "", "", "", err
	}
	defer os.RemoveAll(tmpDir)

	fetchTarget := ref
	if expectedCommit != "" {
		fetchTarget = expectedCommit
	}

	if output, err := runGit(tmpDir, "init", "-q"); err != nil {
		return "", "", "", fmt.Errorf("git init: %w: %s", err, output)
	}
	if _, err := runGit(tmpDir, "fetch", "-q", "--depth", "1", url, fetchTarget); err != nil {
		// Fall back to full fetch when fetching an untagged commit SHA.
		if output, fetchErr := runGit(tmpDir, "fetch", "-q", url); fetchErr != nil {
			return "", "", "", fmt.Errorf("git fetch %s %s: %w: %s", url, fetchTarget, fetchErr, output)
		}
		if output, checkoutErr := runGit(tmpDir, "checkout", "-q", "--detach", fetchTarget); checkoutErr != nil {
			return "", "", "", fmt.Errorf("git checkout %s %s: %w: %s", url, fetchTarget, checkoutErr, output)
		}
	} else {
		if output, err := runGit(tmpDir, "checkout", "-q", "--detach", "FETCH_HEAD"); err != nil {
			return "", "", "", fmt.Errorf("git checkout FETCH_HEAD for %s: %w: %s", url, err, output)
		}
	}

	headOutput, err := runGit(tmpDir, "rev-parse", "HEAD")
	if err != nil {
		return "", "", "", fmt.Errorf("git rev-parse HEAD: %w: %s", err, headOutput)
	}
	commit = strings.TrimSpace(headOutput)
	if expectedCommit != "" && commit != expectedCommit {
		return "", "", "", fmt.Errorf("git commit mismatch for %s: expected %s, got %s", url, expectedCommit, commit)
	}

	if err := os.RemoveAll(filepath.Join(tmpDir, ".git")); err != nil {
		return "", "", "", err
	}

	shaHex, err = hashSourceTree(tmpDir)
	if err != nil {
		return "", "", "", err
	}
	if expectedSHA != "" && shaHex != expectedSHA {
		return "", "", "", fmt.Errorf("git source sha256 mismatch for %s (%s): expected %s, got %s", url, commit, expectedSHA, shaHex)
	}

	finalDir := gitCachedSourceDir(cacheDir, commit)
	if err := os.MkdirAll(filepath.Dir(finalDir), 0o755); err != nil {
		return "", "", "", err
	}
	if err := os.Rename(tmpDir, finalDir); err != nil {
		if isExistingDir(finalDir) {
			return commit, shaHex, finalDir, nil
		}
		return "", "", "", fmt.Errorf("cache git source %s: %w", url, err)
	}
	return commit, shaHex, finalDir, nil
}

func runGit(dir string, args ...string) (string, error) {
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	output, err := cmd.CombinedOutput()
	return strings.TrimSpace(string(output)), err
}

func hashSourceTree(dir string) (string, error) {
	var relPaths []string
	err := filepath.WalkDir(dir, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() {
			if path != dir && strings.HasPrefix(entry.Name(), ".") {
				return filepath.SkipDir
			}
			return nil
		}
		name := entry.Name()
		if !strings.HasSuffix(name, ".java") && name != manifestFileName {
			return nil
		}
		relPath, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		relPaths = append(relPaths, relPath)
		return nil
	})
	if err != nil {
		return "", err
	}
	sort.Strings(relPaths)

	hasher := sha256.New()
	for _, relPath := range relPaths {
		content, err := os.ReadFile(filepath.Join(dir, relPath))
		if err != nil {
			return "", err
		}
		slashPath := filepath.ToSlash(relPath)
		hasher.Write([]byte(strconv.Itoa(len(slashPath))))
		hasher.Write([]byte{':'})
		hasher.Write([]byte(slashPath))
		hasher.Write([]byte{0})
		hasher.Write([]byte(strconv.Itoa(len(content))))
		hasher.Write([]byte{':'})
		hasher.Write(content)
		hasher.Write([]byte{0})
	}
	return hex.EncodeToString(hasher.Sum(nil)), nil
}

func hashFileSHA256(path string) (string, error) {
	content, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	checksum := sha256.Sum256(content)
	return hex.EncodeToString(checksum[:]), nil
}

func resolveProjectDeps(jdk JDK, cacheDir, projectDir string, rootManifest *Manifest, opts CompileOptions, forceSync bool) (ResolvedDeps, error) {
	if rootManifest == nil {
		return ResolvedDeps{}, nil
	}

	absProjectDir, err := filepath.Abs(projectDir)
	if err != nil {
		return ResolvedDeps{}, err
	}

	hasRemote, err := hasRemoteDeps(absProjectDir, rootManifest)
	if err != nil {
		return ResolvedDeps{}, err
	}

	var lockfile *Lockfile
	if hasRemote {
		manifestHash, err := computeRemoteManifestHash(absProjectDir, rootManifest)
		if err != nil {
			return ResolvedDeps{}, err
		}

		if !forceSync {
			existing, ok, err := loadLockfile(absProjectDir)
			if err != nil {
				return ResolvedDeps{}, err
			}
			if ok && existing.ManifestHash == manifestHash {
				lockfile = existing
			}
		}

		if lockfile == nil {
			lockfile, err = resolveAndWriteLockfile(cacheDir, absProjectDir, rootManifest, manifestHash)
			if err != nil {
				return ResolvedDeps{}, err
			}
		} else {
			// Ensure locked artifacts exist in local cache (verifying SHA-256 if re-fetched).
			if _, err := ensureLockedMavenJars(cacheDir, lockfile.Maven); err != nil {
				return ResolvedDeps{}, err
			}
			if _, err := ensureLockedMavenJars(cacheDir, lockfile.Processors); err != nil {
				return ResolvedDeps{}, err
			}
			for _, gitDep := range lockfile.Git {
				if _, _, _, err := fetchGitSource(cacheDir, gitDep.URL, gitDep.Ref, gitDep.Commit, gitDep.SHA256); err != nil {
					return ResolvedDeps{}, err
				}
			}
			for _, gitDep := range lockfile.TestGit {
				if _, _, _, err := fetchGitSource(cacheDir, gitDep.URL, gitDep.Ref, gitDep.Commit, gitDep.SHA256); err != nil {
					return ResolvedDeps{}, err
				}
			}
		}
	}

	// Build lookup maps for locked remote deps.
	lockedGitByRepo := make(map[string]LockedGit)
	var mavenEntries []DepInfo
	var mavenClasspath []string
	var mavenTokens []string
	var processorEntries []DepInfo

	if lockfile != nil {
		for _, gitDep := range lockfile.Git {
			lockedGitByRepo[normalizeGitRepoKey(gitDep.URL)] = gitDep
		}
		for _, gitDep := range lockfile.TestGit {
			if _, exists := lockedGitByRepo[normalizeGitRepoKey(gitDep.URL)]; !exists {
				lockedGitByRepo[normalizeGitRepoKey(gitDep.URL)] = gitDep
			}
		}
		for _, mavenJar := range lockfile.Maven {
			jarPath := mavenCachedJarPath(cacheDir, mavenJar.SHA256)
			mavenEntries = append(mavenEntries, DepInfo{
				Name:           mavenJar.Coord,
				Kind:           "maven",
				Spec:           mavenJar.Coord,
				ClasspathEntry: jarPath,
				CacheToken:     "maven:" + mavenJar.SHA256,
				UsesReflection: mavenJar.UsesReflection,
			})
			mavenClasspath = append(mavenClasspath, jarPath)
			mavenTokens = append(mavenTokens, "maven:"+mavenJar.SHA256)
		}
		for _, procJar := range lockfile.Processors {
			jarPath := mavenCachedJarPath(cacheDir, procJar.SHA256)
			processorEntries = append(processorEntries, DepInfo{
				Name:           procJar.Coord,
				Kind:           "processor",
				Spec:           procJar.Coord,
				ClasspathEntry: jarPath,
				CacheToken:     "proc:" + procJar.SHA256,
				UsesReflection: procJar.UsesReflection,
			})
		}
	}

	// Collect any local .jar annotation processors declared on the root manifest.
	procNames := make([]string, 0, len(rootManifest.Processors))
	for procName := range rootManifest.Processors {
		procNames = append(procNames, procName)
	}
	sort.Strings(procNames)
	for _, procName := range procNames {
		spec := strings.TrimSpace(rootManifest.Processors[procName])
		if !isLocalDepSpec(absProjectDir, spec) {
			continue
		}
		localPath := resolveLocalPath(absProjectDir, spec)
		if !strings.HasSuffix(localPath, ".jar") {
			return ResolvedDeps{}, fmt.Errorf("local processor %s (%s) must be a .jar file", procName, spec)
		}
		shaHex, err := hashFileSHA256(localPath)
		if err != nil {
			return ResolvedDeps{}, fmt.Errorf("local processor %s (%s): %w", procName, spec, err)
		}
		usesReflection, _ := jarUsesReflection(localPath)
		processorEntries = append(processorEntries, DepInfo{
			Name:           procName,
			Kind:           "local-proc",
			Spec:           spec,
			ClasspathEntry: localPath,
			CacheToken:     "local-proc:" + shaHex,
			UsesReflection: usesReflection,
		})
	}

	// Compile source dependencies (local folders and git repos) in post-order with cycle detection.
	compiledSource := make(map[string]DepInfo)
	visiting := make(map[string]bool)
	var orderedEntries []DepInfo
	seenEntry := make(map[string]bool)

	addEntry := func(entry DepInfo) {
		key := entry.Kind + ":" + entry.ClasspathEntry
		if seenEntry[key] {
			return
		}
		seenEntry[key] = true
		orderedEntries = append(orderedEntries, entry)
	}

	var testEntries []DepInfo
	seenTestEntry := make(map[string]bool)
	addTestEntry := func(entry DepInfo) {
		key := entry.Kind + ":" + entry.ClasspathEntry
		if seenTestEntry[key] {
			return
		}
		seenTestEntry[key] = true
		testEntries = append(testEntries, entry)
	}

	var compileDepDir func(depName, kind, spec, dir string, stack []string, sink func(DepInfo)) (DepInfo, error)
	compileDepDir = func(depName, kind, spec, dir string, stack []string, sink func(DepInfo)) (DepInfo, error) {
		absDir, err := filepath.Abs(dir)
		if err != nil {
			return DepInfo{}, err
		}
		if cached, done := compiledSource[absDir]; done {
			info := cached
			info.Name = depName
			info.Kind = kind
			info.Spec = spec
			sink(info)
			return info, nil
		}
		if visiting[absDir] {
			return DepInfo{}, fmt.Errorf("cyclic dependency detected: %s -> %s", strings.Join(stack, " -> "), absDir)
		}
		visiting[absDir] = true
		defer delete(visiting, absDir)

		subManifest, hasSub, err := loadManifest(absDir)
		if err != nil {
			return DepInfo{}, err
		}

		var depClasspath []string
		var depTokens []string
		depClasspath = append(depClasspath, mavenClasspath...)
		depTokens = append(depTokens, mavenTokens...)

		if hasSub {
			subClasspath, subTokens, err := resolveSourceDepMap(absDir, subManifest.Dependencies, "", lockedGitByRepo, cacheDir, append(stack, absDir), compileDepDir, sink)
			if err != nil {
				return DepInfo{}, err
			}
			depClasspath = append(depClasspath, subClasspath...)
			depTokens = append(depTokens, subTokens...)
		}

		subOpts := opts
		if hasSub && subManifest.Java > 0 && subOpts.Release == "" {
			subOpts.Release = strconv.Itoa(subManifest.Java)
		}
		compileResult, err := compileTargetWithInputs(jdk, cacheDir, absDir, subOpts, BuildInputs{
			Classpath:       depClasspath,
			ClasspathTokens: depTokens,
		})
		if err != nil {
			return DepInfo{}, fmt.Errorf("compile dependency %s (%s): %w", depName, spec, err)
		}
		usesReflection, _ := classesDirUsesReflection(compileResult.ClassesDir)
		info := DepInfo{
			Name:           depName,
			Kind:           kind,
			Spec:           spec,
			ClasspathEntry: compileResult.ClassesDir,
			ResourcesDir:   projectResourcesDir(absDir, "main"),
			CacheToken:     "dir:" + compileResult.BuildKey,
			UsesReflection: usesReflection,
		}
		compiledSource[absDir] = info
		sink(info)
		return info, nil
	}

	// Mark root as visiting so a local dependency pointing back at root is detected cleanly.
	visiting[absProjectDir] = true
	if _, _, err := resolveSourceDepMap(absProjectDir, rootManifest.Dependencies, "", lockedGitByRepo, cacheDir, []string{absProjectDir}, compileDepDir, addEntry); err != nil {
		return ResolvedDeps{}, err
	}
	if len(rootManifest.Test.Dependencies) > 0 {
		if _, _, err := resolveSourceDepMap(absProjectDir, rootManifest.Test.Dependencies, "test-", lockedGitByRepo, cacheDir, []string{absProjectDir}, compileDepDir, addTestEntry); err != nil {
			return ResolvedDeps{}, err
		}
	}
	delete(visiting, absProjectDir)

	// Persist reflection flag back onto newly resolved git lock entries if changed.
	if lockfile != nil && (len(lockfile.Git) > 0 || len(lockfile.TestGit) > 0) {
		updated := false
		for i, gitDep := range lockfile.Git {
			if info, ok := compiledSource[gitCachedSourceDir(cacheDir, gitDep.Commit)]; ok && gitDep.UsesReflection != info.UsesReflection {
				lockfile.Git[i].UsesReflection = info.UsesReflection
				updated = true
			}
		}
		for i, gitDep := range lockfile.TestGit {
			if info, ok := compiledSource[gitCachedSourceDir(cacheDir, gitDep.Commit)]; ok && gitDep.UsesReflection != info.UsesReflection {
				lockfile.TestGit[i].UsesReflection = info.UsesReflection
				updated = true
			}
		}
		if updated {
			_ = saveLockfile(absProjectDir, lockfile)
		}
	}

	for _, entry := range mavenEntries {
		addEntry(entry)
	}

	return ResolvedDeps{
		Lockfile:         lockfile,
		Entries:          orderedEntries,
		ProcessorEntries: processorEntries,
		TestEntries:      testEntries,
	}, nil
}

func resolveSourceDepMap(
	baseDir string,
	depsMap map[string]string,
	kindPrefix string,
	lockedGitByRepo map[string]LockedGit,
	cacheDir string,
	stack []string,
	compileDepDir func(depName, kind, spec, dir string, stack []string, sink func(DepInfo)) (DepInfo, error),
	addEntry func(DepInfo),
) (classpath []string, tokens []string, err error) {
	names := make([]string, 0, len(depsMap))
	for name := range depsMap {
		names = append(names, name)
	}
	sort.Strings(names)

	dirKind := "local-dir"
	jarKind := "local-jar"
	gitKind := "git"
	if kindPrefix != "" {
		dirKind = kindPrefix + "dir"
		jarKind = kindPrefix + "jar"
		gitKind = kindPrefix + "git"
	}

	for _, name := range names {
		spec := strings.TrimSpace(depsMap[name])
		if isLocalDepSpec(baseDir, spec) {
			localPath := resolveLocalPath(baseDir, spec)
			statInfo, statErr := os.Stat(localPath)
			if statErr != nil {
				return nil, nil, fmt.Errorf("dependency %s (%s): %w", name, spec, statErr)
			}
			if statInfo.IsDir() {
				info, err := compileDepDir(name, dirKind, spec, localPath, stack, addEntry)
				if err != nil {
					return nil, nil, err
				}
				classpath = append(classpath, info.ClasspathEntry)
				if info.ResourcesDir != "" {
					classpath = append(classpath, info.ResourcesDir)
				}
				tokens = append(tokens, info.CacheToken)
			} else if strings.HasSuffix(localPath, ".jar") {
				shaHex, err := hashFileSHA256(localPath)
				if err != nil {
					return nil, nil, err
				}
				usesReflection, _ := jarUsesReflection(localPath)
				info := DepInfo{
					Name:           name,
					Kind:           jarKind,
					Spec:           spec,
					ClasspathEntry: localPath,
					CacheToken:     "jar:" + shaHex,
					UsesReflection: usesReflection,
				}
				addEntry(info)
				classpath = append(classpath, info.ClasspathEntry)
				tokens = append(tokens, info.CacheToken)
			} else {
				return nil, nil, fmt.Errorf("local dependency %s (%s) must be a directory or .jar file", name, spec)
			}
			continue
		}

		gitSpec, err := parseGitSpec(spec)
		if err != nil {
			return nil, nil, fmt.Errorf("dependency %s: %w", name, err)
		}
		locked, ok := lockedGitByRepo[normalizeGitRepoKey(gitSpec.URL)]
		if !ok {
			return nil, nil, fmt.Errorf("git dependency %s (%s) missing from ja.lock; run `ja sync`", name, spec)
		}
		gitDir := gitCachedSourceDir(cacheDir, locked.Commit)
		info, err := compileDepDir(name, gitKind, gitSpec.URL+"@"+locked.Ref, gitDir, stack, addEntry)
		if err != nil {
			return nil, nil, err
		}
		classpath = append(classpath, info.ClasspathEntry)
		if info.ResourcesDir != "" {
			classpath = append(classpath, info.ResourcesDir)
		}
		tokens = append(tokens, info.CacheToken)
	}
	return classpath, tokens, nil
}

func resolveAndWriteLockfile(cacheDir, absProjectDir string, rootManifest *Manifest, manifestHash string) (*Lockfile, error) {
	// Collect all Git and Maven requirements across root, local source folders, and transitive Git source repos.
	// For Git repos referenced at multiple refs, apply Minimal Version Selection (highest required version wins).
	type gitReq struct {
		Name string
		URL  string
		Ref  string
	}
	selectedGit := make(map[string]gitReq) // normalized repo -> chosen req
	fetchedGit := make(map[string]LockedGit)
	mavenRoots := make(map[string]mavenCoord)
	procRoots := make(map[string]mavenCoord)
	visitedDirs := make(map[string]bool)

	var collect func(dir string, manifest *Manifest) error
	collect = func(dir string, manifest *Manifest) error {
		absDir, err := filepath.Abs(dir)
		if err != nil {
			return err
		}
		if visitedDirs[absDir] {
			return nil
		}
		visitedDirs[absDir] = true

		for groupArtifact, version := range manifest.Maven {
			coord, err := parseMavenCoord(groupArtifact + ":" + strings.TrimSpace(version))
			if err != nil {
				return err
			}
			if existing, ok := mavenRoots[coord.GA()]; !ok || compareVersions(coord.Version, existing.Version) > 0 {
				mavenRoots[coord.GA()] = coord
			}
		}

		for groupArtifact, version := range manifest.Processors {
			spec := strings.TrimSpace(version)
			if isLocalDepSpec(absDir, spec) {
				continue
			}
			coord, err := parseMavenCoord(groupArtifact + ":" + spec)
			if err != nil {
				return err
			}
			if err := checkProcessorSupported(coord); err != nil {
				return err
			}
			if existing, ok := procRoots[coord.GA()]; !ok || compareVersions(coord.Version, existing.Version) > 0 {
				procRoots[coord.GA()] = coord
			}
		}

		names := make([]string, 0, len(manifest.Dependencies))
		for name := range manifest.Dependencies {
			names = append(names, name)
		}
		sort.Strings(names)

		for _, name := range names {
			spec := strings.TrimSpace(manifest.Dependencies[name])
			if isLocalDepSpec(absDir, spec) {
				localPath := resolveLocalPath(absDir, spec)
				if isExistingDir(localPath) {
					subManifest, ok, err := loadManifest(localPath)
					if err != nil {
						return err
					}
					if ok {
						if err := collect(localPath, subManifest); err != nil {
							return err
						}
					}
				}
				continue
			}

			gitSpec, err := parseGitSpec(spec)
			if err != nil {
				return fmt.Errorf("dependency %s: %w", name, err)
			}
			repoKey := normalizeGitRepoKey(gitSpec.URL)
			if existing, ok := selectedGit[repoKey]; !ok || compareVersions(gitSpec.Ref, existing.Ref) > 0 {
				selectedGit[repoKey] = gitReq{Name: name, URL: gitSpec.URL, Ref: gitSpec.Ref}
			}
		}
		return nil
	}

	if err := collect(absProjectDir, rootManifest); err != nil {
		return nil, err
	}

	selectedTestGit := make(map[string]gitReq)
	fetchedTestGit := make(map[string]LockedGit)
	if len(rootManifest.Test.Dependencies) > 0 {
		testNames := make([]string, 0, len(rootManifest.Test.Dependencies))
		for name := range rootManifest.Test.Dependencies {
			testNames = append(testNames, name)
		}
		sort.Strings(testNames)
		for _, name := range testNames {
			spec := strings.TrimSpace(rootManifest.Test.Dependencies[name])
			if isLocalDepSpec(absProjectDir, spec) {
				localPath := resolveLocalPath(absProjectDir, spec)
				if isExistingDir(localPath) {
					subManifest, ok, err := loadManifest(localPath)
					if err != nil {
						return nil, err
					}
					if ok {
						if err := collect(localPath, subManifest); err != nil {
							return nil, err
						}
					}
				}
				continue
			}
			gitSpec, err := parseGitSpec(spec)
			if err != nil {
				return nil, fmt.Errorf("test dependency %s: %w", name, err)
			}
			repoKey := normalizeGitRepoKey(gitSpec.URL)
			if existing, ok := selectedTestGit[repoKey]; !ok || compareVersions(gitSpec.Ref, existing.Ref) > 0 {
				selectedTestGit[repoKey] = gitReq{Name: name, URL: gitSpec.URL, Ref: gitSpec.Ref}
			}
		}
	}

	// Iteratively fetch selected Git repos and discover any transitive Git/Maven deps in their ja.toml.
	for {
		progressed := false
		keys := make([]string, 0, len(selectedGit))
		for repoKey := range selectedGit {
			keys = append(keys, repoKey)
		}
		sort.Strings(keys)

		for _, repoKey := range keys {
			requirement := selectedGit[repoKey]
			if existing, ok := fetchedGit[repoKey]; ok && existing.Ref == requirement.Ref {
				continue
			}
			commit, shaHex, gitDir, err := fetchGitSource(cacheDir, requirement.URL, requirement.Ref, "", "")
			if err != nil {
				return nil, err
			}
			fetchedGit[repoKey] = LockedGit{
				Name:   requirement.Name,
				URL:    requirement.URL,
				Ref:    requirement.Ref,
				Commit: commit,
				SHA256: shaHex,
			}
			progressed = true

			subManifest, ok, err := loadManifest(gitDir)
			if err != nil {
				return nil, err
			}
			if ok {
				if err := collect(gitDir, subManifest); err != nil {
					return nil, err
				}
			}
		}

		testKeys := make([]string, 0, len(selectedTestGit))
		for repoKey := range selectedTestGit {
			testKeys = append(testKeys, repoKey)
		}
		sort.Strings(testKeys)
		for _, repoKey := range testKeys {
			requirement := selectedTestGit[repoKey]
			if existing, ok := fetchedTestGit[repoKey]; ok && existing.Ref == requirement.Ref {
				continue
			}
			commit, shaHex, gitDir, err := fetchGitSource(cacheDir, requirement.URL, requirement.Ref, "", "")
			if err != nil {
				return nil, err
			}
			fetchedTestGit[repoKey] = LockedGit{
				Name:   requirement.Name,
				URL:    requirement.URL,
				Ref:    requirement.Ref,
				Commit: commit,
				SHA256: shaHex,
			}
			progressed = true

			subManifest, ok, err := loadManifest(gitDir)
			if err != nil {
				return nil, err
			}
			if ok {
				if err := collect(gitDir, subManifest); err != nil {
					return nil, err
				}
			}
		}
		if !progressed {
			break
		}
	}

	mavenRootList := make([]mavenCoord, 0, len(mavenRoots))
	for _, coord := range mavenRoots {
		mavenRootList = append(mavenRootList, coord)
	}
	sort.Slice(mavenRootList, func(i, j int) bool { return mavenRootList[i].String() < mavenRootList[j].String() })

	resolver := newMavenResolver(cacheDir)
	lockedMaven, err := resolver.resolveAll(mavenRootList)
	if err != nil {
		return nil, err
	}

	procRootList := make([]mavenCoord, 0, len(procRoots))
	for _, coord := range procRoots {
		procRootList = append(procRootList, coord)
	}
	sort.Slice(procRootList, func(i, j int) bool { return procRootList[i].String() < procRootList[j].String() })

	lockedProcs, err := resolver.resolveAll(procRootList)
	if err != nil {
		return nil, err
	}

	lockedGit := make([]LockedGit, 0, len(fetchedGit))
	for _, gitDep := range fetchedGit {
		lockedGit = append(lockedGit, gitDep)
	}
	lockedTestGit := make([]LockedGit, 0, len(fetchedTestGit))
	for _, gitDep := range fetchedTestGit {
		lockedTestGit = append(lockedTestGit, gitDep)
	}

	lockfile := &Lockfile{
		Version:      lockVersion,
		ManifestHash: manifestHash,
		Git:          lockedGit,
		TestGit:      lockedTestGit,
		Maven:        lockedMaven,
		Processors:   lockedProcs,
	}
	if err := saveLockfile(absProjectDir, lockfile); err != nil {
		return nil, err
	}
	return lockfile, nil
}
