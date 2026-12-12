package main

import (
	"archive/zip"
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func buildTestJar(t *testing.T, jdk JDK, sources map[string]string, extras map[string]string, classpath ...string) []byte {
	t.Helper()
	dir := t.TempDir()
	srcDir := filepath.Join(dir, "src")
	outDir := filepath.Join(dir, "out")
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		t.Fatal(err)
	}
	var srcFiles []string
	for relPath, code := range sources {
		srcPath := filepath.Join(srcDir, relPath)
		if err := os.MkdirAll(filepath.Dir(srcPath), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(srcPath, []byte(code), 0o644); err != nil {
			t.Fatal(err)
		}
		srcFiles = append(srcFiles, srcPath)
	}
	args := []string{"-d", outDir, "-encoding", "UTF-8"}
	if len(classpath) > 0 {
		args = append(args, "-cp", strings.Join(classpath, string(os.PathListSeparator)))
	}
	args = append(args, srcFiles...)
	if out, err := exec.Command(jdk.Javac, args...).CombinedOutput(); err != nil {
		t.Fatalf("javac test jar failed: %v\n%s", err, out)
	}

	var jarBuf bytes.Buffer
	zipWriter := zip.NewWriter(&jarBuf)
	err := filepath.Walk(outDir, func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return err
		}
		relPath, err := filepath.Rel(outDir, path)
		if err != nil {
			return err
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		entryWriter, err := zipWriter.Create(filepath.ToSlash(relPath))
		if err != nil {
			return err
		}
		_, err = entryWriter.Write(raw)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	for name, content := range extras {
		entryWriter, err := zipWriter.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := entryWriter.Write([]byte(content)); err != nil {
			t.Fatal(err)
		}
	}
	if err := zipWriter.Close(); err != nil {
		t.Fatal(err)
	}
	return jarBuf.Bytes()
}

func chdirTemp(t *testing.T, dir string) {
	t.Helper()
	origDir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(origDir) })
}

func TestFlatSrcMainLayoutAndInit(t *testing.T) {
	cacheDir := t.TempDir()
	projectDir := filepath.Join(t.TempDir(), "flatapp")
	if err := os.MkdirAll(projectDir, 0o755); err != nil {
		t.Fatal(err)
	}
	chdirTemp(t, projectDir)

	code, out, errOut := execCLI(t, cacheDir, "", "init", "--org", "com.xavi", "flatapp")
	if code != 0 || !strings.Contains(out, "initialized flatapp") {
		t.Fatalf("ja init failed: code=%d out=%q err=%q", code, out, errOut)
	}

	// Add nested package directly under src/main (no src/main/java/com/xavi bloat)
	// and an invalid file under src/test that must be ignored by build/run.
	writeJavaFile(t, projectDir, "src/main/greet/Greeter.java", `package greet;
public class Greeter {
    public static String hi() { return "flat-ok"; }
}
`)
	writeJavaFile(t, projectDir, "src/main/Main.java", `import greet.Greeter;
public class Main {
    public static void main(String[] args) {
        System.out.println(Greeter.hi());
    }
}
`)
	writeJavaFile(t, projectDir, "src/test/BrokenTest.java", "not valid java code")

	code, out, errOut = execCLI(t, cacheDir, "", "run")
	if code != 0 || strings.TrimSpace(out) != "flat-ok" {
		t.Fatalf("flat ja run failed: code=%d out=%q err=%q", code, out, errOut)
	}

	code, _, errOut = execCLI(t, cacheDir, "", "build")
	if code != 0 {
		t.Fatalf("flat ja build failed: %s", errOut)
	}
	jarPath := filepath.Join(projectDir, "flatapp.jar")
	jdk, err := detectJDK(cacheDir)
	if err != nil {
		t.Fatal(err)
	}
	jarOut, err := exec.Command(jdk.Java, "-jar", jarPath).CombinedOutput()
	if err != nil || strings.TrimSpace(string(jarOut)) != "flat-ok" {
		t.Fatalf("java -jar flatapp.jar failed: err=%v out=%q", err, jarOut)
	}
}

