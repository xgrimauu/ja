package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestIncrementalMethodBodyEditCompilesOnlyOneFile(t *testing.T) {
	cacheDir := t.TempDir()
	jdk, err := detectJDK(cacheDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = stopDaemon(jdk, cacheDir) })

	projDir := t.TempDir()
	writeJavaFile(t, projDir, "src/main/app/Main.java", `package app;
public class Main {
    public static void main(String[] args) {
        System.out.println(Greeter.greet("world") + ":" + MathUtil.square(4) + ":" + ExtraA.tag() + ":" + ExtraB.tag());
    }
}
`)
	writeJavaFile(t, projDir, "src/main/app/Greeter.java", `package app;
public class Greeter {
    private static final String PREFIX = "hello";
    public static String greet(String name) {
        return PREFIX + " " + name;
    }
}
`)
	writeJavaFile(t, projDir, "src/main/app/MathUtil.java", `package app;
public class MathUtil {
    public static int square(int x) { return x * x; }
}
`)
	writeJavaFile(t, projDir, "src/main/app/ExtraA.java", `package app;
public class ExtraA {
    public static String tag() { return "A"; }
}
`)
	writeJavaFile(t, projDir, "src/main/app/ExtraB.java", `package app;
public class ExtraB {
    public static String tag() { return "B"; }
}
`)

	// Initial full compile.
	initialResult, err := compileTarget(jdk, cacheDir, projDir, CompileOptions{})
	if err != nil {
		t.Fatalf("initial compile: %v", err)
	}
	if initialResult.Incremental || initialResult.CompiledFiles != 5 {
		t.Fatalf("expected full compile of 5 files, got incremental=%v compiled=%d", initialResult.Incremental, initialResult.CompiledFiles)
	}

	// Edit only Greeter.java's private constant and method body -> ABI unchanged -> only 1/5 compiled.
	writeJavaFile(t, projDir, "src/main/app/Greeter.java", `package app;
public class Greeter {
    private static final String PREFIX = "hola";
    private static String helper(String s) { return s.toUpperCase(); }
    public static String greet(String name) {
        String tmp = helper(name);
        return PREFIX + " " + tmp;
    }
}
`)

	incrementalResult, err := compileTarget(jdk, cacheDir, projDir, CompileOptions{})
	if err != nil {
		t.Fatalf("incremental compile: %v", err)
	}
	if !incrementalResult.Incremental || incrementalResult.CompiledFiles != 1 || incrementalResult.FileCount != 5 {
		t.Fatalf("expected incremental compile of 1/5 files, got incremental=%v compiled=%d/%d", incrementalResult.Incremental, incrementalResult.CompiledFiles, incrementalResult.FileCount)
	}

	exitCode, stdout, stderr := execCLI(t, cacheDir, "", "run", projDir)
	if exitCode != 0 || strings.TrimSpace(stdout) != "hola WORLD:16:A:B" {
		t.Fatalf("unexpected run output: code=%d out=%q err=%q", exitCode, stdout, stderr)
	}
}

