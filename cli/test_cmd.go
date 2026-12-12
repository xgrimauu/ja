package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"
)

const testRunnerCacheScope = "scope:test-runner-v1"

func cmdTest(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	totalStart := time.Now()
	reordered := reorderTestArgs(args)

	flagSet := flag.NewFlagSet("test", flag.ContinueOnError)
	flagSet.SetOutput(stderr)

	var compileOptions CompileOptions
	var filter string
	var asJSON bool
	var showTiming bool
	var jvmArgs stringSliceFlag

	flagSet.StringVar(&filter, "filter", "", "run only tests matching substring (Class, method, or Class#method)")
	flagSet.BoolVar(&asJSON, "json", false, "output test results as JSON")
	flagSet.StringVar(&compileOptions.Release, "release", "", "target Java release")
	flagSet.BoolVar(&compileOptions.EnablePreview, "enable-preview", false, "enable preview features")
	flagSet.Var(&jvmArgs, "jvm-arg", "extra JVM argument")
	flagSet.BoolVar(&compileOptions.NoCache, "no-cache", false, "bypass build cache")
	flagSet.BoolVar(&compileOptions.NoDaemon, "no-daemon", false, "disable persistent compiler worker")
	flagSet.BoolVar(&showTiming, "timing", false, "print timings")

	if err := flagSet.Parse(reordered); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}

	positionalArgs := flagSet.Args()
	if len(positionalArgs) > 1 {
		fmt.Fprintln(stderr, "ja test: expected at most one project directory")
		return 2
	}
	projectDir := "."
	if len(positionalArgs) == 1 {
		projectDir = positionalArgs[0]
	}
	if !isExistingDir(projectDir) {
		fmt.Fprintf(stderr, "ja test: %s is not a directory\n", projectDir)
		return 1
	}

	testSources, hasTestSources, err := collectTestSources(projectDir)
	if err != nil {
		fmt.Fprintf(stderr, "ja test: %v\n", err)
		return 1
	}
	if !hasTestSources {
		writeNoTestsOutput(stdout, asJSON)
		return 0
	}

	cacheDir, err := resolveCacheDir()
	if err != nil {
		fmt.Fprintf(stderr, "ja test: %v\n", err)
		return 1
	}
	jdk, err := detectJDK(cacheDir)
	if err != nil {
		fmt.Fprintf(stderr, "ja test: %v\n", err)
		return 1
	}

	var deps ResolvedDeps
	var depsDuration time.Duration
	manifest, hasManifest, err := loadManifest(projectDir)
	if err != nil {
		fmt.Fprintf(stderr, "ja test: %v\n", err)
		return 1
	}
	if hasManifest {
		if compileOptions.Release == "" && manifest.Java > 0 {
			compileOptions.Release = strconv.Itoa(manifest.Java)
		}
		depsStart := time.Now()
		deps, err = resolveProjectDeps(jdk, cacheDir, projectDir, manifest, compileOptions, false)
		depsDuration = time.Since(depsStart)
		if err != nil {
			printCompileError(stderr, "test", err)
			return 1
		}
	}

	mainSources, label, hasMain, err := collectMainSourcesIfPresent(projectDir)
	if err != nil {
		fmt.Fprintf(stderr, "ja test: %v\n", err)
		return 1
	}

	var mainResult CompileResult
	if hasMain {
		mainResult, err = compileSourcesWithInputs(jdk, cacheDir, label, mainSources, compileOptions, deps.BuildInputs(), true)
		if err != nil {
			printCompileError(stderr, "test", err)
			return 1
		}
		if strings.TrimSpace(mainResult.Diagnostics) != "" {
			fmt.Fprint(stderr, mainResult.Diagnostics)
		}
	}

	testInputs := BuildInputs{
		ClasspathTokens: []string{"scope:test"},
		ProcessorPath:   deps.ProcessorPaths(),
		ProcessorTokens: deps.ProcessorTokens(),
	}
	if hasMain {
		testInputs.Classpath = append(testInputs.Classpath, mainResult.ClassesDir)
		testInputs.ClasspathTokens = append(testInputs.ClasspathTokens, "main:"+mainResult.BuildKey)
	}
	testInputs.Classpath = append(testInputs.Classpath, deps.Classpaths()...)
	testInputs.Classpath = append(testInputs.Classpath, deps.TestClasspaths()...)
	testInputs.ClasspathTokens = append(testInputs.ClasspathTokens, deps.CacheTokens()...)
	testInputs.ClasspathTokens = append(testInputs.ClasspathTokens, deps.TestCacheTokens()...)

	testResult, err := compileSourcesWithInputs(jdk, cacheDir, label+":test", testSources, compileOptions, testInputs, false)
	if err != nil {
		printCompileError(stderr, "test", err)
		return 1
	}
	if strings.TrimSpace(testResult.Diagnostics) != "" {
		fmt.Fprint(stderr, testResult.Diagnostics)
	}

	allTests, err := findTestMethods(testResult.ClassesDir)
	if err != nil {
		fmt.Fprintf(stderr, "ja test: inspect compiled test classes: %v\n", err)
		return 1
	}
	if len(allTests) == 0 {
		writeNoTestsOutput(stdout, asJSON)
		return 0
	}

	if filter != "" {
		matched := 0
		for _, testCase := range allTests {
			if matchesTestFilter(testCase, filter) {
				matched++
			}
		}
		if matched == 0 {
			fmt.Fprintf(stderr, "ja test: no tests matched filter %q\n", filter)
			return 1
		}
	}

	runnerSources := generateTestRunnerSources(allTests)
	runnerClasspath := make([]string, 0, len(testInputs.Classpath)+1)
	runnerClasspath = append(runnerClasspath, testResult.ClassesDir)
	runnerClasspath = append(runnerClasspath, testInputs.Classpath...)
	runnerInputs := BuildInputs{
		Classpath:       runnerClasspath,
		ClasspathTokens: []string{testRunnerCacheScope},
	}

	runnerResult, err := compileSourcesWithInputs(jdk, cacheDir, "ja-test-runner", runnerSources, compileOptions, runnerInputs, false)
	if err != nil {
		printCompileError(stderr, "test", err)
		return 1
	}

	runClasspath := []string{runnerResult.ClassesDir, testResult.ClassesDir}
	if testResourcesDir := projectResourcesDir(projectDir, "test"); testResourcesDir != "" {
		runClasspath = append(runClasspath, testResourcesDir)
	}
	if hasMain {
		runClasspath = append(runClasspath, mainResult.ClassesDir)
	}
	if mainResourcesDir := projectResourcesDir(projectDir, "main"); mainResourcesDir != "" {
		runClasspath = append(runClasspath, mainResourcesDir)
	}
	runClasspath = append(runClasspath, deps.Classpaths()...)
	runClasspath = append(runClasspath, deps.TestClasspaths()...)

	javaArgs := make([]string, 0, len(jvmArgs)+8)
	javaArgs = append(javaArgs, "-ea")
	if compileOptions.EnablePreview {
		javaArgs = append(javaArgs, "--enable-preview")
	}
	javaArgs = append(javaArgs, jvmArgs...)
	javaArgs = append(javaArgs, "-cp", strings.Join(runClasspath, string(os.PathListSeparator)), "__JaTestRunner")
	if asJSON {
		javaArgs = append(javaArgs, "--json")
	}
	if filter != "" {
		javaArgs = append(javaArgs, "--filter", filter)
	}

	runStart := time.Now()
	exitCode, err := execJava(jdk.Java, javaArgs, stdin, stdout, stderr)
	runDuration := time.Since(runStart)

	if showTiming {
		var parts []string
		if len(deps.AllEntries()) > 0 {
			parts = append(parts, fmt.Sprintf("deps %s (%d)", formatDuration(depsDuration), len(deps.AllEntries())))
		}
		if hasMain {
			parts = append(parts, fmt.Sprintf("main %s (%s)", formatDuration(mainResult.Duration), compileModeLabel(mainResult)))
		}
		parts = append(parts, fmt.Sprintf("test %s (%s)", formatDuration(testResult.Duration), compileModeLabel(testResult)))
		parts = append(parts, fmt.Sprintf("runner %s (%s)", formatDuration(runnerResult.Duration), compileModeLabel(runnerResult)))
		parts = append(parts, fmt.Sprintf("run %s", formatDuration(runDuration)))
		parts = append(parts, fmt.Sprintf("total %s", formatDuration(time.Since(totalStart))))
		fmt.Fprintf(stderr, "ja: %s\n", strings.Join(parts, ", "))
	}

	if err != nil {
		fmt.Fprintf(stderr, "ja test: %v\n", err)
		return 1
	}
	return exitCode
}