func TestLocalSourceDependencyFatJarAndCycleDetection(t *testing.T) {
	cacheDir := t.TempDir()
	root := t.TempDir()
	libDir := filepath.Join(root, "ja-json")
	appDir := filepath.Join(root, "app")
	if err := os.MkdirAll(appDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// Library in flat src/main/ with org in ja.json.
	if err := saveManifest(libDir, &Manifest{Org: "com.xavi", Name: "ja-json", Java: 21}); err != nil {
		t.Fatal(err)
	}
	writeJavaFile(t, libDir, "src/main/Json.java", `package com.xavi.jajson;
public final class Json {
    public static String obj(String k, String v) {
        return "{\"" + k + "\":\"" + v + "\"}";
    }
}
`)

	chdirTemp(t, appDir)
	if code, _, errOut := execCLI(t, cacheDir, "", "init", "--org", "com.xavi", "app"); code != 0 {
		t.Fatalf("init app: %s", errOut)
	}
	if code, out, errOut := execCLI(t, cacheDir, "", "add", "../ja-json"); code != 0 {
		t.Fatalf("add ../ja-json: code=%d out=%q err=%q", code, out, errOut)
	}

	writeJavaFile(t, appDir, "src/main/Main.java", `import com.xavi.jajson.Json;
public class Main {
    public static void main(String[] args) {
        System.out.println(Json.obj("author", "John Doe"));
    }
}
`)

	code, out, errOut := execCLI(t, cacheDir, "", "run", "--timing")
	if code != 0 || strings.TrimSpace(out) != `{"author":"John Doe"}` {
		t.Fatalf("run with local dep failed: code=%d out=%q err=%q", code, out, errOut)
	}

	// Edit local library -> app must detect new library hash and pick up change.
	writeJavaFile(t, libDir, "src/main/Json.java", `package com.xavi.jajson;
public final class Json {
    public static String obj(String k, String v) {
        return "{\"" + k + "\": \"" + v + "\"}";
    }
}
`)
	code, out, errOut = execCLI(t, cacheDir, "", "run")
	if code != 0 || strings.TrimSpace(out) != `{"author": "John Doe"}` {
		t.Fatalf("expected updated library output, code=%d out=%q err=%q", code, out, errOut)
	}

	// Build self-contained fat JAR and execute it from an unrelated empty directory.
	code, _, errOut = execCLI(t, cacheDir, "", "build")
	if code != 0 {
		t.Fatalf("fat jar build failed: %s", errOut)
	}
	isolatedDir := t.TempDir()
	movedJar := filepath.Join(isolatedDir, "standalone.jar")
	jarBytes, err := os.ReadFile(filepath.Join(appDir, "app.jar"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(movedJar, jarBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	jdk, _ := detectJDK(cacheDir)
	jarOut, err := exec.Command(jdk.Java, "-jar", movedJar).CombinedOutput()
	if err != nil || strings.TrimSpace(string(jarOut)) != `{"author": "John Doe"}` {
		t.Fatalf("standalone fat jar failed: err=%v out=%q", err, jarOut)
	}

	// Cycle detection: lib points back at app.
	if err := saveManifest(libDir, &Manifest{
		Org:          "com.xavi",
		Name:         "ja-json",
		Java:         21,
		Dependencies: map[string]string{"app": "../app"},
	}); err != nil {
		t.Fatal(err)
	}
	code, _, errOut = execCLI(t, cacheDir, "", "build")
	if code == 0 || !strings.Contains(errOut, "cyclic dependency") {
		t.Fatalf("expected cyclic dependency error, code=%d err=%q", code, errOut)
	}
}

func initGitRepo(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"init", "-q"},
		{"config", "user.email", "test@ja.local"},
		{"config", "user.name", "ja test"},
	} {
		if out, err := runGit(dir, args...); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
}

func commitAndTag(t *testing.T, dir, message, tag string) {
	t.Helper()
	if out, err := runGit(dir, "add", "."); err != nil {
		t.Fatalf("git add: %v: %s", err, out)
	}
	if out, err := runGit(dir, "commit", "-q", "-m", message); err != nil {
		t.Fatalf("git commit: %v: %s", err, out)
	}
	if out, err := runGit(dir, "tag", tag); err != nil {
		t.Fatalf("git tag %s: %v: %s", tag, err, out)
	}
}

func TestGitSourceDepsMVSAndIntegrity(t *testing.T) {
	cacheDir := t.TempDir()
	root := t.TempDir()

	// Create lib-core git repo with v0.1.0 and v0.2.0.
	coreRepo := filepath.Join(root, "lib-core")
	initGitRepo(t, coreRepo)
	writeJavaFile(t, coreRepo, "src/main/Core.java", `package com.xavi.core;
public class Core {
    public static String ver() { return "0.1.0"; }
}
`)
	commitAndTag(t, coreRepo, "v0.1.0", "v0.1.0")

	writeJavaFile(t, coreRepo, "src/main/Core.java", `package com.xavi.core;
public class Core {
    public static String ver() { return "0.2.0"; }
}
`)
	commitAndTag(t, coreRepo, "v0.2.0", "v0.2.0")

	// Create lib-mid git repo depending on lib-core@v0.2.0.
	midRepo := filepath.Join(root, "lib-mid")
	initGitRepo(t, midRepo)
	if err := saveManifest(midRepo, &Manifest{
		Org:  "com.xavi",
		Name: "lib-mid",
		Java: 21,
		Dependencies: map[string]string{
			"lib-core": "file://" + coreRepo + "@v0.2.0",
		},
	}); err != nil {
		t.Fatal(err)
	}
	writeJavaFile(t, midRepo, "src/main/Mid.java", `package com.xavi.mid;
import com.xavi.core.Core;
public class Mid {
    public static String info() { return "mid+" + Core.ver(); }
}
`)
	commitAndTag(t, midRepo, "v0.1.0", "v0.1.0")

	// App requests lib-core@v0.1.0 and lib-mid@v0.1.0 -> MVS must select lib-core@v0.2.0!
	appDir := filepath.Join(root, "app")
	if err := saveManifest(appDir, &Manifest{
		Org:  "com.xavi",
		Name: "app",
		Java: 21,
		Main: "Main",
		Dependencies: map[string]string{
			"lib-core": "file://" + coreRepo + "@v0.1.0",
			"lib-mid":  "file://" + midRepo + "@v0.1.0",
		},
	}); err != nil {
		t.Fatal(err)
	}
	writeJavaFile(t, appDir, "src/main/Main.java", `import com.xavi.mid.Mid;
public class Main {
    public static void main(String[] args) {
        System.out.println(Mid.info());
    }
}
`)

	chdirTemp(t, appDir)
	code, out, errOut := execCLI(t, cacheDir, "", "run")
	if code != 0 || strings.TrimSpace(out) != "mid+0.2.0" {
		t.Fatalf("expected MVS mid+0.2.0, code=%d out=%q err=%q", code, out, errOut)
	}

	lockfile, ok, err := loadLockfile(appDir)
	if err != nil || !ok || len(lockfile.Git) != 2 {
		t.Fatalf("expected 2 locked git deps, ok=%v err=%v lock=%+v", ok, err, lockfile)
	}

	// Tamper with cached git source -> SHA-256 integrity check must reject build.
	tamperedPath := filepath.Join(gitCachedSourceDir(cacheDir, lockfile.Git[0].Commit), "src/main/Tamper.java")
	if err := os.WriteFile(tamperedPath, []byte("class Tamper {}"), 0o644); err != nil {
		t.Fatal(err)
	}
	code, _, errOut = execCLI(t, cacheDir, "", "run")
	if code == 0 || !strings.Contains(errOut, "sha256 mismatch") {
		t.Fatalf("expected sha256 mismatch error, code=%d err=%q", code, errOut)
	}
}

func TestMavenTransitiveLockReflectionAndFatJarServices(t *testing.T) {
	cacheDir := t.TempDir()
	jdk, err := detectJDK(cacheDir)
	if err != nil {
		t.Fatal(err)
	}

	// Build two real JARs: core (uses java.lang.reflect + ServiceLoader + fake signature)
	// and api (depends on core, no reflection, contributes second ServiceLoader entry).
	coreJarBytes := buildTestJar(t, jdk,
		map[string]string{
			"com/test/core/CoreLib.java": `package com.test.core;
import java.lang.reflect.Method;
public class CoreLib {
    public static String ping() throws Exception {
        Method m = String.class.getMethod("toUpperCase");
        return (String) m.invoke("core");
    }
}
`,
		},
		map[string]string{
			"META-INF/services/com.test.Spi": "com.test.CoreImpl\n",
			"META-INF/FAKE.SF":               "Signature-Version: 1.0\n",
			"META-INF/FAKE.RSA":              "binary-sig",
		},
	)
	coreJarPath := filepath.Join(t.TempDir(), "core.jar")
	if err := os.WriteFile(coreJarPath, coreJarBytes, 0o644); err != nil {
		t.Fatal(err)
	}

	apiJarBytes := buildTestJar(t, jdk,
		map[string]string{
			"com/test/api/ApiLib.java": `package com.test.api;
import com.test.core.CoreLib;
public class ApiLib {
    public static String call() throws Exception {
        return "api+" + CoreLib.ping();
    }
}
`,
		},
		map[string]string{
			"META-INF/services/com.test.Spi": "com.test.ApiImpl\n",
		},
		coreJarPath,
	)

	parentPOM := `<?xml version="1.0" encoding="ISO-8859-1"?>
<project>
  <groupId>com.test</groupId>
  <artifactId>parent</artifactId>
  <version>1.0.0</version>
  <properties>
    <core.ver>1.2.0</core.ver>
  </properties>
  <dependencyManagement>
    <dependencies>
      <dependency>
        <groupId>com.test</groupId>
        <artifactId>core</artifactId>
        <version>${core.ver}</version>
      </dependency>
    </dependencies>
  </dependencyManagement>
</project>`

	corePOM := `<?xml version="1.0" encoding="UTF-8"?>
<project>
  <groupId>com.test</groupId>
  <artifactId>core</artifactId>
  <version>1.2.0</version>
</project>`

	apiPOM := `<?xml version="1.0" encoding="UTF-8"?>
<project>
  <parent>
    <groupId>com.test</groupId>
    <artifactId>parent</artifactId>
    <version>1.0.0</version>
  </parent>
  <artifactId>api</artifactId>
  <version>2.0.0</version>
  <dependencies>
    <dependency>
      <groupId>com.test</groupId>
      <artifactId>core</artifactId>
    </dependency>
    <dependency>
      <groupId>com.test</groupId>
      <artifactId>opt</artifactId>
      <version>1.0.0</version>
      <optional>true</optional>
    </dependency>
    <dependency>
      <groupId>com.test</groupId>
      <artifactId>test-only</artifactId>
      <version>1.0.0</version>
      <scope>test</scope>
    </dependency>
  </dependencies>
</project>`

	var requests atomic.Int32
	var corruptCore atomic.Bool

	files := map[string][]byte{
		"/com/test/parent/1.0.0/parent-1.0.0.pom": []byte(parentPOM),
		"/com/test/core/1.2.0/core-1.2.0.pom":     []byte(corePOM),
		"/com/test/core/1.2.0/core-1.2.0.jar":     coreJarBytes,
		"/com/test/api/2.0.0/api-2.0.0.pom":       []byte(apiPOM),
		"/com/test/api/2.0.0/api-2.0.0.jar":       apiJarBytes,
	}

	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		requests.Add(1)
		if corruptCore.Load() && request.URL.Path == "/com/test/core/1.2.0/core-1.2.0.jar" {
			_, _ = writer.Write([]byte("tampered-bytes"))
			return
		}
		data, ok := files[request.URL.Path]
		if !ok {
			http.NotFound(writer, request)
			return
		}
		_, _ = writer.Write(data)
	}))
	defer server.Close()

	t.Setenv("JA_MAVEN_REPO", server.URL)

	appDir := filepath.Join(t.TempDir(), "mvnapp")
	if err := os.MkdirAll(appDir, 0o755); err != nil {
		t.Fatal(err)
	}
	chdirTemp(t, appDir)

	if code, _, errOut := execCLI(t, cacheDir, "", "init", "mvnapp"); code != 0 {
		t.Fatalf("init: %s", errOut)
	}
	code, out, errOut := execCLI(t, cacheDir, "", "add", "com.test:api:2.0.0")
	if code != 0 {
		t.Fatalf("ja add maven failed: code=%d out=%q err=%q", code, out, errOut)
	}
	if !strings.Contains(out, "2 resolved dependencies") || !strings.Contains(out, "1 using java.lang.reflect") {
		t.Fatalf("unexpected add summary: %q", out)
	}

	// Verify ja deps reports reflection accurately per artifact.
	code, depsOut, errOut := execCLI(t, cacheDir, "", "deps")
	if code != 0 {
		t.Fatalf("ja deps failed: %s", errOut)
	}
	if !strings.Contains(depsOut, "com.test:core:1.2.0") || !strings.Contains(depsOut, "reflection=yes") || !strings.Contains(depsOut, "reflection=no") {
		t.Fatalf("unexpected ja deps output:\n%s", depsOut)
	}

	writeJavaFile(t, appDir, "src/main/Main.java", `import com.test.api.ApiLib;
import java.io.*;
import java.nio.charset.StandardCharsets;
public class Main {
    public static void main(String[] args) throws Exception {
        String spi = "";
        try (InputStream in = Main.class.getClassLoader().getResourceAsStream("META-INF/services/com.test.Spi")) {
            if (in != null) {
                spi = new String(in.readAllBytes(), StandardCharsets.UTF_8).trim().replace("\n", ",");
            }
        }
        System.out.println(ApiLib.call() + "|" + spi);
    }
}
`)

	// Zero HTTP requests must be made now that ja.lock and cache are populated!
	requests.Store(0)
	code, out, errOut = execCLI(t, cacheDir, "", "run")
	if code != 0 || !strings.HasPrefix(strings.TrimSpace(out), "api+CORE|") {
		t.Fatalf("ja run with maven dep failed: code=%d out=%q err=%q", code, out, errOut)
	}
	if got := requests.Load(); got != 0 {
		t.Fatalf("expected 0 HTTP requests with warm ja.lock, got %d", got)
	}

	// Build fat JAR: must merge META-INF/services/com.test.Spi and strip FAKE.SF/FAKE.RSA.
	code, _, errOut = execCLI(t, cacheDir, "", "build")
	if code != 0 {
		t.Fatalf("ja build fat jar failed: %s", errOut)
	}
	fatJar := filepath.Join(appDir, "mvnapp.jar")
	jarOut, err := exec.Command(jdk.Java, "-jar", fatJar).CombinedOutput()
	if err != nil {
		t.Fatalf("java -jar mvnapp.jar failed: %v\n%s", err, jarOut)
	}
	line := strings.TrimSpace(string(jarOut))
	if !strings.Contains(line, "api+CORE|") || !strings.Contains(line, "com.test.ApiImpl") || !strings.Contains(line, "com.test.CoreImpl") {
		t.Fatalf("expected merged META-INF/services entries in fat jar, got %q", line)
	}

	zipReader, err := zip.OpenReader(fatJar)
	if err != nil {
		t.Fatal(err)
	}
	for _, zipFile := range zipReader.File {
		if strings.HasSuffix(zipFile.Name, ".SF") || strings.HasSuffix(zipFile.Name, ".RSA") {
			t.Fatalf("signature file should be stripped from fat jar: %s", zipFile.Name)
		}
	}
	_ = zipReader.Close()

	// Deleting cached Maven JAR and serving corrupted bytes must trigger SHA-256 mismatch.
	if err := os.RemoveAll(filepath.Join(cacheDir, "deps", "maven")); err != nil {
		t.Fatal(err)
	}
	corruptCore.Store(true)
	code, _, errOut = execCLI(t, cacheDir, "", "run")
	if code == 0 || !strings.Contains(errOut, "sha256 mismatch") {
		t.Fatalf("expected sha256 mismatch on corrupted jar re-download, code=%d err=%q", code, errOut)
	}

	// Verify ja.lock is TOML format with [[maven]] entries and ja deps --json works.
	lockRaw, err := os.ReadFile(filepath.Join(appDir, "ja.lock"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(lockRaw), "[[maven]]") || !strings.Contains(string(lockRaw), "uses_reflection = true") {
		t.Fatalf("expected TOML ja.lock format, got:\n%s", lockRaw)
	}
	corruptCore.Store(false)
	code, jsonDeps, errOut := execCLI(t, cacheDir, "", "deps", "--json")
	if code != 0 || !strings.Contains(jsonDeps, `"uses_reflection": true`) {
		t.Fatalf("expected ja deps --json output, code=%d out=%q err=%q", code, jsonDeps, errOut)
	}
}

func TestTomlCommentPreservationAndStrictErrors(t *testing.T) {
	dir := t.TempDir()
	initial := `# Project header comment
org = "com.xavi"
name = "demo"
java = 21

[lint]
# allow * imports
wildcard-import = "off"
`
	manifestPath := filepath.Join(dir, "ja.toml")
	if err := os.WriteFile(manifestPath, []byte(initial), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := upsertManifestEntry(dir, "maven", "com.google.code.gson:gson", "2.11.0"); err != nil {
		t.Fatalf("upsert maven: %v", err)
	}
	if err := upsertManifestEntry(dir, "maven", "com.google.code.gson:gson", "2.12.0"); err != nil {
		t.Fatalf("update maven: %v", err)
	}

	updated, err := os.ReadFile(manifestPath)
	if err != nil {
		t.Fatal(err)
	}
	text := string(updated)
	if !strings.Contains(text, "# Project header comment") || !strings.Contains(text, "# allow * imports") {
		t.Fatalf("expected comments preserved in ja.toml, got:\n%s", text)
	}
	if !strings.Contains(text, `"com.google.code.gson:gson" = "2.12.0"`) || strings.Contains(text, "2.11.0") {
		t.Fatalf("expected updated maven entry, got:\n%s", text)
	}

	manifest, ok, err := loadManifest(dir)
	if err != nil || !ok || manifest.Maven["com.google.code.gson:gson"] != "2.12.0" {
		t.Fatalf("expected valid parsed manifest, ok=%v err=%v m=%+v", ok, err, manifest)
	}

	// Unknown top-level key must be rejected cleanly.
	typoDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(typoDir, "ja.toml"), []byte("jav = 21\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := loadManifest(typoDir); err == nil {
		t.Fatal("expected error for unknown key jav in ja.toml")
	}

	// Invalid lint level must be rejected cleanly.
	badLintDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(badLintDir, "ja.toml"), []byte("[lint]\nrawtypes = \"bogus\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := loadManifest(badLintDir); err == nil || !strings.Contains(err.Error(), "invalid lint level") {
		t.Fatalf("expected invalid lint level error, got %v", err)
	}
}

func TestAnnotationProcessorsBuildRunLintAndExclusion(t *testing.T) {
	cacheDir := t.TempDir()
	jdk, err := detectJDK(cacheDir)
	if err != nil {
		t.Fatal(err)
	}

	// Build a real JSR-269 annotation processor JAR + runtime annotation API JAR.
	annotationJar := buildTestJar(t, jdk,
		map[string]string{
			"com/test/apt/GenGreeting.java": `package com.test.apt;
import java.lang.annotation.*;
@Retention(RetentionPolicy.SOURCE)
@Target(ElementType.TYPE)
public @interface GenGreeting {
    String value();
}
`,
		},
		nil,
	)
	annotationJarPath := filepath.Join(t.TempDir(), "ann.jar")
	if err := os.WriteFile(annotationJarPath, annotationJar, 0o644); err != nil {
		t.Fatal(err)
	}

	processorJar := buildTestJar(t, jdk,
		map[string]string{
			"com/test/apt/GreetingProcessor.java": `package com.test.apt;
import java.io.*;
import java.util.*;
import javax.annotation.processing.*;
import javax.lang.model.SourceVersion;
import javax.lang.model.element.*;
import javax.tools.JavaFileObject;

@SupportedAnnotationTypes("com.test.apt.GenGreeting")
@SupportedSourceVersion(SourceVersion.RELEASE_21)
public final class GreetingProcessor extends AbstractProcessor {
    private boolean done;

    @Override
    public boolean process(Set<? extends TypeElement> annotations, RoundEnvironment roundEnv) {
        if (done) {
            return false;
        }
        for (Element el : roundEnv.getElementsAnnotatedWith(GenGreeting.class)) {
            GenGreeting ann = el.getAnnotation(GenGreeting.class);
            try {
                JavaFileObject file = processingEnv.getFiler().createSourceFile("GeneratedGreeting");
                try (Writer w = file.openWriter()) {
                    w.write("public final class GeneratedGreeting {\n");
                    w.write("    public static String text() { return \"" + ann.value() + "\"; }\n");
                    w.write("}\n");
                }
                done = true;
            } catch (IOException e) {
                throw new UncheckedIOException(e);
            }
        }
        return true;
    }
}
`,
		},
		map[string]string{
			"META-INF/services/javax.annotation.processing.Processor": "com.test.apt.GreetingProcessor\n",
		},
		annotationJarPath,
	)

	annotationPOM := `<?xml version="1.0" encoding="UTF-8"?>
<project>
  <groupId>com.test</groupId>
  <artifactId>greeting-api</artifactId>
  <version>1.0.0</version>
</project>`
	processorPOM := `<?xml version="1.0" encoding="UTF-8"?>
<project>
  <groupId>com.test</groupId>
  <artifactId>greeting-processor</artifactId>
  <version>1.0.0</version>
  <dependencies>
    <dependency>
      <groupId>com.test</groupId>
      <artifactId>greeting-api</artifactId>
      <version>1.0.0</version>
    </dependency>
  </dependencies>
</project>`

	files := map[string][]byte{
		"/com/test/greeting-api/1.0.0/greeting-api-1.0.0.pom":             []byte(annotationPOM),
		"/com/test/greeting-api/1.0.0/greeting-api-1.0.0.jar":             annotationJar,
		"/com/test/greeting-processor/1.0.0/greeting-processor-1.0.0.pom": []byte(processorPOM),
		"/com/test/greeting-processor/1.0.0/greeting-processor-1.0.0.jar": processorJar,
	}

	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		data, ok := files[request.URL.Path]
		if !ok {
			http.NotFound(writer, request)
			return
		}
		_, _ = writer.Write(data)
	}))
	defer server.Close()
	t.Setenv("JA_MAVEN_REPO", server.URL)

	appDir := filepath.Join(t.TempDir(), "aptapp")
	if err := os.MkdirAll(appDir, 0o755); err != nil {
		t.Fatal(err)
	}
	chdirTemp(t, appDir)

	if code, _, errOut := execCLI(t, cacheDir, "", "init", "aptapp"); code != 0 {
		t.Fatalf("init: %s", errOut)
	}

	// Lombok must be rejected explicitly.
	code, _, errOut := execCLI(t, cacheDir, "", "add", "--processor", "org.projectlombok:lombok:1.18.36")
	if code == 0 || !strings.Contains(errOut, "unsupported in ja") {
		t.Fatalf("expected lombok rejection, code=%d err=%q", code, errOut)
	}

	if code, _, errOut := execCLI(t, cacheDir, "", "add", "com.test:greeting-api:1.0.0"); code != 0 {
		t.Fatalf("add api: %s", errOut)
	}
	if code, _, errOut := execCLI(t, cacheDir, "", "add", "--processor", "com.test:greeting-processor:1.0.0"); code != 0 {
		t.Fatalf("add processor: %s", errOut)
	}

	lockRaw, err := os.ReadFile(filepath.Join(appDir, "ja.lock"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(lockRaw), "[[processors]]") {
		t.Fatalf("expected [[processors]] in ja.lock, got:\n%s", lockRaw)
	}

	writeJavaFile(t, appDir, "src/main/Main.java", `import com.test.apt.GenGreeting;

@GenGreeting("hello-from-apt")
public class Main {
    public static void main(String[] args) {
        System.out.println(GeneratedGreeting.text());
    }
}
`)

	// ja run invokes GreetingProcessor and prints generated text.
	code, out, errOut := execCLI(t, cacheDir, "", "run")
	if code != 0 || strings.TrimSpace(out) != "hello-from-apt" {
		t.Fatalf("ja run with processor failed: code=%d out=%q err=%q", code, out, errOut)
	}

	// ja lint passes cleanly against generated class.
	code, out, errOut = execCLI(t, cacheDir, "", "lint")
	if code != 0 || out != "" {
		t.Fatalf("ja lint with processor failed: code=%d out=%q err=%q", code, out, errOut)
	}

	// ja deps reports processor kind.
	code, depsOut, errOut := execCLI(t, cacheDir, "", "deps")
	if code != 0 || !strings.Contains(depsOut, "processor") || !strings.Contains(depsOut, "greeting-processor") {
		t.Fatalf("unexpected ja deps output: code=%d out=%q err=%q", code, depsOut, errOut)
	}

	// ja build produces fat JAR with GeneratedGreeting.class and WITHOUT GreetingProcessor.class.
	code, _, errOut = execCLI(t, cacheDir, "", "build")
	if code != 0 {
		t.Fatalf("ja build failed: %s", errOut)
	}
	fatJar := filepath.Join(appDir, "aptapp.jar")
	jarOut, err := exec.Command(jdk.Java, "-jar", fatJar).CombinedOutput()
	if err != nil || strings.TrimSpace(string(jarOut)) != "hello-from-apt" {
		t.Fatalf("java -jar aptapp.jar failed: err=%v out=%q", err, jarOut)
	}

	zipReader, err := zip.OpenReader(fatJar)
	if err != nil {
		t.Fatal(err)
	}
	defer zipReader.Close()
	foundGenerated := false
	for _, zipFile := range zipReader.File {
		if zipFile.Name == "GeneratedGreeting.class" {
			foundGenerated = true
		}
		if strings.Contains(zipFile.Name, "GreetingProcessor.class") || zipFile.Name == "META-INF/services/javax.annotation.processing.Processor" {
			t.Fatalf("processor artifact leaked into production fat JAR: %s", zipFile.Name)
		}
	}
	if !foundGenerated {
		t.Fatal("expected GeneratedGreeting.class in fat JAR")
	}
}

