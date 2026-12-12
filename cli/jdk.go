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
		digest := sha256.Sum256([]byte(javacPath + "\n" + version))
		fingerprint = hex.EncodeToString(digest[:])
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
		javaBin := filepath.Join(candidate, "bin", "java")
		javacBin := filepath.Join(candidate, "bin", "javac")
		if isExecutableFile(javaBin) && isExecutableFile(javacBin) {
			return javaBin, javacBin, candidate, nil
		}
		if envVar == "JA_JAVA_HOME" {
			return "", "", "", fmt.Errorf("JA_JAVA_HOME=%q does not contain bin/java and bin/javac", candidate)
		}
	}

	javacBin, err := exec.LookPath("javac")
	if err != nil {
		return "", "", "", errors.New("javac not found in PATH or JAVA_HOME")
	}
	javaBin, err := exec.LookPath("java")
	if err != nil {
		return "", "", "", errors.New("java not found in PATH or JAVA_HOME")
	}
	return javaBin, javacBin, "", nil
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

	var javaVersion, runtimeVersion, fullVersion string
	for _, line := range strings.Split(string(data), "\n") {
		key, value, found := strings.Cut(strings.TrimSpace(line), "=")
		if !found {
			continue
		}
		value = strings.Trim(value, "\"")
		switch key {
		case "JAVA_VERSION":
			javaVersion = value
		case "JAVA_RUNTIME_VERSION":
			runtimeVersion = value
		case "FULL_VERSION":
			fullVersion = value
		}
	}

	version = runtimeVersion
	if version == "" {
		version = fullVersion
	}
	if version == "" {
		version = javaVersion
	}
	if version == "" {
		return "", 0, ""
	}

	major = parseMajorVersion(javaVersion)
	if major == 0 {
		major = parseMajorVersion(version)
	}

	hasher := sha256.New()
	hasher.Write([]byte(javacPath))
	hasher.Write([]byte{0})
	hasher.Write(data)
	return version, major, hex.EncodeToString(hasher.Sum(nil))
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

	output, err := exec.Command(javacPath, "-version").CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("run javac -version: %w: %s", err, strings.TrimSpace(string(output)))
	}
	version := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(string(output)), "javac "))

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

func parseMajorVersion(version string) int {
	version = strings.TrimSpace(version)
	if version == "" {
		return 0
	}
	if strings.HasPrefix(version, "1.") {
		version = strings.TrimPrefix(version, "1.")
	}
	end := 0
	for end < len(version) && version[end] >= '0' && version[end] <= '9' {
		end++
	}
	if end == 0 {
		return 0
	}
	major, err := strconv.Atoi(version[:end])
	if err != nil {
		return 0
	}
	return major
}
