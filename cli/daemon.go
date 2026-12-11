package main

import (
	"bufio"
	"crypto/sha256"
	_ "embed"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

//go:embed worker/ja-worker.jar
var workerJarBytes []byte

const workerMainClass = "worker.JaWorker"

type DaemonStatus struct {
	Running    bool   `json:"running"`
	PID        int    `json:"pid,omitempty"`
	SocketPath string `json:"socket_path"`
	JDKVersion string `json:"jdk_version"`
	JDKHome    string `json:"jdk_home"`
}

type workerResponse struct {
	OK          bool
	ElapsedMs   int64
	Diagnostics string
}

type daemonUnavailableError struct {
	err error
}

func (e daemonUnavailableError) Error() string { return e.err.Error() }
func (e daemonUnavailableError) Unwrap() error { return e.err }

func workerInstanceID(cacheDir string, jdk JDK) string {
	h := sha256.New()
	h.Write([]byte(cacheDir))
	h.Write([]byte{0})
	h.Write([]byte(jdk.Fingerprint))
	h.Write([]byte{0})
	h.Write(workerJarBytes)
	return hex.EncodeToString(h.Sum(nil))[:12]
}

func workerSocketPath(cacheDir string, jdk JDK) string {
	id := workerInstanceID(cacheDir, jdk)
	candidate := filepath.Join(cacheDir, "worker-"+id+".sock")
	if len(candidate) <= 95 {
		return candidate
	}
	return filepath.Join("/tmp", fmt.Sprintf("ja-%d-%s.sock", os.Getuid(), id))
}

func workerInfoPath(cacheDir string, jdk JDK) string {
	return filepath.Join(cacheDir, "worker-"+workerInstanceID(cacheDir, jdk)+".json")
}

func workerLockPath(cacheDir string, jdk JDK) string {
	return filepath.Join(cacheDir, "worker-"+workerInstanceID(cacheDir, jdk)+".lock")
}

func workerLogPath(cacheDir string, jdk JDK) string {
	return filepath.Join(cacheDir, "worker-"+workerInstanceID(cacheDir, jdk)+".log")
}

func ensureWorkerJar(cacheDir string) (string, error) {
	sum := sha256.Sum256(workerJarBytes)
	workerHash := hex.EncodeToString(sum[:])[:16]

	jarPath := filepath.Join(cacheDir, "worker", "ja-worker-"+workerHash+".jar")
	if info, err := os.Stat(jarPath); err == nil && info.Size() == int64(len(workerJarBytes)) {
		return jarPath, nil
	}

	if err := writeFileAtomic(jarPath, workerJarBytes); err != nil {
		return "", fmt.Errorf("install compiler worker jar: %w", err)
	}
	return jarPath, nil
}

func encodeCompileRequest(options, files []string) string {
	var b strings.Builder
	b.WriteString("COMPILE ")
	b.WriteString(strconv.Itoa(len(options)))
	for _, opt := range options {
		b.WriteByte(' ')
		b.WriteString(base64.StdEncoding.EncodeToString([]byte(opt)))
	}
	for _, file := range files {
		b.WriteByte(' ')
		b.WriteString(base64.StdEncoding.EncodeToString([]byte(file)))
	}
	b.WriteByte('\n')
	return b.String()
}

func encodeLintRequest(options, rules, files []string) string {
	var b strings.Builder
	b.WriteString("LINT ")
	b.WriteString(strconv.Itoa(len(options)))
	for _, opt := range options {
		b.WriteByte(' ')
		b.WriteString(base64.StdEncoding.EncodeToString([]byte(opt)))
	}
	b.WriteByte(' ')
	b.WriteString(strconv.Itoa(len(rules)))
	for _, rule := range rules {
		b.WriteByte(' ')
		b.WriteString(base64.StdEncoding.EncodeToString([]byte(rule)))
	}
	for _, file := range files {
		b.WriteByte(' ')
		b.WriteString(base64.StdEncoding.EncodeToString([]byte(file)))
	}
	b.WriteByte('\n')
	return b.String()
}

func decodeCompileResponse(line string) (workerResponse, error) {
	parts := strings.SplitN(strings.TrimRight(line, "\r\n"), " ", 3)
	if len(parts) < 3 {
		return workerResponse{}, fmt.Errorf("malformed worker response: %q", line)
	}
	elapsed, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil {
		return workerResponse{}, fmt.Errorf("invalid worker elapsed time: %w", err)
	}
	diagBytes, err := base64.StdEncoding.DecodeString(parts[2])
	if err != nil {
		return workerResponse{}, fmt.Errorf("decode worker diagnostics: %w", err)
	}
	return workerResponse{
		OK:          parts[0] == "OK",
		ElapsedMs:   elapsed,
		Diagnostics: string(diagBytes),
	}, nil
}

func sendWorkerLine(sockPath, line string, timeout time.Duration) (string, error) {
	conn, err := net.DialTimeout("unix", sockPath, timeout)
	if err != nil {
		return "", err
	}
	defer conn.Close()

	_ = conn.SetDeadline(time.Now().Add(timeout))
	if _, err := io.WriteString(conn, line); err != nil {
		return "", err
	}
	reader := bufio.NewReader(conn)
	resp, err := reader.ReadString('\n')
	if err != nil {
		return "", err
	}
	return strings.TrimRight(resp, "\r\n"), nil
}

func pingWorker(sockPath string) error {
	resp, err := sendWorkerLine(sockPath, "PING\n", 300*time.Millisecond)
	if err != nil {
		return err
	}
	if resp != "PONG" {
		return fmt.Errorf("unexpected ping response: %q", resp)
	}
	return nil
}

func daemonIdleSeconds() int {
	if raw := strings.TrimSpace(os.Getenv("JA_DAEMON_IDLE_SECONDS")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n >= 0 {
			return n
		}
	}
	return 300
}

func probeUnixSockets(cacheDir string) error {
	probePath := filepath.Join(cacheDir, fmt.Sprintf("probe-%d-%d.sock", os.Getpid(), time.Now().UnixNano()))
	if len(probePath) > 95 {
		probePath = filepath.Join("/tmp", fmt.Sprintf("ja-probe-%d-%d.sock", os.Getpid(), time.Now().UnixNano()))
	}
	_ = os.Remove(probePath)
	ln, err := net.Listen("unix", probePath)
	if err != nil {
		return err
	}
	defer func() {
		_ = ln.Close()
		_ = os.Remove(probePath)
	}()

	conn, err := net.DialTimeout("unix", probePath, 100*time.Millisecond)
	if err != nil {
		return err
	}
	_ = conn.Close()
	return nil
}

func ensureDaemonRunning(jdk JDK, cacheDir string) (string, error) {
	sockPath := workerSocketPath(cacheDir, jdk)
	if err := pingWorker(sockPath); err == nil {
		return sockPath, nil
	} else if errors.Is(err, syscall.EPERM) || errors.Is(err, syscall.EACCES) {
		return "", daemonUnavailableError{err: err}
	}

	if err := os.MkdirAll(cacheDir, 0o755); err != nil {
		return "", daemonUnavailableError{err: err}
	}
	if err := probeUnixSockets(cacheDir); err != nil {
		return "", daemonUnavailableError{err: err}
	}
	lockFile, err := os.OpenFile(workerLockPath(cacheDir, jdk), os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return "", daemonUnavailableError{err: err}
	}
	defer lockFile.Close()
	if err := syscall.Flock(int(lockFile.Fd()), syscall.LOCK_EX); err != nil {
		return "", daemonUnavailableError{err: err}
	}
	defer syscall.Flock(int(lockFile.Fd()), syscall.LOCK_UN)

	if err := pingWorker(sockPath); err == nil {
		return sockPath, nil
	}

	workerJar, err := ensureWorkerJar(cacheDir)
	if err != nil {
		return "", daemonUnavailableError{err: err}
	}

	_ = os.Remove(sockPath)
	logFile, err := os.OpenFile(workerLogPath(cacheDir, jdk), os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return "", daemonUnavailableError{err: err}
	}
	defer logFile.Close()

	cmd := exec.Command(
		jdk.Java,
		"-Xmx128m",
		"-cp", workerJar,
		workerMainClass,
		"--socket", sockPath,
		"--idle-seconds", strconv.Itoa(daemonIdleSeconds()),
	)
	cmd.Stdin = nil
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}

	if err := cmd.Start(); err != nil {
		return "", daemonUnavailableError{err: err}
	}

	exited := make(chan error, 1)
	go func() {
		exited <- cmd.Wait()
	}()

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if err := pingWorker(sockPath); err == nil {
			info := DaemonStatus{
				Running:    true,
				PID:        cmd.Process.Pid,
				SocketPath: sockPath,
				JDKVersion: jdk.Version,
				JDKHome:    jdk.Home,
			}
			if encoded, err := json.Marshal(info); err == nil {
				_ = os.WriteFile(workerInfoPath(cacheDir, jdk), encoded, 0o644)
			}
			return sockPath, nil
		} else if errors.Is(err, syscall.EPERM) || errors.Is(err, syscall.EACCES) {
			_ = cmd.Process.Kill()
			_ = os.Remove(sockPath)
			return "", daemonUnavailableError{err: err}
		}

		select {
		case waitErr := <-exited:
			_ = os.Remove(sockPath)
			return "", daemonUnavailableError{err: fmt.Errorf("compiler daemon exited early: %w", waitErr)}
		case <-time.After(15 * time.Millisecond):
		}
	}

	_ = cmd.Process.Kill()
	_ = os.Remove(sockPath)
	return "", daemonUnavailableError{err: errors.New("timed out waiting for compiler daemon")}
}