func TestResourcesParametersSpringFatJarAndPomOnlyMaven(t *testing.T) {
	cacheDir := t.TempDir()
	jdk, err := detectJDK(cacheDir)
	if err != nil {
		t.Fatal(err)
	}

	// Create two Maven JARs with Spring metadata, multi-release entries, and INDEX.LIST,
	// plus a POM-only starter artifact with NO .jar file on the repo.
	jarA := buildTestJar(t, jdk,
		map[string]string{
			"com/mock/a/LibA.java": `package com.mock.a;
public class LibA { public static String id() { return "A"; } }
`,
		},
		map[string]string{
			"META-INF/spring/org.springframework.boot.autoconfigure.AutoConfiguration.imports": "com.mock.a.AutoA\n",
			"META-INF/spring.factories":               "org.springframework.context.ApplicationContextInitializer=\\\n  com.mock.a.InitA1,\\\n  com.mock.a.InitA2\n",
			"META-INF/spring.schemas":                 "http\\://example.com/a.xsd=com/mock/a/a.xsd\n",
			"META-INF/versions/21/com/mock/a/V21.txt": "v21\n",
			"META-INF/INDEX.LIST":                     "JarIndex-Version: 1.0\n",
		},
	)
	jarB := buildTestJar(t, jdk,
		map[string]string{
			"com/mock/b/LibB.java": `package com.mock.b;
public class LibB { public static String id() { return "B"; } }
`,
		},
		map[string]string{
			"META-INF/spring/org.springframework.boot.autoconfigure.AutoConfiguration.imports": "com.mock.b.AutoB\ncom.mock.a.AutoA\n",
			"META-INF/spring.factories": "org.springframework.context.ApplicationContextInitializer=com.mock.b.InitB,com.mock.a.InitA1\n",
			"META-INF/spring.schemas":   "http\\://example.com/b.xsd=com/mock/b/b.xsd\n",
		},
	)

	starterPOM := `<?xml version="1.0" encoding="UTF-8"?>
<project>
  <groupId>com.mock</groupId>
  <artifactId>mock-starter</artifactId>
  <version>1.0.0</version>
  <packaging>pom</packaging>
  <dependencies>
    <dependency>
      <groupId>com.mock</groupId>
      <artifactId>lib-a</artifactId>
      <version>1.0.0</version>
    </dependency>
    <dependency>
      <groupId>com.mock</groupId>
      <artifactId>lib-b</artifactId>
      <version>1.0.0</version>
    </dependency>
  </dependencies>
</project>`
	pomA := `<?xml version="1.0" encoding="UTF-8"?>
<project>
  <groupId>com.mock</groupId>
  <artifactId>lib-a</artifactId>
  <version>1.0.0</version>
</project>`
	pomB := `<?xml version="1.0" encoding="UTF-8"?>
<project>
  <groupId>com.mock</groupId>
  <artifactId>lib-b</artifactId>
  <version>1.0.0</version>
</project>`

	files := map[string][]byte{
		"/com/mock/mock-starter/1.0.0/mock-starter-1.0.0.pom": []byte(starterPOM),
		// Intentionally NO mock-starter-1.0.0.jar!
		"/com/mock/lib-a/1.0.0/lib-a-1.0.0.pom": []byte(pomA),
		"/com/mock/lib-a/1.0.0/lib-a-1.0.0.jar": jarA,
		"/com/mock/lib-b/1.0.0/lib-b-1.0.0.pom": []byte(pomB),
		"/com/mock/lib-b/1.0.0/lib-b-1.0.0.jar": jarB,
	}
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		data, ok := files[request.URL.Path]
		if !ok {
			http.NotFound(writer, request)
			return
		}
		_, _ = writer.Write(data)
	}))
	defer server.Close()
	t.Setenv("JA_MAVEN_REPO", server.URL)

	root := t.TempDir()
	depDir := filepath.Join(root, "shared")
	appDir := filepath.Join(root, "svc")

	// Local dependency with its own src/main/resources file.
	writeJavaFile(t, depDir, "ja.toml", "name = \"shared\"\njava = 21\n")
	writeJavaFile(t, depDir, "src/main/shared/Shared.java", `package shared;
import java.io.*;
import java.nio.charset.StandardCharsets;
public class Shared {
    public static String sharedRes() throws Exception {
        try (InputStream in = Shared.class.getResourceAsStream("/shared.txt")) {
            return in == null ? "missing" : new String(in.readAllBytes(), StandardCharsets.UTF_8).trim();
        }
    }
}
`)
	writeJavaFile(t, depDir, "src/main/resources/shared.txt", "from-dep-res\n")

	// Main Spring-like service with src/main/resources, src/test/resources, and template .java inside resources.
	writeJavaFile(t, appDir, "ja.toml", `org = "com.demo"
name = "svc"
java = 21
main = "app.Main"

[dependencies]
shared = "../shared"

[maven]
"com.mock:mock-starter" = "1.0.0"
`)
	writeJavaFile(t, appDir, "src/main/app/Main.java", `package app;
import com.mock.a.LibA;
import com.mock.b.LibB;
import shared.Shared;
import java.io.*;
import java.lang.reflect.Method;
import java.nio.charset.StandardCharsets;

public class Main {
    public static String readResource(String path) throws Exception {
        try (InputStream in = Main.class.getResourceAsStream(path)) {
            return in == null ? "missing" : new String(in.readAllBytes(), StandardCharsets.UTF_8).trim();
        }
    }

    public static String greet(String userId) {
        return userId;
    }

    public static void main(String[] args) throws Exception {
        Method m = Main.class.getMethod("greet", String.class);
        String paramName = m.getParameters()[0].getName();
        boolean hasPkgDir = Main.class.getClassLoader().getResources("app/").hasMoreElements();
        System.out.println(readResource("/application.properties")
            + "|" + readResource("/base.txt")
            + "|" + Shared.sharedRes()
            + "|" + LibA.id() + LibB.id()
            + "|param=" + paramName
            + "|dir=" + hasPkgDir);
    }
}
`)
	writeJavaFile(t, appDir, "src/main/resources/application.properties", "env=prod\n")
	writeJavaFile(t, appDir, "src/main/resources/base.txt", "base-only\n")
	// Invalid Java syntax inside src/main/resources must NEVER be compiled by javac.
	writeJavaFile(t, appDir, "src/main/resources/templates/Template.java", "not valid java {{{ @@@\n")

	writeJavaFile(t, appDir, "src/test/app/MainTest.java", `package app;
class MainTest {
    void testTestResourcesOverrideMainResources() throws Exception {
        assert Main.readResource("/application.properties").equals("env=test")
            : "expected test override, got " + Main.readResource("/application.properties");
        assert Main.readResource("/base.txt").equals("base-only");
        assert shared.Shared.sharedRes().equals("from-dep-res");
    }
}
`)
	writeJavaFile(t, appDir, "src/test/resources/application.properties", "env=test\n")

	// ja run reads src/main/resources, dep resources, POM-only starter transitive libs, and -parameters name.
	code, out, errOut := execCLI(t, cacheDir, "", "run", "--timing", appDir)
	if code != 0 {
		t.Fatalf("ja run failed: code=%d out=%q err=%q", code, out, errOut)
	}
	if strings.TrimSpace(out) != "env=prod|base-only|from-dep-res|AB|param=userId|dir=true" {
		t.Fatalf("unexpected ja run output: %q", out)
	}

	// Editing src/main/resources keeps compiled classes cached and serves updated content.
	writeJavaFile(t, appDir, "src/main/resources/application.properties", "env=staging\n")
	code, out, errOut = execCLI(t, cacheDir, "", "run", "--timing", appDir)
	if code != 0 || !strings.Contains(errOut, "(cached)") {
		t.Fatalf("expected cached compile after resource edit: code=%d out=%q err=%q", code, out, errOut)
	}
	if strings.TrimSpace(out) != "env=staging|base-only|from-dep-res|AB|param=userId|dir=true" {
		t.Fatalf("expected updated resource content, got %q", out)
	}

	// ja test uses src/test/resources override over src/main/resources.
	code, out, errOut = execCLI(t, cacheDir, "", "test", appDir)
	if code != 0 || !strings.Contains(out, "1 passed, 0 failed") {
		t.Fatalf("ja test failed: code=%d out=%q err=%q", code, out, errOut)
	}

	// ja build embeds resources and merges Spring metadata + Multi-Release header.
	fatJar := filepath.Join(appDir, "svc.jar")
	code, _, errOut = execCLI(t, cacheDir, "", "build", "-o", fatJar, appDir)
	if code != 0 {
		t.Fatalf("ja build failed: code=%d err=%q", code, errOut)
	}
	jarOut, err := exec.Command(jdk.Java, "-jar", fatJar).CombinedOutput()
	if err != nil {
		t.Fatalf("java -jar svc.jar failed: %v\n%s", err, jarOut)
	}
	if strings.TrimSpace(string(jarOut)) != "env=staging|base-only|from-dep-res|AB|param=userId|dir=true" {
		t.Fatalf("unexpected fat JAR output: %q", string(jarOut))
	}

	// Inspect fat JAR contents directly.
	zipReader, err := zip.OpenReader(fatJar)
	if err != nil {
		t.Fatal(err)
	}
	defer zipReader.Close()
	jarEntries := make(map[string]string)
	jarDirs := make(map[string]bool)
	for _, zipFile := range zipReader.File {
		if zipFile.FileInfo().IsDir() || strings.HasSuffix(zipFile.Name, "/") {
			jarDirs[zipFile.Name] = true
			continue
		}
		entryReader, err := zipFile.Open()
		if err != nil {
			t.Fatal(err)
		}
		raw, err := io.ReadAll(entryReader)
		_ = entryReader.Close()
		if err != nil {
			t.Fatal(err)
		}
		jarEntries[zipFile.Name] = string(raw)
	}
	for _, wantDir := range []string{"META-INF/", "app/", "com/", "com/mock/", "com/mock/a/", "com/mock/b/"} {
		if !jarDirs[wantDir] {
			t.Fatalf("expected directory entry %q in fat JAR, got dirs=%v", wantDir, jarDirs)
		}
	}

	if _, hasIndex := jarEntries["META-INF/INDEX.LIST"]; hasIndex {
		t.Fatal("META-INF/INDEX.LIST should be stripped from fat JAR")
	}
	if !strings.Contains(jarEntries["META-INF/MANIFEST.MF"], "Multi-Release: true") {
		t.Fatalf("expected Multi-Release: true in MANIFEST.MF, got:\n%s", jarEntries["META-INF/MANIFEST.MF"])
	}
	imports := jarEntries["META-INF/spring/org.springframework.boot.autoconfigure.AutoConfiguration.imports"]
	if strings.Count(imports, "com.mock.a.AutoA") != 1 || !strings.Contains(imports, "com.mock.b.AutoB") {
		t.Fatalf("expected merged deduplicated AutoConfiguration.imports, got:\n%s", imports)
	}
	factories := jarEntries["META-INF/spring.factories"]
	if factories != "org.springframework.context.ApplicationContextInitializer=com.mock.a.InitA1,com.mock.a.InitA2,com.mock.b.InitB\n" {
		t.Fatalf("unexpected merged spring.factories:\n%s", factories)
	}
	schemas := jarEntries["META-INF/spring.schemas"]
	if !strings.Contains(schemas, `http\://example.com/a.xsd=com/mock/a/a.xsd`) || !strings.Contains(schemas, `http\://example.com/b.xsd=com/mock/b/b.xsd`) {
		t.Fatalf("unexpected merged spring.schemas:\n%s", schemas)
	}
	if strings.TrimSpace(jarEntries["application.properties"]) != "env=staging" {
		t.Fatalf("expected application.properties in fat JAR, got %q", jarEntries["application.properties"])
	}

	// Building to a directory also copies src/main/resources alongside .class files.
	outDir := filepath.Join(appDir, "dist-classes")
	code, _, errOut = execCLI(t, cacheDir, "", "build", "-o", outDir, appDir)
	if code != 0 {
		t.Fatalf("ja build dir failed: code=%d err=%q", code, errOut)
	}
	if raw, err := os.ReadFile(filepath.Join(outDir, "application.properties")); err != nil || strings.TrimSpace(string(raw)) != "env=staging" {
		t.Fatalf("expected application.properties in build dir, err=%v raw=%q", err, string(raw))
	}
}

