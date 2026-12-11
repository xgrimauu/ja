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

func (r ResolvedDeps) Classpaths() []string {
	return uniquePaths(r.Entries)
}

func (r ResolvedDeps) CacheTokens() []string {
	return collectTokens(r.Entries)
}

func (r ResolvedDeps) ProcessorPaths() []string {
	return uniquePaths(r.ProcessorEntries)
}

func (r ResolvedDeps) ProcessorTokens() []string {
	return collectTokens(r.ProcessorEntries)
}

func (r ResolvedDeps) TestClasspaths() []string {
	return uniquePaths(r.TestEntries)
}

func (r ResolvedDeps) TestCacheTokens() []string {
	return collectTokens(r.TestEntries)
}

func (r ResolvedDeps) BuildInputs() BuildInputs {
	return BuildInputs{
		Classpath:       r.Classpaths(),
		ClasspathTokens: r.CacheTokens(),
		ProcessorPath:   r.ProcessorPaths(),
		ProcessorTokens: r.ProcessorTokens(),
	}
}

func (r ResolvedDeps) AllEntries() []DepInfo {
	out := make([]DepInfo, 0, len(r.Entries)+len(r.ProcessorEntries)+len(r.TestEntries))
	out = append(out, r.Entries...)
	out = append(out, r.ProcessorEntries...)
	out = append(out, r.TestEntries...)
	return out
}

func uniquePaths(entries []DepInfo) []string {
	seen := make(map[string]bool, len(entries))
	out := make([]string, 0, len(entries))
	for _, e := range entries {
		for _, p := range []string{e.ClasspathEntry, e.ResourcesDir} {
			if p == "" || seen[p] {
				continue
			}
			seen[p] = true
			out = append(out, p)
		}
	}
	return out
}

