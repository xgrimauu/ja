package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const incrementalFormatVersion = 1

type IncClassInfo struct {
	RelClassPath   string   `json:"rel_class_path"`
	BinaryName     string   `json:"binary_name"`
	OwnerSource    string   `json:"owner_source"`
	ABIHash        string   `json:"abi_hash"`
	AnnotationHash string   `json:"annotation_hash"`
	Refs           []string `json:"refs,omitempty"`
}

type IncState struct {
	Version    int                     `json:"version"`
	BuildKey   string                  `json:"build_key"`
	FileHashes map[string]string       `json:"file_hashes"`
	Classes    map[string]IncClassInfo `json:"classes"`
}

func computeIncrementalScopeKey(jdk JDK, label string, sources []sourceFile, opts CompileOptions, tokens []string) string {
	if len(sources) < 2 || sources[0].AbsPath == "" {
		return ""
	}
	root := commonSourceRoot(sources)
	h := sha256.New()
	write := func(s string) {
		h.Write([]byte(strconv.Itoa(len(s))))
		h.Write([]byte{':'})
		h.Write([]byte(s))
		h.Write([]byte{0})
	}
	write(cacheFormatVersion)
	write("inc-" + strconv.Itoa(incrementalFormatVersion))
	write(jdk.Fingerprint)
	write(label)
	write(root)
	write(opts.Release)
	write(strconv.FormatBool(opts.EnablePreview))
	write(strconv.Itoa(len(tokens)))
	for _, tok := range tokens {
		write(tok)
	}
	return hex.EncodeToString(h.Sum(nil)[:16])
}

func commonSourceRoot(sources []sourceFile) string {
	// Derive the scan root from the first file's AbsPath minus its RelPath.
	for _, s := range sources {
		if s.AbsPath == "" || s.RelPath == "" {
			continue
		}
		relOS := filepath.FromSlash(s.RelPath)
		if strings.HasSuffix(s.AbsPath, relOS) {
			root := strings.TrimSuffix(s.AbsPath, relOS)
			return filepath.Clean(root)
		}
	}
	return ""
}

func incStatePath(cacheDir, scopeKey string) string {
	return filepath.Join(cacheDir, "incremental", scopeKey+".json")
}

func loadIncState(cacheDir, scopeKey string) (*IncState, bool) {
	if scopeKey == "" {
		return nil, false
	}
	raw, err := os.ReadFile(incStatePath(cacheDir, scopeKey))
	if err != nil {
		return nil, false
	}
	var st IncState
	if err := json.Unmarshal(raw, &st); err != nil {
		return nil, false
	}
	if st.Version != incrementalFormatVersion || st.BuildKey == "" {
		return nil, false
	}
	return &st, true
}

func saveIncState(cacheDir, scopeKey string, st *IncState) error {
	if scopeKey == "" || st == nil {
		return nil
	}
	raw, err := json.Marshal(st)
	if err != nil {
		return err
	}
	return writeFileAtomic(incStatePath(cacheDir, scopeKey), raw)
}

func hashSourceFiles(sources []sourceFile) map[string]string {
	out := make(map[string]string, len(sources))
	for _, s := range sources {
		sum := sha256.Sum256(s.Bytes)
		out[s.RelPath] = hex.EncodeToString(sum[:16])
	}
	return out
}

func buildSourceOwnerLookup(sources []sourceFile) (pkgBaseToRel map[string]string, relToPkg map[string]string) {
	pkgBaseToRel = make(map[string]string, len(sources))
	relToPkg = make(map[string]string, len(sources))
	for _, s := range sources {
		pkg := extractJavaPackage(s.Bytes)
		relToPkg[s.RelPath] = pkg
		base := path.Base(s.RelPath)
		key := base
		if pkg != "" {
			key = pkg + "/" + base
		}
		if _, exists := pkgBaseToRel[key]; exists {
			pkgBaseToRel[key] = "" // ambiguous
		} else {
			pkgBaseToRel[key] = s.RelPath
		}
	}
	return pkgBaseToRel, relToPkg
}

func resolveClassOwner(relClassPath, sourceFile string, pkgBaseToRel map[string]string) string {
	if sourceFile == "" {
		return ""
	}
	dir := path.Dir(relClassPath)
	pkg := ""
	if dir != "." && dir != "" {
		pkg = strings.ReplaceAll(dir, "/", ".")
	}
	key := sourceFile
	if pkg != "" {
		key = pkg + "/" + sourceFile
	}
	return pkgBaseToRel[key]
}