func TestIncrementalABIChangePropagatesToDependents(t *testing.T) {
	cacheDir := t.TempDir()
	jdk, err := detectJDK(cacheDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = stopDaemon(jdk, cacheDir) })

	projDir := t.TempDir()
	writeJavaFile(t, projDir, "src/main/app/Main.java", `package app;
public class Main {
    public static void main(String[] args) {
        System.out.println(Greeter.greet("world"));
    }
}
`)
	writeJavaFile(t, projDir, "src/main/app/Greeter.java", `package app;
public class Greeter {
    public static String greet(String name) { return "hi " + name; }
}
`)
	writeJavaFile(t, projDir, "src/main/app/Unrelated1.java", `package app;
public class Unrelated1 { public static int v() { return 1; } }
`)
	writeJavaFile(t, projDir, "src/main/app/Unrelated2.java", `package app;
public class Unrelated2 { public static int v() { return 2; } }
`)
	writeJavaFile(t, projDir, "src/main/app/Unrelated3.java", `package app;
public class Unrelated3 { public static int v() { return 3; } }
`)
	writeJavaFile(t, projDir, "src/main/app/Unrelated4.java", `package app;
public class Unrelated4 { public static int v() { return 4; } }
`)

	if _, err := compileTarget(jdk, cacheDir, projDir, CompileOptions{}); err != nil {
		t.Fatalf("initial compile: %v", err)
	}

	// Break Greeter.greet's signature without updating Main.java -> must fail compiling Main.java.
	writeJavaFile(t, projDir, "src/main/app/Greeter.java", `package app;
public class Greeter {
    public static String greet(String name, int times) { return name.repeat(times); }
}
`)
	if _, err := compileTarget(jdk, cacheDir, projDir, CompileOptions{}); err == nil {
		t.Fatal("expected compilation failure in dependent Main.java after breaking Greeter signature")
	} else if !strings.Contains(err.Error(), "Main.java") {
		t.Fatalf("expected error in Main.java, got: %v", err)
	}

	// Now fix Main.java too -> incremental compile of 2/6 files succeeds.
	writeJavaFile(t, projDir, "src/main/app/Main.java", `package app;
public class Main {
    public static void main(String[] args) {
        System.out.println(Greeter.greet("go", 2));
    }
}
`)
	result, err := compileTarget(jdk, cacheDir, projDir, CompileOptions{})
	if err != nil {
		t.Fatalf("compile after fixing caller: %v", err)
	}
	if !result.Incremental || result.CompiledFiles != 2 {
		t.Fatalf("expected incremental compile of 2/6 files, got incremental=%v compiled=%d/%d", result.Incremental, result.CompiledFiles, result.FileCount)
	}

	exitCode, stdout, stderr := execCLI(t, cacheDir, "", "run", projDir)
	if exitCode != 0 || strings.TrimSpace(stdout) != "gogo" {
		t.Fatalf("unexpected output: code=%d out=%q err=%q", exitCode, stdout, stderr)
	}
}

func TestIncrementalCompileTimeConstantRecompilesCallers(t *testing.T) {
	cacheDir := t.TempDir()
	jdk, err := detectJDK(cacheDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = stopDaemon(jdk, cacheDir) })

	projDir := t.TempDir()
	writeJavaFile(t, projDir, "src/main/app/Constants.java", `package app;
public class Constants {
    public static final String VERSION = "v1";
}
`)
	writeJavaFile(t, projDir, "src/main/app/Main.java", `package app;
public class Main {
    public static void main(String[] args) {
        System.out.println(Constants.VERSION);
    }
}
`)
	for _, className := range []string{"U1", "U2", "U3", "U4"} {
		writeJavaFile(t, projDir, "src/main/app/"+className+".java", "package app; public class "+className+" {}")
	}

	exitCode, stdout, stderr := execCLI(t, cacheDir, "", "run", projDir)
	if exitCode != 0 || strings.TrimSpace(stdout) != "v1" {
		t.Fatalf("initial run: code=%d out=%q err=%q", exitCode, stdout, stderr)
	}

	// Change inlined compile-time constant -> must recompile Main.java so it does not print stale "v1".
	writeJavaFile(t, projDir, "src/main/app/Constants.java", `package app;
public class Constants {
    public static final String VERSION = "v2";
}
`)

	result, err := compileTarget(jdk, cacheDir, projDir, CompileOptions{})
	if err != nil {
		t.Fatalf("compile after constant change: %v", err)
	}
	if !result.Incremental || result.CompiledFiles != 2 {
		t.Fatalf("expected incremental compile of 2/6 files (Constants + Main), got incremental=%v compiled=%d/%d", result.Incremental, result.CompiledFiles, result.FileCount)
	}

	exitCode, stdout, stderr = execCLI(t, cacheDir, "", "run", projDir)
	if exitCode != 0 || strings.TrimSpace(stdout) != "v2" {
		t.Fatalf("expected updated constant v2, got code=%d out=%q err=%q", exitCode, stdout, stderr)
	}
}