func collectTokens(entries []DepInfo) []string {
	tokens := make([]string, 0, len(entries))
	for _, e := range entries {
		if e.CacheToken != "" {
			tokens = append(tokens, e.CacheToken)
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
	at := strings.LastIndexByte(spec, '@')
	if at <= 0 || at == len(spec)-1 {
		return gitDepSpec{}, fmt.Errorf("invalid git dependency %q (expected <repo>@<tag-or-commit>)", spec)
	}
	rawURL := spec[:at]
	ref := spec[at+1:]
	if !strings.Contains(rawURL, "://") && !strings.HasPrefix(rawURL, "git@") {
		rawURL = "https://" + rawURL
		if !strings.HasSuffix(rawURL, ".git") {
			rawURL += ".git"
		}
	}
	return gitDepSpec{URL: rawURL, Ref: ref}, nil
}

func normalizeGitRepoKey(rawURL string) string {
	u := strings.TrimSpace(rawURL)
	u = strings.TrimSuffix(u, ".git")
	u = strings.TrimSuffix(u, "/")
	return u
}

func gitCachedSourceDir(cacheDir, commit string) string {
	return filepath.Join(cacheDir, "deps", "git", commit)
}

func fetchGitSource(cacheDir, url, ref, expectedCommit, expectedSHA string) (commit, shaHex, dir string, err error) {
	if expectedCommit != "" {
		existing := gitCachedSourceDir(cacheDir, expectedCommit)
		if isExistingDir(existing) {
			if expectedSHA != "" {
				got, hashErr := hashSourceTree(existing)
				if hashErr != nil {
					return "", "", "", hashErr
				}
				if got != expectedSHA {
					return "", "", "", fmt.Errorf("cached git source %s (%s) sha256 mismatch: expected %s, got %s", url, expectedCommit, expectedSHA, got)
				}
				return expectedCommit, got, existing, nil
			}
			got, hashErr := hashSourceTree(existing)
			if hashErr != nil {
				return "", "", "", hashErr
			}
			return expectedCommit, got, existing, nil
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

	if out, err := runGit(tmpDir, "init", "-q"); err != nil {
		return "", "", "", fmt.Errorf("git init: %w: %s", err, out)
	}
	if _, err := runGit(tmpDir, "fetch", "-q", "--depth", "1", url, fetchTarget); err != nil {
		// Fall back to full fetch when fetching an untagged commit SHA.
		if out, err2 := runGit(tmpDir, "fetch", "-q", url); err2 != nil {
			return "", "", "", fmt.Errorf("git fetch %s %s: %w: %s", url, fetchTarget, err2, out)
		}
		if out, err2 := runGit(tmpDir, "checkout", "-q", "--detach", fetchTarget); err2 != nil {
			return "", "", "", fmt.Errorf("git checkout %s %s: %w: %s", url, fetchTarget, err2, out)
		}
	} else {
		if out, err := runGit(tmpDir, "checkout", "-q", "--detach", "FETCH_HEAD"); err != nil {
			return "", "", "", fmt.Errorf("git checkout FETCH_HEAD for %s: %w: %s", url, err, out)
		}
	}

	headOut, err := runGit(tmpDir, "rev-parse", "HEAD")
	if err != nil {
		return "", "", "", fmt.Errorf("git rev-parse HEAD: %w: %s", err, headOut)
	}
	commit = strings.TrimSpace(headOut)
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
	out, err := cmd.CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

func hashSourceTree(dir string) (string, error) {
	var rels []string
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			if path != dir && strings.HasPrefix(d.Name(), ".") {
				return filepath.SkipDir
			}
			return nil
		}
		name := d.Name()
		if !strings.HasSuffix(name, ".java") && name != manifestFileName {
			return nil
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		rels = append(rels, rel)
		return nil
	})
	if err != nil {
		return "", err
	}
	sort.Strings(rels)

	h := sha256.New()
	for _, rel := range rels {
		raw, err := os.ReadFile(filepath.Join(dir, rel))
		if err != nil {
			return "", err
		}
		slash := filepath.ToSlash(rel)
		h.Write([]byte(strconv.Itoa(len(slash))))
		h.Write([]byte{':'})
		h.Write([]byte(slash))
		h.Write([]byte{0})
		h.Write([]byte(strconv.Itoa(len(raw))))
		h.Write([]byte{':'})
		h.Write(raw)
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func hashFileSHA256(path string) (string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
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

	var lock *Lockfile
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
				lock = existing
			}
		}

		if lock == nil {
			lock, err = resolveAndWriteLockfile(cacheDir, absProjectDir, rootManifest, manifestHash)
			if err != nil {
				return ResolvedDeps{}, err
			}
		} else {
			// Ensure locked artifacts exist in local cache (verifying SHA-256 if re-fetched).
			if _, err := ensureLockedMavenJars(cacheDir, lock.Maven); err != nil {
				return ResolvedDeps{}, err
			}
			if _, err := ensureLockedMavenJars(cacheDir, lock.Processors); err != nil {
				return ResolvedDeps{}, err
			}
			for _, g := range lock.Git {
				if _, _, _, err := fetchGitSource(cacheDir, g.URL, g.Ref, g.Commit, g.SHA256); err != nil {
					return ResolvedDeps{}, err
				}
			}
			for _, g := range lock.TestGit {
				if _, _, _, err := fetchGitSource(cacheDir, g.URL, g.Ref, g.Commit, g.SHA256); err != nil {
					return ResolvedDeps{}, err
				}
			}
		}
	}

	// Build lookup maps for locked remote deps.
	lockedGitByRepo := make(map[string]LockedGit)
	var mavenEntries []DepInfo
	var mavenCP []string
	var mavenTokens []string
	var processorEntries []DepInfo

	if lock != nil {
		for _, g := range lock.Git {
			lockedGitByRepo[normalizeGitRepoKey(g.URL)] = g
		}
		for _, g := range lock.TestGit {
			if _, exists := lockedGitByRepo[normalizeGitRepoKey(g.URL)]; !exists {
				lockedGitByRepo[normalizeGitRepoKey(g.URL)] = g
			}
		}
		for _, m := range lock.Maven {
			jarPath := mavenCachedJarPath(cacheDir, m.SHA256)
			mavenEntries = append(mavenEntries, DepInfo{
				Name:           m.Coord,
				Kind:           "maven",
				Spec:           m.Coord,
				ClasspathEntry: jarPath,
				CacheToken:     "maven:" + m.SHA256,
				UsesReflection: m.UsesReflection,
			})
			mavenCP = append(mavenCP, jarPath)
			mavenTokens = append(mavenTokens, "maven:"+m.SHA256)
		}
		for _, p := range lock.Processors {
			jarPath := mavenCachedJarPath(cacheDir, p.SHA256)
			processorEntries = append(processorEntries, DepInfo{
				Name:           p.Coord,
				Kind:           "processor",
				Spec:           p.Coord,
				ClasspathEntry: jarPath,
				CacheToken:     "proc:" + p.SHA256,
				UsesReflection: p.UsesReflection,
			})
		}
	}

	// Collect any local .jar annotation processors declared on the root manifest.
	procNames := make([]string, 0, len(rootManifest.Processors))
	for k := range rootManifest.Processors {
		procNames = append(procNames, k)
	}
	sort.Strings(procNames)
	for _, k := range procNames {
		spec := strings.TrimSpace(rootManifest.Processors[k])
		if !isLocalDepSpec(absProjectDir, spec) {
			continue
		}
		localPath := resolveLocalPath(absProjectDir, spec)
		if !strings.HasSuffix(localPath, ".jar") {
			return ResolvedDeps{}, fmt.Errorf("local processor %s (%s) must be a .jar file", k, spec)
		}
		sha, err := hashFileSHA256(localPath)
		if err != nil {
			return ResolvedDeps{}, fmt.Errorf("local processor %s (%s): %w", k, spec, err)
		}
		usesRefl, _ := jarUsesReflection(localPath)
		processorEntries = append(processorEntries, DepInfo{
			Name:           k,
			Kind:           "local-proc",
			Spec:           spec,
			ClasspathEntry: localPath,
			CacheToken:     "local-proc:" + sha,
			UsesReflection: usesRefl,
		})
	}

	// Compile source dependencies (local folders and git repos) in post-order with cycle detection.
	compiledSource := make(map[string]DepInfo)
	visiting := make(map[string]bool)
	var orderedEntries []DepInfo
	seenEntry := make(map[string]bool)

	addEntry := func(e DepInfo) {
		key := e.Kind + ":" + e.ClasspathEntry
		if seenEntry[key] {
			return
		}
		seenEntry[key] = true
		orderedEntries = append(orderedEntries, e)
	}

	var testEntries []DepInfo
	seenTestEntry := make(map[string]bool)
	addTestEntry := func(e DepInfo) {
		key := e.Kind + ":" + e.ClasspathEntry
		if seenTestEntry[key] {
			return
		}
		seenTestEntry[key] = true
		testEntries = append(testEntries, e)
	}

	var compileDepDir func(depName, kind, spec, dir string, stack []string, sink func(DepInfo)) (DepInfo, error)
	compileDepDir = func(depName, kind, spec, dir string, stack []string, sink func(DepInfo)) (DepInfo, error) {
		absDir, err := filepath.Abs(dir)
		if err != nil {
			return DepInfo{}, err
		}
		if prev, done := compiledSource[absDir]; done {
			info := prev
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

		var depCP []string
		var depTokens []string
		depCP = append(depCP, mavenCP...)
		depTokens = append(depTokens, mavenTokens...)

		if hasSub {
			subCP, subTokens, err := resolveSourceDepMap(absDir, subManifest.Dependencies, "", lockedGitByRepo, cacheDir, append(stack, absDir), compileDepDir, sink)
			if err != nil {
				return DepInfo{}, err
			}
			depCP = append(depCP, subCP...)
			depTokens = append(depTokens, subTokens...)
		}

		subOpts := opts
		if hasSub && subManifest.Java > 0 && subOpts.Release == "" {
			subOpts.Release = strconv.Itoa(subManifest.Java)
		}
		res, err := compileTargetWithInputs(jdk, cacheDir, absDir, subOpts, BuildInputs{
			Classpath:       depCP,
			ClasspathTokens: depTokens,
		})
		if err != nil {
			return DepInfo{}, fmt.Errorf("compile dependency %s (%s): %w", depName, spec, err)
		}
		usesRefl, _ := classesDirUsesReflection(res.ClassesDir)
		info := DepInfo{
			Name:           depName,
			Kind:           kind,
			Spec:           spec,
			ClasspathEntry: res.ClassesDir,
			ResourcesDir:   projectResourcesDir(absDir, "main"),
			CacheToken:     "dir:" + res.BuildKey,
			UsesReflection: usesRefl,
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
	if lock != nil && (len(lock.Git) > 0 || len(lock.TestGit) > 0) {
		updated := false
		for i, g := range lock.Git {
			if info, ok := compiledSource[gitCachedSourceDir(cacheDir, g.Commit)]; ok && g.UsesReflection != info.UsesReflection {
				lock.Git[i].UsesReflection = info.UsesReflection
				updated = true
			}
		}
		for i, g := range lock.TestGit {
			if info, ok := compiledSource[gitCachedSourceDir(cacheDir, g.Commit)]; ok && g.UsesReflection != info.UsesReflection {
				lock.TestGit[i].UsesReflection = info.UsesReflection
				updated = true
			}
		}
		if updated {
			_ = saveLockfile(absProjectDir, lock)
		}
	}

	for _, m := range mavenEntries {
		addEntry(m)
	}

	return ResolvedDeps{
		Lockfile:         lock,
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
) (cp []string, tokens []string, err error) {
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
			st, statErr := os.Stat(localPath)
			if statErr != nil {
				return nil, nil, fmt.Errorf("dependency %s (%s): %w", name, spec, statErr)
			}
			if st.IsDir() {
				info, err := compileDepDir(name, dirKind, spec, localPath, stack, addEntry)
				if err != nil {
					return nil, nil, err
				}
				cp = append(cp, info.ClasspathEntry)
				if info.ResourcesDir != "" {
					cp = append(cp, info.ResourcesDir)
				}
				tokens = append(tokens, info.CacheToken)
			} else if strings.HasSuffix(localPath, ".jar") {
				sha, err := hashFileSHA256(localPath)
				if err != nil {
					return nil, nil, err
				}
				usesRefl, _ := jarUsesReflection(localPath)
				info := DepInfo{
					Name:           name,
					Kind:           jarKind,
					Spec:           spec,
					ClasspathEntry: localPath,
					CacheToken:     "jar:" + sha,
					UsesReflection: usesRefl,
				}
				addEntry(info)
				cp = append(cp, info.ClasspathEntry)
				tokens = append(tokens, info.CacheToken)
			} else {
				return nil, nil, fmt.Errorf("local dependency %s (%s) must be a directory or .jar file", name, spec)
			}
			continue
		}

		gs, err := parseGitSpec(spec)
		if err != nil {
			return nil, nil, fmt.Errorf("dependency %s: %w", name, err)
		}
		locked, ok := lockedGitByRepo[normalizeGitRepoKey(gs.URL)]
		if !ok {
			return nil, nil, fmt.Errorf("git dependency %s (%s) missing from ja.lock; run `ja sync`", name, spec)
		}
		gitDir := gitCachedSourceDir(cacheDir, locked.Commit)
		info, err := compileDepDir(name, gitKind, gs.URL+"@"+locked.Ref, gitDir, stack, addEntry)
		if err != nil {
			return nil, nil, err
		}
		cp = append(cp, info.ClasspathEntry)
		if info.ResourcesDir != "" {
			cp = append(cp, info.ResourcesDir)
		}
		tokens = append(tokens, info.CacheToken)
	}
	return cp, tokens, nil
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

	var collect func(dir string, m *Manifest) error
	collect = func(dir string, m *Manifest) error {
		absDir, err := filepath.Abs(dir)
		if err != nil {
			return err
		}
		if visitedDirs[absDir] {
			return nil
		}
		visitedDirs[absDir] = true

		for ga, ver := range m.Maven {
			coord, err := parseMavenCoord(ga + ":" + strings.TrimSpace(ver))
			if err != nil {
				return err
			}
			if prev, ok := mavenRoots[coord.GA()]; !ok || compareVersions(coord.Version, prev.Version) > 0 {
				mavenRoots[coord.GA()] = coord
			}
		}

		for ga, ver := range m.Processors {
			spec := strings.TrimSpace(ver)
			if isLocalDepSpec(absDir, spec) {
				continue
			}
			coord, err := parseMavenCoord(ga + ":" + spec)
			if err != nil {
				return err
			}
			if err := checkProcessorSupported(coord); err != nil {
				return err
			}
			if prev, ok := procRoots[coord.GA()]; !ok || compareVersions(coord.Version, prev.Version) > 0 {
				procRoots[coord.GA()] = coord
			}
		}

		names := make([]string, 0, len(m.Dependencies))
		for n := range m.Dependencies {
			names = append(names, n)
		}
		sort.Strings(names)

		for _, name := range names {
			spec := strings.TrimSpace(m.Dependencies[name])
			if isLocalDepSpec(absDir, spec) {
				localPath := resolveLocalPath(absDir, spec)
				if isExistingDir(localPath) {
					sub, ok, err := loadManifest(localPath)
					if err != nil {
						return err
					}
					if ok {
						if err := collect(localPath, sub); err != nil {
							return err
						}
					}
				}
				continue
			}

			gs, err := parseGitSpec(spec)
			if err != nil {
				return fmt.Errorf("dependency %s: %w", name, err)
			}
			repoKey := normalizeGitRepoKey(gs.URL)
			if prev, ok := selectedGit[repoKey]; !ok || compareVersions(gs.Ref, prev.Ref) > 0 {
				selectedGit[repoKey] = gitReq{Name: name, URL: gs.URL, Ref: gs.Ref}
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
		for n := range rootManifest.Test.Dependencies {
			testNames = append(testNames, n)
		}
		sort.Strings(testNames)
		for _, name := range testNames {
			spec := strings.TrimSpace(rootManifest.Test.Dependencies[name])
			if isLocalDepSpec(absProjectDir, spec) {
				localPath := resolveLocalPath(absProjectDir, spec)
				if isExistingDir(localPath) {
					sub, ok, err := loadManifest(localPath)
					if err != nil {
						return nil, err
					}
					if ok {
						if err := collect(localPath, sub); err != nil {
							return nil, err
						}
					}
				}
				continue
			}
			gs, err := parseGitSpec(spec)
			if err != nil {
				return nil, fmt.Errorf("test dependency %s: %w", name, err)
			}
			repoKey := normalizeGitRepoKey(gs.URL)
			if prev, ok := selectedTestGit[repoKey]; !ok || compareVersions(gs.Ref, prev.Ref) > 0 {
				selectedTestGit[repoKey] = gitReq{Name: name, URL: gs.URL, Ref: gs.Ref}
			}
		}
	}

	// Iteratively fetch selected Git repos and discover any transitive Git/Maven deps in their ja.toml.
	for {
		progressed := false
		keys := make([]string, 0, len(selectedGit))
		for k := range selectedGit {
			keys = append(keys, k)
		}
		sort.Strings(keys)

		for _, repoKey := range keys {
			req := selectedGit[repoKey]
			if prev, ok := fetchedGit[repoKey]; ok && prev.Ref == req.Ref {
				continue
			}
			commit, shaHex, gitDir, err := fetchGitSource(cacheDir, req.URL, req.Ref, "", "")
			if err != nil {
				return nil, err
			}
			fetchedGit[repoKey] = LockedGit{
				Name:   req.Name,
				URL:    req.URL,
				Ref:    req.Ref,
				Commit: commit,
				SHA256: shaHex,
			}
			progressed = true

			sub, ok, err := loadManifest(gitDir)
			if err != nil {
				return nil, err
			}
			if ok {
				if err := collect(gitDir, sub); err != nil {
					return nil, err
				}
			}
		}

		testKeys := make([]string, 0, len(selectedTestGit))
		for k := range selectedTestGit {
			testKeys = append(testKeys, k)
		}
		sort.Strings(testKeys)
		for _, repoKey := range testKeys {
			req := selectedTestGit[repoKey]
			if prev, ok := fetchedTestGit[repoKey]; ok && prev.Ref == req.Ref {
				continue
			}
			commit, shaHex, gitDir, err := fetchGitSource(cacheDir, req.URL, req.Ref, "", "")
			if err != nil {
				return nil, err
			}
			fetchedTestGit[repoKey] = LockedGit{
				Name:   req.Name,
				URL:    req.URL,
				Ref:    req.Ref,
				Commit: commit,
				SHA256: shaHex,
			}
			progressed = true

			sub, ok, err := loadManifest(gitDir)
			if err != nil {
				return nil, err
			}
			if ok {
				if err := collect(gitDir, sub); err != nil {
					return nil, err
				}
			}
		}
		if !progressed {
			break
		}
	}

	mavenRootList := make([]mavenCoord, 0, len(mavenRoots))
	for _, c := range mavenRoots {
		mavenRootList = append(mavenRootList, c)
	}
	sort.Slice(mavenRootList, func(i, j int) bool { return mavenRootList[i].String() < mavenRootList[j].String() })

	resolver := newMavenResolver(cacheDir)
	lockedMaven, err := resolver.resolveAll(mavenRootList)
	if err != nil {
		return nil, err
	}

	procRootList := make([]mavenCoord, 0, len(procRoots))
	for _, c := range procRoots {
		procRootList = append(procRootList, c)
	}
	sort.Slice(procRootList, func(i, j int) bool { return procRootList[i].String() < procRootList[j].String() })

	lockedProcs, err := resolver.resolveAll(procRootList)
	if err != nil {
		return nil, err
	}

	lockedGit := make([]LockedGit, 0, len(fetchedGit))
	for _, g := range fetchedGit {
		lockedGit = append(lockedGit, g)
	}
	lockedTestGit := make([]LockedGit, 0, len(fetchedTestGit))
	for _, g := range fetchedTestGit {
		lockedTestGit = append(lockedTestGit, g)
	}

	lock := &Lockfile{
		Version:      lockVersion,
		ManifestHash: manifestHash,
		Git:          lockedGit,
		TestGit:      lockedTestGit,
		Maven:        lockedMaven,
		Processors:   lockedProcs,
	}
	if err := saveLockfile(absProjectDir, lock); err != nil {
		return nil, err
	}
	return lock, nil
}