// extractJavaPackage reads the package declaration from Java source, skipping comments and whitespace.
func extractJavaPackage(src []byte) string {
	i, n := 0, len(src)
	skipWSAndComments := func() {
		for i < n {
			c := src[i]
			if c == ' ' || c == '\t' || c == '\r' || c == '\n' || c == '\f' {
				i++
				continue
			}
			if c == '/' && i+1 < n && src[i+1] == '/' {
				i += 2
				for i < n && src[i] != '\n' {
					i++
				}
				continue
			}
			if c == '/' && i+1 < n && src[i+1] == '*' {
				i += 2
				for i+1 < n && !(src[i] == '*' && src[i+1] == '/') {
					i++
				}
				if i+1 < n {
					i += 2
				}
				continue
			}
			break
		}
	}
	// Strip optional UTF-8 BOM.
	if n >= 3 && src[0] == 0xEF && src[1] == 0xBB && src[2] == 0xBF {
		i = 3
	}
	skipWSAndComments()
	if i+7 >= n || string(src[i:i+7]) != "package" {
		return ""
	}
	if i+7 < n {
		next := src[i+7]
		if (next >= 'a' && next <= 'z') || (next >= 'A' && next <= 'Z') || (next >= '0' && next <= '9') || next == '_' || next == '$' {
			return ""
		}
	}
	i += 7
	var b strings.Builder
	for i < n {
		skipWSAndComments()
		if i >= n || src[i] == ';' {
			break
		}
		b.WriteByte(src[i])
		i++
	}
	return b.String()
}

