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
	var m Manifest
	dec := toml.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&m); err != nil {
		var de *toml.DecodeError
		if errors.As(err, &de) {
			return nil, true, fmt.Errorf("parse %s:\n%s", path, de.String())
		}
		return nil, true, fmt.Errorf("parse %s: %w", path, err)
	}
	if err := validateLintConfig(&m); err != nil {
		return nil, true, fmt.Errorf("invalid %s: %w", path, err)
	}
	return &m, true, nil
}

func validateLintConfig(m *Manifest) error {
	for rule, raw := range m.Lint {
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
	switch v := raw.(type) {
	case string:
		return strings.ToLower(strings.TrimSpace(v)), nil, nil
	case map[string]any:
		lvl := "error"
		if rawLvl, ok := v["level"]; ok {
			s, ok := rawLvl.(string)
			if !ok {
				return "", nil, fmt.Errorf("lint.%s.level must be a string", rule)
			}
			lvl = strings.ToLower(strings.TrimSpace(s))
		}
		return lvl, v, nil
	default:
		return "", nil, fmt.Errorf("lint.%s must be a level string or table", rule)
	}
}

func manifestLintLevel(m *Manifest, rule string) (level string, configured bool) {
	if m == nil || len(m.Lint) == 0 {
		return "error", false
	}
	raw, ok := m.Lint[rule]
	if !ok {
		return "error", false
	}
	lvl, _, err := parseLintSetting(rule, raw)
	if err != nil {
		return "error", false
	}
	if lvl == "allow" {
		lvl = "off"
	} else if lvl == "deny" {
		lvl = "error"
	}
	return lvl, true
}

func saveManifest(projectDir string, m *Manifest) error {
	var b strings.Builder
	wroteTop := false
	if m.Org != "" {
		fmt.Fprintf(&b, "org = %s\n", strconv.Quote(m.Org))
		wroteTop = true
	}
	if m.Name != "" {
		fmt.Fprintf(&b, "name = %s\n", strconv.Quote(m.Name))
		wroteTop = true
	}
	if m.Java > 0 {
		fmt.Fprintf(&b, "java = %d\n", m.Java)
		wroteTop = true
	}
	if m.Main != "" {
		fmt.Fprintf(&b, "main = %s\n", strconv.Quote(m.Main))
		wroteTop = true
	}

	writeStringMap := func(section string, kv map[string]string) {
		if len(kv) == 0 {
			return
		}
		if wroteTop || b.Len() > 0 {
			b.WriteByte('\n')
		}
		fmt.Fprintf(&b, "[%s]\n", section)
		keys := make([]string, 0, len(kv))
		for k := range kv {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			fmt.Fprintf(&b, "%s = %s\n", formatTomlKey(k), strconv.Quote(kv[k]))
		}
		wroteTop = true
	}

	writeStringMap("dependencies", m.Dependencies)
	writeStringMap("maven", m.Maven)
	writeStringMap("processors", m.Processors)
	writeStringMap("test.dependencies", m.Test.Dependencies)

	if len(m.Lint) > 0 {
		if wroteTop || b.Len() > 0 {
			b.WriteByte('\n')
		}
		b.WriteString("[lint]\n")
		keys := make([]string, 0, len(m.Lint))
		for k := range m.Lint {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			fmt.Fprintf(&b, "%s = %s\n", formatTomlKey(k), formatTomlValue(m.Lint[k]))
		}
	}

	return writeFileAtomic(filepath.Join(projectDir, manifestFileName), []byte(b.String()))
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

	secStart := -1
	secEnd := len(lines)
	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "[") && !strings.HasPrefix(trimmed, "[[") {
			if secStart >= 0 {
				secEnd = i
				break
			}
			// Strip trailing comment on section header if present.
			hdr := trimmed
			if hash := strings.IndexByte(hdr, '#'); hash >= 0 {
				hdr = strings.TrimSpace(hdr[:hash])
			}
			if hdr == header {
				secStart = i
			}
		}
	}

	var out []string
	if secStart < 0 {
		out = append(out, lines...)
		if len(out) > 0 && strings.TrimSpace(out[len(out)-1]) != "" {
			out = append(out, "")
		}
		out = append(out, header, newLine)
	} else {
		replaced := false
		for i := secStart + 1; i < secEnd; i++ {
			if k, ok := extractTomlLineKey(lines[i]); ok && k == key {
				lines[i] = newLine
				replaced = true
				break
			}
		}
		if replaced {
			out = lines
		} else {
			insertAt := secEnd
			for insertAt > secStart+1 && strings.TrimSpace(lines[insertAt-1]) == "" {
				insertAt--
			}
			out = make([]string, 0, len(lines)+1)
			out = append(out, lines[:insertAt]...)
			out = append(out, newLine)
			out = append(out, lines[insertAt:]...)
		}
	}

	result := strings.Join(out, "\n") + "\n"
	return writeFileAtomic(path, []byte(result))
}