func TestMavenUserAgentRetry429AndCoordCache(t *testing.T) {
	origDelay := mavenRetryBaseDelay
	mavenRetryBaseDelay = 5 * time.Millisecond
	t.Cleanup(func() { mavenRetryBaseDelay = origDelay })

	cacheDir := t.TempDir()
	jdk, err := detectJDK(cacheDir)
	if err != nil {
		t.Fatal(err)
	}

	jarBytes := buildTestJar(t, jdk,
		map[string]string{
			"com/retry/Lib.java": `package com.retry;
public class Lib { public static String msg() { return "retried-ok"; } }
`,
		},
		nil,
	)
	pomXML := `<?xml version="1.0" encoding="UTF-8"?>
<project>
  <groupId>com.retry</groupId>
  <artifactId>demo</artifactId>
  <version>1.0.0</version>
</project>`

	var jarRequests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.Header.Get("User-Agent") != "ja/"+jaVersion {
			writer.Header().Set("Retry-After", "1601")
			writer.WriteHeader(http.StatusTooManyRequests)
			return
		}
		switch request.URL.Path {
		case "/com/retry/demo/1.0.0/demo-1.0.0.pom":
			_, _ = writer.Write([]byte(pomXML))
		case "/com/retry/demo/1.0.0/demo-1.0.0.jar":
			requestCount := jarRequests.Add(1)
			if requestCount == 1 {
				writer.Header().Set("Retry-After", "0")
				writer.WriteHeader(http.StatusTooManyRequests)
				return
			}
			_, _ = writer.Write(jarBytes)
		default:
			http.NotFound(writer, request)
		}
	}))
	defer server.Close()
	t.Setenv("JA_MAVEN_REPO", server.URL)

	projectDir := t.TempDir()
	writeJavaFile(t, projectDir, "ja.toml", "name = \"retryapp\"\njava = 21\n\n[maven]\n\"com.retry:demo\" = \"1.0.0\"\n")
	writeJavaFile(t, projectDir, "src/main/Main.java", `import com.retry.Lib;
public class Main {
    public static void main(String[] args) {
        System.out.println(Lib.msg());
    }
}
`)

	// First sync retries HTTP 429 once and succeeds with User-Agent: ja/<version>.
	code, _, errOut := execCLI(t, cacheDir, "", "sync", projectDir)
	if code != 0 {
		t.Fatalf("first ja sync failed: code=%d err=%q", code, errOut)
	}
	if got := jarRequests.Load(); got != 2 {
		t.Fatalf("expected 2 JAR requests (1st 429, 2nd 200), got %d", got)
	}

	// Second ja sync hits the coordinate cache and makes zero JAR HTTP requests.
	code, _, errOut = execCLI(t, cacheDir, "", "sync", projectDir)
	if code != 0 {
		t.Fatalf("second ja sync failed: code=%d err=%q", code, errOut)
	}
	if got := jarRequests.Load(); got != 2 {
		t.Fatalf("expected coordinate cache hit on second sync (still 2 requests), got %d", got)
	}

	// Removing cached JAR forces ensureLockedMavenJars to re-fetch with User-Agent header.
	if err := os.RemoveAll(filepath.Join(cacheDir, "deps", "maven")); err != nil {
		t.Fatal(err)
	}
	code, out, errOut := execCLI(t, cacheDir, "", "run", projectDir)
	if code != 0 || strings.TrimSpace(out) != "retried-ok" {
		t.Fatalf("ja run after locked re-fetch failed: code=%d out=%q err=%q", code, out, errOut)
	}
	if got := jarRequests.Load(); got != 3 {
		t.Fatalf("expected 3 total JAR requests after locked re-fetch, got %d", got)
	}
}

