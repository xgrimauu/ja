package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLintWorkerProtocolAndNoDaemonFallback(t *testing.T) {
	request := encodeLintRequest([]string{"-encoding", "UTF-8"}, []string{"unused-import", "wildcard-import"}, []string{"/tmp/App.java"})
	if !strings.HasPrefix(request, "LINT 2 ") || !strings.HasSuffix(request, "\n") {
		t.Fatalf("unexpected encoded lint request: %q", request)
	}

	cacheDir := t.TempDir()
	workDir := t.TempDir()
	sourceFile := writeJavaFile(t, workDir, "NoDaemon.java", `import java.util.*;
import java.io.File;
public class NoDaemon {
    public static List raw() { return List.of("a"); }
}
`)
	exitCode, stdout, stderr := execCLI(t, cacheDir, "", "lint", "--no-daemon", "--file", sourceFile)
	if exitCode != 1 {
		t.Fatalf("expected exit 1 on --no-daemon lint, code=%d out=%q err=%q", exitCode, stdout, stderr)
	}
	for _, expected := range []string{"[rawtypes]", "[unused-import]", "[wildcard-import]"} {
		if !strings.Contains(stdout, expected) {
			t.Fatalf("expected %s in --no-daemon lint output, got:\n%s", expected, stdout)
		}
	}
}

func TestCLILintProjectAndSingleFile(t *testing.T) {
	cacheDir := t.TempDir()
	projectDir := filepath.Join(t.TempDir(), "lintproj")
	if err := os.MkdirAll(projectDir, 0o755); err != nil {
		t.Fatal(err)
	}
	chdirTemp(t, projectDir)

	if err := saveManifest(projectDir, &Manifest{Org: "com.xavi", Name: "lintproj", Java: 21, Main: "Main"}); err != nil {
		t.Fatal(err)
	}

	// Clean project passes with exit 0 and empty output.
	writeJavaFile(t, projectDir, "src/main/util/Helper.java", `package util;
public final class Helper {
    public static String greet() { return "ok"; }
}
`)
	writeJavaFile(t, projectDir, "src/main/Main.java", `import util.Helper;
public class Main {
    public static void main(String[] args) {
        System.out.println(Helper.greet());
    }
}
`)

	exitCode, stdout, stderr := execCLI(t, cacheDir, "", "lint", "--timing")
	if exitCode != 0 || stdout != "" {
		t.Fatalf("expected clean lint exit 0, code=%d out=%q err=%q", exitCode, stdout, stderr)
	}
	if !strings.Contains(stderr, "0 findings") {
		t.Fatalf("expected timing summary on stderr, got %q", stderr)
	}

	exitCode, stdout, stderr = execCLI(t, cacheDir, "", "lint", "--json")
	if exitCode != 0 || strings.TrimSpace(stdout) != "[]" {
		t.Fatalf("expected empty JSON array on clean lint, code=%d out=%q err=%q", exitCode, stdout, stderr)
	}

	// Introduce warnings in BOTH Helper.java (rawtypes) and Main.java (unchecked + rawtypes).
	writeJavaFile(t, projectDir, "src/main/util/Helper.java", `package util;
import java.util.List;
public final class Helper {
    public static List rawList() { return List.of("a"); }
}
`)
	writeJavaFile(t, projectDir, "src/main/Main.java", `import util.Helper;
import java.util.List;
public class Main {
    public static void main(String[] args) {
        List<String> items = (List<String>) Helper.rawList();
        System.out.println(items);
    }
}
`)

	// Whole project lint reports warnings in both files.
	exitCode, stdout, stderr = execCLI(t, cacheDir, "", "lint")
	if exitCode != 1 {
		t.Fatalf("expected exit 1 with lint warnings, got %d; out=%q err=%q", exitCode, stdout, stderr)
	}
	if !strings.Contains(stdout, "src/main/util/Helper.java") || !strings.Contains(stdout, "src/main/Main.java") {
		t.Fatalf("expected warnings from both files, got:\n%s", stdout)
	}
	if !strings.Contains(stdout, "[rawtypes]") || !strings.Contains(stdout, "[unchecked]") {
		t.Fatalf("expected [rawtypes] and [unchecked] rules, got:\n%s", stdout)
	}

	// Single-file lint inside multi-file project resolves Helper.java but reports ONLY Main.java warnings.
	exitCode, stdout, stderr = execCLI(t, cacheDir, "", "lint", "--file", "src/main/Main.java", "--json")
	if exitCode != 1 {
		t.Fatalf("expected exit 1 for --file Main.java, code=%d out=%q err=%q", exitCode, stdout, stderr)
	}
	var findings []LintDiagnostic
	if err := json.Unmarshal([]byte(stdout), &findings); err != nil {
		t.Fatalf("invalid json output: %v\n%s", err, stdout)
	}
	if len(findings) == 0 {
		t.Fatalf("expected at least 1 finding in Main.java")
	}
	for _, finding := range findings {
		if finding.File != "src/main/Main.java" {
			t.Fatalf("expected only Main.java findings with --file, got %+v", finding)
		}
		if finding.Rule != "unchecked" {
			t.Fatalf("expected unchecked rule in Main.java, got %+v", finding)
		}
	}

	// Setting rawtypes and unchecked to "warn" exits 0 without --strict and exits 1 with --strict.
	if err := saveManifest(projectDir, &Manifest{
		Org:  "com.xavi",
		Name: "lintproj",
		Java: 21,
		Main: "Main",
		Lint: map[string]any{
			"rawtypes":  "warn",
			"unchecked": map[string]any{"level": "warn"},
		},
	}); err != nil {
		t.Fatal(err)
	}
	exitCode, stdout, stderr = execCLI(t, cacheDir, "", "lint")
	if exitCode != 0 || !strings.Contains(stdout, "[rawtypes]") || !strings.Contains(stdout, "[unchecked]") {
		t.Fatalf("expected warn-only rules to print and exit 0, code=%d out=%q err=%q", exitCode, stdout, stderr)
	}
	exitCode, _, _ = execCLI(t, cacheDir, "", "lint", "--strict")
	if exitCode != 1 {
		t.Fatalf("expected --strict to exit 1 on warn rules, got %d", exitCode)
	}

	// Setting rawtypes and unchecked to "off" in ja.toml suppresses them completely.
	if err := saveManifest(projectDir, &Manifest{
		Org:  "com.xavi",
		Name: "lintproj",
		Java: 21,
		Main: "Main",
		Lint: map[string]any{
			"rawtypes":  "off",
			"unchecked": "off",
		},
	}); err != nil {
		t.Fatal(err)
	}
	exitCode, stdout, stderr = execCLI(t, cacheDir, "", "lint")
	if exitCode != 0 || stdout != "" {
		t.Fatalf("expected off lint rules to pass, code=%d out=%q err=%q", exitCode, stdout, stderr)
	}
}