func scanClassesDirForInc(classesDir string, pkgBaseToRel map[string]string) (map[string]IncClassInfo, error) {
	raw := make(map[string]IncClassInfo)
	projectClasses := make(map[string]bool)

	err := filepath.WalkDir(classesDir, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() || !strings.HasSuffix(d.Name(), ".class") || d.Name() == "module-info.class" {
			return nil
		}
		rel, err := filepath.Rel(classesDir, p)
		if err != nil {
			return err
		}
		relSlash := filepath.ToSlash(rel)
		data, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		abi, err := parseClassABI(data)
		if err != nil {
			return fmt.Errorf("parse ABI for %s: %w", relSlash, err)
		}
		owner := resolveClassOwner(relSlash, abi.SourceFile, pkgBaseToRel)
		projectClasses[abi.BinaryName] = true
		raw[relSlash] = IncClassInfo{
			RelClassPath:   relSlash,
			BinaryName:     abi.BinaryName,
			OwnerSource:    owner,
			ABIHash:        abi.ABIHash,
			AnnotationHash: abi.AnnotationHash,
			Refs:           abi.Refs,
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	// Keep only references to classes within this compilation unit.
	for k, info := range raw {
		var internal []string
		for _, ref := range info.Refs {
			if projectClasses[ref] {
				internal = append(internal, ref)
			}
		}
		info.Refs = internal
		raw[k] = info
	}
	return raw, nil
}

func buildFullIncState(buildKey, classesDir string, sources []sourceFile) (*IncState, error) {
	pkgBaseToRel, _ := buildSourceOwnerLookup(sources)
	classes, err := scanClassesDirForInc(classesDir, pkgBaseToRel)
	if err != nil {
		return nil, err
	}
	return &IncState{
		Version:    incrementalFormatVersion,
		BuildKey:   buildKey,
		FileHashes: hashSourceFiles(sources),
		Classes:    classes,
	}, nil
}

func tryIncrementalCompile(
	jdk JDK,
	cacheDir string,
	scopeKey string,
	buildKey string,
	entryDir string,
	label string,
	sources []sourceFile,
	opts CompileOptions,
	inputs BuildInputs,
	inspectMain bool,
	start time.Time,
) (CompileResult, bool, error) {
	if opts.NoCache || scopeKey == "" || len(sources) < 2 {
		return CompileResult{}, false, nil
	}

	prevState, ok := loadIncState(cacheDir, scopeKey)
	if !ok {
		return CompileResult{}, false, nil
	}
	prevEntryDir := buildCacheEntryDir(cacheDir, prevState.BuildKey)
	prevMeta, prevClassesDir, ok := loadCacheEntry(prevEntryDir)
	if !ok {
		return CompileResult{}, false, nil
	}

	fileHashes := hashSourceFiles(sources)
	sourceByRel := make(map[string]sourceFile, len(sources))
	for _, s := range sources {
		sourceByRel[s.RelPath] = s
	}

	var added, modified []string
	for rel, h := range fileHashes {
		prevH, exists := prevState.FileHashes[rel]
		if !exists {
			added = append(added, rel)
		} else if prevH != h {
			modified = append(modified, rel)
		}
	}
	for rel := range prevState.FileHashes {
		if _, exists := fileHashes[rel]; !exists {
			// File deleted: fall back to clean full compile for soundness.
			return CompileResult{}, false, nil
		}
	}
	if len(added) == 0 && len(modified) == 0 {
		return CompileResult{}, false, nil
	}

	// Fall back on module-info.java or package-info.java edits.
	for _, rel := range append(append([]string(nil), added...), modified...) {
		base := path.Base(rel)
		if base == "module-info.java" || base == "package-info.java" {
			return CompileResult{}, false, nil
		}
	}

	pkgBaseToRel, relToPkg := buildSourceOwnerLookup(sources)
	hasProcessors := len(inputs.ProcessorPath) > 0

	// Build indexes from previous state.
	classToSource := make(map[string]string, len(prevState.Classes))
	sourceToPrevClasses := make(map[string]map[string]IncClassInfo)
	prevGeneratedByRel := make(map[string]IncClassInfo)
	for _, ci := range prevState.Classes {
		if ci.OwnerSource == "" {
			if !hasProcessors {
				return CompileResult{}, false, nil
			}
			prevGeneratedByRel[ci.RelClassPath] = ci
			continue
		}
		classToSource[ci.BinaryName] = ci.OwnerSource
		m := sourceToPrevClasses[ci.OwnerSource]
		if m == nil {
			m = make(map[string]IncClassInfo)
			sourceToPrevClasses[ci.OwnerSource] = m
		}
		m[ci.BinaryName] = ci
	}

	// Reverse dependency graph: ownerSource -> set of dependent sources, plus binaryName -> dependent sources.
	reverseBySource := make(map[string]map[string]bool)
	reverseByClass := make(map[string]map[string]bool)
	for _, ci := range prevState.Classes {
		if ci.OwnerSource == "" {
			continue
		}
		for _, ref := range ci.Refs {
			if reverseByClass[ref] == nil {
				reverseByClass[ref] = make(map[string]bool)
			}
			reverseByClass[ref][ci.OwnerSource] = true

			targetSrc := classToSource[ref]
			if targetSrc != "" && targetSrc != ci.OwnerSource {
				if reverseBySource[targetSrc] == nil {
					reverseBySource[targetSrc] = make(map[string]bool)
				}
				reverseBySource[targetSrc][ci.OwnerSource] = true
			}
		}
	}

	dirtySet := make(map[string]bool)
	for _, rel := range modified {
		dirtySet[rel] = true
	}
	if len(added) > 0 {
		addedPkgs := make(map[string]bool)
		for _, rel := range added {
			dirtySet[rel] = true
			addedPkgs[relToPkg[rel]] = true
		}
		// Include same-package files when new classes are added to catch wildcard shadowing.
		for rel, pkg := range relToPkg {
			if addedPkgs[pkg] {
				dirtySet[rel] = true
			}
		}
	}

	if len(dirtySet)*100 > len(sources)*40 {
		return CompileResult{}, false, nil
	}

	tmpRoot := filepath.Join(cacheDir, "tmp")
	if err := os.MkdirAll(tmpRoot, 0o755); err != nil {
		return CompileResult{}, false, err
	}
	workDir, err := os.MkdirTemp(tmpRoot, "inc-*")
	if err != nil {
		return CompileResult{}, false, err
	}
	defer os.RemoveAll(workDir)

	var finalIncOut string
	var finalNewClasses map[string]IncClassInfo
	var finalDiag string
	usedWorker := false

	for round := 0; round < 2; round++ {
		incOut := filepath.Join(workDir, fmt.Sprintf("out-%d", round))
		if err := os.MkdirAll(incOut, 0o755); err != nil {
			return CompileResult{}, false, err
		}

		// On round 0, javac prefers source files passed on the command line over .class files
		// in prevClassesDir, avoiding copying the full class tree before compilation.
		// On round 1 (ABI/removal propagation), stage a filtered classpath without dirty classes.
		roundCP := prevClassesDir
		if round > 0 {
			stageCP := filepath.Join(workDir, fmt.Sprintf("stage-%d", round))
			if err := os.MkdirAll(stageCP, 0o755); err != nil {
				return CompileResult{}, false, err
			}
			if err := copyUntouchedClassesParallel(prevClassesDir, stageCP, prevState.Classes, dirtySet, nil); err != nil {
				return CompileResult{}, false, err
			}
			roundCP = stageCP
		}

		dirtyRels := make([]string, 0, len(dirtySet))
		for rel := range dirtySet {
			dirtyRels = append(dirtyRels, rel)
		}
		sort.Strings(dirtyRels)
		dirtyPaths := make([]string, len(dirtyRels))
		for i, rel := range dirtyRels {
			dirtyPaths[i] = sourceByRel[rel].AbsPath
		}

		cpList := make([]string, 0, len(inputs.Classpath)+1)
		cpList = append(cpList, roundCP)
		cpList = append(cpList, inputs.Classpath...)

		javacOpts := []string{"-d", incOut, "-encoding", "UTF-8", "-parameters", "-cp", strings.Join(cpList, string(os.PathListSeparator))}
		if hasProcessors {
			tmpGen := filepath.Join(workDir, fmt.Sprintf("gen-%d", round))
			if err := os.MkdirAll(tmpGen, 0o755); err != nil {
				return CompileResult{}, false, err
			}
			javacOpts = append(javacOpts,
				"-proc:full",
				"-processorpath", strings.Join(inputs.ProcessorPath, string(os.PathListSeparator)),
				"-s", tmpGen,
			)
		} else {
			javacOpts = append(javacOpts, "-proc:none")
		}
		if opts.Release != "" {
			javacOpts = append(javacOpts, "--release", opts.Release)
		}
		if opts.EnablePreview {
			javacOpts = append(javacOpts, "--enable-preview")
		}

		diag, workerOK, compErr := runJavac(jdk, cacheDir, opts, javacOpts, dirtyPaths)
		if compErr != nil {
			return CompileResult{}, true, compErr
		}
		usedWorker = workerOK
		finalDiag = diag

		newClasses, err := scanNewIncClasses(incOut, pkgBaseToRel)
		if err != nil {
			return CompileResult{}, false, nil
		}

		// Check ABI and annotation changes for every dirty source and any processor-generated classes.
		newBySource := make(map[string]map[string]IncClassInfo)
		abiChangedSources := make(map[string]bool)
		abiChangedGenerated := make(map[string]bool)

		for _, ci := range newClasses {
			if ci.OwnerSource == "" {
				if !hasProcessors {
					return CompileResult{}, false, nil
				}
				prevGen, existed := prevGeneratedByRel[ci.RelClassPath]
				if !existed {
					// Brand-new generated class: fall back to full compile to ensure full processor graph consistency.
					return CompileResult{}, false, nil
				}
				if prevGen.ABIHash != ci.ABIHash {
					abiChangedGenerated[ci.BinaryName] = true
				}
				continue
			}
			m := newBySource[ci.OwnerSource]
			if m == nil {
				m = make(map[string]IncClassInfo)
				newBySource[ci.OwnerSource] = m
			}
			m[ci.BinaryName] = ci
		}

		classRemoved := false
		for rel := range dirtySet {
			prevMap := sourceToPrevClasses[rel]
			newMap := newBySource[rel]
			for prevBin := range prevMap {
				if _, stillThere := newMap[prevBin]; !stillThere {
					classRemoved = true
					break
				}
			}
			if len(prevMap) != len(newMap) {
				if hasProcessors {
					return CompileResult{}, false, nil
				}
				abiChangedSources[rel] = true
				continue
			}
			for binName, newCI := range newMap {
				prevCI, existed := prevMap[binName]
				if !existed {
					if hasProcessors {
						return CompileResult{}, false, nil
					}
					abiChangedSources[rel] = true
					break
				}
				if hasProcessors && prevCI.AnnotationHash != newCI.AnnotationHash {
					// Annotation changes can alter processor-generated classes: fall back to full compile.
					return CompileResult{}, false, nil
				}
				if prevCI.ABIHash != newCI.ABIHash {
					abiChangedSources[rel] = true
					break
				}
			}
		}

		// Collect transitive dependents of any ABI-changed sources or generated classes.
		nextDependents := collectTransitiveDependents(abiChangedSources, abiChangedGenerated, dirtySet, reverseBySource, reverseByClass)
		if len(nextDependents) == 0 && !(round == 0 && classRemoved) {
			finalIncOut = incOut
			finalNewClasses = newClasses
			break
		}

		if round == 1 || (len(dirtySet)+len(nextDependents))*100 > len(sources)*40 {
			return CompileResult{}, false, nil
		}
		for dep := range nextDependents {
			dirtySet[dep] = true
		}
	}

	if finalIncOut == "" {
		return CompileResult{}, false, nil
	}

	// Assemble final cache entry: hard-link untouched classes + move freshly compiled classes.
	tmpDir, err := os.MkdirTemp(tmpRoot, "build-*")
	if err != nil {
		return CompileResult{}, false, err
	}
	defer os.RemoveAll(tmpDir)

	tmpClasses := filepath.Join(tmpDir, "classes")
	if err := os.MkdirAll(tmpClasses, 0o755); err != nil {
		return CompileResult{}, false, err
	}

	overwrittenRels := make(map[string]bool, len(finalNewClasses))
	for rel := range finalNewClasses {
		overwrittenRels[rel] = true
	}
	if err := copyUntouchedClassesParallel(prevClassesDir, tmpClasses, prevState.Classes, dirtySet, overwrittenRels); err != nil {
		return CompileResult{}, false, err
	}
	var mainClasses []MainCandidate
	if inspectMain {
		newMain, err := findMainClasses(finalIncOut)
		if err != nil {
			return CompileResult{}, false, fmt.Errorf("inspect compiled classes: %w", err)
		}
		mainClasses = mergeMainCandidates(prevMeta.MainClasses, sourceToPrevClasses, dirtySet, newMain)
	}

	if err := moveClassesTree(finalIncOut, tmpClasses); err != nil {
		return CompileResult{}, false, err
	}

	meta := CacheMeta{
		SourceName:  label,
		MainClasses: mainClasses,
	}
	if err := commitCacheEntry(cacheDir, tmpDir, entryDir, meta, false); err != nil {
		return CompileResult{}, false, err
	}

	// Persist updated incremental state.
	updatedClasses := make(map[string]IncClassInfo, len(prevState.Classes)+len(finalNewClasses))
	projectClasses := make(map[string]bool, len(prevState.Classes)+len(finalNewClasses))
	for rel, ci := range prevState.Classes {
		if dirtySet[ci.OwnerSource] || overwrittenRels[rel] {
			continue
		}
		updatedClasses[rel] = ci
		projectClasses[ci.BinaryName] = true
	}
	for rel, ci := range finalNewClasses {
		updatedClasses[rel] = ci
		projectClasses[ci.BinaryName] = true
	}
	for rel, ci := range finalNewClasses {
		var internal []string
		for _, ref := range ci.Refs {
			if projectClasses[ref] {
				internal = append(internal, ref)
			}
		}
		ci.Refs = internal
		updatedClasses[rel] = ci
	}

	_ = saveIncState(cacheDir, scopeKey, &IncState{
		Version:    incrementalFormatVersion,
		BuildKey:   buildKey,
		FileHashes: fileHashes,
		Classes:    updatedClasses,
	})

	return CompileResult{
		BuildKey:      buildKey,
		ClassesDir:    filepath.Join(entryDir, "classes"),
		MainClasses:   mainClasses,
		FileCount:     len(sources),
		CompiledFiles: len(dirtySet),
		Incremental:   true,
		CacheHit:      false,
		UsedWorker:    usedWorker,
		Diagnostics:   finalDiag,
		Duration:      time.Since(start),
	}, true, nil
}

func scanNewIncClasses(incOut string, pkgBaseToRel map[string]string) (map[string]IncClassInfo, error) {
	out := make(map[string]IncClassInfo)
	err := filepath.WalkDir(incOut, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() || !strings.HasSuffix(d.Name(), ".class") || d.Name() == "module-info.class" {
			return nil
		}
		rel, err := filepath.Rel(incOut, p)
		if err != nil {
			return err
		}
		relSlash := filepath.ToSlash(rel)
		data, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		abi, err := parseClassABI(data)
		if err != nil {
			return err
		}
		out[relSlash] = IncClassInfo{
			RelClassPath:   relSlash,
			BinaryName:     abi.BinaryName,
			OwnerSource:    resolveClassOwner(relSlash, abi.SourceFile, pkgBaseToRel),
			ABIHash:        abi.ABIHash,
			AnnotationHash: abi.AnnotationHash,
			Refs:           abi.Refs,
		}
		return nil
	})
	return out, err
}

func collectTransitiveDependents(
	abiChangedSources map[string]bool,
	abiChangedGenerated map[string]bool,
	alreadyDirty map[string]bool,
	reverseBySource map[string]map[string]bool,
	reverseByClass map[string]map[string]bool,
) map[string]bool {
	out := make(map[string]bool)
	var queue []string
	seen := make(map[string]bool)

	enqueue := func(src string) {
		if seen[src] {
			return
		}
		seen[src] = true
		if !alreadyDirty[src] {
			out[src] = true
		}
		queue = append(queue, src)
	}

	for src := range abiChangedSources {
		seen[src] = true
		for dep := range reverseBySource[src] {
			enqueue(dep)
		}
	}
	for genCls := range abiChangedGenerated {
		for dep := range reverseByClass[genCls] {
			enqueue(dep)
		}
	}

	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		for dep := range reverseBySource[cur] {
			enqueue(dep)
		}
	}
	return out
}

