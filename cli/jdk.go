package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
)

type JDK struct {
	Home         string
	Java         string
	Javac        string
	Version      string
	MajorVersion int
	Fingerprint  string
}

type cachedJDKVersion struct {
	JavacPath string `json:"javac_path"`
	ModTime   int64  `json:"mod_time"`
	Size      int64  `json:"size"`
	Version   string `json:"version"`
}

func detectJDK(cacheDir string) (JDK, error) {
	javaPath, javacPath, home, err := locateJDKBinaries()
	if err != nil {
		return JDK{}, err
	}

	realJavac, err := filepath.EvalSymlinks(javacPath)
	if err == nil {
		javacPath = realJavac
	}
	realJava, err := filepath.EvalSymlinks(javaPath)
	if err == nil {
		javaPath = realJava
	}
	if home == "" {
		home = filepath.Dir(filepath.Dir(javacPath))
	}

	version, major, fingerprint := readReleaseFile(home, javacPath)
	if version == "" {
		version, err = detectJavacVersionCached(cacheDir, javacPath)
		if err != nil {
			return JDK{}, err
		}
		major = parseMajorVersion(version)
		h := sha256.Sum256([]byte(javacPath + "\n" + version))
		fingerprint = hex.EncodeToString(h[:])
	}

	return JDK{
		Home:         home,
		Java:         javaPath,
		Javac:        javacPath,
		Version:      version,
		MajorVersion: major,
		Fingerprint:  fingerprint,
	}, nil
}

func locateJDKBinaries() (javaPath, javacPath, home string, err error) {
	for _, envVar := range []string{"JA_JAVA_HOME", "JAVA_HOME"} {
		candidate := strings.TrimSpace(os.Getenv(envVar))
		if candidate == "" {
			continue
		}
		j := filepath.Join(candidate, "bin", "java")
		jc := filepath.Join(candidate, "bin", "javac")
		if isExecutableFile(j) && isExecutableFile(jc) {
			return j, jc, candidate, nil
		}
		if envVar == "JA_JAVA_HOME" {
			return "", "", "", fmt.Errorf("JA_JAVA_HOME=%q does not contain bin/java and bin/javac", candidate)
		}
	}

	jc, err := exec.LookPath("javac")
	if err != nil {
		return "", "", "", errors.New("javac not found in PATH or JAVA_HOME")
	}
	j, err := exec.LookPath("java")
	if err != nil {
		return "", "", "", errors.New("java not found in PATH or JAVA_HOME")
	}
	return j, jc, "", nil
}

func isExecutableFile(path string) bool {
	info, err := os.Stat(path)
	if err != nil || info.IsDir() {
		return false
	}
	return info.Mode()&0o111 != 0
}

func readReleaseFile(home, javacPath string) (version string, major int, fingerprint string) {
	data, err := os.ReadFile(filepath.Join(home, "release"))
	if err != nil {
		return "", 0, ""
	}

	var javaVer, runtimeVer, fullVer string
	for _, line := range strings.Split(string(data), "\n") {
		k, v, ok := strings.Cut(strings.TrimSpace(line), "=")
		if !ok {
			continue
		}
		v = strings.Trim(v, "\"")
		switch k {
		case "JAVA_VERSION":
			javaVer = v
		case "JAVA_RUNTIME_VERSION":
			runtimeVer = v
		case "FULL_VERSION":
			fullVer = v
		}
	}

	version = runtimeVer
	if version == "" {
		version = fullVer
	}
	if version == "" {
		version = javaVer
	}
	if version == "" {
		return "", 0, ""
	}

	major = parseMajorVersion(javaVer)
	if major == 0 {
		major = parseMajorVersion(version)
	}

	h := sha256.New()
	h.Write([]byte(javacPath))
	h.Write([]byte{0})
	h.Write(data)
	return version, major, hex.EncodeToString(h.Sum(nil))
}

func detectJavacVersionCached(cacheDir, javacPath string) (string, error) {
	info, err := os.Stat(javacPath)
	if err != nil {
		return "", fmt.Errorf("stat javac: %w", err)
	}

	cacheFile := filepath.Join(cacheDir, "jdk-version.json")
	if cacheDir != "" {
		if raw, err := os.ReadFile(cacheFile); err == nil {
			var entry cachedJDKVersion
			if json.Unmarshal(raw, &entry) == nil &&
				entry.JavacPath == javacPath &&
				entry.ModTime == info.ModTime().UnixNano() &&
				entry.Size == info.Size() &&
				entry.Version != "" {
				return entry.Version, nil
			}
		}
	}

	out, err := exec.Command(javacPath, "-version").CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("run javac -version: %w: %s", err, strings.TrimSpace(string(out)))
	}
	version := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(string(out)), "javac "))

	if cacheDir != "" {
		_ = os.MkdirAll(cacheDir, 0o755)
		entry := cachedJDKVersion{
			JavacPath: javacPath,
			ModTime:   info.ModTime().UnixNano(),
			Size:      info.Size(),
			Version:   version,
		}
		if encoded, err := json.Marshal(entry); err == nil {
			_ = os.WriteFile(cacheFile, encoded, 0o644)
		}
	}
	return version, nil
}

func parseMajorVersion(v string) int {
	v = strings.TrimSpace(v)
	if v == "" {
		return 0
	}
	if strings.HasPrefix(v, "1.") {
		v = strings.TrimPrefix(v, "1.")
	}
	end := 0
	for end < len(v) && v[end] >= '0' && v[end] <= '9' {
		end++
	}
	if end == 0 {
		return 0
	}
	n, err := strconv.Atoi(v[:end])
	if err != nil {
		return 0
	}
	return n
}
