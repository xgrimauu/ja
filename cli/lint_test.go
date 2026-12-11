package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLintWorkerProtocolAndNoDaemonFallback(t *testing.T) {
	req := encodeLintRequest([]string{"-encoding", "UTF-8"}, []string{"unused-import", "wildcard-import"}, []string{"/tmp/App.java"})
	if !strings.HasPrefix(req, "LINT 2 ") || !strings.HasSuffix(req, "\n") {
		t.Fatalf("unexpected encoded lint request: %q", req)
	}

	cacheDir := t.TempDir()
	workDir := t.TempDir()
	src := writeJavaFile(t, workDir, "NoDaemon.java", `import java.util.*;
import java.io.File;
public class NoDaemon {
    public static List raw() { return List.of("a"); }
}
`)
	code, out, errOut := execCLI(t, cacheDir, "", "lint", "--no-daemon", "--file", src)
	if code != 1 {
		t.Fatalf("expected exit 1 on --no-daemon lint, code=%d out=%q err=%q", code, out, errOut)
	}
	for _, want := range []string{"[rawtypes]", "[unused-import]", "[wildcard-import]"} {
		if !strings.Contains(out, want) {
			t.Fatalf("expected %s in --no-daemon lint output, got:\n%s", want, out)
		}
	}
}