func TestIncrementalFileDeletionFallsBackSoundly(t *testing.T) {
	cacheDir := t.TempDir()
	jdk, err := detectJDK(cacheDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = stopDaemon(jdk, cacheDir) })

	projDir := t.TempDir()
	writeJavaFile(t, projDir, "src/main/app/Main.java", `package app;
public class Main {
    public static void main(String[] args) { System.out.println(Dep.v()); }
}
`)
	writeJavaFile(t, projDir, "src/main/app/Dep.java", `package app;
public class Dep { public static String v() { return "ok"; } }
`)
	writeJavaFile(t, projDir, "src/main/app/Other.java", `package app;
public class Other {}
`)

	if _, err := compileTarget(jdk, cacheDir, projDir, CompileOptions{}); err != nil {
		t.Fatalf("initial compile: %v", err)
	}
	if err := os.Remove(filepath.Join(projDir, "src/main/app/Dep.java")); err != nil {
		t.Fatal(err)
	}
	if _, err := compileTarget(jdk, cacheDir, projDir, CompileOptions{}); err == nil {
		t.Fatal("expected compile error after deleting referenced Dep.java")
	}
}

func TestIncrementalFlatLayoutWithoutPackageDirs(t *testing.T) {
	cacheDir := t.TempDir()
	jdk, err := detectJDK(cacheDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = stopDaemon(jdk, cacheDir) })

	projDir := t.TempDir()
	// Flat layout: files directly in src/main with package com.flat.
	writeJavaFile(t, projDir, "src/main/Main.java", `package com.flat;
public class Main {
    public static void main(String[] args) { System.out.println(Service.msg()); }
}
`)
	writeJavaFile(t, projDir, "src/main/Service.java", `package com.flat;
public class Service { public static String msg() { return "one"; } }
`)
	writeJavaFile(t, projDir, "src/main/A.java", `package com.flat; public class A {}`)
	writeJavaFile(t, projDir, "src/main/B.java", `package com.flat; public class B {}`)
	writeJavaFile(t, projDir, "src/main/C.java", `package com.flat; public class C {}`)

	if _, err := compileTarget(jdk, cacheDir, projDir, CompileOptions{}); err != nil {
		t.Fatalf("initial compile: %v", err)
	}
	writeJavaFile(t, projDir, "src/main/Service.java", `package com.flat;
public class Service { public static String msg() { return "two"; } }
`)
	result, err := compileTarget(jdk, cacheDir, projDir, CompileOptions{})
	if err != nil {
		t.Fatalf("incremental compile on flat layout: %v", err)
	}
	if !result.Incremental || result.CompiledFiles != 1 {
		t.Fatalf("expected incremental compile of 1/5 files, got incremental=%v compiled=%d/%d", result.Incremental, result.CompiledFiles, result.FileCount)
	}

	exitCode, stdout, stderr := execCLI(t, cacheDir, "", "run", projDir)
	if exitCode != 0 || strings.TrimSpace(stdout) != "two" {
		t.Fatalf("unexpected run output: code=%d out=%q err=%q", exitCode, stdout, stderr)
	}
}

func TestExtractJavaPackage(t *testing.T) {
	cases := []struct {
		src  string
		want string
	}{
		{"package com.example.app;\nclass A {}", "com.example.app"},
		{"// comment\n/* block\npackage fake; */\npackage foo.bar;\nclass B {}", "foo.bar"},
		{"public class DefaultPkg {}", ""},
		{"packageName = 1;", ""},
	}
	for _, testCase := range cases {
		if got := extractJavaPackage([]byte(testCase.src)); got != testCase.want {
			t.Errorf("extractJavaPackage(%q) = %q, want %q", testCase.src, got, testCase.want)
		}
	}
}

