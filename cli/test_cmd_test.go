package main

import (
	"archive/zip"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type testJSONReport struct {
	Passed     int     `json:"passed"`
	Failed     int     `json:"failed"`
	DurationMs float64 `json:"duration_ms"`
	Tests      []struct {
		Class      string   `json:"class"`
		Method     string   `json:"method"`
		Status     string   `json:"status"`
		DurationMs float64  `json:"duration_ms"`
		Error      string   `json:"error"`
		Location   string   `json:"location"`
		Stack      []string `json:"stack"`
	} `json:"tests"`
}

func TestCLITestOnlyReadsSrcTest(t *testing.T) {
	cacheDir := t.TempDir()
	projectDir := t.TempDir()

	writeJavaFile(t, projectDir, "ja.toml", "name = \"only-src-test\"\njava = 21\n")
	writeJavaFile(t, projectDir, "src/main/App.java", `package app;

public class App {
    public static int add(int a, int b) {
        return a + b;
    }

    public static void testInMainMustNeverRun() {
        throw new AssertionError("src/main test method should never be discovered");
    }
}
`)
	writeJavaFile(t, projectDir, "src/test/AppTest.java", `package app;

class AppTest {
    void testAdd() {
        assert App.add(2, 3) == 5 : "expected 5";
    }
}
`)

	exitCode, stdout, stderr := execCLI(t, cacheDir, "", "test", projectDir)
	if exitCode != 0 {
		t.Fatalf("expected exit 0, got %d\nstdout=%s\nstderr=%s", exitCode, stdout, stderr)
	}
	if !strings.Contains(stdout, "PASS app.AppTest#testAdd") {
		t.Fatalf("expected AppTest#testAdd pass, got:\n%s", stdout)
	}
	if strings.Contains(stdout, "testInMainMustNeverRun") {
		t.Fatalf("src/main test method must not run, got:\n%s", stdout)
	}
	if !strings.Contains(stdout, "1 passed, 0 failed") {
		t.Fatalf("expected 1 passed summary, got:\n%s", stdout)
	}
}

func TestCLITestPackagePrivateStaticInstanceIsolationAndUnnamedPackage(t *testing.T) {
	cacheDir := t.TempDir()
	projectDir := t.TempDir()

	writeJavaFile(t, projectDir, "src/main/calc/SecretAdder.java", `package calc;

class SecretAdder {
    static int doubleIt(int x) {
        return x * 2;
    }
}
`)
	writeJavaFile(t, projectDir, "src/test/calc/SecretAdderTest.java", `package calc;

import java.io.IOException;

class SecretAdderTest {
    private int counter = 0;

    void testPackagePrivateMainAccess() throws IOException {
        counter++;
        assert counter == 1 : "fresh instance expected";
        assert SecretAdder.doubleIt(21) == 42 : "expected 42";
    }

    void testInstanceIsolation() {
        counter++;
        assert counter == 1 : "instance state leaked across test methods";
    }

    static void testStaticMethod() {
        assert SecretAdder.doubleIt(0) == 0;
    }
}
`)
	// Unnamed package class literally named TestCase checks there is no collision with runner inner types.
	writeJavaFile(t, projectDir, "src/test/TestCase.java", `class TestCase {
    void testUnnamedPackageAndAssertionsEnabled() {
        boolean ea = false;
        assert (ea = true);
        if (!ea) {
            throw new IllegalStateException("assertions must be enabled with -ea");
        }
    }
}
`)

	exitCode, stdout, stderr := execCLI(t, cacheDir, "", "test", projectDir)
	if exitCode != 0 {
		t.Fatalf("expected exit 0, got %d\nstdout=%s\nstderr=%s", exitCode, stdout, stderr)
	}
	for _, expected := range []string{
		"PASS TestCase#testUnnamedPackageAndAssertionsEnabled",
		"PASS calc.SecretAdderTest#testPackagePrivateMainAccess",
		"PASS calc.SecretAdderTest#testInstanceIsolation",
		"PASS calc.SecretAdderTest#testStaticMethod",
		"4 passed, 0 failed",
	} {
		if !strings.Contains(stdout, expected) {
			t.Fatalf("missing %q in output:\n%s", expected, stdout)
		}
	}
}

func TestCLITestFailuresContinueAndJSON(t *testing.T) {
	cacheDir := t.TempDir()
	projectDir := t.TempDir()

	writeJavaFile(t, projectDir, "src/test/MathTest.java", `package demo;

public class MathTest {
    public void testPassFirst() {
        System.out.println("noise that must not break json");
        assert 1 + 1 == 2;
    }

    public void testAssertFails() {
        assert 2 + 2 == 5 : "math is broken";
    }

    public void testThrowsRuntime() {
        throw new IllegalArgumentException("bad input");
    }

    public void testPassLast() {
        assert true;
    }
}
`)

	// Human-readable output continues through all tests and exits 1.
	exitCode, stdout, stderr := execCLI(t, cacheDir, "", "test", projectDir)
	if exitCode != 1 {
		t.Fatalf("expected exit 1, got %d\nstdout=%s\nstderr=%s", exitCode, stdout, stderr)
	}
	for _, expected := range []string{
		"PASS demo.MathTest#testPassFirst",
		"FAIL demo.MathTest#testAssertFails",
		"java.lang.AssertionError: math is broken",
		"MathTest.java:10",
		"FAIL demo.MathTest#testThrowsRuntime",
		"java.lang.IllegalArgumentException: bad input",
		"PASS demo.MathTest#testPassLast",
		"2 passed, 2 failed",
	} {
		if !strings.Contains(stdout, expected) {
			t.Fatalf("missing %q in stdout:\n%s", expected, stdout)
		}
	}
	if strings.Contains(stdout, "__JaTestRunner") || strings.Contains(stdout, "__JaTestBridge") {
		t.Fatalf("internal runner frames should be filtered from stack trace:\n%s", stdout)
	}

	// JSON output remains valid even though testPassFirst writes to System.out.
	exitCode, jsonStdout, stderr := execCLI(t, cacheDir, "", "test", projectDir, "--json")
	if exitCode != 1 {
		t.Fatalf("expected exit 1 for --json, got %d\nstdout=%s\nstderr=%s", exitCode, jsonStdout, stderr)
	}
	var report testJSONReport
	if err := json.Unmarshal([]byte(jsonStdout), &report); err != nil {
		t.Fatalf("invalid json output: %v\nraw=%s", err, jsonStdout)
	}
	if report.Passed != 2 || report.Failed != 2 || len(report.Tests) != 4 {
		t.Fatalf("unexpected summary: %+v", report)
	}
	if report.Tests[1].Status != "fail" || report.Tests[1].Location != "MathTest.java:10" {
		t.Fatalf("unexpected second test entry: %+v", report.Tests[1])
	}
	if !strings.Contains(report.Tests[1].Error, "math is broken") {
		t.Fatalf("unexpected error string: %q", report.Tests[1].Error)
	}
	if !strings.Contains(stderr, "noise that must not break json") {
		t.Fatalf("expected redirected test stdout on stderr in --json mode, got stderr=%q", stderr)
	}
}

func TestCLITestFilterCachingAndTiming(t *testing.T) {
	cacheDir := t.TempDir()
	projectDir := t.TempDir()

	writeJavaFile(t, projectDir, "src/main/Greet.java", `package demo;

public class Greet {
    public static String hi(String who) {
        return "hi " + who;
    }
}
`)
	writeJavaFile(t, projectDir, "src/test/GreetTest.java", `package demo;

class GreetTest {
    void testAlpha() {
        assert Greet.hi("a").equals("hi a");
    }

    void testBeta() {
        assert Greet.hi("b").equals("hi b");
    }
}
`)

	// First run compiles main, test, runner.
	exitCode, stdout, stderr := execCLI(t, cacheDir, "", "test", "--timing", projectDir)
	if exitCode != 0 || !strings.Contains(stdout, "2 passed, 0 failed") {
		t.Fatalf("initial run failed: code=%d out=%q err=%q", exitCode, stdout, stderr)
	}
	if !strings.Contains(stderr, "ja: main ") || !strings.Contains(stderr, "test ") || !strings.Contains(stderr, "runner ") {
		t.Fatalf("expected full timing breakdown, got %q", stderr)
	}

	// Filter by Class#method hits cache for main, test, and runner.
	exitCode, stdout, stderr = execCLI(t, cacheDir, "", "test", projectDir, "--filter", "GreetTest#testAlpha", "--timing")
	if exitCode != 0 {
		t.Fatalf("filtered run failed: code=%d out=%q err=%q", exitCode, stdout, stderr)
	}
	if !strings.Contains(stdout, "PASS demo.GreetTest#testAlpha") || strings.Contains(stdout, "testBeta") {
		t.Fatalf("unexpected filtered output:\n%s", stdout)
	}
	if !strings.Contains(stdout, "1 passed, 0 failed") {
		t.Fatalf("expected 1 passed, got:\n%s", stdout)
	}
	if strings.Count(stderr, "(cached") != 3 {
		t.Fatalf("expected main, test, and runner to all be cached, got %q", stderr)
	}

	// Filter with dot separator also works.
	exitCode, stdout, stderr = execCLI(t, cacheDir, "", "test", "--filter", "GreetTest.testBeta", projectDir)
	if exitCode != 0 || !strings.Contains(stdout, "PASS demo.GreetTest#testBeta") || strings.Contains(stdout, "testAlpha") {
		t.Fatalf("dot filter failed: code=%d out=%q err=%q", exitCode, stdout, stderr)
	}

	// Non-matching filter fails with exit 1 so typos are caught.
	exitCode, _, stderr = execCLI(t, cacheDir, "", "test", "--filter", "DoesNotExist", projectDir)
	if exitCode != 1 || !strings.Contains(stderr, "no tests matched filter") {
		t.Fatalf("expected exit 1 on empty filter match, got code=%d err=%q", exitCode, stderr)
	}

	// Editing only a test body hits cache for main AND runner, recompiling only test.
	writeJavaFile(t, projectDir, "src/test/GreetTest.java", `package demo;

class GreetTest {
    void testAlpha() {
        assert Greet.hi("edited").equals("hi edited");
    }

    void testBeta() {
        assert Greet.hi("b").equals("hi b");
    }
}
`)
	exitCode, stdout, stderr = execCLI(t, cacheDir, "", "test", "--timing", projectDir)
	if exitCode != 0 || !strings.Contains(stdout, "2 passed, 0 failed") {
		t.Fatalf("edited test run failed: code=%d out=%q err=%q", exitCode, stdout, stderr)
	}
	if !strings.Contains(stderr, "main ") || !strings.Contains(stderr, "(cached), test ") {
		t.Fatalf("expected main cached and test recompiled, got %q", stderr)
	}
	if !strings.Contains(stderr, "runner ") || !strings.Contains(stderr, "2 files), run ") || strings.Count(stderr, "(cached") != 2 {
		t.Fatalf("expected main and runner cached while test recompiled, got %q", stderr)
	}

	// Editing src/main invalidates both main and test.
	writeJavaFile(t, projectDir, "src/main/Greet.java", `package demo;

public class Greet {
    public static String hi(String who) {
        return "hello " + who;
    }
}
`)
	exitCode, stdout, stderr = execCLI(t, cacheDir, "", "test", projectDir)
	if exitCode != 1 || !strings.Contains(stdout, "0 passed, 2 failed") {
		t.Fatalf("expected both tests to fail after src/main change: code=%d out=%q err=%q", exitCode, stdout, stderr)
	}
}

func TestCLITestNoTestsAndTestOnlyProject(t *testing.T) {
	cacheDir := t.TempDir()
	noTestsDir := t.TempDir()

	writeJavaFile(t, noTestsDir, "src/main/Main.java", `public class Main {
    public static void testMainIgnored() {}
    public static void main(String[] args) {}
}
`)

	exitCode, stdout, stderr := execCLI(t, cacheDir, "", "test", noTestsDir)
	if exitCode != 0 || !strings.Contains(stdout, "no tests found in src/test") {
		t.Fatalf("expected clean no-tests message, code=%d out=%q err=%q", exitCode, stdout, stderr)
	}

	exitCode, jsonStdout, stderr := execCLI(t, cacheDir, "", "test", "--json", noTestsDir)
	if exitCode != 0 {
		t.Fatalf("expected exit 0 for --json with no tests, code=%d err=%q", exitCode, stderr)
	}
	var emptyReport testJSONReport
	if err := json.Unmarshal([]byte(jsonStdout), &emptyReport); err != nil {
		t.Fatalf("invalid empty json: %v\nraw=%s", err, jsonStdout)
	}
	if emptyReport.Passed != 0 || emptyReport.Failed != 0 || len(emptyReport.Tests) != 0 {
		t.Fatalf("unexpected empty report: %+v", emptyReport)
	}

	// Test-only project without src/main works cleanly.
	testOnlyDir := t.TempDir()
	writeJavaFile(t, testOnlyDir, "src/test/StandaloneTest.java", `class StandaloneTest {
    void testStandalone() {
        assert "ja".length() == 2;
    }
}
`)
	exitCode, stdout, stderr = execCLI(t, cacheDir, "", "test", testOnlyDir)
	if exitCode != 0 || !strings.Contains(stdout, "PASS StandaloneTest#testStandalone") || !strings.Contains(stdout, "1 passed, 0 failed") {
		t.Fatalf("test-only project failed: code=%d out=%q err=%q", exitCode, stdout, stderr)
	}
}

func TestCLITestWithLocalDependency(t *testing.T) {
	cacheDir := t.TempDir()
	root := t.TempDir()
	libDir := root + "/mylib"
	appDir := root + "/myapp"

	writeJavaFile(t, libDir, "ja.toml", "name = \"mylib\"\njava = 21\n")
	writeJavaFile(t, libDir, "src/main/mylib/Strings.java", `package mylib;

public class Strings {
    public static String shout(String s) {
        return s.toUpperCase() + "!";
    }
}
`)

	writeJavaFile(t, appDir, "ja.toml", "name = \"myapp\"\njava = 21\n\n[dependencies]\nmylib = \"../mylib\"\n")
	writeJavaFile(t, appDir, "src/main/app/Banner.java", `package app;

import mylib.Strings;

public class Banner {
    public static String render(String name) {
        return Strings.shout("hi " + name);
    }
}
`)
	writeJavaFile(t, appDir, "src/test/app/BannerTest.java", `package app;

import mylib.Strings;

class BannerTest {
    void testBannerUsesDep() {
        assert Banner.render("ja").equals("HI JA!");
        assert Strings.shout("ok").equals("OK!");
    }
}
`)

	exitCode, stdout, stderr := execCLI(t, cacheDir, "", "test", "--timing", appDir)
	if exitCode != 0 || !strings.Contains(stdout, "1 passed, 0 failed") {
		t.Fatalf("dependency test failed: code=%d out=%q err=%q", exitCode, stdout, stderr)
	}
	if !strings.Contains(stderr, "deps ") {
		t.Fatalf("expected deps in timing line, got %q", stderr)
	}
}

func TestCLITestOnlyDependencyAndExclusionFromFatJar(t *testing.T) {
	cacheDir := t.TempDir()
	root := t.TempDir()
	helperDir := filepath.Join(root, "testutil")
	appDir := filepath.Join(root, "myapp")

	writeJavaFile(t, helperDir, "ja.toml", "name = \"testutil\"\njava = 21\n")
	writeJavaFile(t, helperDir, "src/main/testutil/Check.java", `package testutil;

public final class Check {
    public static void equal(Object expected, Object actual) {
        if (!java.util.Objects.equals(expected, actual)) {
            throw new AssertionError("expected " + expected + ", got " + actual);
        }
    }
}
`)

	writeJavaFile(t, appDir, "ja.toml", "name = \"myapp\"\njava = 21\nmain = \"app.Main\"\n")
	writeJavaFile(t, appDir, "src/main/app/Main.java", `package app;

public class Main {
    public static String greet() { return "prod"; }
    public static void main(String[] args) { System.out.println(greet()); }
}
`)
	writeJavaFile(t, appDir, "src/test/app/MainTest.java", `package app;

import testutil.Check;

class MainTest {
    void testUsesTestOnlyDep() {
        Check.equal("prod", Main.greet());
    }
}
`)

	originalWorkDir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(appDir); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chdir(originalWorkDir) }()

	// ja add --test ../testutil adds under [test.dependencies].
	exitCode, stdout, stderr := execCLI(t, cacheDir, "", "add", "--test", "../testutil")
	if exitCode != 0 || !strings.Contains(stdout, "added test testutil") {
		t.Fatalf("ja add --test failed: code=%d out=%q err=%q", exitCode, stdout, stderr)
	}
	tomlRaw, err := os.ReadFile(filepath.Join(appDir, "ja.toml"))
	if err != nil || !strings.Contains(string(tomlRaw), "[test.dependencies]") {
		t.Fatalf("expected [test.dependencies] in ja.toml, err=%v raw=%s", err, string(tomlRaw))
	}

	// ja test compiles and runs using testutil.
	exitCode, stdout, stderr = execCLI(t, cacheDir, "", "test")
	if exitCode != 0 || !strings.Contains(stdout, "PASS app.MainTest#testUsesTestOnlyDep") {
		t.Fatalf("ja test with test.dependencies failed: code=%d out=%q err=%q", exitCode, stdout, stderr)
	}

	// ja deps lists test-dir kind.
	exitCode, depsStdout, stderr := execCLI(t, cacheDir, "", "deps")
	if exitCode != 0 || !strings.Contains(depsStdout, "test-dir") || !strings.Contains(depsStdout, "testutil") {
		t.Fatalf("unexpected ja deps output: code=%d out=%q err=%q", exitCode, depsStdout, stderr)
	}

	// ja build must NOT include testutil classes in production fat JAR.
	fatJar := filepath.Join(appDir, "myapp.jar")
	exitCode, _, stderr = execCLI(t, cacheDir, "", "build", "-o", fatJar)
	if exitCode != 0 {
		t.Fatalf("ja build failed: code=%d err=%q", exitCode, stderr)
	}
	zipReader, err := zip.OpenReader(fatJar)
	if err != nil {
		t.Fatal(err)
	}
	defer zipReader.Close()
	for _, entry := range zipReader.File {
		if strings.HasPrefix(entry.Name, "testutil/") {
			t.Fatalf("test-only dependency leaked into fat JAR: %s", entry.Name)
		}
	}

	// Production src/main must NOT be able to import test-only dependency.
	writeJavaFile(t, appDir, "src/main/app/Bad.java", `package app;
import testutil.Check;
public class Bad { static void x() { Check.equal(1, 1); } }
`)
	exitCode, _, stderr = execCLI(t, cacheDir, "", "build")
	if exitCode == 0 {
		t.Fatalf("expected src/main compile error when importing test-only dependency")
	}
}