func TestCompareVersionsPreReleaseAndQualifiers(t *testing.T) {
	cases := []struct {
		a, b string
		want int
	}{
		{"4.0.0", "4.0.0-M3", 1},
		{"4.0.0-M3", "4.0.0", -1},
		{"4.0.0-M3", "4.0.0-M10", -1},
		{"4.0.0-M3", "4.0.0-RC1", -1},
		{"4.0.0-RC1", "4.0.0", -1},
		{"4.0.0-SNAPSHOT", "4.0.0", -1},
		{"1.0.0-alpha1", "1.0.0-beta1", -1},
		{"1.0.0.Final", "1.0.0", 0},
		{"1.2", "1.2.0", 0},
		{"1.2", "1.2.1", -1},
		{"v0.1.0", "v0.2.0", -1},
	}
	for _, testCase := range cases {
		if got := compareVersions(testCase.a, testCase.b); got != testCase.want {
			t.Errorf("compareVersions(%q, %q) = %d, want %d", testCase.a, testCase.b, got, testCase.want)
		}
	}
}

func TestMavenExclusionsDoNotBlockUnexcludedPath(t *testing.T) {
	cacheDir := t.TempDir()
	jdk, err := detectJDK(cacheDir)
	if err != nil {
		t.Fatal(err)
	}

	emptyJar := buildTestJar(t, jdk, map[string]string{"com/ex/Stub.java": "package com.ex; public class Stub {}"}, nil)
	files := map[string][]byte{
		// Root A depends on shared:2.0.0 but excludes leaf.
		"/com/ex/root-a/1.0.0/root-a-1.0.0.pom": []byte(`<project><groupId>com.ex</groupId><artifactId>root-a</artifactId><version>1.0.0</version><dependencies><dependency><groupId>com.ex</groupId><artifactId>shared</artifactId><version>2.0.0</version><exclusions><exclusion><groupId>com.ex</groupId><artifactId>leaf</artifactId></exclusion></exclusions></dependency></dependencies></project>`),
		"/com/ex/root-a/1.0.0/root-a-1.0.0.jar": emptyJar,
		// Root B depends on shared:2.0.0 WITHOUT excluding leaf.
		"/com/ex/root-b/1.0.0/root-b-1.0.0.pom": []byte(`<project><groupId>com.ex</groupId><artifactId>root-b</artifactId><version>1.0.0</version><dependencies><dependency><groupId>com.ex</groupId><artifactId>shared</artifactId><version>2.0.0</version></dependency></dependencies></project>`),
		"/com/ex/root-b/1.0.0/root-b-1.0.0.jar": emptyJar,
		// shared:2.0.0 depends on leaf:2.0.0.
		"/com/ex/shared/2.0.0/shared-2.0.0.pom": []byte(`<project><groupId>com.ex</groupId><artifactId>shared</artifactId><version>2.0.0</version><dependencies><dependency><groupId>com.ex</groupId><artifactId>leaf</artifactId><version>2.0.0</version></dependency></dependencies></project>`),
		"/com/ex/shared/2.0.0/shared-2.0.0.jar": emptyJar,
		// leaf:1.0.0 and leaf:2.0.0.
		"/com/ex/leaf/1.0.0/leaf-1.0.0.pom": []byte(`<project><groupId>com.ex</groupId><artifactId>leaf</artifactId><version>1.0.0</version></project>`),
		"/com/ex/leaf/1.0.0/leaf-1.0.0.jar": emptyJar,
		"/com/ex/leaf/2.0.0/leaf-2.0.0.pom": []byte(`<project><groupId>com.ex</groupId><artifactId>leaf</artifactId><version>2.0.0</version></project>`),
		"/com/ex/leaf/2.0.0/leaf-2.0.0.jar": emptyJar,
	}

	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		data, ok := files[request.URL.Path]
		if !ok {
			http.NotFound(writer, request)
			return
		}
		_, _ = writer.Write(data)
	}))
	defer server.Close()
	t.Setenv("JA_MAVEN_REPO", server.URL)

	resolver := newMavenResolver(cacheDir)
	locked, err := resolver.resolveAll([]mavenCoord{
		{Group: "com.ex", Artifact: "root-a", Version: "1.0.0"},
		{Group: "com.ex", Artifact: "leaf", Version: "1.0.0"},
		{Group: "com.ex", Artifact: "root-b", Version: "1.0.0"},
	})
	if err != nil {
		t.Fatalf("resolveAll: %v", err)
	}
	gotLeaf := ""
	for _, jar := range locked {
		if strings.HasPrefix(jar.Coord, "com.ex:leaf:") {
			gotLeaf = jar.Coord
		}
	}
	if gotLeaf != "com.ex:leaf:2.0.0" {
		t.Fatalf("expected unexcluded root-b path to upgrade leaf to 2.0.0, got %q", gotLeaf)
	}
}
