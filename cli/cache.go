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
	if env := os.Getenv("JA_CACHE_DIR"); env != "" {
		if err := os.MkdirAll(env, 0o755); err != nil {
			return "", fmt.Errorf("create JA_CACHE_DIR %q: %w", env, err)
		}
		return env, nil
	}

	if userCache, err := os.UserCacheDir(); err == nil && userCache != "" {
		dir := filepath.Join(userCache, "ja")
		if err := os.MkdirAll(dir, 0o755); err == nil {
			return dir, nil
		}
	}

	fallback := filepath.Join(os.TempDir(), fmt.Sprintf("ja-cache-%d", os.Getuid()))
	if err := os.MkdirAll(fallback, 0o755); err != nil {
		return "", fmt.Errorf("create cache dir %q: %w", fallback, err)
	}
	return fallback, nil
}

func computeBuildKey(jdk JDK, sources []sourceFile, opts CompileOptions, classpathTokens ...string) string {
	h := sha256.New()
	writeField := func(s string) {
		h.Write([]byte(strconv.Itoa(len(s))))
		h.Write([]byte{':'})
		h.Write([]byte(s))
		h.Write([]byte{0})
	}

	writeField(cacheFormatVersion)
	writeField(jdk.Fingerprint)
	writeField(opts.Release)
	writeField(strconv.FormatBool(opts.EnablePreview))
	writeField(strconv.Itoa(len(classpathTokens)))
	for _, tok := range classpathTokens {
		writeField(tok)
	}
	writeField(strconv.Itoa(len(sources)))
	for _, src := range sources {
		writeField(src.RelPath)
		h.Write([]byte(strconv.Itoa(len(src.Bytes))))
		h.Write([]byte{':'})
		h.Write(src.Bytes)
		h.Write([]byte{0})
	}

	sum := h.Sum(nil)
	return hex.EncodeToString(sum[:16])
}

func buildCacheEntryDir(cacheDir, key string) string {
	return filepath.Join(cacheDir, "builds", key)
}

func loadCacheEntry(entryDir string) (CacheMeta, string, bool) {
	classesDir := filepath.Join(entryDir, "classes")
	metaPath := filepath.Join(entryDir, "meta.json")

	info, err := os.Stat(classesDir)
	if err != nil || !info.IsDir() {
		return CacheMeta{}, "", false
	}
	raw, err := os.ReadFile(metaPath)
	if err != nil {
		return CacheMeta{}, "", false
	}
	var meta CacheMeta
	if err := json.Unmarshal(raw, &meta); err != nil {
		return CacheMeta{}, "", false
	}
	return meta, classesDir, true
}

func commitCacheEntry(cacheDir, tmpDir, entryDir string, meta CacheMeta, overwrite bool) error {
	raw, err := json.Marshal(meta)
	if err != nil {
		return fmt.Errorf("encode cache metadata: %w", err)
	}
	if err := os.WriteFile(filepath.Join(tmpDir, "meta.json"), raw, 0o644); err != nil {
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

	if err := os.Rename(tmpDir, entryDir); err != nil {
		if _, _, ok := loadCacheEntry(entryDir); ok {
			_ = os.RemoveAll(tmpDir)
			return nil
		}
		return fmt.Errorf("commit cache entry: %w", err)
	}
	return nil
}
