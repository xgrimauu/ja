package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestComputeBuildKeySensitivity(t *testing.T) {
	jdk1 := JDK{Fingerprint: "jdk-21"}
	jdk2 := JDK{Fingerprint: "jdk-25"}
	src := []byte("public class Hello {}")

	kBase := computeBuildKey(jdk1, []sourceFile{{RelPath: "Hello.java", Bytes: src}}, CompileOptions{})
	kDiffSrc := computeBuildKey(jdk1, []sourceFile{{RelPath: "Hello.java", Bytes: []byte("public class Hello { int x; }")}}, CompileOptions{})
	kDiffName := computeBuildKey(jdk1, []sourceFile{{RelPath: "Other.java", Bytes: src}}, CompileOptions{})
	kDiffRelease := computeBuildKey(jdk1, []sourceFile{{RelPath: "Hello.java", Bytes: src}}, CompileOptions{Release: "17"})
	kDiffPreview := computeBuildKey(jdk1, []sourceFile{{RelPath: "Hello.java", Bytes: src}}, CompileOptions{EnablePreview: true})
	kDiffJDK := computeBuildKey(jdk2, []sourceFile{{RelPath: "Hello.java", Bytes: src}}, CompileOptions{})
	kMulti := computeBuildKey(jdk1, []sourceFile{
		{RelPath: "a/A.java", Bytes: src},
		{RelPath: "b/B.java", Bytes: src},
	}, CompileOptions{})

	keys := map[string]string{
		"base":    kBase,
		"src":     kDiffSrc,
		"name":    kDiffName,
		"release": kDiffRelease,
		"preview": kDiffPreview,
		"jdk":     kDiffJDK,
		"multi":   kMulti,
	}
	seen := make(map[string]string)
	for label, k := range keys {
		if prev, dup := seen[k]; dup {
			t.Fatalf("cache key collision between %s and %s: %s", prev, label, k)
		}
		seen[k] = label
	}
}

func TestCacheCommitLoadOverwriteAndCorruption(t *testing.T) {
	cacheDir := t.TempDir()
	entryDir := buildCacheEntryDir(cacheDir, "testkey")

	makeTmp := func(marker string) string {
		tmpDir, err := os.MkdirTemp(cacheDir, "tmp-*")
		if err != nil {
			t.Fatal(err)
		}
		classes := filepath.Join(tmpDir, "classes")
		if err := os.MkdirAll(classes, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(classes, "Hello.class"), []byte(marker), 0o644); err != nil {
			t.Fatal(err)
		}
		return tmpDir
	}

	meta1 := CacheMeta{
		SourceName:  "Hello.java",
		MainClasses: []MainCandidate{{ClassName: "Hello", SimpleName: "Hello", Rank: 4}},
	}
	if err := commitCacheEntry(cacheDir, makeTmp("v1"), entryDir, meta1, false); err != nil {
		t.Fatalf("commit v1: %v", err)
	}

	loaded, classesDir, ok := loadCacheEntry(entryDir)
	if !ok {
		t.Fatal("expected cache hit after commit")
	}
	if len(loaded.MainClasses) != 1 || loaded.MainClasses[0].ClassName != "Hello" {
		t.Fatalf("unexpected loaded metadata: %+v", loaded)
	}
	raw, err := os.ReadFile(filepath.Join(classesDir, "Hello.class"))
	if err != nil || string(raw) != "v1" {
		t.Fatalf("expected v1 class bytes, got %q (err=%v)", raw, err)
	}

	// Non-overwrite commit when entry already exists keeps existing entry cleanly.
	if err := commitCacheEntry(cacheDir, makeTmp("v2-ignored"), entryDir, meta1, false); err != nil {
		t.Fatalf("non-overwrite commit should succeed: %v", err)
	}
	raw, _ = os.ReadFile(filepath.Join(classesDir, "Hello.class"))
	if string(raw) != "v1" {
		t.Fatalf("expected v1 preserved, got %q", raw)
	}

	// Overwrite commit replaces entry atomically.
	if err := os.MkdirAll(filepath.Join(cacheDir, "tmp"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := commitCacheEntry(cacheDir, makeTmp("v2"), entryDir, meta1, true); err != nil {
		t.Fatalf("overwrite commit: %v", err)
	}
	raw, _ = os.ReadFile(filepath.Join(classesDir, "Hello.class"))
	if string(raw) != "v2" {
		t.Fatalf("expected v2 after overwrite, got %q", raw)
	}

	// Corrupted meta.json is treated as cache miss.
	if err := os.WriteFile(filepath.Join(entryDir, "meta.json"), []byte("{not-json"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, ok := loadCacheEntry(entryDir); ok {
		t.Fatal("expected cache miss on corrupted meta.json")
	}
}
