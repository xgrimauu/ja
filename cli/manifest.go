package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/pelletier/go-toml/v2"
)

const (
	manifestFileName = "ja.toml"
	lockFileName     = "ja.lock"
	lockVersion      = 2
)

type TestConfig struct {
	Dependencies map[string]string `toml:"dependencies,omitempty"`
}

type Manifest struct {
	Org          string            `toml:"org,omitempty"`
	Name         string            `toml:"name,omitempty"`
	Java         int               `toml:"java,omitempty"`
	Main         string            `toml:"main,omitempty"`
	Dependencies map[string]string `toml:"dependencies,omitempty"`
	Maven        map[string]string `toml:"maven,omitempty"`
	Processors   map[string]string `toml:"processors,omitempty"`
	Test         TestConfig        `toml:"test,omitempty"`
	Lint         map[string]any    `toml:"lint,omitempty"`
}

type Lockfile struct {
	Version      int         `toml:"version"`
	ManifestHash string      `toml:"manifest_hash"`
	Git          []LockedGit `toml:"git,omitempty"`
	TestGit      []LockedGit `toml:"test_git,omitempty"`
	Maven        []LockedJar `toml:"maven,omitempty"`
	Processors   []LockedJar `toml:"processors,omitempty"`
}

type LockedGit struct {
	Name           string `toml:"name"`
	URL            string `toml:"url"`
	Ref            string `toml:"ref"`
	Commit         string `toml:"commit"`
	SHA256         string `toml:"sha256"`
	UsesReflection bool   `toml:"uses_reflection,omitempty"`
}

type LockedJar struct {
	Coord          string `toml:"coord"`
	URL            string `toml:"url"`
	SHA256         string `toml:"sha256"`
	UsesReflection bool   `toml:"uses_reflection,omitempty"`
}

func loadManifest(projectDir string) (*Manifest, bool, error) {
	path := filepath.Join(projectDir, manifestFileName)
	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, false, nil
		}
		return nil, false, fmt.Errorf("read %s: %w", path, err)
	}
	var manifest Manifest
	decoder := toml.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&manifest); err != nil {
		var decodeErr *toml.DecodeError
		if errors.As(err, &decodeErr) {
			return nil, true, fmt.Errorf("parse %s:\n%s", path, decodeErr.String())
		}
		return nil, true, fmt.Errorf("parse %s: %w", path, err)
	}
	if err := validateLintConfig(&manifest); err != nil {
		return nil, true, fmt.Errorf("invalid %s: %w", path, err)
	}
	return &manifest, true, nil
}

func validateLintConfig(manifest *Manifest) error {
	for rule, raw := range manifest.Lint {
		level, _, err := parseLintSetting(rule, raw)
		if err != nil {
			return err
		}
		switch level {
		case "off", "allow", "warn", "error", "deny":
		default:
			return fmt.Errorf("invalid lint level %q for rule %q (expected off, warn, or error)", level, rule)
		}
	}
	return nil
}

func parseLintSetting(rule string, raw any) (level string, opts map[string]any, err error) {
	switch setting := raw.(type) {
	case string:
		return strings.ToLower(strings.TrimSpace(setting)), nil, nil
	case map[string]any:
		parsedLevel := "error"
		if rawLevel, ok := setting["level"]; ok {
			levelStr, ok := rawLevel.(string)
			if !ok {
				return "", nil, fmt.Errorf("lint.%s.level must be a string", rule)
			}
			parsedLevel = strings.ToLower(strings.TrimSpace(levelStr))
		}
		return parsedLevel, setting, nil
	default:
		return "", nil, fmt.Errorf("lint.%s must be a level string or table", rule)
	}
}

func manifestLintLevel(manifest *Manifest, rule string) (level string, configured bool) {
	if manifest == nil || len(manifest.Lint) == 0 {
		return "error", false
	}
	raw, ok := manifest.Lint[rule]
	if !ok {
		return "error", false
	}
	parsedLevel, _, err := parseLintSetting(rule, raw)
	if err != nil {
		return "error", false
	}
	if parsedLevel == "allow" {
		parsedLevel = "off"
	} else if parsedLevel == "deny" {
		parsedLevel = "error"
	}
	return parsedLevel, true
}

