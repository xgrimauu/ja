package main

import (
	"encoding/base64"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestWorkerProtocolRoundTrip(t *testing.T) {
	options := []string{"-d", "/tmp/dir with spaces/out", "-encoding", "UTF-8"}
	files := []string{"/tmp/dir with spaces/Hello.java"}
	request := encodeCompileRequest(options, files)
	if !strings.HasPrefix(request, "COMPILE 4 ") || !strings.HasSuffix(request, "\n") {
		t.Fatalf("unexpected encoded request: %q", request)
	}

	diagnostics := "Hello.java:3: error: ';' expected\n        System.out.println(\"hi\")\n                                ^\n"
	line := fmt.Sprintf("ERR 12 %s", base64.StdEncoding.EncodeToString([]byte(diagnostics)))
	response, err := decodeCompileResponse(line)
	if err != nil {
		t.Fatalf("decodeCompileResponse: %v", err)
	}
	if response.OK || response.ElapsedMs != 12 || response.Diagnostics != diagnostics {
		t.Fatalf("unexpected decoded response: %+v", response)
	}
}

func TestStdioWorkerWarmCompilesAndErrorRecovery(t *testing.T) {
	cacheDir := t.TempDir()
	jdk, err := detectJDK(cacheDir)
	if err != nil {
		t.Fatalf("detectJDK: %v", err)
	}

	worker, err := startStdioWorker(jdk, cacheDir)
	if err != nil {
		t.Fatalf("startStdioWorker: %v", err)
	}
	defer worker.Close()

	if err := worker.Ping(); err != nil {
		t.Fatalf("Ping: %v", err)
	}

	workDir := t.TempDir()
	sourcePath := filepath.Join(workDir, "Hello.java")

	var warmDuration time.Duration
	for i := 0; i < 6; i++ {
		outputDir := filepath.Join(workDir, fmt.Sprintf("out-%d", i))
		if err := os.MkdirAll(outputDir, 0o755); err != nil {
			t.Fatal(err)
		}
		source := fmt.Sprintf("public class Hello { public static void main(String[] args) { System.out.println(\"v%d\"); } }\n", i)
		if err := os.WriteFile(sourcePath, []byte(source), 0o644); err != nil {
			t.Fatal(err)
		}
		compileStart := time.Now()
		response, err := worker.Compile([]string{"-d", outputDir, "-encoding", "UTF-8"}, []string{sourcePath})
		elapsed := time.Since(compileStart)
		if err != nil {
			t.Fatalf("compile #%d transport error: %v", i, err)
		}
		if !response.OK {
			t.Fatalf("compile #%d failed: %s", i, response.Diagnostics)
		}
		if _, err := os.Stat(filepath.Join(outputDir, "Hello.class")); err != nil {
			t.Fatalf("compile #%d did not emit Hello.class: %v", i, err)
		}
		if i == 5 {
			warmDuration = elapsed
		}
	}
	t.Logf("warm worker compile #6 took %s", warmDuration)
	if warmDuration > 200*time.Millisecond {
		t.Fatalf("expected warm worker compile under 200ms, took %s", warmDuration)
	}

	// Syntax error must return OK=false with javac diagnostics and keep worker healthy.
	badOutputDir := filepath.Join(workDir, "out-bad")
	_ = os.MkdirAll(badOutputDir, 0o755)
	if err := os.WriteFile(sourcePath, []byte("public class Hello { invalid syntax }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	badResponse, err := worker.Compile([]string{"-d", badOutputDir, "-encoding", "UTF-8"}, []string{sourcePath})
	if err != nil {
		t.Fatalf("bad compile transport error: %v", err)
	}
	if badResponse.OK {
		t.Fatal("expected compilation failure for invalid syntax")
	}
	if !strings.Contains(badResponse.Diagnostics, "Hello.java") || !strings.Contains(badResponse.Diagnostics, "error:") {
		t.Fatalf("expected javac diagnostics, got %q", badResponse.Diagnostics)
	}

	// Worker must still compile cleanly after a failed compile.
	recoverOutputDir := filepath.Join(workDir, "out-recover")
	_ = os.MkdirAll(recoverOutputDir, 0o755)
	if err := os.WriteFile(sourcePath, []byte("public class Hello { public static void main(String[] a) {} }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	recoverResponse, err := worker.Compile([]string{"-d", recoverOutputDir, "-encoding", "UTF-8"}, []string{sourcePath})
	if err != nil || !recoverResponse.OK {
		t.Fatalf("worker failed to recover: ok=%v err=%v diag=%s", recoverResponse.OK, err, recoverResponse.Diagnostics)
	}
}

func TestSocketDaemonEndToEndWhenAllowed(t *testing.T) {
	cacheDir := t.TempDir()
	if err := probeUnixSockets(cacheDir); err != nil {
		t.Skipf("skipping Unix socket daemon test in restricted environment: %v", err)
	}

	jdk, err := detectJDK(cacheDir)
	if err != nil {
		t.Fatalf("detectJDK: %v", err)
	}
	defer stopDaemon(jdk, cacheDir)

	workDir := t.TempDir()
	sourcePath := filepath.Join(workDir, "SocketTest.java")
	if err := os.WriteFile(sourcePath, []byte("public class SocketTest { public static void main(String[] args) { System.out.println(\"v1\"); } }\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	firstResult, err := compileTarget(jdk, cacheDir, sourcePath, CompileOptions{})
	if err != nil {
		t.Fatalf("first compile: %v", err)
	}
	if !firstResult.UsedWorker {
		t.Fatal("expected first compile to use socket worker daemon")
	}

	status := getDaemonStatus(jdk, cacheDir)
	if !status.Running || status.PID <= 0 {
		t.Fatalf("expected daemon running, got %+v", status)
	}

	// Edit source and verify second compile reuses warm worker fast.
	if err := os.WriteFile(sourcePath, []byte("public class SocketTest { public static void main(String[] args) { System.out.println(\"v2\"); } }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	secondResult, err := compileTarget(jdk, cacheDir, sourcePath, CompileOptions{})
	if err != nil {
		t.Fatalf("second compile: %v", err)
	}
	if !secondResult.UsedWorker || secondResult.CacheHit {
		t.Fatalf("expected warm worker miss compile, got %+v", secondResult)
	}
	t.Logf("socket daemon warm compile took %s", secondResult.Duration)

	stopped, err := stopDaemon(jdk, cacheDir)
	if err != nil || !stopped {
		t.Fatalf("stopDaemon: stopped=%v err=%v", stopped, err)
	}
}