func writeNoTestsOutput(stdout io.Writer, asJSON bool) {
	if asJSON {
		fmt.Fprintln(stdout, `{"passed":0,"failed":0,"duration_ms":0,"tests":[]}`)
		return
	}
	fmt.Fprintln(stdout, "no tests found in src/test")
}

func matchesTestFilter(testCase TestMethod, filter string) bool {
	if filter == "" {
		return true
	}
	return strings.Contains(testCase.ClassName+"#"+testCase.MethodName, filter) ||
		strings.Contains(testCase.ClassName+"."+testCase.MethodName, filter)
}

func reorderTestArgs(args []string) []string {
	valueFlags := map[string]bool{
		"-filter":   true,
		"--filter":  true,
		"-release":  true,
		"--release": true,
		"-jvm-arg":  true,
		"--jvm-arg": true,
	}
	var flags, positional []string
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			positional = append(positional, args[i+1:]...)
			break
		}
		if strings.HasPrefix(arg, "-") && arg != "-" {
			flags = append(flags, arg)
			if !strings.Contains(arg, "=") && valueFlags[arg] && i+1 < len(args) {
				i++
				flags = append(flags, args[i])
			}
		} else {
			positional = append(positional, arg)
		}
	}
	return append(flags, positional...)
}

func generateTestRunnerSources(tests []TestMethod) []sourceFile {
	type bridgeCall struct {
		idx int
		tc  TestMethod
	}
	packageCalls := make(map[string][]bridgeCall)
	callExpressions := make([]string, len(tests))

	for i, testCase := range tests {
		if testCase.PackageName == "" {
			if testCase.IsStatic {
				callExpressions[i] = fmt.Sprintf("%s.%s()", testCase.SimpleName, testCase.MethodName)
			} else {
				callExpressions[i] = fmt.Sprintf("new %s().%s()", testCase.SimpleName, testCase.MethodName)
			}
		} else {
			calls := packageCalls[testCase.PackageName]
			methodIndex := len(calls)
			packageCalls[testCase.PackageName] = append(calls, bridgeCall{idx: methodIndex, tc: testCase})
			callExpressions[i] = fmt.Sprintf("%s.__JaTestBridge.run%d()", testCase.PackageName, methodIndex)
		}
	}

	var files []sourceFile

	packages := make([]string, 0, len(packageCalls))
	for packageName := range packageCalls {
		packages = append(packages, packageName)
	}
	sort.Strings(packages)

	for _, packageName := range packages {
		var bridgeBuilder strings.Builder
		bridgeBuilder.WriteString("package ")
		bridgeBuilder.WriteString(packageName)
		bridgeBuilder.WriteString(";\n\npublic final class __JaTestBridge {\n    private __JaTestBridge() {}\n")
		for _, call := range packageCalls[packageName] {
			bridgeBuilder.WriteString(fmt.Sprintf("\n    public static void run%d() throws java.lang.Throwable {\n        ", call.idx))
			if call.tc.IsStatic {
				bridgeBuilder.WriteString(fmt.Sprintf("%s.%s();\n", call.tc.SimpleName, call.tc.MethodName))
			} else {
				bridgeBuilder.WriteString(fmt.Sprintf("new %s().%s();\n", call.tc.SimpleName, call.tc.MethodName))
			}
			bridgeBuilder.WriteString("    }\n")
		}
		bridgeBuilder.WriteString("}\n")
		relPath := strings.ReplaceAll(packageName, ".", "/") + "/__JaTestBridge.java"
		files = append(files, sourceFile{
			RelPath: relPath,
			Bytes:   []byte(bridgeBuilder.String()),
		})
	}

	var runnerBuilder strings.Builder
	runnerBuilder.WriteString(`public final class __JaTestRunner {
    @java.lang.FunctionalInterface
    private interface __JaAction {
        void run() throws java.lang.Throwable;
    }

    private static final class __JaCase {
        final java.lang.String className;
        final java.lang.String methodName;
        final __JaAction action;

        __JaCase(java.lang.String className, java.lang.String methodName, __JaAction action) {
            this.className = className;
            this.methodName = methodName;
            this.action = action;
        }
    }

    private static final class __JaResult {
        final java.lang.String className;
        final java.lang.String methodName;
        final boolean passed;
        final long durationNanos;
        final java.lang.String error;
        final java.lang.String location;
        final java.util.List<java.lang.String> stack;

        __JaResult(java.lang.String className, java.lang.String methodName, boolean passed, long durationNanos, java.lang.String error, java.lang.String location, java.util.List<java.lang.String> stack) {
            this.className = className;
            this.methodName = methodName;
            this.passed = passed;
            this.durationNanos = durationNanos;
            this.error = error;
            this.location = location;
            this.stack = stack;
        }
    }

    private static java.util.List<__JaCase> __jaCases() {
        java.util.List<__JaCase> __jaList = new java.util.ArrayList<__JaCase>();
`)

	for i, testCase := range tests {
		runnerBuilder.WriteString(fmt.Sprintf("        __jaList.add(new __JaCase(%s, %s, () -> %s));\n",
			javaStringLiteral(testCase.ClassName),
			javaStringLiteral(testCase.MethodName),
			callExpressions[i],
		))
	}

	runnerBuilder.WriteString(`        return __jaList;
    }

    public static void main(java.lang.String[] args) {
        boolean asJson = false;
        java.lang.String filter = "";
        for (int i = 0; i < args.length; i++) {
            if ("--json".equals(args[i])) {
                asJson = true;
            } else if ("--filter".equals(args[i]) && i + 1 < args.length) {
                filter = args[++i];
            }
        }

        java.util.List<__JaCase> cases = __jaCases();
        java.io.PrintStream output = java.lang.System.out;
        if (asJson) {
            java.lang.System.setOut(java.lang.System.err);
        }

        java.util.List<__JaResult> results = new java.util.ArrayList<__JaResult>();
        int passed = 0;
        int failed = 0;
        long totalTestNanos = 0L;

        for (int i = 0; i < cases.size(); i++) {
            __JaCase testCase = cases.get(i);
            if (!matchesFilter(testCase.className, testCase.methodName, filter)) {
                continue;
            }
            long start = java.lang.System.nanoTime();
            java.lang.Throwable caught = null;
            try {
                testCase.action.run();
            } catch (java.lang.Throwable failure) {
                caught = failure;
            }
            long elapsed = java.lang.System.nanoTime() - start;
            totalTestNanos += elapsed;

            if (caught == null) {
                passed++;
                results.add(new __JaResult(testCase.className, testCase.methodName, true, elapsed, null, null, null));
                if (!asJson) {
                    output.println("PASS " + testCase.className + "#" + testCase.methodName + " (" + formatMs(elapsed) + ")");
                }
            } else {
                failed++;
                java.lang.String errorText = formatError(caught);
                java.util.List<java.lang.String> stack = filterStack(caught);
                java.lang.String location = findLocation(caught, testCase.className);
                results.add(new __JaResult(testCase.className, testCase.methodName, false, elapsed, errorText, location, stack));
                if (!asJson) {
                    output.println("FAIL " + testCase.className + "#" + testCase.methodName + " (" + formatMs(elapsed) + "): " + errorText);
                    for (int j = 0; j < stack.size(); j++) {
                        output.println("    at " + stack.get(j));
                    }
                    java.lang.Throwable cause = caught.getCause();
                    if (cause != null && cause != caught) {
                        output.println("    Caused by: " + formatError(cause));
                    }
                }
            }
        }

        if (asJson) {
            output.println(formatJson(passed, failed, totalTestNanos, results));
        } else {
            output.println();
            output.println(passed + " passed, " + failed + " failed (" + formatMs(totalTestNanos) + ")");
        }
        output.flush();
        if (failed > 0) {
            java.lang.System.exit(1);
        }
    }

    private static boolean matchesFilter(java.lang.String className, java.lang.String methodName, java.lang.String filter) {
        if (filter == null || filter.isEmpty()) {
            return true;
        }
        return (className + "#" + methodName).contains(filter) || (className + "." + methodName).contains(filter);
    }

    private static java.lang.String formatError(java.lang.Throwable throwable) {
        java.lang.String message = throwable.getMessage();
        if (message == null || message.isEmpty()) {
            return throwable.getClass().getName();
        }
        return throwable.getClass().getName() + ": " + message;
    }

    private static boolean isRunnerFrame(java.lang.String className) {
        return "__JaTestRunner".equals(className)
            || className.startsWith("__JaTestRunner$")
            || "__JaTestBridge".equals(className)
            || className.endsWith(".__JaTestBridge");
    }

    private static java.util.List<java.lang.String> filterStack(java.lang.Throwable throwable) {
        java.lang.StackTraceElement[] stackTrace = throwable.getStackTrace();
        java.util.List<java.lang.String> filteredFrames = new java.util.ArrayList<java.lang.String>();
        for (int i = 0; i < stackTrace.length && filteredFrames.size() < 12; i++) {
            java.lang.StackTraceElement stackFrame = stackTrace[i];
            if (isRunnerFrame(stackFrame.getClassName())) {
                continue;
            }
            filteredFrames.add(stackFrame.toString());
        }
        return filteredFrames;
    }

    private static java.lang.String findLocation(java.lang.Throwable throwable, java.lang.String testClass) {
        java.lang.StackTraceElement[] stackTrace = throwable.getStackTrace();
        java.lang.String fallback = null;
        for (int i = 0; i < stackTrace.length; i++) {
            java.lang.StackTraceElement stackFrame = stackTrace[i];
            if (isRunnerFrame(stackFrame.getClassName())) {
                continue;
            }
            java.lang.String fileName = stackFrame.getFileName();
            int lineNumber = stackFrame.getLineNumber();
            if (fileName != null && lineNumber > 0) {
                java.lang.String location = fileName + ":" + lineNumber;
                if (stackFrame.getClassName().equals(testClass) || stackFrame.getClassName().startsWith(testClass + "$")) {
                    return location;
                }
                if (fallback == null) {
                    fallback = location;
                }
            }
        }
        return fallback;
    }

    private static java.lang.String formatMs(long nanos) {
        if (nanos < 1000000L) {
            long hundredths = (nanos + 5000L) / 10000L;
            return (hundredths / 100L) + "." + twoDigits(hundredths % 100L) + "ms";
        }
        long tenths = (nanos + 50000L) / 100000L;
        return (tenths / 10L) + "." + (tenths % 10L) + "ms";
    }

    private static java.lang.String formatDecimal2(long nanos) {
        long hundredths = (nanos + 5000L) / 10000L;
        return (hundredths / 100L) + "." + twoDigits(hundredths % 100L);
    }

    private static java.lang.String twoDigits(long value) {
        return value < 10L ? "0" + value : java.lang.Long.toString(value);
    }

    private static java.lang.String formatJson(int passed, int failed, long totalNanos, java.util.List<__JaResult> results) {
        java.lang.StringBuilder stringBuilder = new java.lang.StringBuilder();
        stringBuilder.append("{\n");
        stringBuilder.append("  \"passed\": ").append(passed).append(",\n");
        stringBuilder.append("  \"failed\": ").append(failed).append(",\n");
        stringBuilder.append("  \"duration_ms\": ").append(formatDecimal2(totalNanos)).append(",\n");
        stringBuilder.append("  \"tests\": [");
        for (int i = 0; i < results.size(); i++) {
            __JaResult result = results.get(i);
            if (i > 0) {
                stringBuilder.append(",");
            }
            stringBuilder.append("\n    {\n");
            stringBuilder.append("      \"class\": ").append(jsonString(result.className)).append(",\n");
            stringBuilder.append("      \"method\": ").append(jsonString(result.methodName)).append(",\n");
            stringBuilder.append("      \"status\": \"").append(result.passed ? "pass" : "fail").append("\",\n");
            stringBuilder.append("      \"duration_ms\": ").append(formatDecimal2(result.durationNanos));
            if (!result.passed) {
                stringBuilder.append(",\n      \"error\": ").append(jsonString(result.error));
                if (result.location != null) {
                    stringBuilder.append(",\n      \"location\": ").append(jsonString(result.location));
                }
                if (result.stack != null && !result.stack.isEmpty()) {
                    stringBuilder.append(",\n      \"stack\": [");
                    for (int j = 0; j < result.stack.size(); j++) {
                        if (j > 0) {
                            stringBuilder.append(", ");
                        }
                        stringBuilder.append(jsonString(result.stack.get(j)));
                    }
                    stringBuilder.append("]");
                }
            }
            stringBuilder.append("\n    }");
        }
        if (!results.isEmpty()) {
            stringBuilder.append("\n  ");
        }
        stringBuilder.append("]\n}");
        return stringBuilder.toString();
    }

    private static java.lang.String jsonString(java.lang.String text) {
        if (text == null) {
            return "null";
        }
        java.lang.StringBuilder stringBuilder = new java.lang.StringBuilder(text.length() + 2);
        stringBuilder.append('"');
        for (int i = 0; i < text.length(); i++) {
            char character = text.charAt(i);
            switch (character) {
                case '"': stringBuilder.append("\\\""); break;
                case '\\': stringBuilder.append("\\\\"); break;
                case '\b': stringBuilder.append("\\b"); break;
                case '\f': stringBuilder.append("\\f"); break;
                case '\n': stringBuilder.append("\\n"); break;
                case '\r': stringBuilder.append("\\r"); break;
                case '\t': stringBuilder.append("\\t"); break;
                default:
                    if (character < 0x20) {
                        final java.lang.String hexDigits = "0123456789abcdef";
                        stringBuilder.append("\\u00");
                        stringBuilder.append(hexDigits.charAt((character >> 4) & 0xf));
                        stringBuilder.append(hexDigits.charAt(character & 0xf));
                    } else {
                        stringBuilder.append(character);
                    }
            }
        }
        stringBuilder.append('"');
        return stringBuilder.toString();
    }
}
`)

	files = append(files, sourceFile{
		RelPath: "__JaTestRunner.java",
		Bytes:   []byte(runnerBuilder.String()),
	})
	sort.Slice(files, func(i, j int) bool {
		return files[i].RelPath < files[j].RelPath
	})
	return files
}

func javaStringLiteral(value string) string {
	var builder strings.Builder
	builder.WriteByte('"')
	for _, character := range value {
		switch character {
		case '\\':
			builder.WriteString(`\\`)
		case '"':
			builder.WriteString(`\"`)
		case '\n':
			builder.WriteString(`\n`)
		case '\r':
			builder.WriteString(`\r`)
		case '\t':
			builder.WriteString(`\t`)
		default:
			builder.WriteRune(character)
		}
	}
	builder.WriteByte('"')
	return builder.String()
}