func saveManifest(projectDir string, manifest *Manifest) error {
	var builder strings.Builder
	wroteTop := false
	if manifest.Org != "" {
		fmt.Fprintf(&builder, "org = %s\n", strconv.Quote(manifest.Org))
		wroteTop = true
	}
	if manifest.Name != "" {
		fmt.Fprintf(&builder, "name = %s\n", strconv.Quote(manifest.Name))
		wroteTop = true
	}
	if manifest.Java > 0 {
		fmt.Fprintf(&builder, "java = %d\n", manifest.Java)
		wroteTop = true
	}
	if manifest.Main != "" {
		fmt.Fprintf(&builder, "main = %s\n", strconv.Quote(manifest.Main))
		wroteTop = true
	}

	writeStringMap := func(section string, entries map[string]string) {
		if len(entries) == 0 {
			return
		}
		if wroteTop || builder.Len() > 0 {
			builder.WriteByte('\n')
		}
		fmt.Fprintf(&builder, "[%s]\n", section)
		keys := make([]string, 0, len(entries))
		for key := range entries {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		for _, key := range keys {
			fmt.Fprintf(&builder, "%s = %s\n", formatTomlKey(key), strconv.Quote(entries[key]))
		}
		wroteTop = true
	}

	writeStringMap("dependencies", manifest.Dependencies)
	writeStringMap("maven", manifest.Maven)
	writeStringMap("processors", manifest.Processors)
	writeStringMap("test.dependencies", manifest.Test.Dependencies)

	if len(manifest.Lint) > 0 {
		if wroteTop || builder.Len() > 0 {
			builder.WriteByte('\n')
		}
		builder.WriteString("[lint]\n")
		keys := make([]string, 0, len(manifest.Lint))
		for key := range manifest.Lint {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		for _, key := range keys {
			fmt.Fprintf(&builder, "%s = %s\n", formatTomlKey(key), formatTomlValue(manifest.Lint[key]))
		}
	}

	return writeFileAtomic(filepath.Join(projectDir, manifestFileName), []byte(builder.String()))
}

// upsertManifestEntry inserts or updates one key = value line under [section]
// in ja.toml while preserving all existing comments and formatting.
func upsertManifestEntry(projectDir, section, key, value string) error {
	path := filepath.Join(projectDir, manifestFileName)
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}

	formattedKey := formatTomlKey(key)
	newLine := fmt.Sprintf("%s = %s", formattedKey, strconv.Quote(value))
	header := "[" + section + "]"

	content := strings.ReplaceAll(string(raw), "\r\n", "\n")
	lines := strings.Split(content, "\n")
	hadTrailingNewline := len(lines) > 0 && lines[len(lines)-1] == ""
	if hadTrailingNewline {
		lines = lines[:len(lines)-1]
	}

	sectionStart := -1
	sectionEnd := len(lines)
	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "[") && !strings.HasPrefix(trimmed, "[[") {
			if sectionStart >= 0 {
				sectionEnd = i
				break
			}
			// Strip trailing comment on section header if present.
			cleanHeader := trimmed
			if commentIdx := strings.IndexByte(cleanHeader, '#'); commentIdx >= 0 {
				cleanHeader = strings.TrimSpace(cleanHeader[:commentIdx])
			}
			if cleanHeader == header {
				sectionStart = i
			}
		}
	}

	var outLines []string
	if sectionStart < 0 {
		outLines = append(outLines, lines...)
		if len(outLines) > 0 && strings.TrimSpace(outLines[len(outLines)-1]) != "" {
			outLines = append(outLines, "")
		}
		outLines = append(outLines, header, newLine)
	} else {
		replaced := false
		for i := sectionStart + 1; i < sectionEnd; i++ {
			if lineKey, ok := extractTomlLineKey(lines[i]); ok && lineKey == key {
				lines[i] = newLine
				replaced = true
				break
			}
		}
		if replaced {
			outLines = lines
		} else {
			insertAt := sectionEnd
			for insertAt > sectionStart+1 && strings.TrimSpace(lines[insertAt-1]) == "" {
				insertAt--
			}
			outLines = make([]string, 0, len(lines)+1)
			outLines = append(outLines, lines[:insertAt]...)
			outLines = append(outLines, newLine)
			outLines = append(outLines, lines[insertAt:]...)
		}
	}

	result := strings.Join(outLines, "\n") + "\n"
	return writeFileAtomic(path, []byte(result))
}