func extractTomlLineKey(line string) (string, bool) {
	trimmed := strings.TrimSpace(line)
	if trimmed == "" || strings.HasPrefix(trimmed, "#") || strings.HasPrefix(trimmed, "[") {
		return "", false
	}
	eq := strings.IndexByte(trimmed, '=')
	if eq <= 0 {
		return "", false
	}
	rawKey := strings.TrimSpace(trimmed[:eq])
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

func formatTomlKey(k string) string {
	if k == "" {
		return `""`
	}
	for i := 0; i < len(k); i++ {
		c := k[i]
		ok := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_'
		if !ok {
			return strconv.Quote(k)
		}
	}
	return k
}

func formatTomlValue(v any) string {
	switch val := v.(type) {
	case string:
		return strconv.Quote(val)
	case int:
		return strconv.Itoa(val)
	case int64:
		return strconv.FormatInt(val, 10)
	case bool:
		return strconv.FormatBool(val)
	case []string:
		parts := make([]string, len(val))
		for i, s := range val {
			parts[i] = strconv.Quote(s)
		}
		return "[" + strings.Join(parts, ", ") + "]"
	case []any:
		parts := make([]string, len(val))
		for i, item := range val {
			parts[i] = formatTomlValue(item)
		}
		return "[" + strings.Join(parts, ", ") + "]"
	case map[string]any:
		keys := make([]string, 0, len(val))
		for k := range val {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		parts := make([]string, len(keys))
		for i, k := range keys {
			parts[i] = fmt.Sprintf("%s = %s", formatTomlKey(k), formatTomlValue(val[k]))
		}
		return "{ " + strings.Join(parts, ", ") + " }"
	default:
		return strconv.Quote(fmt.Sprint(val))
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
	var l Lockfile
	if err := toml.Unmarshal(raw, &l); err != nil {
		return nil, true, fmt.Errorf("parse %s: %w", path, err)
	}
	if l.Version != lockVersion {
		return nil, false, nil
	}
	return &l, true, nil
}

func saveLockfile(projectDir string, l *Lockfile) error {
	l.Version = lockVersion
	sort.Slice(l.Git, func(i, j int) bool { return l.Git[i].Name < l.Git[j].Name })
	sort.Slice(l.TestGit, func(i, j int) bool { return l.TestGit[i].URL < l.TestGit[j].URL })
	sort.Slice(l.Maven, func(i, j int) bool { return l.Maven[i].Coord < l.Maven[j].Coord })
	sort.Slice(l.Processors, func(i, j int) bool { return l.Processors[i].Coord < l.Processors[j].Coord })

	var b strings.Builder
	fmt.Fprintf(&b, "version = %d\n", l.Version)
	fmt.Fprintf(&b, "manifest_hash = %s\n", strconv.Quote(l.ManifestHash))

	writeGit := func(section string, items []LockedGit) {
		for _, g := range items {
			fmt.Fprintf(&b, "\n[[%s]]\n", section)
			fmt.Fprintf(&b, "name = %s\n", strconv.Quote(g.Name))
			fmt.Fprintf(&b, "url = %s\n", strconv.Quote(g.URL))
			fmt.Fprintf(&b, "ref = %s\n", strconv.Quote(g.Ref))
			fmt.Fprintf(&b, "commit = %s\n", strconv.Quote(g.Commit))
			fmt.Fprintf(&b, "sha256 = %s\n", strconv.Quote(g.SHA256))
			if g.UsesReflection {
				b.WriteString("uses_reflection = true\n")
			}
		}
	}

	writeGit("git", l.Git)
	writeGit("test_git", l.TestGit)

	writeJars := func(section string, jars []LockedJar) {
		for _, m := range jars {
			fmt.Fprintf(&b, "\n[[%s]]\n", section)
			fmt.Fprintf(&b, "coord = %s\n", strconv.Quote(m.Coord))
			fmt.Fprintf(&b, "url = %s\n", strconv.Quote(m.URL))
			fmt.Fprintf(&b, "sha256 = %s\n", strconv.Quote(m.SHA256))
			if m.UsesReflection {
				b.WriteString("uses_reflection = true\n")
			}
		}
	}

	writeJars("maven", l.Maven)
	writeJars("processors", l.Processors)

	return writeFileAtomic(filepath.Join(projectDir, lockFileName), []byte(b.String()))
}

func writeFileAtomic(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".ja-tmp-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	ok := false
	defer func() {
		if !ok {
			_ = tmp.Close()
			_ = os.Remove(tmpPath)
		}
	}()
	if _, err := tmp.Write(data); err != nil {
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return err
	}
	ok = true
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

	var walk func(dir string, m *Manifest) error
	walk = func(dir string, m *Manifest) error {
		absDir, err := filepath.Abs(dir)
		if err != nil {
			return err
		}
		if visited[absDir] {
			return nil
		}
		visited[absDir] = true

		depNames := make([]string, 0, len(m.Dependencies))
		for k := range m.Dependencies {
			depNames = append(depNames, k)
		}
		sort.Strings(depNames)

		for _, name := range depNames {
			spec := strings.TrimSpace(m.Dependencies[name])
			if isLocalDepSpec(absDir, spec) {
				localPath := resolveLocalPath(absDir, spec)
				if isExistingDir(localPath) {
					sub, ok, err := loadManifest(localPath)
					if err != nil {
						return err
					}
					if ok {
						if err := walk(localPath, sub); err != nil {
							return err
						}
					}
				}
				continue
			}
			entries = append(entries, "git:"+name+"="+spec)
		}

		mvnKeys := make([]string, 0, len(m.Maven))
		for k := range m.Maven {
			mvnKeys = append(mvnKeys, k)
		}
		sort.Strings(mvnKeys)
		for _, k := range mvnKeys {
			entries = append(entries, "maven:"+k+"="+strings.TrimSpace(m.Maven[k]))
		}

		procKeys := make([]string, 0, len(m.Processors))
		for k := range m.Processors {
			procKeys = append(procKeys, k)
		}
		sort.Strings(procKeys)
		for _, k := range procKeys {
			v := strings.TrimSpace(m.Processors[k])
			if !isLocalDepSpec(absDir, v) {
				entries = append(entries, "proc:"+k+"="+v)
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
		for k := range root.Test.Dependencies {
			testNames = append(testNames, k)
		}
		sort.Strings(testNames)
		for _, name := range testNames {
			spec := strings.TrimSpace(root.Test.Dependencies[name])
			if isLocalDepSpec(absRoot, spec) {
				localPath := resolveLocalPath(absRoot, spec)
				if isExistingDir(localPath) {
					sub, ok, err := loadManifest(localPath)
					if err != nil {
						return "", err
					}
					if ok {
						if err := walk(localPath, sub); err != nil {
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
	h := sha256.New()
	h.Write([]byte("ja-lock-v" + strconv.Itoa(lockVersion) + "\n"))
	for _, e := range entries {
		h.Write([]byte(e))
		h.Write([]byte{'\n'})
	}
	return hex.EncodeToString(h.Sum(nil))[:32], nil
}

func hasRemoteDeps(projectDir string, root *Manifest) (bool, error) {
	if root == nil {
		return false, nil
	}
	visited := make(map[string]bool)
	var found bool
	var walk func(dir string, m *Manifest) error
	walk = func(dir string, m *Manifest) error {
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
		if len(m.Maven) > 0 {
			found = true
			return nil
		}
		for _, spec := range m.Processors {
			if !isLocalDepSpec(absDir, strings.TrimSpace(spec)) {
				found = true
				return nil
			}
		}
		for _, spec := range m.Dependencies {
			spec = strings.TrimSpace(spec)
			if !isLocalDepSpec(absDir, spec) {
				found = true
				return nil
			}
			localPath := resolveLocalPath(absDir, spec)
			if isExistingDir(localPath) {
				sub, ok, err := loadManifest(localPath)
				if err != nil {
					return err
				}
				if ok {
					if err := walk(localPath, sub); err != nil {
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
				sub, ok, err := loadManifest(localPath)
				if err != nil {
					return false, err
				}
				if ok {
					if err := walk(localPath, sub); err != nil {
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
