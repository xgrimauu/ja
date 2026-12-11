package main

import (
	"archive/zip"
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func execCLI(t *testing.T, cacheDir string, stdin string, args ...string) (int, string, string) {
	t.Helper()
	t.Setenv("JA_CACHE_DIR", cacheDir)
	t.Cleanup(func() {
		if jdk, err := detectJDK(cacheDir); err == nil {
			_, _ = stopDaemon(jdk, cacheDir)
		}
	})
	var outBuf, errBuf bytes.Buffer
	code := runCLI(args, strings.NewReader(stdin), &outBuf, &errBuf)
	return code, outBuf.String(), errBuf.String()
}

func writeJavaFile(t *testing.T, dir, name, content string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestCLIRunArgsStdinExitCodeAndCaching(t *testing.T) {
	cacheDir := t.TempDir()
	workDir := t.TempDir()

	src := `import java.io.*;
public class Echo {
    public static void main(String[] args) throws Exception {
        String in = new String(System.in.readAllBytes()).trim();
        System.out.println("in=" + in + " args=" + String.join(",", args) + " prop=" + System.getProperty("ja.k", ""));
        if (args.length > 0 && args[0].equals("--fail")) {
            System.exit(42);
        }
    }
}
`
	file := writeJavaFile(t, workDir, "dir with spaces/Echo.java", src)

	// Flags after filename must go to Echo.main, NOT ja.
	code, out, errOut := execCLI(t, cacheDir, "hello-stdin\n", "run", "--timing", "--jvm-arg", "-Dja.k=val", file, "--flag", "123")
	if code != 0 {
		t.Fatalf("expected exit 0, got %d; stderr=%s", code, errOut)
	}
	if strings.TrimSpace(out) != "in=hello-stdin args=--flag,123 prop=val" {
		t.Fatalf("unexpected stdout: %q", out)
	}
	if !strings.Contains(errOut, "ja: compile") {
		t.Fatalf("expected timing line on stderr, got %q", errOut)
	}

	// Second run must be a cache hit and propagate exit code 42.
	code, out, errOut = execCLI(t, cacheDir, "hi", "run", "--timing", file, "--fail")
	if code != 42 {
		t.Fatalf("expected exit 42, got %d; stderr=%s", code, errOut)
	}
	if !strings.Contains(errOut, "(cached)") {
		t.Fatalf("expected cached compile on second run, got %q", errOut)
	}
	if !strings.Contains(out, "args=--fail") {
		t.Fatalf("unexpected stdout: %q", out)
	}

	// Edit source -> must invalidate cache and run new code.
	edited := `public class Echo { public static void main(String[] args) { System.out.println("edited"); } }`
	writeJavaFile(t, workDir, "dir with spaces/Echo.java", edited)
	code, out, errOut = execCLI(t, cacheDir, "", "run", "--timing", file)
	if code != 0 || strings.TrimSpace(out) != "edited" {
		t.Fatalf("expected edited output, code=%d out=%q err=%q", code, out, errOut)
	}
	if strings.Contains(errOut, "(cached)") {
		t.Fatalf("expected cache miss after edit, got %q", errOut)
	}

	// --no-cache forces recompile even on unchanged file.
	code, _, errOut = execCLI(t, cacheDir, "", "run", "--no-cache", "--timing", file)
	if code != 0 || strings.Contains(errOut, "(cached)") {
		t.Fatalf("expected --no-cache to bypass cache, code=%d err=%q", code, errOut)
	}
}

func TestCLIRunPackagedAndMultipleMains(t *testing.T) {
	cacheDir := t.TempDir()
	workDir := t.TempDir()

	src := `package com.demo.app;

class First {
    public static void main(String[] args) {
        System.out.println("first");
    }
}

class Second {
    public static void main(String[] args) {
        System.out.println("second");
    }
}
`
	file := writeJavaFile(t, workDir, "Multi.java", src)

	// Ambiguous without --main.
	code, _, errOut := execCLI(t, cacheDir, "", "run", file)
	if code == 0 || !strings.Contains(errOut, "multiple main classes") {
		t.Fatalf("expected ambiguity error, code=%d err=%q", code, errOut)
	}

	// --main with simple name resolves into package com.demo.app.Second.
	code, out, errOut := execCLI(t, cacheDir, "", "run", "--main", "Second", file)
	if code != 0 || strings.TrimSpace(out) != "second" {
		t.Fatalf("expected second, code=%d out=%q err=%q", code, out, errOut)
	}
}

func TestCLIRunPreviewInstanceMain(t *testing.T) {
	cacheDir := t.TempDir()
	workDir := t.TempDir()

	src := `class SimpleMain {
    void main() {
        System.out.println("preview-main");
    }
}
`
	file := writeJavaFile(t, workDir, "SimpleMain.java", src)
	code, out, errOut := execCLI(t, cacheDir, "", "run", "--enable-preview", file)
	if code != 0 || strings.TrimSpace(out) != "preview-main" {
		t.Fatalf("expected preview-main, code=%d out=%q err=%q", code, out, errOut)
	}
}

func TestCLIRunErrors(t *testing.T) {
	cacheDir := t.TempDir()
	workDir := t.TempDir()

	// Syntax error.
	badFile := writeJavaFile(t, workDir, "Broken.java", "public class Broken { oops }")
	code, _, errOut := execCLI(t, cacheDir, "", "run", badFile)
	if code != 1 || !strings.Contains(errOut, "Broken.java") {
		t.Fatalf("expected compile error, code=%d err=%q", code, errOut)
	}

	// Library class with no main.
	libFile := writeJavaFile(t, workDir, "Lib.java", "public class Lib { public static int add(int a, int b) { return a + b; } }")
	code, _, errOut = execCLI(t, cacheDir, "", "run", libFile)
	if code != 1 || !strings.Contains(errOut, "no main method") {
		t.Fatalf("expected no main method error, code=%d err=%q", code, errOut)
	}

	// Non-.java file.
	txtFile := writeJavaFile(t, workDir, "notes.txt", "hi")
	code, _, errOut = execCLI(t, cacheDir, "", "run", txtFile)
	if code != 1 || !strings.Contains(errOut, "not a .java file") {
		t.Fatalf("expected .java extension error, code=%d err=%q", code, errOut)
	}
}

func TestCLIBuildJarAndClassesDir(t *testing.T) {
	cacheDir := t.TempDir()
	workDir := t.TempDir()
	jdk, err := detectJDK(cacheDir)
	if err != nil {
		t.Fatalf("detectJDK: %v", err)
	}

	src := `package com.acme;
public class Greeter {
    public static void main(String[] args) {
        System.out.println("jar-ok:" + (args.length > 0 ? args[0] : "none"));
    }
}
`
	file := writeJavaFile(t, workDir, "Greeter.java", src)

	// Build JAR with -o AFTER filename (reordered flags).
	jarPath := filepath.Join(workDir, "out", "greeter.jar")
	code, _, errOut := execCLI(t, cacheDir, "", "build", file, "-o", jarPath, "--timing")
	if code != 0 {
		t.Fatalf("ja build jar failed: code=%d err=%s", code, errOut)
	}

	// Verify JAR executes via java -jar.
	out, err := exec.Command(jdk.Java, "-jar", jarPath, "hello").CombinedOutput()
	if err != nil || strings.TrimSpace(string(out)) != "jar-ok:hello" {
		t.Fatalf("java -jar failed: err=%v out=%q", err, out)
	}

	// Verify JAR is byte-for-byte deterministic across rebuilds.
	jar1, err := os.ReadFile(jarPath)
	if err != nil {
		t.Fatal(err)
	}
	jarPath2 := filepath.Join(workDir, "out", "greeter2.jar")
	code, _, errOut = execCLI(t, cacheDir, "", "build", "-o", jarPath2, file)
	if code != 0 {
		t.Fatalf("second build failed: %s", errOut)
	}
	jar2, err := os.ReadFile(jarPath2)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(jar1, jar2) {
		t.Fatal("expected deterministic JAR bytes across builds")
	}

	// Build raw .class directory.
	classesOut := filepath.Join(workDir, "raw-classes")
	code, _, errOut = execCLI(t, cacheDir, "", "build", "-o", classesOut, file)
	if code != 0 {
		t.Fatalf("ja build classes dir failed: %s", errOut)
	}
	if _, err := os.Stat(filepath.Join(classesOut, "com", "acme", "Greeter.class")); err != nil {
		t.Fatalf("expected com/acme/Greeter.class: %v", err)
	}

	// Build library class (no main) succeeds without Main-Class in manifest.
	libFile := writeJavaFile(t, workDir, "MathUtil.java", "public class MathUtil { public static int dbl(int x) { return x * 2; } }")
	libJar := filepath.Join(workDir, "math.jar")
	code, _, errOut = execCLI(t, cacheDir, "", "build", "-o", libJar, libFile)
	if code != 0 {
		t.Fatalf("library jar build failed: %s", errOut)
	}
	zr, err := zip.OpenReader(libJar)
	if err != nil {
		t.Fatal(err)
	}
	defer zr.Close()
	for _, f := range zr.File {
		if f.Name == "META-INF/MANIFEST.MF" {
			rc, err := f.Open()
			if err != nil {
				t.Fatal(err)
			}
			var buf bytes.Buffer
			_, _ = buf.ReadFrom(rc)
			_ = rc.Close()
			if strings.Contains(buf.String(), "Main-Class:") {
				t.Fatalf("library jar should not contain Main-Class: %s", buf.String())
			}
		}
	}
}

func TestCLICleanVersionHelpAndUnknown(t *testing.T) {
	cacheDir := t.TempDir()
	workDir := t.TempDir()

	file := writeJavaFile(t, workDir, "Hi.java", "public class Hi { public static void main(String[] a) {} }")
	if code, _, errOut := execCLI(t, cacheDir, "", "run", file); code != 0 {
		t.Fatalf("run failed: %s", errOut)
	}
	entries, err := os.ReadDir(filepath.Join(cacheDir, "builds"))
	if err != nil || len(entries) == 0 {
		t.Fatalf("expected build cache entries, err=%v len=%d", err, len(entries))
	}

	code, out, errOut := execCLI(t, cacheDir, "", "clean")
	if code != 0 || !strings.Contains(out, "cleaned") {
		t.Fatalf("clean failed: code=%d out=%q err=%q", code, out, errOut)
	}
	if _, err := os.Stat(filepath.Join(cacheDir, "builds")); !os.IsNotExist(err) {
		t.Fatalf("expected builds dir deleted after clean, err=%v", err)
	}

	code, out, _ = execCLI(t, cacheDir, "", "version")
	if code != 0 || !strings.Contains(out, "ja "+jaVersion) {
		t.Fatalf("unexpected version output: code=%d out=%q", code, out)
	}

	code, out, _ = execCLI(t, cacheDir, "", "help")
	if code != 0 || !strings.Contains(out, "ja run") {
		t.Fatalf("unexpected help output: code=%d out=%q", code, out)
	}

	code, _, errOut = execCLI(t, cacheDir, "", "nope")
	if code != 2 || !strings.Contains(errOut, "unknown command") {
		t.Fatalf("expected exit 2 on unknown command, code=%d err=%q", code, errOut)
	}
}

func TestCLIBuildDefaultOutputReleaseAndUTF8(t *testing.T) {
	cacheDir := t.TempDir()
	workDir := t.TempDir()

	src := `public class Utf8App {
    public static void main(String[] args) {
        System.out.println("hola España");
    }
}
`
	file := writeJavaFile(t, workDir, "src/Utf8App.java", src)

	// Run default ja build from workDir -> writes ./Utf8App.jar.
	origWD, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(workDir); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chdir(origWD) }()

	code, _, errOut := execCLI(t, cacheDir, "", "build", "--release", "17", file)
	if code != 0 {
		t.Fatalf("default build failed: code=%d err=%s", code, errOut)
	}
	defaultJar := filepath.Join(workDir, "Utf8App.jar")
	if _, err := os.Stat(defaultJar); err != nil {
		t.Fatalf("expected default Utf8App.jar: %v", err)
	}

	// Verify emitted bytecode major version is 61 (Java 17).
	classesDir := filepath.Join(workDir, "classes17")
	code, _, errOut = execCLI(t, cacheDir, "", "build", "--release", "17", "-o", classesDir, file)
	if code != 0 {
		t.Fatalf("build classes17 failed: %s", errOut)
	}
	classBytes, err := os.ReadFile(filepath.Join(classesDir, "Utf8App.class"))
	if err != nil {
		t.Fatal(err)
	}
	info, err := parseClassFile(classBytes)
	if err != nil {
		t.Fatal(err)
	}
	if info.MajorVersion != 61 {
		t.Fatalf("expected Java 17 major version 61, got %d", info.MajorVersion)
	}

	// Verify UTF-8 output via ja run.
	code, out, errOut := execCLI(t, cacheDir, "", "run", "--release", "17", file)
	if code != 0 || strings.TrimSpace(out) != "hola España" {
		t.Fatalf("unexpected UTF-8 output: code=%d out=%q err=%q", code, out, errOut)
	}
}

func TestCLIMultiFileDirectoryBuildAndRun(t *testing.T) {
	cacheDir := t.TempDir()
	projDir := filepath.Join(t.TempDir(), "myservice")
	jdk, err := detectJDK(cacheDir)
	if err != nil {
		t.Fatalf("detectJDK: %v", err)
	}

	writeJavaFile(t, projDir, "src/main/java/com/acme/model/Greeting.java", `package com.acme.model;
public record Greeting(String who) {}
`)
	writeJavaFile(t, projDir, "src/main/java/com/acme/service/Greeter.java", `package com.acme.service;
import com.acme.model.Greeting;
public class Greeter {
    public String format(Greeting g) { return "hello " + g.who(); }
}
`)
	writeJavaFile(t, projDir, "src/main/java/com/acme/Main.java", `package com.acme;
import com.acme.model.Greeting;
import com.acme.service.Greeter;
public class Main {
    public static void main(String[] args) {
        String who = args.length > 0 ? args[0] : "world";
        System.out.println(new Greeter().format(new Greeting(who)));
    }
}
`)
	// A stray .java inside build/ must be ignored by source discovery.
	writeJavaFile(t, projDir, "build/Ignored.java", "this is not valid java")

	code, out, errOut := execCLI(t, cacheDir, "", "run", "--timing", projDir, "xavi")
	if code != 0 || strings.TrimSpace(out) != "hello xavi" {
		t.Fatalf("multi-file run failed: code=%d out=%q err=%q", code, out, errOut)
	}
	if !strings.Contains(errOut, "3 files") {
		t.Fatalf("expected 3 files in timing, got %q", errOut)
	}

	// Second run must hit cache.
	code, out, errOut = execCLI(t, cacheDir, "", "run", "--timing", projDir, "again")
	if code != 0 || strings.TrimSpace(out) != "hello again" || !strings.Contains(errOut, "cached") {
		t.Fatalf("expected cached multi-file run, code=%d out=%q err=%q", code, out, errOut)
	}

	// Edit one nested file -> cache must invalidate and pick up new behavior.
	writeJavaFile(t, projDir, "src/main/java/com/acme/service/Greeter.java", `package com.acme.service;
import com.acme.model.Greeting;
public class Greeter {
    public String format(Greeting g) { return "hola " + g.who(); }
}
`)
	code, out, errOut = execCLI(t, cacheDir, "", "run", "--timing", projDir, "xavi")
	if code != 0 || strings.TrimSpace(out) != "hola xavi" || strings.Contains(errOut, "cached") {
		t.Fatalf("expected recompile after nested edit, code=%d out=%q err=%q", code, out, errOut)
	}

	// Build runnable JAR from project directory.
	jarPath := filepath.Join(projDir, "dist", "myservice.jar")
	code, _, errOut = execCLI(t, cacheDir, "", "build", "-o", jarPath, projDir)
	if code != 0 {
		t.Fatalf("multi-file jar build failed: %s", errOut)
	}
	jarOut, err := exec.Command(jdk.Java, "-jar", jarPath, "jar").CombinedOutput()
	if err != nil || strings.TrimSpace(string(jarOut)) != "hola jar" {
		t.Fatalf("java -jar failed: err=%v out=%q", err, jarOut)
	}

	// Bare `ja run` and `ja run -- --arg` from inside project directory default to ".".
	origWD, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(projDir); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chdir(origWD) }()

	code, out, errOut = execCLI(t, cacheDir, "", "run")
	if code != 0 || strings.TrimSpace(out) != "hola world" {
		t.Fatalf("bare ja run failed: code=%d out=%q err=%q", code, out, errOut)
	}

	code, out, errOut = execCLI(t, cacheDir, "", "run", "--", "--flag")
	if code != 0 || strings.TrimSpace(out) != "hola --flag" {
		t.Fatalf("ja run -- --flag failed: code=%d out=%q err=%q", code, out, errOut)
	}
}