func compileViaDaemon(jdk JDK, cacheDir string, options, files []string) (workerResponse, error) {
	sockPath, err := ensureDaemonRunning(jdk, cacheDir)
	if err != nil {
		return workerResponse{}, err
	}

	req := encodeCompileRequest(options, files)
	respLine, err := sendWorkerLine(sockPath, req, 60*time.Second)
	if err != nil {
		return workerResponse{}, daemonUnavailableError{err: err}
	}
	return decodeCompileResponse(respLine)
}

func lintViaDaemon(jdk JDK, cacheDir string, options, rules, files []string) (workerResponse, error) {
	sockPath, err := ensureDaemonRunning(jdk, cacheDir)
	if err != nil {
		return workerResponse{}, err
	}

	req := encodeLintRequest(options, rules, files)
	respLine, err := sendWorkerLine(sockPath, req, 60*time.Second)
	if err != nil {
		return workerResponse{}, daemonUnavailableError{err: err}
	}
	return decodeCompileResponse(respLine)
}

func lintViaStdio(jdk JDK, cacheDir string, options, rules, files []string) (workerResponse, error) {
	worker, err := startStdioWorker(jdk, cacheDir)
	if err != nil {
		return workerResponse{}, err
	}
	defer worker.Close()
	return worker.Lint(options, rules, files)
}

