package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func compileFixture(t *testing.T, jdk JDK, fileName, source string, extraArgs ...string) string {
	t.Helper()
	tempDir := t.TempDir()
	sourcePath := filepath.Join(tempDir, fileName)
	outputDir := filepath.Join(tempDir, "classes")
	if err := os.MkdirAll(outputDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(sourcePath, []byte(source), 0o644); err != nil {
		t.Fatal(err)
	}
	args := append([]string{"-d", outputDir, "-encoding", "UTF-8"}, extraArgs...)
	args = append(args, sourcePath)
	output, err := exec.Command(jdk.Javac, args...).CombinedOutput()
	if err != nil {
		t.Fatalf("javac failed: %v\n%s", err, output)
	}
	return outputDir
}

func TestFindMainClassesComplexBytecode(t *testing.T) {
	jdk, err := detectJDK(t.TempDir())
	if err != nil {
		t.Fatalf("detectJDK: %v", err)
	}

	// Exercises packages, records, lambdas (invokedynamic), long/double constant pool
	// 2-slot entries, helper classes, inner classes, and private main ignored.
	source := `package com.example.demo;

import java.util.List;

record Point(long x, double y) {}

class Helper {
    private static void main(String[] args) {}
    static String render(Point p) { return p.x() + ":" + p.y(); }
}

public class App {
    static class Nested {}
    public static void main(String[] args) {
        var list = List.of(new Point(100000000000L, 3.1415926535));
        list.stream().map(Helper::render).forEach(System.out::println);
    }
}
`
	classesDir := compileFixture(t, jdk, "App.java", source)
	candidates, err := findMainClasses(classesDir)
	if err != nil {
		t.Fatalf("findMainClasses: %v", err)
	}
	if len(candidates) != 1 {
		t.Fatalf("expected 1 candidate, got %+v", candidates)
	}
	if candidates[0].ClassName != "com.example.demo.App" {
		t.Fatalf("expected com.example.demo.App, got %q", candidates[0].ClassName)
	}
	if candidates[0].Rank != 4 {
		t.Fatalf("expected classic main rank 4, got %d", candidates[0].Rank)
	}
}

func TestFindMainClassesNonPublicAndFilenameMismatch(t *testing.T) {
	jdk, err := detectJDK(t.TempDir())
	if err != nil {
		t.Fatalf("detectJDK: %v", err)
	}

	source := `class Runner {
    public static void main(String[] args) {
        System.out.println("ok");
    }
}
`
	classesDir := compileFixture(t, jdk, "script.java", source)
	candidates, err := findMainClasses(classesDir)
	if err != nil {
		t.Fatalf("findMainClasses: %v", err)
	}
	mainClass, err := selectMainClass(candidates, "script.java", "")
	if err != nil {
		t.Fatalf("selectMainClass: %v", err)
	}
	if mainClass != "Runner" {
		t.Fatalf("expected Runner, got %q", mainClass)
	}
}

func TestSelectMainClassDisambiguation(t *testing.T) {
	candidates := []MainCandidate{
		{ClassName: "com.acme.Alpha", SimpleName: "Alpha", Rank: 4},
		{ClassName: "com.acme.Beta", SimpleName: "Beta", Rank: 4},
	}

	// Filename matches Beta -> selects Beta automatically.
	got, err := selectMainClass(candidates, "Beta.java", "")
	if err != nil {
		t.Fatalf("expected filename match to succeed, got %v", err)
	}
	if got != "com.acme.Beta" {
		t.Fatalf("expected com.acme.Beta, got %q", got)
	}

	// Filename matches neither -> ambiguous error.
	if _, err := selectMainClass(candidates, "Other.java", ""); err == nil || !strings.Contains(err.Error(), "multiple main classes") {
		t.Fatalf("expected ambiguity error, got %v", err)
	}

	// Explicit --main with simple name resolves to qualified class name.
	got, err = selectMainClass(candidates, "Other.java", "Alpha")
	if err != nil {
		t.Fatalf("explicit simple name failed: %v", err)
	}
	if got != "com.acme.Alpha" {
		t.Fatalf("expected com.acme.Alpha, got %q", got)
	}

	// Empty candidates returns clear error.
	if _, err := selectMainClass(nil, "Lib.java", ""); err == nil || !strings.Contains(err.Error(), "no main method") {
		t.Fatalf("expected no main method error, got %v", err)
	}
}

func TestParseClassFileErrors(t *testing.T) {
	if _, err := parseClassFile([]byte{0x00, 0x01}); err == nil {
		t.Fatal("expected error for truncated file")
	}
	if _, err := parseClassFile([]byte{0xDE, 0xAD, 0xBE, 0xEF, 0, 0, 0, 65}); err == nil {
		t.Fatal("expected error for invalid magic")
	}
}

func TestFindTestMethodsDiscoveryRules(t *testing.T) {
	jdk, err := detectJDK(t.TempDir())
	if err != nil {
		t.Fatalf("detectJDK: %v", err)
	}

	source := `package demo.math;

interface IgnoredInterface {
    default void testDefault() {}
}

abstract class IgnoredAbstract {
    void testAbstract() {}
}

class NoDefaultCtor {
    NoDefaultCtor(int x) {}
    void testInstanceSkipped() {}
    static void testStaticAllowed() {}
}

class SampleTest {
    void testOne() {}
    public static void testTwo() {}
    protected void testThree() {}
    private void testPrivateIgnored() {}
    void testWithParamIgnored(int x) {}
    int testNonVoidIgnored() { return 1; }
    void helperNotATest() {}

    static class NestedIgnored {
        void testNestedIgnored() {}
    }
}
`
	classesDir := compileFixture(t, jdk, "SampleTest.java", source)
	methods, err := findTestMethods(classesDir)
	if err != nil {
		t.Fatalf("findTestMethods: %v", err)
	}

	got := make([]string, len(methods))
	for i, method := range methods {
		kind := "instance"
		if method.IsStatic {
			kind = "static"
		}
		got[i] = method.ClassName + "#" + method.MethodName + ":" + kind
	}

	want := []string{
		"demo.math.NoDefaultCtor#testStaticAllowed:static",
		"demo.math.SampleTest#testOne:instance",
		"demo.math.SampleTest#testTwo:static",
		"demo.math.SampleTest#testThree:instance",
	}
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("index %d: got %q, want %q (all=%v)", i, got[i], want[i], got)
		}
	}
}
