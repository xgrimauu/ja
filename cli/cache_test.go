package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestComputeBuildKeySensitivity(t *testing.T) {
	jdk21 := JDK{Fingerprint: "jdk-21"}
	jdk25 := JDK{Fingerprint: "jdk-25"}
	sourceBytes := []byte("public class Hello {}")

	baseKey := computeBuildKey(jdk21, []sourceFile{{RelPath: "Hello.java", Bytes: sourceBytes}}, CompileOptions{})
	diffSourceKey := computeBuildKey(jdk21, []sourceFile{{RelPath: "Hello.java", Bytes: []byte("public class Hello { int x; }")}}, CompileOptions{})
	diffNameKey := computeBuildKey(jdk21, []sourceFile{{RelPath: "Other.java", Bytes: sourceBytes}}, CompileOptions{})
	diffReleaseKey := computeBuildKey(jdk21, []sourceFile{{RelPath: "Hello.java", Bytes: sourceBytes}}, CompileOptions{Release: "17"})
	diffPreviewKey := computeBuildKey(jdk21, []sourceFile{{RelPath: "Hello.java", Bytes: sourceBytes}}, CompileOptions{EnablePreview: true})
	diffJDKKey := computeBuildKey(jdk25, []sourceFile{{RelPath: "Hello.java", Bytes: sourceBytes}}, CompileOptions{})
	multiFileKey := computeBuildKey(jdk21, []sourceFile{
		{RelPath: "a/A.java", Bytes: sourceBytes},
		{RelPath: "b/B.java", Bytes: sourceBytes},
	}, CompileOptions{})

	keys := map[string]string{
		"base":    baseKey,
		"src":     diffSourceKey,
		"name":    diffNameKey,
		"release": diffReleaseKey,
		"preview": diffPreviewKey,
		"jdk":     diffJDKKey,
		"multi":   multiFileKey,
	}
	seen := make(map[string]string)
	for label, buildKey := range keys {
		if prevLabel, exists := seen[buildKey]; exists {
			t.Fatalf("cache key collision between %s and %s: %s", prevLabel, label, buildKey)
		}
		seen[buildKey] = label
	}
}

func TestCacheCommitLoadOverwriteAndCorruption(t *testing.T) {
	cacheDir := t.TempDir()
	entryDir := buildCacheEntryDir(cacheDir, "testkey")

	makeTempEntry := func(marker string) string {
		tempDir, err := os.MkdirTemp(cacheDir, "tmp-*")
		if err != nil {
			t.Fatal(err)
		}
		classesDir := filepath.Join(tempDir, "classes")
		if err := os.MkdirAll(classesDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(classesDir, "Hello.class"), []byte(marker), 0o644); err != nil {
			t.Fatal(err)
		}
		return tempDir
	}

	meta := CacheMeta{
		SourceName:  "Hello.java",
		MainClasses: []MainCandidate{{ClassName: "Hello", SimpleName: "Hello", Rank: 4}},
	}
	if err := commitCacheEntry(cacheDir, makeTempEntry("v1"), entryDir, meta, false); err != nil {
		t.Fatalf("commit v1: %v", err)
	}

	loadedMeta, classesDir, ok := loadCacheEntry(entryDir)
	if !ok {
		t.Fatal("expected cache hit after commit")
	}
	if len(loadedMeta.MainClasses) != 1 || loadedMeta.MainClasses[0].ClassName != "Hello" {
		t.Fatalf("unexpected loaded metadata: %+v", loadedMeta)
	}
	classBytes, err := os.ReadFile(filepath.Join(classesDir, "Hello.class"))
	if err != nil || string(classBytes) != "v1" {
		t.Fatalf("expected v1 class bytes, got %q (err=%v)", classBytes, err)
	}

	// Non-overwrite commit when entry already exists keeps existing entry cleanly.
	if err := commitCacheEntry(cacheDir, makeTempEntry("v2-ignored"), entryDir, meta, false); err != nil {
		t.Fatalf("non-overwrite commit should succeed: %v", err)
	}
	classBytes, _ = os.ReadFile(filepath.Join(classesDir, "Hello.class"))
	if string(classBytes) != "v1" {
		t.Fatalf("expected v1 preserved, got %q", classBytes)
	}

	// Overwrite commit replaces entry atomically.
	if err := os.MkdirAll(filepath.Join(cacheDir, "tmp"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := commitCacheEntry(cacheDir, makeTempEntry("v2"), entryDir, meta, true); err != nil {
		t.Fatalf("overwrite commit: %v", err)
	}
	classBytes, _ = os.ReadFile(filepath.Join(classesDir, "Hello.class"))
	if string(classBytes) != "v2" {
		t.Fatalf("expected v2 after overwrite, got %q", classBytes)
	}

	// Corrupted meta.json is treated as cache miss.
	if err := os.WriteFile(filepath.Join(entryDir, "meta.json"), []byte("{not-json"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, ok := loadCacheEntry(entryDir); ok {
		t.Fatal("expected cache miss on corrupted meta.json")
	}
}
