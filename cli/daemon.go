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

func (daemonErr daemonUnavailableError) Error() string { return daemonErr.err.Error() }
func (daemonErr daemonUnavailableError) Unwrap() error { return daemonErr.err }

func workerInstanceID(cacheDir string, jdk JDK) string {
	hasher := sha256.New()
	hasher.Write([]byte(cacheDir))
	hasher.Write([]byte{0})
	hasher.Write([]byte(jdk.Fingerprint))
	hasher.Write([]byte{0})
	hasher.Write(workerJarBytes)
	return hex.EncodeToString(hasher.Sum(nil))[:12]
}

func workerSocketPath(cacheDir string, jdk JDK) string {
	instanceID := workerInstanceID(cacheDir, jdk)
	candidate := filepath.Join(cacheDir, "worker-"+instanceID+".sock")
	if len(candidate) <= 95 {
		return candidate
	}
	return filepath.Join("/tmp", fmt.Sprintf("ja-%d-%s.sock", os.Getuid(), instanceID))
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
	var builder strings.Builder
	builder.WriteString("COMPILE ")
	builder.WriteString(strconv.Itoa(len(options)))
	for _, option := range options {
		builder.WriteByte(' ')
		builder.WriteString(base64.StdEncoding.EncodeToString([]byte(option)))
	}
	for _, file := range files {
		builder.WriteByte(' ')
		builder.WriteString(base64.StdEncoding.EncodeToString([]byte(file)))
	}
	builder.WriteByte('\n')
	return builder.String()
}

func encodeLintRequest(options, rules, files []string) string {
	var builder strings.Builder
	builder.WriteString("LINT ")
	builder.WriteString(strconv.Itoa(len(options)))
	for _, option := range options {
		builder.WriteByte(' ')
		builder.WriteString(base64.StdEncoding.EncodeToString([]byte(option)))
	}
	builder.WriteByte(' ')
	builder.WriteString(strconv.Itoa(len(rules)))
	for _, rule := range rules {
		builder.WriteByte(' ')
		builder.WriteString(base64.StdEncoding.EncodeToString([]byte(rule)))
	}
	for _, file := range files {
		builder.WriteByte(' ')
		builder.WriteString(base64.StdEncoding.EncodeToString([]byte(file)))
	}
	builder.WriteByte('\n')
	return builder.String()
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
	diagnosticsBytes, err := base64.StdEncoding.DecodeString(parts[2])
	if err != nil {
		return workerResponse{}, fmt.Errorf("decode worker diagnostics: %w", err)
	}
	return workerResponse{
		OK:          parts[0] == "OK",
		ElapsedMs:   elapsed,
		Diagnostics: string(diagnosticsBytes),
	}, nil
}

func sendWorkerLine(socketPath, line string, timeout time.Duration) (string, error) {
	conn, err := net.DialTimeout("unix", socketPath, timeout)
	if err != nil {
		return "", err
	}
	defer conn.Close()

	_ = conn.SetDeadline(time.Now().Add(timeout))
	if _, err := io.WriteString(conn, line); err != nil {
		return "", err
	}
	reader := bufio.NewReader(conn)
	response, err := reader.ReadString('\n')
	if err != nil {
		return "", err
	}
	return strings.TrimRight(response, "\r\n"), nil
}

func pingWorker(socketPath string) error {
	response, err := sendWorkerLine(socketPath, "PING\n", 300*time.Millisecond)
	if err != nil {
		return err
	}
	if response != "PONG" {
		return fmt.Errorf("unexpected ping response: %q", response)
	}
	return nil
}

