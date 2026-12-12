package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"time"
)

const cacheFormatVersion = "ja-cache-v4"

type sourceFile struct {
	AbsPath string
	RelPath string
	Bytes   []byte
}

type CacheMeta struct {
	SourceName  string          `json:"source_name"`
	MainClasses []MainCandidate `json:"main_classes"`
}

func resolveCacheDir() (string, error) {
	if envCacheDir := os.Getenv("JA_CACHE_DIR"); envCacheDir != "" {
		if err := os.MkdirAll(envCacheDir, 0o755); err != nil {
			return "", fmt.Errorf("create JA_CACHE_DIR %q: %w", envCacheDir, err)
		}
		return envCacheDir, nil
	}

	if userCacheDir, err := os.UserCacheDir(); err == nil && userCacheDir != "" {
		cacheDir := filepath.Join(userCacheDir, "ja")
		if err := os.MkdirAll(cacheDir, 0o755); err == nil {
			return cacheDir, nil
		}
	}

	fallbackDir := filepath.Join(os.TempDir(), fmt.Sprintf("ja-cache-%d", os.Getuid()))
	if err := os.MkdirAll(fallbackDir, 0o755); err != nil {
		return "", fmt.Errorf("create cache dir %q: %w", fallbackDir, err)
	}
	return fallbackDir, nil
}

func computeBuildKey(jdk JDK, sources []sourceFile, options CompileOptions, classpathTokens ...string) string {
	hasher := sha256.New()
	writeField := func(value string) {
		hasher.Write([]byte(strconv.Itoa(len(value))))
		hasher.Write([]byte{':'})
		hasher.Write([]byte(value))
		hasher.Write([]byte{0})
	}

	writeField(cacheFormatVersion)
	writeField(jdk.Fingerprint)
	writeField(options.Release)
	writeField(strconv.FormatBool(options.EnablePreview))
	writeField(strconv.Itoa(len(classpathTokens)))
	for _, token := range classpathTokens {
		writeField(token)
	}
	writeField(strconv.Itoa(len(sources)))
	for _, source := range sources {
		writeField(source.RelPath)
		hasher.Write([]byte(strconv.Itoa(len(source.Bytes))))
		hasher.Write([]byte{':'})
		hasher.Write(source.Bytes)
		hasher.Write([]byte{0})
	}

	sum := hasher.Sum(nil)
	return hex.EncodeToString(sum[:16])
}

func buildCacheEntryDir(cacheDir, buildKey string) string {
	return filepath.Join(cacheDir, "builds", buildKey)
}

func loadCacheEntry(entryDir string) (CacheMeta, string, bool) {
	classesDir := filepath.Join(entryDir, "classes")
	metaPath := filepath.Join(entryDir, "meta.json")

	info, err := os.Stat(classesDir)
	if err != nil || !info.IsDir() {
		return CacheMeta{}, "", false
	}
	rawMeta, err := os.ReadFile(metaPath)
	if err != nil {
		return CacheMeta{}, "", false
	}
	var meta CacheMeta
	if err := json.Unmarshal(rawMeta, &meta); err != nil {
		return CacheMeta{}, "", false
	}
	return meta, classesDir, true
}

func commitCacheEntry(cacheDir, tempDir, entryDir string, meta CacheMeta, overwrite bool) error {
	rawMeta, err := json.Marshal(meta)
	if err != nil {
		return fmt.Errorf("encode cache metadata: %w", err)
	}
	if err := os.WriteFile(filepath.Join(tempDir, "meta.json"), rawMeta, 0o644); err != nil {
		return fmt.Errorf("write cache metadata: %w", err)
	}

	if err := os.MkdirAll(filepath.Dir(entryDir), 0o755); err != nil {
		return fmt.Errorf("create cache builds dir: %w", err)
	}

	if overwrite {
		if _, err := os.Stat(entryDir); err == nil {
			trashDir := filepath.Join(cacheDir, "tmp", fmt.Sprintf("old-%d-%d", os.Getpid(), time.Now().UnixNano()))
			_ = os.RemoveAll(trashDir)
			if err := os.Rename(entryDir, trashDir); err == nil {
				_ = os.RemoveAll(trashDir)
			} else {
				_ = os.RemoveAll(entryDir)
			}
		}
	}

	if err := os.Rename(tempDir, entryDir); err != nil {
		if _, _, ok := loadCacheEntry(entryDir); ok {
			_ = os.RemoveAll(tempDir)
			return nil
		}
		return fmt.Errorf("commit cache entry: %w", err)
	}
	return nil
}
