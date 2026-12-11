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

	fs := flag.NewFlagSet("test", flag.ContinueOnError)
	fs.SetOutput(stderr)

	var opts CompileOptions
	var filter string
	var asJSON bool
	var showTiming bool
	var jvmArgs stringSliceFlag

	fs.StringVar(&filter, "filter", "", "run only tests matching substring (Class, method, or Class#method)")
	fs.BoolVar(&asJSON, "json", false, "output test results as JSON")
	fs.StringVar(&opts.Release, "release", "", "target Java release")
	fs.BoolVar(&opts.EnablePreview, "enable-preview", false, "enable preview features")
	fs.Var(&jvmArgs, "jvm-arg", "extra JVM argument")
	fs.BoolVar(&opts.NoCache, "no-cache", false, "bypass build cache")
	fs.BoolVar(&opts.NoDaemon, "no-daemon", false, "disable persistent compiler worker")
	fs.BoolVar(&showTiming, "timing", false, "print timings")

	if err := fs.Parse(reordered); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}

	rest := fs.Args()
	if len(rest) > 1 {
		fmt.Fprintln(stderr, "ja test: expected at most one project directory")
		return 2
	}
	projectDir := "."
	if len(rest) == 1 {
		projectDir = rest[0]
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
	var depsDur time.Duration
	manifest, hasManifest, err := loadManifest(projectDir)
	if err != nil {
		fmt.Fprintf(stderr, "ja test: %v\n", err)
		return 1
	}
	if hasManifest {
		if opts.Release == "" && manifest.Java > 0 {
			opts.Release = strconv.Itoa(manifest.Java)
		}
		depsStart := time.Now()
		deps, err = resolveProjectDeps(jdk, cacheDir, projectDir, manifest, opts, false)
		depsDur = time.Since(depsStart)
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

	var mainRes CompileResult
	if hasMain {
		mainRes, err = compileSourcesWithInputs(jdk, cacheDir, label, mainSources, opts, deps.BuildInputs(), true)
		if err != nil {
			printCompileError(stderr, "test", err)
			return 1
		}
		if strings.TrimSpace(mainRes.Diagnostics) != "" {
			fmt.Fprint(stderr, mainRes.Diagnostics)
		}
	}

	testInputs := BuildInputs{
		ClasspathTokens: []string{"scope:test"},
		ProcessorPath:   deps.ProcessorPaths(),
		ProcessorTokens: deps.ProcessorTokens(),
	}
	if hasMain {
		testInputs.Classpath = append(testInputs.Classpath, mainRes.ClassesDir)
		testInputs.ClasspathTokens = append(testInputs.ClasspathTokens, "main:"+mainRes.BuildKey)
	}
	testInputs.Classpath = append(testInputs.Classpath, deps.Classpaths()...)
	testInputs.Classpath = append(testInputs.Classpath, deps.TestClasspaths()...)
	testInputs.ClasspathTokens = append(testInputs.ClasspathTokens, deps.CacheTokens()...)
	testInputs.ClasspathTokens = append(testInputs.ClasspathTokens, deps.TestCacheTokens()...)

	testRes, err := compileSourcesWithInputs(jdk, cacheDir, label+":test", testSources, opts, testInputs, false)
	if err != nil {
		printCompileError(stderr, "test", err)
		return 1
	}
	if strings.TrimSpace(testRes.Diagnostics) != "" {
		fmt.Fprint(stderr, testRes.Diagnostics)
	}

	allTests, err := findTestMethods(testRes.ClassesDir)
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
		for _, tc := range allTests {
			if matchesTestFilter(tc, filter) {
				matched++
			}
		}
		if matched == 0 {
			fmt.Fprintf(stderr, "ja test: no tests matched filter %q\n", filter)
			return 1
		}
	}

	runnerSources := generateTestRunnerSources(allTests)
	runnerCP := make([]string, 0, len(testInputs.Classpath)+1)
	runnerCP = append(runnerCP, testRes.ClassesDir)
	runnerCP = append(runnerCP, testInputs.Classpath...)
	runnerInputs := BuildInputs{
		Classpath:       runnerCP,
		ClasspathTokens: []string{testRunnerCacheScope},
	}

	runnerRes, err := compileSourcesWithInputs(jdk, cacheDir, "ja-test-runner", runnerSources, opts, runnerInputs, false)
	if err != nil {
		printCompileError(stderr, "test", err)
		return 1
	}

	runCP := []string{runnerRes.ClassesDir, testRes.ClassesDir}
	if testResDir := projectResourcesDir(projectDir, "test"); testResDir != "" {
		runCP = append(runCP, testResDir)
	}
	if hasMain {
		runCP = append(runCP, mainRes.ClassesDir)
	}
	if mainResDir := projectResourcesDir(projectDir, "main"); mainResDir != "" {
		runCP = append(runCP, mainResDir)
	}
	runCP = append(runCP, deps.Classpaths()...)
	runCP = append(runCP, deps.TestClasspaths()...)

	javaArgs := make([]string, 0, len(jvmArgs)+8)
	javaArgs = append(javaArgs, "-ea")
	if opts.EnablePreview {
		javaArgs = append(javaArgs, "--enable-preview")
	}
	javaArgs = append(javaArgs, jvmArgs...)
	javaArgs = append(javaArgs, "-cp", strings.Join(runCP, string(os.PathListSeparator)), "__JaTestRunner")
	if asJSON {
		javaArgs = append(javaArgs, "--json")
	}
	if filter != "" {
		javaArgs = append(javaArgs, "--filter", filter)
	}

	runStart := time.Now()
	exitCode, err := execJava(jdk.Java, javaArgs, stdin, stdout, stderr)
	runDur := time.Since(runStart)

	if showTiming {
		var parts []string
		if len(deps.AllEntries()) > 0 {
			parts = append(parts, fmt.Sprintf("deps %s (%d)", formatDuration(depsDur), len(deps.AllEntries())))
		}
		if hasMain {
			parts = append(parts, fmt.Sprintf("main %s (%s)", formatDuration(mainRes.Duration), compileModeLabel(mainRes)))
		}
		parts = append(parts, fmt.Sprintf("test %s (%s)", formatDuration(testRes.Duration), compileModeLabel(testRes)))
		parts = append(parts, fmt.Sprintf("runner %s (%s)", formatDuration(runnerRes.Duration), compileModeLabel(runnerRes)))
		parts = append(parts, fmt.Sprintf("run %s", formatDuration(runDur)))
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

func matchesTestFilter(tc TestMethod, filter string) bool {
	if filter == "" {
		return true
	}
	return strings.Contains(tc.ClassName+"#"+tc.MethodName, filter) ||
		strings.Contains(tc.ClassName+"."+tc.MethodName, filter)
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
	var flags, pos []string
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			pos = append(pos, args[i+1:]...)
			break
		}
		if strings.HasPrefix(arg, "-") && arg != "-" {
			flags = append(flags, arg)
			if !strings.Contains(arg, "=") && valueFlags[arg] && i+1 < len(args) {
				i++
				flags = append(flags, args[i])
			}
		} else {
			pos = append(pos, arg)
		}
	}
	return append(flags, pos...)
}