func daemonIdleSeconds() int {
	if raw := strings.TrimSpace(os.Getenv("JA_DAEMON_IDLE_SECONDS")); raw != "" {
		if seconds, err := strconv.Atoi(raw); err == nil && seconds >= 0 {
			return seconds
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
	listener, err := net.Listen("unix", probePath)
	if err != nil {
		return err
	}
	defer func() {
		_ = listener.Close()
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
	socketPath := workerSocketPath(cacheDir, jdk)
	if err := pingWorker(socketPath); err == nil {
		return socketPath, nil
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

	if err := pingWorker(socketPath); err == nil {
		return socketPath, nil
	}

	workerJar, err := ensureWorkerJar(cacheDir)
	if err != nil {
		return "", daemonUnavailableError{err: err}
	}

	_ = os.Remove(socketPath)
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
		"--socket", socketPath,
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
		if err := pingWorker(socketPath); err == nil {
			info := DaemonStatus{
				Running:    true,
				PID:        cmd.Process.Pid,
				SocketPath: socketPath,
				JDKVersion: jdk.Version,
				JDKHome:    jdk.Home,
			}
			if encoded, err := json.Marshal(info); err == nil {
				_ = os.WriteFile(workerInfoPath(cacheDir, jdk), encoded, 0o644)
			}
			return socketPath, nil
		} else if errors.Is(err, syscall.EPERM) || errors.Is(err, syscall.EACCES) {
			_ = cmd.Process.Kill()
			_ = os.Remove(socketPath)
			return "", daemonUnavailableError{err: err}
		}

		select {
		case waitErr := <-exited:
			_ = os.Remove(socketPath)
			return "", daemonUnavailableError{err: fmt.Errorf("compiler daemon exited early: %w", waitErr)}
		case <-time.After(15 * time.Millisecond):
		}
	}

	_ = cmd.Process.Kill()
	_ = os.Remove(socketPath)
	return "", daemonUnavailableError{err: errors.New("timed out waiting for compiler daemon")}
}

func compileViaDaemon(jdk JDK, cacheDir string, options, files []string) (workerResponse, error) {
	socketPath, err := ensureDaemonRunning(jdk, cacheDir)
	if err != nil {
		return workerResponse{}, err
	}

	request := encodeCompileRequest(options, files)
	responseLine, err := sendWorkerLine(socketPath, request, 60*time.Second)
	if err != nil {
		return workerResponse{}, daemonUnavailableError{err: err}
	}
	return decodeCompileResponse(responseLine)
}

func lintViaDaemon(jdk JDK, cacheDir string, options, rules, files []string) (workerResponse, error) {
	socketPath, err := ensureDaemonRunning(jdk, cacheDir)
	if err != nil {
		return workerResponse{}, err
	}

	request := encodeLintRequest(options, rules, files)
	responseLine, err := sendWorkerLine(socketPath, request, 60*time.Second)
	if err != nil {
		return workerResponse{}, daemonUnavailableError{err: err}
	}
	return decodeCompileResponse(responseLine)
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
	socketPath := workerSocketPath(cacheDir, jdk)
	status := DaemonStatus{
		SocketPath: socketPath,
		JDKVersion: jdk.Version,
		JDKHome:    jdk.Home,
	}
	if raw, err := os.ReadFile(workerInfoPath(cacheDir, jdk)); err == nil {
		var saved DaemonStatus
		if json.Unmarshal(raw, &saved) == nil {
			status.PID = saved.PID
		}
	}
	if pingWorker(socketPath) == nil {
		status.Running = true
	} else {
		status.PID = 0
	}
	return status
}

func stopDaemon(jdk JDK, cacheDir string) (bool, error) {
	socketPath := workerSocketPath(cacheDir, jdk)
	var savedPID int
	if raw, err := os.ReadFile(workerInfoPath(cacheDir, jdk)); err == nil {
		var saved DaemonStatus
		if json.Unmarshal(raw, &saved) == nil {
			savedPID = saved.PID
		}
	}

	stopped := false
	if response, err := sendWorkerLine(socketPath, "STOP\n", 1*time.Second); err == nil && response == "BYE" {
		stopped = true
	} else if savedPID > 0 {
		if process, err := os.FindProcess(savedPID); err == nil {
			if err := process.Signal(syscall.SIGTERM); err == nil {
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

	_ = os.Remove(socketPath)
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

func (worker *StdioWorker) Ping() error {
	if _, err := io.WriteString(worker.stdin, "PING\n"); err != nil {
		return err
	}
	line, err := worker.stdout.ReadString('\n')
	if err != nil {
		return err
	}
	if strings.TrimRight(line, "\r\n") != "PONG" {
		return fmt.Errorf("unexpected ping reply: %q", line)
	}
	return nil
}

func (worker *StdioWorker) Compile(options, files []string) (workerResponse, error) {
	if _, err := io.WriteString(worker.stdin, encodeCompileRequest(options, files)); err != nil {
		return workerResponse{}, err
	}
	line, err := worker.stdout.ReadString('\n')
	if err != nil {
		return workerResponse{}, err
	}
	return decodeCompileResponse(line)
}

func (worker *StdioWorker) Lint(options, rules, files []string) (workerResponse, error) {
	if _, err := io.WriteString(worker.stdin, encodeLintRequest(options, rules, files)); err != nil {
		return workerResponse{}, err
	}
	line, err := worker.stdout.ReadString('\n')
	if err != nil {
		return workerResponse{}, err
	}
	return decodeCompileResponse(line)
}

func (worker *StdioWorker) Close() error {
	_, _ = io.WriteString(worker.stdin, "STOP\n")
	_ = worker.stdin.Close()
	return worker.cmd.Wait()
}