func extractTomlLineKey(line string) (string, bool) {
	trimmed := strings.TrimSpace(line)
	if trimmed == "" || strings.HasPrefix(trimmed, "#") || strings.HasPrefix(trimmed, "[") {
		return "", false
	}
	equalsIdx := strings.IndexByte(trimmed, '=')
	if equalsIdx <= 0 {
		return "", false
	}
	rawKey := strings.TrimSpace(trimmed[:equalsIdx])
	if strings.HasPrefix(rawKey, "\"") && strings.HasSuffix(rawKey, "\"") {
		if unquoted, err := strconv.Unquote(rawKey); err == nil {
			return unquoted, true
		}
	}
	if strings.HasPrefix(rawKey, "'") && strings.HasSuffix(rawKey, "'") && len(rawKey) >= 2 {
		return rawKey[1 : len(rawKey)-1], true
	}
	return rawKey, true
}

func formatTomlKey(key string) string {
	if key == "" {
		return `""`
	}
	for i := 0; i < len(key); i++ {
		char := key[i]
		isBareChar := (char >= 'a' && char <= 'z') || (char >= 'A' && char <= 'Z') || (char >= '0' && char <= '9') || char == '-' || char == '_'
		if !isBareChar {
			return strconv.Quote(key)
		}
	}
	return key
}

func formatTomlValue(raw any) string {
	switch value := raw.(type) {
	case string:
		return strconv.Quote(value)
	case int:
		return strconv.Itoa(value)
	case int64:
		return strconv.FormatInt(value, 10)
	case bool:
		return strconv.FormatBool(value)
	case []string:
		parts := make([]string, len(value))
		for i, item := range value {
			parts[i] = strconv.Quote(item)
		}
		return "[" + strings.Join(parts, ", ") + "]"
	case []any:
		parts := make([]string, len(value))
		for i, item := range value {
			parts[i] = formatTomlValue(item)
		}
		return "[" + strings.Join(parts, ", ") + "]"
	case map[string]any:
		keys := make([]string, 0, len(value))
		for key := range value {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		parts := make([]string, len(keys))
		for i, key := range keys {
			parts[i] = fmt.Sprintf("%s = %s", formatTomlKey(key), formatTomlValue(value[key]))
		}
		return "{ " + strings.Join(parts, ", ") + " }"
	default:
		return strconv.Quote(fmt.Sprint(value))
	}
}

func loadLockfile(projectDir string) (*Lockfile, bool, error) {
	path := filepath.Join(projectDir, lockFileName)
	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, false, nil
		}
		return nil, false, fmt.Errorf("read %s: %w", path, err)
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) > 0 && trimmed[0] == '{' {
		// Treat legacy JSON lockfile as stale so ja regenerates TOML ja.lock smoothly.
		return nil, false, nil
	}
	var lockfile Lockfile
	if err := toml.Unmarshal(raw, &lockfile); err != nil {
		return nil, true, fmt.Errorf("parse %s: %w", path, err)
	}
	if lockfile.Version != lockVersion {
		return nil, false, nil
	}
	return &lockfile, true, nil
}