func TestNestedOutBuildTargetPackagesCompiled(t *testing.T) {
	cacheDir := t.TempDir()
	projDir := t.TempDir()

	writeJavaFile(t, projDir, "ja.toml", "name = \"hex\"\njava = 21\nmain = \"app.Main\"\n")
	writeJavaFile(t, projDir, "src/main/app/adapters/out/Repo.java", `package app.adapters.out;
public class Repo { public static String name() { return "out"; } }
`)
	writeJavaFile(t, projDir, "src/main/app/build/Builder.java", `package app.build;
public class Builder { public static String name() { return "build"; } }
`)
	writeJavaFile(t, projDir, "src/main/app/target/Target.java", `package app.target;
public class Target { public static String name() { return "target"; } }
`)
	writeJavaFile(t, projDir, "src/main/app/Main.java", `package app;
import app.adapters.out.Repo;
import app.build.Builder;
import app.target.Target;
public class Main {
    public static void main(String[] args) {
        System.out.println(Repo.name() + "-" + Builder.name() + "-" + Target.name());
    }
}
`)
	writeJavaFile(t, projDir, "src/main/resources/ignored/Bad.java", "broken syntax {{{")
	writeJavaFile(t, projDir, "src/test/app/adapters/out/RepoTest.java", `package app.adapters.out;
class RepoTest {
    void testOutPackageVisible() {
        assert Repo.name().equals("out");
    }
}
`)

	code, out, errOut := execCLI(t, cacheDir, "", "run", projDir)
	if code != 0 || strings.TrimSpace(out) != "out-build-target" {
		t.Fatalf("expected nested out/build/target packages to compile, code=%d out=%q err=%q", code, out, errOut)
	}

	code, out, errOut = execCLI(t, cacheDir, "", "test", projDir)
	if code != 0 || !strings.Contains(out, "PASS app.adapters.out.RepoTest#testOutPackageVisible") {
		t.Fatalf("expected test in adapters.out to run, code=%d out=%q err=%q", code, out, errOut)
	}

	// Flat root directory (no src/main) skips top-level build/out/target/test dirs,
	// while still compiling nested packages named out.
	flatDir := t.TempDir()
	writeJavaFile(t, flatDir, "out/Broken.java", "broken {{{")
	writeJavaFile(t, flatDir, "build/Broken.java", "broken {{{")
	writeJavaFile(t, flatDir, "src/test/Broken.java", "broken {{{")
	writeJavaFile(t, flatDir, "com/demo/adapters/out/Nested.java", `package com.demo.adapters.out;
public class Nested { public static String ok() { return "nested-out-ok"; } }
`)
	writeJavaFile(t, flatDir, "Main.java", `import com.demo.adapters.out.Nested;
public class Main {
    public static void main(String[] args) {
        System.out.println(Nested.ok());
    }
}
`)

	code, out, errOut = execCLI(t, cacheDir, "", "run", flatDir)
	if code != 0 || strings.TrimSpace(out) != "nested-out-ok" {
		t.Fatalf("flat root nested out failed: code=%d out=%q err=%q", code, out, errOut)
	}
}