func copyUntouchedClassesParallel(srcRoot, dstRoot string, prevClasses map[string]IncClassInfo, dirtySources, skipRels map[string]bool) error {
	type copyJob struct {
		src string
		dst string
	}
	jobs := make([]copyJob, 0, len(prevClasses))
	madeDirs := make(map[string]bool)
	for rel, ci := range prevClasses {
		if dirtySources[ci.OwnerSource] || (skipRels != nil && skipRels[rel]) {
			continue
		}
		srcPath := filepath.Join(srcRoot, filepath.FromSlash(rel))
		dstPath := filepath.Join(dstRoot, filepath.FromSlash(rel))
		dstDir := filepath.Dir(dstPath)
		if !madeDirs[dstDir] {
			if err := os.MkdirAll(dstDir, 0o755); err != nil {
				return err
			}
			madeDirs[dstDir] = true
		}
		jobs = append(jobs, copyJob{src: srcPath, dst: dstPath})
	}
	if len(jobs) == 0 {
		return nil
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

func moveClassesTree(srcRoot, dstRoot string) error {
	return filepath.WalkDir(srcRoot, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(srcRoot, p)
		if err != nil {
			return err
		}
		dst := filepath.Join(dstRoot, rel)
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return err
		}
		if err := os.Rename(p, dst); err != nil {
			return copySingleFile(p, dst)
		}
		return nil
	})
}

func copySingleFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}

func mergeMainCandidates(
	prevMain []MainCandidate,
	sourceToPrevClasses map[string]map[string]IncClassInfo,
	dirtySet map[string]bool,
	newMain []MainCandidate,
) []MainCandidate {
	removed := make(map[string]bool)
	for rel := range dirtySet {
		for binName := range sourceToPrevClasses[rel] {
			removed[binName] = true
		}
	}
	byName := make(map[string]MainCandidate, len(prevMain)+len(newMain))
	for _, c := range prevMain {
		if !removed[c.ClassName] {
			byName[c.ClassName] = c
		}
	}
	for _, c := range newMain {
		byName[c.ClassName] = c
	}
	out := make([]MainCandidate, 0, len(byName))
	for _, c := range byName {
		out = append(out, c)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Nested != out[j].Nested {
			return !out[i].Nested
		}
		if out[i].Rank != out[j].Rank {
			return out[i].Rank > out[j].Rank
		}
		return out[i].ClassName < out[j].ClassName
	})
	return out
}

func runJavac(jdk JDK, cacheDir string, opts CompileOptions, javacOpts, filePaths []string) (string, bool, error) {
	if !opts.NoDaemon {
		resp, err := compileViaDaemon(jdk, cacheDir, javacOpts, filePaths)
		if err == nil {
			if !resp.OK {
				return resp.Diagnostics, true, &CompileError{Diagnostics: resp.Diagnostics}
			}
			return resp.Diagnostics, true, nil
		}
		var unavail daemonUnavailableError
		if !errors.As(err, &unavail) {
			return "", false, err
		}
	}
	out, err := compileDirect(jdk, javacOpts, filePaths)
	if err != nil {
		return out, false, &CompileError{Diagnostics: out}
	}
	return out, false, nil
}