func getDaemonStatus(jdk JDK, cacheDir string) DaemonStatus {
	sockPath := workerSocketPath(cacheDir, jdk)
	status := DaemonStatus{
		SocketPath: sockPath,
		JDKVersion: jdk.Version,
		JDKHome:    jdk.Home,
	}
	if raw, err := os.ReadFile(workerInfoPath(cacheDir, jdk)); err == nil {
		var saved DaemonStatus
		if json.Unmarshal(raw, &saved) == nil {
			status.PID = saved.PID
		}
	}
	if pingWorker(sockPath) == nil {
		status.Running = true
	} else {
		status.PID = 0
	}
	return status
}

func stopDaemon(jdk JDK, cacheDir string) (bool, error) {
	sockPath := workerSocketPath(cacheDir, jdk)
	var savedPID int
	if raw, err := os.ReadFile(workerInfoPath(cacheDir, jdk)); err == nil {
		var saved DaemonStatus
		if json.Unmarshal(raw, &saved) == nil {
			savedPID = saved.PID
		}
	}

	stopped := false
	if resp, err := sendWorkerLine(sockPath, "STOP\n", 1*time.Second); err == nil && resp == "BYE" {
		stopped = true
	} else if savedPID > 0 {
		if proc, err := os.FindProcess(savedPID); err == nil {
			if err := proc.Signal(syscall.SIGTERM); err == nil {
				stopped = true
			}
		}
	}

	if stopped && savedPID > 0 {
		deadline := time.Now().Add(500 * time.Millisecond)
		for time.Now().Before(deadline) {
			if err := syscall.Kill(savedPID, 0); err != nil {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
	}

	_ = os.Remove(sockPath)
	_ = os.Remove(workerInfoPath(cacheDir, jdk))
	return stopped, nil
}

// StdioWorker runs JaWorker over stdin/stdout pipes for direct in-process testing
// and environments where Unix domain sockets are restricted.
type StdioWorker struct {
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	stdout *bufio.Reader
}

func startStdioWorker(jdk JDK, cacheDir string) (*StdioWorker, error) {
	workerJar, err := ensureWorkerJar(cacheDir)
	if err != nil {
		return nil, err
	}
	cmd := exec.Command(jdk.Java, "-Xmx128m", "-cp", workerJar, workerMainClass, "--stdio")
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	return &StdioWorker{
		cmd:    cmd,
		stdin:  stdin,
		stdout: bufio.NewReader(stdoutPipe),
	}, nil
}

func (w *StdioWorker) Ping() error {
	if _, err := io.WriteString(w.stdin, "PING\n"); err != nil {
		return err
	}
	line, err := w.stdout.ReadString('\n')
	if err != nil {
		return err
	}
	if strings.TrimRight(line, "\r\n") != "PONG" {
		return fmt.Errorf("unexpected ping reply: %q", line)
	}
	return nil
}

func (w *StdioWorker) Compile(options, files []string) (workerResponse, error) {
	if _, err := io.WriteString(w.stdin, encodeCompileRequest(options, files)); err != nil {
		return workerResponse{}, err
	}
	line, err := w.stdout.ReadString('\n')
	if err != nil {
		return workerResponse{}, err
	}
	return decodeCompileResponse(line)
}

func (w *StdioWorker) Lint(options, rules, files []string) (workerResponse, error) {
	if _, err := io.WriteString(w.stdin, encodeLintRequest(options, rules, files)); err != nil {
		return workerResponse{}, err
	}
	line, err := w.stdout.ReadString('\n')
	if err != nil {
		return workerResponse{}, err
	}
	return decodeCompileResponse(line)
}

func (w *StdioWorker) Close() error {
	_, _ = io.WriteString(w.stdin, "STOP\n")
	_ = w.stdin.Close()
	return w.cmd.Wait()
}