func TestCLILintStandaloneFileAndCompileError(t *testing.T) {
	cacheDir := t.TempDir()
	workDir := t.TempDir()

	warningFile := writeJavaFile(t, workDir, "Fallthrough.java", `public class Fallthrough {
    static int f(int x) {
        int r = 0;
        switch (x) {
            case 1:
                r = 1;
            case 2:
                r = 2;
                break;
        }
        return r;
    }
}
`)
	exitCode, stdout, stderr := execCLI(t, cacheDir, "", "lint", "--file", warningFile)
	if exitCode != 1 || !strings.Contains(stdout, "[fallthrough]") {
		t.Fatalf("expected [fallthrough] warning, code=%d out=%q err=%q", exitCode, stdout, stderr)
	}

	brokenFile := writeJavaFile(t, workDir, "Broken.java", "public class Broken { int x = ; }\n")
	exitCode, stdout, stderr = execCLI(t, cacheDir, "", "lint", "--file", brokenFile)
	if exitCode != 1 || !strings.Contains(stdout, "error [compile]") {
		t.Fatalf("expected compile error diagnostic, code=%d out=%q err=%q", exitCode, stdout, stderr)
	}
}

func TestCLILintUnusedImports(t *testing.T) {
	cacheDir := t.TempDir()
	projectDir := filepath.Join(t.TempDir(), "impproj")
	if err := os.MkdirAll(projectDir, 0o755); err != nil {
		t.Fatal(err)
	}
	chdirTemp(t, projectDir)

	if err := saveManifest(projectDir, &Manifest{Org: "com.xavi", Name: "impproj", Java: 21, Main: "Main"}); err != nil {
		t.Fatal(err)
	}

	// HashMap appears only inside a comment and a string literal -> MUST be flagged unused.
	// Duration is referenced in Javadoc @link -> MUST NOT be flagged unused.
	// List is used normally; second List import -> flagged duplicate.
	writeJavaFile(t, projectDir, "src/main/Main.java", `import java.time.Duration;
import java.util.HashMap;
import java.util.List;
import java.util.List;

/** Uses {@link Duration} in docs. */
public class Main {
    // HashMap in comment should not count as usage
    public static void main(String[] args) {
        List<String> items = List.of("HashMap");
        System.out.println(items);
    }
}
`)

	exitCode, stdout, stderr := execCLI(t, cacheDir, "", "lint")
	if exitCode != 1 {
		t.Fatalf("expected exit 1 on unused import, code=%d out=%q err=%q", exitCode, stdout, stderr)
	}
	if !strings.Contains(stdout, "src/main/Main.java:2:1 warning [unused-import] unused import: java.util.HashMap") {
		t.Fatalf("expected unused HashMap finding, got:\n%s", stdout)
	}
	if !strings.Contains(stdout, "src/main/Main.java:4:1 warning [unused-import] duplicate import: java.util.List") {
		t.Fatalf("expected duplicate List finding, got:\n%s", stdout)
	}
	if strings.Contains(stdout, "Duration") {
		t.Fatalf("Javadoc @link Duration should not be flagged unused, got:\n%s", stdout)
	}

	// Disabling unused-import in ja.toml suppresses it cleanly.
	if err := saveManifest(projectDir, &Manifest{
		Org:  "com.xavi",
		Name: "impproj",
		Java: 21,
		Main: "Main",
		Lint: map[string]any{"unused-import": "off"},
	}); err != nil {
		t.Fatal(err)
	}
	exitCode, stdout, stderr = execCLI(t, cacheDir, "", "lint")
	if exitCode != 0 || stdout != "" {
		t.Fatalf("expected disabled unused-import to pass, code=%d out=%q err=%q", exitCode, stdout, stderr)
	}
}