func saveLockfile(projectDir string, lockfile *Lockfile) error {
	lockfile.Version = lockVersion
	sort.Slice(lockfile.Git, func(i, j int) bool { return lockfile.Git[i].Name < lockfile.Git[j].Name })
	sort.Slice(lockfile.TestGit, func(i, j int) bool { return lockfile.TestGit[i].URL < lockfile.TestGit[j].URL })
	sort.Slice(lockfile.Maven, func(i, j int) bool { return lockfile.Maven[i].Coord < lockfile.Maven[j].Coord })
	sort.Slice(lockfile.Processors, func(i, j int) bool { return lockfile.Processors[i].Coord < lockfile.Processors[j].Coord })

	var builder strings.Builder
	fmt.Fprintf(&builder, "version = %d\n", lockfile.Version)
	fmt.Fprintf(&builder, "manifest_hash = %s\n", strconv.Quote(lockfile.ManifestHash))

	writeGit := func(section string, items []LockedGit) {
		for _, gitDep := range items {
			fmt.Fprintf(&builder, "\n[[%s]]\n", section)
			fmt.Fprintf(&builder, "name = %s\n", strconv.Quote(gitDep.Name))
			fmt.Fprintf(&builder, "url = %s\n", strconv.Quote(gitDep.URL))
			fmt.Fprintf(&builder, "ref = %s\n", strconv.Quote(gitDep.Ref))
			fmt.Fprintf(&builder, "commit = %s\n", strconv.Quote(gitDep.Commit))
			fmt.Fprintf(&builder, "sha256 = %s\n", strconv.Quote(gitDep.SHA256))
			if gitDep.UsesReflection {
				builder.WriteString("uses_reflection = true\n")
			}
		}
	}

	writeGit("git", lockfile.Git)
	writeGit("test_git", lockfile.TestGit)

	writeJars := func(section string, jars []LockedJar) {
		for _, jar := range jars {
			fmt.Fprintf(&builder, "\n[[%s]]\n", section)
			fmt.Fprintf(&builder, "coord = %s\n", strconv.Quote(jar.Coord))
			fmt.Fprintf(&builder, "url = %s\n", strconv.Quote(jar.URL))
			fmt.Fprintf(&builder, "sha256 = %s\n", strconv.Quote(jar.SHA256))
			if jar.UsesReflection {
				builder.WriteString("uses_reflection = true\n")
			}
		}
	}

	writeJars("maven", lockfile.Maven)
	writeJars("processors", lockfile.Processors)

	return writeFileAtomic(filepath.Join(projectDir, lockFileName), []byte(builder.String()))
}

func writeFileAtomic(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmpFile, err := os.CreateTemp(dir, ".ja-tmp-*")
	if err != nil {
		return err
	}
	tmpPath := tmpFile.Name()
	committed := false
	defer func() {
		if !committed {
			_ = tmpFile.Close()
			_ = os.Remove(tmpPath)
		}
	}()
	if _, err := tmpFile.Write(data); err != nil {
		return err
	}
	if err := tmpFile.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return err
	}
	committed = true
	return nil
}

// computeRemoteManifestHash hashes all remote dependency declarations across
// the root manifest and any transitive local source manifests so ja.lock knows
// when remote resolution must re-run.
func computeRemoteManifestHash(projectDir string, root *Manifest) (string, error) {
	if root == nil {
		return "", nil
	}
	var entries []string
	visited := make(map[string]bool)

	var walk func(dir string, manifest *Manifest) error
	walk = func(dir string, manifest *Manifest) error {
		absDir, err := filepath.Abs(dir)
		if err != nil {
			return err
		}
		if visited[absDir] {
			return nil
		}
		visited[absDir] = true

		depNames := make([]string, 0, len(manifest.Dependencies))
		for depName := range manifest.Dependencies {
			depNames = append(depNames, depName)
		}
		sort.Strings(depNames)

		for _, name := range depNames {
			spec := strings.TrimSpace(manifest.Dependencies[name])
			if isLocalDepSpec(absDir, spec) {
				localPath := resolveLocalPath(absDir, spec)
				if isExistingDir(localPath) {
					subManifest, ok, err := loadManifest(localPath)
					if err != nil {
						return err
					}
					if ok {
						if err := walk(localPath, subManifest); err != nil {
							return err
						}
					}
				}
				continue
			}
			entries = append(entries, "git:"+name+"="+spec)
		}

		mvnKeys := make([]string, 0, len(manifest.Maven))
		for coordKey := range manifest.Maven {
			mvnKeys = append(mvnKeys, coordKey)
		}
		sort.Strings(mvnKeys)
		for _, coordKey := range mvnKeys {
			entries = append(entries, "maven:"+coordKey+"="+strings.TrimSpace(manifest.Maven[coordKey]))
		}

		procKeys := make([]string, 0, len(manifest.Processors))
		for procKey := range manifest.Processors {
			procKeys = append(procKeys, procKey)
		}
		sort.Strings(procKeys)
		for _, procKey := range procKeys {
			spec := strings.TrimSpace(manifest.Processors[procKey])
			if !isLocalDepSpec(absDir, spec) {
				entries = append(entries, "proc:"+procKey+"="+spec)
			}
		}
		return nil
	}

	if err := walk(projectDir, root); err != nil {
		return "", err
	}
	if len(root.Test.Dependencies) > 0 {
		absRoot, err := filepath.Abs(projectDir)
		if err != nil {
			return "", err
		}
		testNames := make([]string, 0, len(root.Test.Dependencies))
		for depName := range root.Test.Dependencies {
			testNames = append(testNames, depName)
		}
		sort.Strings(testNames)
		for _, name := range testNames {
			spec := strings.TrimSpace(root.Test.Dependencies[name])
			if isLocalDepSpec(absRoot, spec) {
				localPath := resolveLocalPath(absRoot, spec)
				if isExistingDir(localPath) {
					subManifest, ok, err := loadManifest(localPath)
					if err != nil {
						return "", err
					}
					if ok {
						if err := walk(localPath, subManifest); err != nil {
							return "", err
						}
					}
				}
				continue
			}
			entries = append(entries, "test-git:"+name+"="+spec)
		}
	}
	sort.Strings(entries)
	hasher := sha256.New()
	hasher.Write([]byte("ja-lock-v" + strconv.Itoa(lockVersion) + "\n"))
	for _, entry := range entries {
		hasher.Write([]byte(entry))
		hasher.Write([]byte{'\n'})
	}
	return hex.EncodeToString(hasher.Sum(nil))[:32], nil
}

