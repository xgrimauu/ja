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
	opts := []string{"-d", "/tmp/dir with spaces/out", "-encoding", "UTF-8"}
	files := []string{"/tmp/dir with spaces/Hello.java"}
	req := encodeCompileRequest(opts, files)
	if !strings.HasPrefix(req, "COMPILE 4 ") || !strings.HasSuffix(req, "\n") {
		t.Fatalf("unexpected encoded request: %q", req)
	}

	diag := "Hello.java:3: error: ';' expected\n        System.out.println(\"hi\")\n                                ^\n"
	line := fmt.Sprintf("ERR 12 %s", base64.StdEncoding.EncodeToString([]byte(diag)))
	resp, err := decodeCompileResponse(line)
	if err != nil {
		t.Fatalf("decodeCompileResponse: %v", err)
	}
	if resp.OK || resp.ElapsedMs != 12 || resp.Diagnostics != diag {
		t.Fatalf("unexpected decoded response: %+v", resp)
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
	srcPath := filepath.Join(workDir, "Hello.java")

	var warmDur time.Duration
	for i := 0; i < 6; i++ {
		outDir := filepath.Join(workDir, fmt.Sprintf("out-%d", i))
		if err := os.MkdirAll(outDir, 0o755); err != nil {
			t.Fatal(err)
		}
		src := fmt.Sprintf("public class Hello { public static void main(String[] args) { System.out.println(\"v%d\"); } }\n", i)
		if err := os.WriteFile(srcPath, []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
		t0 := time.Now()
		resp, err := worker.Compile([]string{"-d", outDir, "-encoding", "UTF-8"}, []string{srcPath})
		dt := time.Since(t0)
		if err != nil {
			t.Fatalf("compile #%d transport error: %v", i, err)
		}
		if !resp.OK {
			t.Fatalf("compile #%d failed: %s", i, resp.Diagnostics)
		}
		if _, err := os.Stat(filepath.Join(outDir, "Hello.class")); err != nil {
			t.Fatalf("compile #%d did not emit Hello.class: %v", i, err)
		}
		if i == 5 {
			warmDur = dt
		}
	}
	t.Logf("warm worker compile #6 took %s", warmDur)
	if warmDur > 200*time.Millisecond {
		t.Fatalf("expected warm worker compile under 200ms, took %s", warmDur)
	}

	// Syntax error must return OK=false with javac diagnostics and keep worker healthy.
	badOut := filepath.Join(workDir, "out-bad")
	_ = os.MkdirAll(badOut, 0o755)
	if err := os.WriteFile(srcPath, []byte("public class Hello { invalid syntax }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	badResp, err := worker.Compile([]string{"-d", badOut, "-encoding", "UTF-8"}, []string{srcPath})
	if err != nil {
		t.Fatalf("bad compile transport error: %v", err)
	}
	if badResp.OK {
		t.Fatal("expected compilation failure for invalid syntax")
	}
	if !strings.Contains(badResp.Diagnostics, "Hello.java") || !strings.Contains(badResp.Diagnostics, "error:") {
		t.Fatalf("expected javac diagnostics, got %q", badResp.Diagnostics)
	}

	// Worker must still compile cleanly after a failed compile.
	recoverOut := filepath.Join(workDir, "out-recover")
	_ = os.MkdirAll(recoverOut, 0o755)
	if err := os.WriteFile(srcPath, []byte("public class Hello { public static void main(String[] a) {} }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	recResp, err := worker.Compile([]string{"-d", recoverOut, "-encoding", "UTF-8"}, []string{srcPath})
	if err != nil || !recResp.OK {
		t.Fatalf("worker failed to recover: ok=%v err=%v diag=%s", recResp.OK, err, recResp.Diagnostics)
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
	srcPath := filepath.Join(workDir, "SocketTest.java")
	if err := os.WriteFile(srcPath, []byte("public class SocketTest { public static void main(String[] args) { System.out.println(\"v1\"); } }\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	res1, err := compileTarget(jdk, cacheDir, srcPath, CompileOptions{})
	if err != nil {
		t.Fatalf("first compile: %v", err)
	}
	if !res1.UsedWorker {
		t.Fatal("expected first compile to use socket worker daemon")
	}

	status := getDaemonStatus(jdk, cacheDir)
	if !status.Running || status.PID <= 0 {
		t.Fatalf("expected daemon running, got %+v", status)
	}

	// Edit source and verify second compile reuses warm worker fast.
	if err := os.WriteFile(srcPath, []byte("public class SocketTest { public static void main(String[] args) { System.out.println(\"v2\"); } }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	res2, err := compileTarget(jdk, cacheDir, srcPath, CompileOptions{})
	if err != nil {
		t.Fatalf("second compile: %v", err)
	}
	if !res2.UsedWorker || res2.CacheHit {
		t.Fatalf("expected warm worker miss compile, got %+v", res2)
	}
	t.Logf("socket daemon warm compile took %s", res2.Duration)

	stopped, err := stopDaemon(jdk, cacheDir)
	if err != nil || !stopped {
		t.Fatalf("stopDaemon: stopped=%v err=%v", stopped, err)
	}
}