func TestCLILintWildcardImports(t *testing.T) {
	cacheDir := t.TempDir()
	projectDir := filepath.Join(t.TempDir(), "wildproj")
	if err := os.MkdirAll(projectDir, 0o755); err != nil {
		t.Fatal(err)
	}
	chdirTemp(t, projectDir)

	if err := saveManifest(projectDir, &Manifest{Org: "com.xavi", Name: "wildproj", Java: 21, Main: "Main"}); err != nil {
		t.Fatal(err)
	}

	writeJavaFile(t, projectDir, "src/main/Main.java", `import java.util.*;
import static java.lang.Math.*;

public class Main {
    // import java.io.*; in comment must be ignored
    public static void main(String[] args) {
        String s = "import java.net.*;";
        System.out.println(List.of(abs(-1), s));
    }
}
`)

	exitCode, stdout, stderr := execCLI(t, cacheDir, "", "lint")
	if exitCode != 1 {
		t.Fatalf("expected exit 1 on wildcard imports, code=%d out=%q err=%q", exitCode, stdout, stderr)
	}
	if !strings.Contains(stdout, "src/main/Main.java:1:1 warning [wildcard-import] wildcard import: java.util.*") {
		t.Fatalf("expected java.util.* warning, got:\n%s", stdout)
	}
	if !strings.Contains(stdout, "src/main/Main.java:2:1 warning [wildcard-import] wildcard import: java.lang.Math.*") {
		t.Fatalf("expected java.lang.Math.* warning, got:\n%s", stdout)
	}
	if strings.Contains(stdout, "java.io") || strings.Contains(stdout, "java.net") {
		t.Fatalf("comments or strings should not trigger wildcard-import, got:\n%s", stdout)
	}

	// Allowing wildcard imports in ja.toml via wildcard-import = "off" passes cleanly.
	if err := saveManifest(projectDir, &Manifest{
		Org:  "com.xavi",
		Name: "wildproj",
		Java: 21,
		Main: "Main",
		Lint: map[string]any{"wildcard-import": "off"},
	}); err != nil {
		t.Fatal(err)
	}
	exitCode, stdout, stderr = execCLI(t, cacheDir, "", "lint")
	if exitCode != 0 || stdout != "" {
		t.Fatalf("expected disabled wildcard-import to pass cleanly, code=%d out=%q err=%q", exitCode, stdout, stderr)
	}
}