func TestCLILintProjectAndSingleFile(t *testing.T) {
	cacheDir := t.TempDir()
	projDir := filepath.Join(t.TempDir(), "lintproj")
	if err := os.MkdirAll(projDir, 0o755); err != nil {
		t.Fatal(err)
	}
	chdirTemp(t, projDir)

	if err := saveManifest(projDir, &Manifest{Org: "com.xavi", Name: "lintproj", Java: 21, Main: "Main"}); err != nil {
		t.Fatal(err)
	}

	// Clean project passes with exit 0 and empty output.
	writeJavaFile(t, projDir, "src/main/util/Helper.java", `package util;
public final class Helper {
    public static String greet() { return "ok"; }
}
`)
	writeJavaFile(t, projDir, "src/main/Main.java", `import util.Helper;
public class Main {
    public static void main(String[] args) {
        System.out.println(Helper.greet());
    }
}
`)

	code, out, errOut := execCLI(t, cacheDir, "", "lint", "--timing")
	if code != 0 || out != "" {
		t.Fatalf("expected clean lint exit 0, code=%d out=%q err=%q", code, out, errOut)
	}
	if !strings.Contains(errOut, "0 findings") {
		t.Fatalf("expected timing summary on stderr, got %q", errOut)
	}

	code, out, errOut = execCLI(t, cacheDir, "", "lint", "--json")
	if code != 0 || strings.TrimSpace(out) != "[]" {
		t.Fatalf("expected empty JSON array on clean lint, code=%d out=%q err=%q", code, out, errOut)
	}

	// Introduce warnings in BOTH Helper.java (rawtypes) and Main.java (unchecked + rawtypes).
	writeJavaFile(t, projDir, "src/main/util/Helper.java", `package util;
import java.util.List;
public final class Helper {
    public static List rawList() { return List.of("a"); }
}
`)
	writeJavaFile(t, projDir, "src/main/Main.java", `import util.Helper;
import java.util.List;
public class Main {
    public static void main(String[] args) {
        List<String> items = (List<String>) Helper.rawList();
        System.out.println(items);
    }
}
`)

	// Whole project lint reports warnings in both files.
	code, out, errOut = execCLI(t, cacheDir, "", "lint")
	if code != 1 {
		t.Fatalf("expected exit 1 with lint warnings, got %d; out=%q err=%q", code, out, errOut)
	}
	if !strings.Contains(out, "src/main/util/Helper.java") || !strings.Contains(out, "src/main/Main.java") {
		t.Fatalf("expected warnings from both files, got:\n%s", out)
	}
	if !strings.Contains(out, "[rawtypes]") || !strings.Contains(out, "[unchecked]") {
		t.Fatalf("expected [rawtypes] and [unchecked] rules, got:\n%s", out)
	}

	// Single-file lint inside multi-file project resolves Helper.java but reports ONLY Main.java warnings.
	code, out, errOut = execCLI(t, cacheDir, "", "lint", "--file", "src/main/Main.java", "--json")
	if code != 1 {
		t.Fatalf("expected exit 1 for --file Main.java, code=%d out=%q err=%q", code, out, errOut)
	}
	var findings []LintDiagnostic
	if err := json.Unmarshal([]byte(out), &findings); err != nil {
		t.Fatalf("invalid json output: %v\n%s", err, out)
	}
	if len(findings) == 0 {
		t.Fatalf("expected at least 1 finding in Main.java")
	}
	for _, f := range findings {
		if f.File != "src/main/Main.java" {
			t.Fatalf("expected only Main.java findings with --file, got %+v", f)
		}
		if f.Rule != "unchecked" {
			t.Fatalf("expected unchecked rule in Main.java, got %+v", f)
		}
	}

	// Setting rawtypes and unchecked to "warn" exits 0 without --strict and exits 1 with --strict.
	if err := saveManifest(projDir, &Manifest{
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
	code, out, errOut = execCLI(t, cacheDir, "", "lint")
	if code != 0 || !strings.Contains(out, "[rawtypes]") || !strings.Contains(out, "[unchecked]") {
		t.Fatalf("expected warn-only rules to print and exit 0, code=%d out=%q err=%q", code, out, errOut)
	}
	code, _, _ = execCLI(t, cacheDir, "", "lint", "--strict")
	if code != 1 {
		t.Fatalf("expected --strict to exit 1 on warn rules, got %d", code)
	}

	// Setting rawtypes and unchecked to "off" in ja.toml suppresses them completely.
	if err := saveManifest(projDir, &Manifest{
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
	code, out, errOut = execCLI(t, cacheDir, "", "lint")
	if code != 0 || out != "" {
		t.Fatalf("expected off lint rules to pass, code=%d out=%q err=%q", code, out, errOut)
	}
}

func TestCLILintStandaloneFileAndCompileError(t *testing.T) {
	cacheDir := t.TempDir()
	workDir := t.TempDir()

	warnFile := writeJavaFile(t, workDir, "Fallthrough.java", `public class Fallthrough {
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
	code, out, errOut := execCLI(t, cacheDir, "", "lint", "--file", warnFile)
	if code != 1 || !strings.Contains(out, "[fallthrough]") {
		t.Fatalf("expected [fallthrough] warning, code=%d out=%q err=%q", code, out, errOut)
	}

	badFile := writeJavaFile(t, workDir, "Broken.java", "public class Broken { int x = ; }\n")
	code, out, errOut = execCLI(t, cacheDir, "", "lint", "--file", badFile)
	if code != 1 || !strings.Contains(out, "error [compile]") {
		t.Fatalf("expected compile error diagnostic, code=%d out=%q err=%q", code, out, errOut)
	}
}

func TestCLILintUnusedImports(t *testing.T) {
	cacheDir := t.TempDir()
	projDir := filepath.Join(t.TempDir(), "impproj")
	if err := os.MkdirAll(projDir, 0o755); err != nil {
		t.Fatal(err)
	}
	chdirTemp(t, projDir)

	if err := saveManifest(projDir, &Manifest{Org: "com.xavi", Name: "impproj", Java: 21, Main: "Main"}); err != nil {
		t.Fatal(err)
	}

	// HashMap appears only inside a comment and a string literal -> MUST be flagged unused.
	// Duration is referenced in Javadoc @link -> MUST NOT be flagged unused.
	// List is used normally; second List import -> flagged duplicate.
	writeJavaFile(t, projDir, "src/main/Main.java", `import java.time.Duration;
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

	code, out, errOut := execCLI(t, cacheDir, "", "lint")
	if code != 1 {
		t.Fatalf("expected exit 1 on unused import, code=%d out=%q err=%q", code, out, errOut)
	}
	if !strings.Contains(out, "src/main/Main.java:2:1 warning [unused-import] unused import: java.util.HashMap") {
		t.Fatalf("expected unused HashMap finding, got:\n%s", out)
	}
	if !strings.Contains(out, "src/main/Main.java:4:1 warning [unused-import] duplicate import: java.util.List") {
		t.Fatalf("expected duplicate List finding, got:\n%s", out)
	}
	if strings.Contains(out, "Duration") {
		t.Fatalf("Javadoc @link Duration should not be flagged unused, got:\n%s", out)
	}

	// Disabling unused-import in ja.toml suppresses it cleanly.
	if err := saveManifest(projDir, &Manifest{
		Org:  "com.xavi",
		Name: "impproj",
		Java: 21,
		Main: "Main",
		Lint: map[string]any{"unused-import": "off"},
	}); err != nil {
		t.Fatal(err)
	}
	code, out, errOut = execCLI(t, cacheDir, "", "lint")
	if code != 0 || out != "" {
		t.Fatalf("expected disabled unused-import to pass, code=%d out=%q err=%q", code, out, errOut)
	}
}

func TestCLILintWildcardImports(t *testing.T) {
	cacheDir := t.TempDir()
	projDir := filepath.Join(t.TempDir(), "wildproj")
	if err := os.MkdirAll(projDir, 0o755); err != nil {
		t.Fatal(err)
	}
	chdirTemp(t, projDir)

	if err := saveManifest(projDir, &Manifest{Org: "com.xavi", Name: "wildproj", Java: 21, Main: "Main"}); err != nil {
		t.Fatal(err)
	}

	writeJavaFile(t, projDir, "src/main/Main.java", `import java.util.*;
import static java.lang.Math.*;

public class Main {
    // import java.io.*; in comment must be ignored
    public static void main(String[] args) {
        String s = "import java.net.*;";
        System.out.println(List.of(abs(-1), s));
    }
}
`)

	code, out, errOut := execCLI(t, cacheDir, "", "lint")
	if code != 1 {
		t.Fatalf("expected exit 1 on wildcard imports, code=%d out=%q err=%q", code, out, errOut)
	}
	if !strings.Contains(out, "src/main/Main.java:1:1 warning [wildcard-import] wildcard import: java.util.*") {
		t.Fatalf("expected java.util.* warning, got:\n%s", out)
	}
	if !strings.Contains(out, "src/main/Main.java:2:1 warning [wildcard-import] wildcard import: java.lang.Math.*") {
		t.Fatalf("expected java.lang.Math.* warning, got:\n%s", out)
	}
	if strings.Contains(out, "java.io") || strings.Contains(out, "java.net") {
		t.Fatalf("comments or strings should not trigger wildcard-import, got:\n%s", out)
	}

	// Allowing wildcard imports in ja.toml via wildcard-import = "off" passes cleanly.
	if err := saveManifest(projDir, &Manifest{
		Org:  "com.xavi",
		Name: "wildproj",
		Java: 21,
		Main: "Main",
		Lint: map[string]any{"wildcard-import": "off"},
	}); err != nil {
		t.Fatal(err)
	}
	code, out, errOut = execCLI(t, cacheDir, "", "lint")
	if code != 0 || out != "" {
		t.Fatalf("expected disabled wildcard-import to pass cleanly, code=%d out=%q err=%q", code, out, errOut)
	}
}