func TestIncrementalWithAnnotationProcessor(t *testing.T) {
	cacheDir := t.TempDir()
	jdk, err := detectJDK(cacheDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = stopDaemon(jdk, cacheDir) })

	annotationJarBytes := buildTestJar(t, jdk, map[string]string{
		"com/inc/apt/Tag.java": `package com.inc.apt;
import java.lang.annotation.*;
@Retention(RetentionPolicy.CLASS)
@Target(ElementType.TYPE)
public @interface Tag { String value(); }
`,
	}, nil)
	annotationJarPath := filepath.Join(t.TempDir(), "tag-api.jar")
	if err := os.WriteFile(annotationJarPath, annotationJarBytes, 0o644); err != nil {
		t.Fatal(err)
	}

	processorJarBytes := buildTestJar(t, jdk, map[string]string{
		"com/inc/apt/TagProcessor.java": `package com.inc.apt;
import java.io.*;
import java.util.*;
import javax.annotation.processing.*;
import javax.lang.model.SourceVersion;
import javax.lang.model.element.*;
import javax.tools.JavaFileObject;

@SupportedAnnotationTypes("com.inc.apt.Tag")
@SupportedSourceVersion(SourceVersion.RELEASE_17)
public final class TagProcessor extends AbstractProcessor {
    private boolean done;
    @Override
    public boolean process(Set<? extends TypeElement> annotations, RoundEnvironment roundEnv) {
        if (done) return false;
        for (Element el : roundEnv.getElementsAnnotatedWith(Tag.class)) {
            Tag tag = el.getAnnotation(Tag.class);
            try {
                JavaFileObject f = processingEnv.getFiler().createSourceFile("app.GeneratedTag");
                try (Writer w = f.openWriter()) {
                    w.write("package app; public final class GeneratedTag { public static String value() { return \"" + tag.value() + "\"; } }\n");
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
	}, map[string]string{
		"META-INF/services/javax.annotation.processing.Processor": "com.inc.apt.TagProcessor\n",
	}, annotationJarPath)
	processorJarPath := filepath.Join(t.TempDir(), "tag-proc.jar")
	if err := os.WriteFile(processorJarPath, processorJarBytes, 0o644); err != nil {
		t.Fatal(err)
	}

	projDir := t.TempDir()
	writeJavaFile(t, projDir, "src/main/app/Main.java", `package app;
import com.inc.apt.Tag;
@Tag("v1")
public class Main {
    public static void main(String[] args) {
        System.out.println(GeneratedTag.value() + ":" + Helper.label());
    }
}
`)
	writeJavaFile(t, projDir, "src/main/app/Helper.java", `package app;
public class Helper { public static String label() { return "one"; } }
`)
	for _, className := range []string{"A", "B", "C"} {
		writeJavaFile(t, projDir, "src/main/app/"+className+".java", "package app; public class "+className+" {}")
	}

	inputs := BuildInputs{
		Classpath:       []string{annotationJarPath},
		ClasspathTokens: []string{"jar:tag-api"},
		ProcessorPath:   []string{processorJarPath, annotationJarPath},
		ProcessorTokens: []string{"proc:tag-proc"},
	}

	// 1. Initial full compile generates app.GeneratedTag.
	initialResult, err := compileTargetWithInputs(jdk, cacheDir, projDir, CompileOptions{}, inputs)
	if err != nil {
		t.Fatalf("initial compile: %v", err)
	}
	if initialResult.Incremental {
		t.Fatal("expected initial full compile")
	}

	// 2. Edit Helper.java body -> incremental compile of 1/5 files, GeneratedTag preserved!
	writeJavaFile(t, projDir, "src/main/app/Helper.java", `package app;
public class Helper { public static String label() { return "two"; } }
`)
	incrementalResult, err := compileTargetWithInputs(jdk, cacheDir, projDir, CompileOptions{}, inputs)
	if err != nil {
		t.Fatalf("incremental compile on Helper.java: %v", err)
	}
	if !incrementalResult.Incremental || incrementalResult.CompiledFiles != 1 {
		t.Fatalf("expected incremental compile of 1/5 files, got incremental=%v compiled=%d/%d", incrementalResult.Incremental, incrementalResult.CompiledFiles, incrementalResult.FileCount)
	}
	if _, err := os.Stat(filepath.Join(incrementalResult.ClassesDir, "app", "GeneratedTag.class")); err != nil {
		t.Fatalf("expected GeneratedTag.class to be preserved: %v", err)
	}

	// 3. Edit @Tag("v1") -> @Tag("v2") on Main.java -> AnnotationHash changes -> falls back to full compile and regenerates GeneratedTag!
	writeJavaFile(t, projDir, "src/main/app/Main.java", `package app;
import com.inc.apt.Tag;
@Tag("v2")
public class Main {
    public static void main(String[] args) {
        System.out.println(GeneratedTag.value() + ":" + Helper.label());
    }
}
`)
	fallbackResult, err := compileTargetWithInputs(jdk, cacheDir, projDir, CompileOptions{}, inputs)
	if err != nil {
		t.Fatalf("compile after annotation edit: %v", err)
	}
	if fallbackResult.Incremental {
		t.Fatalf("expected full compile fallback after annotation change with active processor, got incremental=%v", fallbackResult.Incremental)
	}
}
