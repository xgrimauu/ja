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
	hasher := sha256.New()
	writePart := func(value string) {
		hasher.Write([]byte(strconv.Itoa(len(value))))
		hasher.Write([]byte{':'})
		hasher.Write([]byte(value))
		hasher.Write([]byte{0})
	}
	writePart(cacheFormatVersion)
	writePart("inc-" + strconv.Itoa(incrementalFormatVersion))
	writePart(jdk.Fingerprint)
	writePart(label)
	writePart(root)
	writePart(opts.Release)
	writePart(strconv.FormatBool(opts.EnablePreview))
	writePart(strconv.Itoa(len(tokens)))
	for _, token := range tokens {
		writePart(token)
	}
	return hex.EncodeToString(hasher.Sum(nil)[:16])
}

func commonSourceRoot(sources []sourceFile) string {
	// Derive the scan root from the first file's AbsPath minus its RelPath.
	for _, source := range sources {
		if source.AbsPath == "" || source.RelPath == "" {
			continue
		}
		relNative := filepath.FromSlash(source.RelPath)
		if strings.HasSuffix(source.AbsPath, relNative) {
			root := strings.TrimSuffix(source.AbsPath, relNative)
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
	data, err := os.ReadFile(incStatePath(cacheDir, scopeKey))
	if err != nil {
		return nil, false
	}
	var state IncState
	if err := json.Unmarshal(data, &state); err != nil {
		return nil, false
	}
	if state.Version != incrementalFormatVersion || state.BuildKey == "" {
		return nil, false
	}
	return &state, true
}

func saveIncState(cacheDir, scopeKey string, state *IncState) error {
	if scopeKey == "" || state == nil {
		return nil
	}
	data, err := json.Marshal(state)
	if err != nil {
		return err
	}
	return writeFileAtomic(incStatePath(cacheDir, scopeKey), data)
}

func hashSourceFiles(sources []sourceFile) map[string]string {
	hashes := make(map[string]string, len(sources))
	for _, source := range sources {
		digest := sha256.Sum256(source.Bytes)
		hashes[source.RelPath] = hex.EncodeToString(digest[:16])
	}
	return hashes
}

func buildSourceOwnerLookup(sources []sourceFile) (pkgBaseToRel map[string]string, relToPkg map[string]string) {
	pkgBaseToRel = make(map[string]string, len(sources))
	relToPkg = make(map[string]string, len(sources))
	for _, source := range sources {
		packageName := extractJavaPackage(source.Bytes)
		relToPkg[source.RelPath] = packageName
		baseName := path.Base(source.RelPath)
		key := baseName
		if packageName != "" {
			key = packageName + "/" + baseName
		}
		if _, exists := pkgBaseToRel[key]; exists {
			pkgBaseToRel[key] = "" // ambiguous
		} else {
			pkgBaseToRel[key] = source.RelPath
		}
	}
	return pkgBaseToRel, relToPkg
}

func resolveClassOwner(relClassPath, sourceFile string, pkgBaseToRel map[string]string) string {
	if sourceFile == "" {
		return ""
	}
	classDir := path.Dir(relClassPath)
	packageName := ""
	if classDir != "." && classDir != "" {
		packageName = strings.ReplaceAll(classDir, "/", ".")
	}
	key := sourceFile
	if packageName != "" {
		key = packageName + "/" + sourceFile
	}
	return pkgBaseToRel[key]
}

// extractJavaPackage reads the package declaration from Java source, skipping comments and whitespace.
func extractJavaPackage(source []byte) string {
	pos, length := 0, len(source)
	skipWSAndComments := func() {
		for pos < length {
			char := source[pos]
			if char == ' ' || char == '\t' || char == '\r' || char == '\n' || char == '\f' {
				pos++
				continue
			}
			if char == '/' && pos+1 < length && source[pos+1] == '/' {
				pos += 2
				for pos < length && source[pos] != '\n' {
					pos++
				}
				continue
			}
			if char == '/' && pos+1 < length && source[pos+1] == '*' {
				pos += 2
				for pos+1 < length && !(source[pos] == '*' && source[pos+1] == '/') {
					pos++
				}
				if pos+1 < length {
					pos += 2
				}
				continue
			}
			break
		}
	}
	// Strip optional UTF-8 BOM.
	if length >= 3 && source[0] == 0xEF && source[1] == 0xBB && source[2] == 0xBF {
		pos = 3
	}
	skipWSAndComments()
	if pos+7 >= length || string(source[pos:pos+7]) != "package" {
		return ""
	}
	if pos+7 < length {
		nextChar := source[pos+7]
		if (nextChar >= 'a' && nextChar <= 'z') || (nextChar >= 'A' && nextChar <= 'Z') || (nextChar >= '0' && nextChar <= '9') || nextChar == '_' || nextChar == '$' {
			return ""
		}
	}
	pos += 7
	var builder strings.Builder
	for pos < length {
		skipWSAndComments()
		if pos >= length || source[pos] == ';' {
			break
		}
		builder.WriteByte(source[pos])
		pos++
	}
	return builder.String()
}

func scanClassesDirForInc(classesDir string, pkgBaseToRel map[string]string) (map[string]IncClassInfo, error) {
	classes := make(map[string]IncClassInfo)
	projectClasses := make(map[string]bool)

	err := filepath.WalkDir(classesDir, func(filePath string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".class") || entry.Name() == "module-info.class" {
			return nil
		}
		relPath, err := filepath.Rel(classesDir, filePath)
		if err != nil {
			return err
		}
		relSlash := filepath.ToSlash(relPath)
		data, err := os.ReadFile(filePath)
		if err != nil {
			return err
		}
		abi, err := parseClassABI(data)
		if err != nil {
			return fmt.Errorf("parse ABI for %s: %w", relSlash, err)
		}
		owner := resolveClassOwner(relSlash, abi.SourceFile, pkgBaseToRel)
		projectClasses[abi.BinaryName] = true
		classes[relSlash] = IncClassInfo{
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
	for relClassPath, info := range classes {
		var internalRefs []string
		for _, ref := range info.Refs {
			if projectClasses[ref] {
				internalRefs = append(internalRefs, ref)
			}
		}
		info.Refs = internalRefs
		classes[relClassPath] = info
	}
	return classes, nil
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
	for _, source := range sources {
		sourceByRel[source.RelPath] = source
	}

	var added, modified []string
	for relPath, currentHash := range fileHashes {
		prevHash, exists := prevState.FileHashes[relPath]
		if !exists {
			added = append(added, relPath)
		} else if prevHash != currentHash {
			modified = append(modified, relPath)
		}
	}
	for relPath := range prevState.FileHashes {
		if _, exists := fileHashes[relPath]; !exists {
			// File deleted: fall back to clean full compile for soundness.
			return CompileResult{}, false, nil
		}
	}
	if len(added) == 0 && len(modified) == 0 {
		return CompileResult{}, false, nil
	}

	// Fall back on module-info.java or package-info.java edits.
	for _, relPath := range append(append([]string(nil), added...), modified...) {
		baseName := path.Base(relPath)
		if baseName == "module-info.java" || baseName == "package-info.java" {
			return CompileResult{}, false, nil
		}
	}

	pkgBaseToRel, relToPkg := buildSourceOwnerLookup(sources)
	hasProcessors := len(inputs.ProcessorPath) > 0

	// Build indexes from previous state.
	classToSource := make(map[string]string, len(prevState.Classes))
	sourceToPrevClasses := make(map[string]map[string]IncClassInfo)
	prevGeneratedByRel := make(map[string]IncClassInfo)
	for _, classInfo := range prevState.Classes {
		if classInfo.OwnerSource == "" {
			if !hasProcessors {
				return CompileResult{}, false, nil
			}
			prevGeneratedByRel[classInfo.RelClassPath] = classInfo
			continue
		}
		classToSource[classInfo.BinaryName] = classInfo.OwnerSource
		ownerClasses := sourceToPrevClasses[classInfo.OwnerSource]
		if ownerClasses == nil {
			ownerClasses = make(map[string]IncClassInfo)
			sourceToPrevClasses[classInfo.OwnerSource] = ownerClasses
		}
		ownerClasses[classInfo.BinaryName] = classInfo
	}

	// Reverse dependency graph: ownerSource -> set of dependent sources, plus binaryName -> dependent sources.
	reverseBySource := make(map[string]map[string]bool)
	reverseByClass := make(map[string]map[string]bool)
	for _, classInfo := range prevState.Classes {
		if classInfo.OwnerSource == "" {
			continue
		}
		for _, ref := range classInfo.Refs {
			if reverseByClass[ref] == nil {
				reverseByClass[ref] = make(map[string]bool)
			}
			reverseByClass[ref][classInfo.OwnerSource] = true

			targetSource := classToSource[ref]
			if targetSource != "" && targetSource != classInfo.OwnerSource {
				if reverseBySource[targetSource] == nil {
					reverseBySource[targetSource] = make(map[string]bool)
				}
				reverseBySource[targetSource][classInfo.OwnerSource] = true
			}
		}
	}

	dirtySet := make(map[string]bool)
	for _, relPath := range modified {
		dirtySet[relPath] = true
	}
	if len(added) > 0 {
		addedPackages := make(map[string]bool)
		for _, relPath := range added {
			dirtySet[relPath] = true
			addedPackages[relToPkg[relPath]] = true
		}
		// Include same-package files when new classes are added to catch wildcard shadowing.
		for relPath, packageName := range relToPkg {
			if addedPackages[packageName] {
				dirtySet[relPath] = true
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

	var finalIncOutDir string
	var finalNewClasses map[string]IncClassInfo
	var finalDiagnostics string
	usedWorker := false

	for round := 0; round < 2; round++ {
		incOutDir := filepath.Join(workDir, fmt.Sprintf("out-%d", round))
		if err := os.MkdirAll(incOutDir, 0o755); err != nil {
			return CompileResult{}, false, err
		}

		// On round 0, javac prefers source files passed on the command line over .class files
		// in prevClassesDir, avoiding copying the full class tree before compilation.
		// On round 1 (ABI/removal propagation), stage a filtered classpath without dirty classes.
		roundClasspath := prevClassesDir
		if round > 0 {
			stageClasspath := filepath.Join(workDir, fmt.Sprintf("stage-%d", round))
			if err := os.MkdirAll(stageClasspath, 0o755); err != nil {
				return CompileResult{}, false, err
			}
			if err := copyUntouchedClassesParallel(prevClassesDir, stageClasspath, prevState.Classes, dirtySet, nil); err != nil {
				return CompileResult{}, false, err
			}
			roundClasspath = stageClasspath
		}

		dirtyRelPaths := make([]string, 0, len(dirtySet))
		for relPath := range dirtySet {
			dirtyRelPaths = append(dirtyRelPaths, relPath)
		}
		sort.Strings(dirtyRelPaths)
		dirtyPaths := make([]string, len(dirtyRelPaths))
		for i, relPath := range dirtyRelPaths {
			dirtyPaths[i] = sourceByRel[relPath].AbsPath
		}

		classpathEntries := make([]string, 0, len(inputs.Classpath)+1)
		classpathEntries = append(classpathEntries, roundClasspath)
		classpathEntries = append(classpathEntries, inputs.Classpath...)

		javacOpts := []string{"-d", incOutDir, "-encoding", "UTF-8", "-parameters", "-cp", strings.Join(classpathEntries, string(os.PathListSeparator))}
		if hasProcessors {
			generatedDir := filepath.Join(workDir, fmt.Sprintf("gen-%d", round))
			if err := os.MkdirAll(generatedDir, 0o755); err != nil {
				return CompileResult{}, false, err
			}
			javacOpts = append(javacOpts,
				"-proc:full",
				"-processorpath", strings.Join(inputs.ProcessorPath, string(os.PathListSeparator)),
				"-s", generatedDir,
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

		diagnostics, workerOK, compileErr := runJavac(jdk, cacheDir, opts, javacOpts, dirtyPaths)
		if compileErr != nil {
			return CompileResult{}, true, compileErr
		}
		usedWorker = workerOK
		finalDiagnostics = diagnostics

		newClasses, err := scanNewIncClasses(incOutDir, pkgBaseToRel)
		if err != nil {
			return CompileResult{}, false, nil
		}

		// Check ABI and annotation changes for every dirty source and any processor-generated classes.
		newBySource := make(map[string]map[string]IncClassInfo)
		abiChangedSources := make(map[string]bool)
		abiChangedGenerated := make(map[string]bool)

		for _, classInfo := range newClasses {
			if classInfo.OwnerSource == "" {
				if !hasProcessors {
					return CompileResult{}, false, nil
				}
				prevGenerated, existed := prevGeneratedByRel[classInfo.RelClassPath]
				if !existed {
					// Brand-new generated class: fall back to full compile to ensure full processor graph consistency.
					return CompileResult{}, false, nil
				}
				if prevGenerated.ABIHash != classInfo.ABIHash {
					abiChangedGenerated[classInfo.BinaryName] = true
				}
				continue
			}
			ownerClasses := newBySource[classInfo.OwnerSource]
			if ownerClasses == nil {
				ownerClasses = make(map[string]IncClassInfo)
				newBySource[classInfo.OwnerSource] = ownerClasses
			}
			ownerClasses[classInfo.BinaryName] = classInfo
		}

		classRemoved := false
		for relPath := range dirtySet {
			prevClasses := sourceToPrevClasses[relPath]
			compiledClasses := newBySource[relPath]
			for prevBinaryName := range prevClasses {
				if _, stillThere := compiledClasses[prevBinaryName]; !stillThere {
					classRemoved = true
					break
				}
			}
			if len(prevClasses) != len(compiledClasses) {
				if hasProcessors {
					return CompileResult{}, false, nil
				}
				abiChangedSources[relPath] = true
				continue
			}
			for binaryName, newClassInfo := range compiledClasses {
				prevClassInfo, existed := prevClasses[binaryName]
				if !existed {
					if hasProcessors {
						return CompileResult{}, false, nil
					}
					abiChangedSources[relPath] = true
					break
				}
				if hasProcessors && prevClassInfo.AnnotationHash != newClassInfo.AnnotationHash {
					// Annotation changes can alter processor-generated classes: fall back to full compile.
					return CompileResult{}, false, nil
				}
				if prevClassInfo.ABIHash != newClassInfo.ABIHash {
					abiChangedSources[relPath] = true
					break
				}
			}
		}

		// Collect transitive dependents of any ABI-changed sources or generated classes.
		nextDependents := collectTransitiveDependents(abiChangedSources, abiChangedGenerated, dirtySet, reverseBySource, reverseByClass)
		if len(nextDependents) == 0 && !(round == 0 && classRemoved) {
			finalIncOutDir = incOutDir
			finalNewClasses = newClasses
			break
		}

		if round == 1 || (len(dirtySet)+len(nextDependents))*100 > len(sources)*40 {
			return CompileResult{}, false, nil
		}
		for dependent := range nextDependents {
			dirtySet[dependent] = true
		}
	}

	if finalIncOutDir == "" {
		return CompileResult{}, false, nil
	}

	// Assemble final cache entry: hard-link untouched classes + move freshly compiled classes.
	stagingDir, err := os.MkdirTemp(tmpRoot, "build-*")
	if err != nil {
		return CompileResult{}, false, err
	}
	defer os.RemoveAll(stagingDir)

	stagingClassesDir := filepath.Join(stagingDir, "classes")
	if err := os.MkdirAll(stagingClassesDir, 0o755); err != nil {
		return CompileResult{}, false, err
	}

	overwrittenPaths := make(map[string]bool, len(finalNewClasses))
	for relPath := range finalNewClasses {
		overwrittenPaths[relPath] = true
	}
	if err := copyUntouchedClassesParallel(prevClassesDir, stagingClassesDir, prevState.Classes, dirtySet, overwrittenPaths); err != nil {
		return CompileResult{}, false, err
	}
	var mainClasses []MainCandidate
	if inspectMain {
		newMainClasses, err := findMainClasses(finalIncOutDir)
		if err != nil {
			return CompileResult{}, false, fmt.Errorf("inspect compiled classes: %w", err)
		}
		mainClasses = mergeMainCandidates(prevMeta.MainClasses, sourceToPrevClasses, dirtySet, newMainClasses)
	}

	if err := moveClassesTree(finalIncOutDir, stagingClassesDir); err != nil {
		return CompileResult{}, false, err
	}

	meta := CacheMeta{
		SourceName:  label,
		MainClasses: mainClasses,
	}
	if err := commitCacheEntry(cacheDir, stagingDir, entryDir, meta, false); err != nil {
		return CompileResult{}, false, err
	}

	// Persist updated incremental state.
	updatedClasses := make(map[string]IncClassInfo, len(prevState.Classes)+len(finalNewClasses))
	projectClasses := make(map[string]bool, len(prevState.Classes)+len(finalNewClasses))
	for relPath, classInfo := range prevState.Classes {
		if dirtySet[classInfo.OwnerSource] || overwrittenPaths[relPath] {
			continue
		}
		updatedClasses[relPath] = classInfo
		projectClasses[classInfo.BinaryName] = true
	}
	for relPath, classInfo := range finalNewClasses {
		updatedClasses[relPath] = classInfo
		projectClasses[classInfo.BinaryName] = true
	}
	for relPath, classInfo := range finalNewClasses {
		var internalRefs []string
		for _, ref := range classInfo.Refs {
			if projectClasses[ref] {
				internalRefs = append(internalRefs, ref)
			}
		}
		classInfo.Refs = internalRefs
		updatedClasses[relPath] = classInfo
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
		Diagnostics:   finalDiagnostics,
		Duration:      time.Since(start),
	}, true, nil
}

func scanNewIncClasses(incOutDir string, pkgBaseToRel map[string]string) (map[string]IncClassInfo, error) {
	classes := make(map[string]IncClassInfo)
	err := filepath.WalkDir(incOutDir, func(filePath string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".class") || entry.Name() == "module-info.class" {
			return nil
		}
		relPath, err := filepath.Rel(incOutDir, filePath)
		if err != nil {
			return err
		}
		relSlash := filepath.ToSlash(relPath)
		data, err := os.ReadFile(filePath)
		if err != nil {
			return err
		}
		abi, err := parseClassABI(data)
		if err != nil {
			return err
		}
		classes[relSlash] = IncClassInfo{
			RelClassPath:   relSlash,
			BinaryName:     abi.BinaryName,
			OwnerSource:    resolveClassOwner(relSlash, abi.SourceFile, pkgBaseToRel),
			ABIHash:        abi.ABIHash,
			AnnotationHash: abi.AnnotationHash,
			Refs:           abi.Refs,
		}
		return nil
	})
	return classes, err
}

func collectTransitiveDependents(
	abiChangedSources map[string]bool,
	abiChangedGenerated map[string]bool,
	alreadyDirty map[string]bool,
	reverseBySource map[string]map[string]bool,
	reverseByClass map[string]map[string]bool,
) map[string]bool {
	dependents := make(map[string]bool)
	var queue []string
	seen := make(map[string]bool)

	enqueue := func(sourcePath string) {
		if seen[sourcePath] {
			return
		}
		seen[sourcePath] = true
		if !alreadyDirty[sourcePath] {
			dependents[sourcePath] = true
		}
		queue = append(queue, sourcePath)
	}

	for sourcePath := range abiChangedSources {
		seen[sourcePath] = true
		for dependent := range reverseBySource[sourcePath] {
			enqueue(dependent)
		}
	}
	for generatedClass := range abiChangedGenerated {
		for dependent := range reverseByClass[generatedClass] {
			enqueue(dependent)
		}
	}

	for len(queue) > 0 {
		current := queue[0]
		queue = queue[1:]
		for dependent := range reverseBySource[current] {
			enqueue(dependent)
		}
	}
	return dependents
}

func copyUntouchedClassesParallel(srcRoot, dstRoot string, prevClasses map[string]IncClassInfo, dirtySources, skipRelPaths map[string]bool) error {
	type copyJob struct {
		src string
		dst string
	}
	jobs := make([]copyJob, 0, len(prevClasses))
	madeDirs := make(map[string]bool)
	for relPath, classInfo := range prevClasses {
		if dirtySources[classInfo.OwnerSource] || (skipRelPaths != nil && skipRelPaths[relPath]) {
			continue
		}
		srcPath := filepath.Join(srcRoot, filepath.FromSlash(relPath))
		dstPath := filepath.Join(dstRoot, filepath.FromSlash(relPath))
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

func moveClassesTree(srcRoot, dstRoot string) error {
	return filepath.WalkDir(srcRoot, func(filePath string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() {
			return nil
		}
		relPath, err := filepath.Rel(srcRoot, filePath)
		if err != nil {
			return err
		}
		dstPath := filepath.Join(dstRoot, relPath)
		if err := os.MkdirAll(filepath.Dir(dstPath), 0o755); err != nil {
			return err
		}
		if err := os.Rename(filePath, dstPath); err != nil {
			return copySingleFile(filePath, dstPath)
		}
		return nil
	})
}

func copySingleFile(srcPath, dstPath string) error {
	srcFile, err := os.Open(srcPath)
	if err != nil {
		return err
	}
	defer srcFile.Close()
	dstFile, err := os.OpenFile(dstPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	if _, err := io.Copy(dstFile, srcFile); err != nil {
		_ = dstFile.Close()
		return err
	}
	return dstFile.Close()
}

func mergeMainCandidates(
	prevMainClasses []MainCandidate,
	sourceToPrevClasses map[string]map[string]IncClassInfo,
	dirtySet map[string]bool,
	newMainClasses []MainCandidate,
) []MainCandidate {
	removed := make(map[string]bool)
	for relPath := range dirtySet {
		for binaryName := range sourceToPrevClasses[relPath] {
			removed[binaryName] = true
		}
	}
	byName := make(map[string]MainCandidate, len(prevMainClasses)+len(newMainClasses))
	for _, candidate := range prevMainClasses {
		if !removed[candidate.ClassName] {
			byName[candidate.ClassName] = candidate
		}
	}
	for _, candidate := range newMainClasses {
		byName[candidate.ClassName] = candidate
	}
	merged := make([]MainCandidate, 0, len(byName))
	for _, candidate := range byName {
		merged = append(merged, candidate)
	}
	sort.Slice(merged, func(i, j int) bool {
		if merged[i].Nested != merged[j].Nested {
			return !merged[i].Nested
		}
		if merged[i].Rank != merged[j].Rank {
			return merged[i].Rank > merged[j].Rank
		}
		return merged[i].ClassName < merged[j].ClassName
	})
	return merged
}

func runJavac(jdk JDK, cacheDir string, opts CompileOptions, javacOpts, filePaths []string) (string, bool, error) {
	if !opts.NoDaemon {
		response, err := compileViaDaemon(jdk, cacheDir, javacOpts, filePaths)
		if err == nil {
			if !response.OK {
				return response.Diagnostics, true, &CompileError{Diagnostics: response.Diagnostics}
			}
			return response.Diagnostics, true, nil
		}
		var unavailableErr daemonUnavailableError
		if !errors.As(err, &unavailableErr) {
			return "", false, err
		}
	}
	output, err := compileDirect(jdk, javacOpts, filePaths)
	if err != nil {
		return output, false, &CompileError{Diagnostics: output}
	}
	return output, false, nil
}