func hasRemoteDeps(projectDir string, root *Manifest) (bool, error) {
	if root == nil {
		return false, nil
	}
	visited := make(map[string]bool)
	var found bool
	var walk func(dir string, manifest *Manifest) error
	walk = func(dir string, manifest *Manifest) error {
		if found {
			return nil
		}
		absDir, err := filepath.Abs(dir)
		if err != nil {
			return err
		}
		if visited[absDir] {
			return nil
		}
		visited[absDir] = true
		if len(manifest.Maven) > 0 {
			found = true
			return nil
		}
		for _, spec := range manifest.Processors {
			if !isLocalDepSpec(absDir, strings.TrimSpace(spec)) {
				found = true
				return nil
			}
		}
		for _, spec := range manifest.Dependencies {
			spec = strings.TrimSpace(spec)
			if !isLocalDepSpec(absDir, spec) {
				found = true
				return nil
			}
			localPath := resolveLocalPath(absDir, spec)
			if isExistingDir(localPath) {
				subManifest, ok, err := loadManifest(localPath)
				if err != nil {
					return err
				}
				if ok {
					if err := walk(localPath, subManifest); err != nil {
						return err
					}
				}
			}
		}
		return nil
	}
	if err := walk(projectDir, root); err != nil {
		return false, err
	}
	if !found && len(root.Test.Dependencies) > 0 {
		absRoot, err := filepath.Abs(projectDir)
		if err != nil {
			return false, err
		}
		for _, spec := range root.Test.Dependencies {
			spec = strings.TrimSpace(spec)
			if !isLocalDepSpec(absRoot, spec) {
				return true, nil
			}
			localPath := resolveLocalPath(absRoot, spec)
			if isExistingDir(localPath) {
				subManifest, ok, err := loadManifest(localPath)
				if err != nil {
					return false, err
				}
				if ok {
					if err := walk(localPath, subManifest); err != nil {
						return false, err
					}
					if found {
						return true, nil
					}
				}
			}
		}
	}
	return found, nil
}

func isLocalDepSpec(baseDir, spec string) bool {
	if strings.HasPrefix(spec, "./") || strings.HasPrefix(spec, "../") || strings.HasPrefix(spec, "/") {
		return true
	}
	if strings.Contains(spec, "://") || strings.Contains(spec, "@") {
		return false
	}
	if strings.HasSuffix(spec, ".jar") {
		return true
	}
	candidate := filepath.Join(baseDir, spec)
	_, err := os.Stat(candidate)
	return err == nil
}

func resolveLocalPath(baseDir, spec string) string {
	if filepath.IsAbs(spec) {
		return filepath.Clean(spec)
	}
	return filepath.Clean(filepath.Join(baseDir, spec))
}