func generateTestRunnerSources(tests []TestMethod) []sourceFile {
	type bridgeCall struct {
		idx int
		tc  TestMethod
	}
	pkgCalls := make(map[string][]bridgeCall)
	callExprs := make([]string, len(tests))

	for i, tc := range tests {
		if tc.PackageName == "" {
			if tc.IsStatic {
				callExprs[i] = fmt.Sprintf("%s.%s()", tc.SimpleName, tc.MethodName)
			} else {
				callExprs[i] = fmt.Sprintf("new %s().%s()", tc.SimpleName, tc.MethodName)
			}
		} else {
			list := pkgCalls[tc.PackageName]
			methodIdx := len(list)
			pkgCalls[tc.PackageName] = append(list, bridgeCall{idx: methodIdx, tc: tc})
			callExprs[i] = fmt.Sprintf("%s.__JaTestBridge.run%d()", tc.PackageName, methodIdx)
		}
	}

	var files []sourceFile

	pkgs := make([]string, 0, len(pkgCalls))
	for pkg := range pkgCalls {
		pkgs = append(pkgs, pkg)
	}
	sort.Strings(pkgs)

	for _, pkg := range pkgs {
		var b strings.Builder
		b.WriteString("package ")
		b.WriteString(pkg)
		b.WriteString(";\n\npublic final class __JaTestBridge {\n    private __JaTestBridge() {}\n")
		for _, call := range pkgCalls[pkg] {
			b.WriteString(fmt.Sprintf("\n    public static void run%d() throws java.lang.Throwable {\n        ", call.idx))
			if call.tc.IsStatic {
				b.WriteString(fmt.Sprintf("%s.%s();\n", call.tc.SimpleName, call.tc.MethodName))
			} else {
				b.WriteString(fmt.Sprintf("new %s().%s();\n", call.tc.SimpleName, call.tc.MethodName))
			}
			b.WriteString("    }\n")
		}
		b.WriteString("}\n")
		relPath := strings.ReplaceAll(pkg, ".", "/") + "/__JaTestBridge.java"
		files = append(files, sourceFile{
			RelPath: relPath,
			Bytes:   []byte(b.String()),
		})
	}

	var runner strings.Builder
	runner.WriteString(`public final class __JaTestRunner {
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

	for i, tc := range tests {
		runner.WriteString(fmt.Sprintf("        __jaList.add(new __JaCase(%s, %s, () -> %s));\n",
			javaStringLiteral(tc.ClassName),
			javaStringLiteral(tc.MethodName),
			callExprs[i],
		))
	}

	runner.WriteString(`        return __jaList;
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
        java.io.PrintStream out = java.lang.System.out;
        if (asJson) {
            java.lang.System.setOut(java.lang.System.err);
        }

        java.util.List<__JaResult> results = new java.util.ArrayList<__JaResult>();
        int passed = 0;
        int failed = 0;
        long totalTestNanos = 0L;

        for (int i = 0; i < cases.size(); i++) {
            __JaCase tc = cases.get(i);
            if (!matchesFilter(tc.className, tc.methodName, filter)) {
                continue;
            }
            long start = java.lang.System.nanoTime();
            java.lang.Throwable caught = null;
            try {
                tc.action.run();
            } catch (java.lang.Throwable t) {
                caught = t;
            }
            long elapsed = java.lang.System.nanoTime() - start;
            totalTestNanos += elapsed;

            if (caught == null) {
                passed++;
                results.add(new __JaResult(tc.className, tc.methodName, true, elapsed, null, null, null));
                if (!asJson) {
                    out.println("PASS " + tc.className + "#" + tc.methodName + " (" + formatMs(elapsed) + ")");
                }
            } else {
                failed++;
                java.lang.String errText = formatError(caught);
                java.util.List<java.lang.String> stack = filterStack(caught);
                java.lang.String location = findLocation(caught, tc.className);
                results.add(new __JaResult(tc.className, tc.methodName, false, elapsed, errText, location, stack));
                if (!asJson) {
                    out.println("FAIL " + tc.className + "#" + tc.methodName + " (" + formatMs(elapsed) + "): " + errText);
                    for (int j = 0; j < stack.size(); j++) {
                        out.println("    at " + stack.get(j));
                    }
                    java.lang.Throwable cause = caught.getCause();
                    if (cause != null && cause != caught) {
                        out.println("    Caused by: " + formatError(cause));
                    }
                }
            }
        }

        if (asJson) {
            out.println(formatJson(passed, failed, totalTestNanos, results));
        } else {
            out.println();
            out.println(passed + " passed, " + failed + " failed (" + formatMs(totalTestNanos) + ")");
        }
        out.flush();
        if (failed > 0) {
            java.lang.System.exit(1);
        }
    }

    private static boolean matchesFilter(java.lang.String cls, java.lang.String method, java.lang.String filter) {
        if (filter == null || filter.isEmpty()) {
            return true;
        }
        return (cls + "#" + method).contains(filter) || (cls + "." + method).contains(filter);
    }

    private static java.lang.String formatError(java.lang.Throwable t) {
        java.lang.String msg = t.getMessage();
        if (msg == null || msg.isEmpty()) {
            return t.getClass().getName();
        }
        return t.getClass().getName() + ": " + msg;
    }

    private static boolean isRunnerFrame(java.lang.String className) {
        return "__JaTestRunner".equals(className)
            || className.startsWith("__JaTestRunner$")
            || "__JaTestBridge".equals(className)
            || className.endsWith(".__JaTestBridge");
    }

    private static java.util.List<java.lang.String> filterStack(java.lang.Throwable t) {
        java.lang.StackTraceElement[] trace = t.getStackTrace();
        java.util.List<java.lang.String> out = new java.util.ArrayList<java.lang.String>();
        for (int i = 0; i < trace.length && out.size() < 12; i++) {
            java.lang.StackTraceElement el = trace[i];
            if (isRunnerFrame(el.getClassName())) {
                continue;
            }
            out.add(el.toString());
        }
        return out;
    }

    private static java.lang.String findLocation(java.lang.Throwable t, java.lang.String testClass) {
        java.lang.StackTraceElement[] trace = t.getStackTrace();
        java.lang.String fallback = null;
        for (int i = 0; i < trace.length; i++) {
            java.lang.StackTraceElement el = trace[i];
            if (isRunnerFrame(el.getClassName())) {
                continue;
            }
            java.lang.String file = el.getFileName();
            int line = el.getLineNumber();
            if (file != null && line > 0) {
                java.lang.String loc = file + ":" + line;
                if (el.getClassName().equals(testClass) || el.getClassName().startsWith(testClass + "$")) {
                    return loc;
                }
                if (fallback == null) {
                    fallback = loc;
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

    private static java.lang.String twoDigits(long v) {
        return v < 10L ? "0" + v : java.lang.Long.toString(v);
    }

    private static java.lang.String formatJson(int passed, int failed, long totalNanos, java.util.List<__JaResult> results) {
        java.lang.StringBuilder sb = new java.lang.StringBuilder();
        sb.append("{\n");
        sb.append("  \"passed\": ").append(passed).append(",\n");
        sb.append("  \"failed\": ").append(failed).append(",\n");
        sb.append("  \"duration_ms\": ").append(formatDecimal2(totalNanos)).append(",\n");
        sb.append("  \"tests\": [");
        for (int i = 0; i < results.size(); i++) {
            __JaResult r = results.get(i);
            if (i > 0) {
                sb.append(",");
            }
            sb.append("\n    {\n");
            sb.append("      \"class\": ").append(jsonString(r.className)).append(",\n");
            sb.append("      \"method\": ").append(jsonString(r.methodName)).append(",\n");
            sb.append("      \"status\": \"").append(r.passed ? "pass" : "fail").append("\",\n");
            sb.append("      \"duration_ms\": ").append(formatDecimal2(r.durationNanos));
            if (!r.passed) {
                sb.append(",\n      \"error\": ").append(jsonString(r.error));
                if (r.location != null) {
                    sb.append(",\n      \"location\": ").append(jsonString(r.location));
                }
                if (r.stack != null && !r.stack.isEmpty()) {
                    sb.append(",\n      \"stack\": [");
                    for (int j = 0; j < r.stack.size(); j++) {
                        if (j > 0) {
                            sb.append(", ");
                        }
                        sb.append(jsonString(r.stack.get(j)));
                    }
                    sb.append("]");
                }
            }
            sb.append("\n    }");
        }
        if (!results.isEmpty()) {
            sb.append("\n  ");
        }
        sb.append("]\n}");
        return sb.toString();
    }

    private static java.lang.String jsonString(java.lang.String s) {
        if (s == null) {
            return "null";
        }
        java.lang.StringBuilder sb = new java.lang.StringBuilder(s.length() + 2);
        sb.append('"');
        for (int i = 0; i < s.length(); i++) {
            char c = s.charAt(i);
            switch (c) {
                case '"': sb.append("\\\""); break;
                case '\\': sb.append("\\\\"); break;
                case '\b': sb.append("\\b"); break;
                case '\f': sb.append("\\f"); break;
                case '\n': sb.append("\\n"); break;
                case '\r': sb.append("\\r"); break;
                case '\t': sb.append("\\t"); break;
                default:
                    if (c < 0x20) {
                        final java.lang.String hex = "0123456789abcdef";
                        sb.append("\\u00");
                        sb.append(hex.charAt((c >> 4) & 0xf));
                        sb.append(hex.charAt(c & 0xf));
                    } else {
                        sb.append(c);
                    }
            }
        }
        sb.append('"');
        return sb.toString();
    }
}
`)

	files = append(files, sourceFile{
		RelPath: "__JaTestRunner.java",
		Bytes:   []byte(runner.String()),
	})
	sort.Slice(files, func(i, j int) bool {
		return files[i].RelPath < files[j].RelPath
	})
	return files
}

func javaStringLiteral(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch r {
		case '\\':
			b.WriteString(`\\`)
		case '"':
			b.WriteString(`\"`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte('"')
	return b.String()
}
