package framesource

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

func helperEnv(mode, dataDir string) []string {
	base := os.Environ()
	env := make([]string, 0, len(base)+2)
	for _, kv := range base {
		if strings.HasPrefix(kv, "WARDREEL_PROC_HELPER=") || strings.HasPrefix(kv, "WARDREEL_PROC_DATA_DIR=") {
			continue
		}
		env = append(env, kv)
	}
	env = append(env, "WARDREEL_PROC_HELPER="+mode)
	if dataDir != "" {
		env = append(env, "WARDREEL_PROC_DATA_DIR="+dataDir)
	}
	return env
}

func runParentHelper() {
	// Keep the spawning OS thread alive until the process dies so Linux
	// PR_SET_PDEATHSIG triggers only on actual parent process death.
	runtime.LockOSThread()

	guard, err := NewChildGuard(os.Getenv("WARDREEL_PROC_DATA_DIR"))
	if err != nil {
		os.Exit(3)
	}
	defer func() { _ = guard.Close() }()

	child := exec.Command(os.Args[0], "-test.run=^TestProcHelperProcess$")
	child.Env = helperEnv("sleep", "")
	childStdout, err := child.StdoutPipe()
	if err != nil {
		os.Exit(4)
	}

	guard.Prepare(child)
	if err := child.Start(); err != nil {
		os.Exit(5)
	}
	if err := guard.Track(child); err != nil {
		_ = child.Process.Kill()
		_ = child.Wait()
		os.Exit(6)
	}

	line, err := bufio.NewReader(childStdout).ReadString('\n')
	if err != nil || strings.TrimSpace(line) != "READY" {
		_ = child.Process.Kill()
		_ = child.Wait()
		os.Exit(7)
	}

	_, _ = fmt.Fprintf(os.Stdout, "READY %d\n", child.Process.Pid)
	time.Sleep(60 * time.Second)
}

// TestProcHelperProcess is not a real test; it is invoked as a subprocess by
// the child process lifecycle tests in this file.
func TestProcHelperProcess(t *testing.T) {
	mode := os.Getenv("WARDREEL_PROC_HELPER")
	if mode == "" {
		return
	}

	switch mode {
	case "sleep":
		// Signal readiness, ignore stdin, and sleep long enough to simulate a hung child.
		_, _ = os.Stdout.WriteString("READY\n")
		time.Sleep(60 * time.Second)
	case "exit_on_eof":
		_, _ = os.Stdout.WriteString("READY\n")
		_, _ = io.Copy(io.Discard, os.Stdin)
	case "parent":
		runParentHelper()
	default:
		os.Exit(2)
	}
	os.Exit(0)
}

func startHelperProcess(t *testing.T, mode string, guard *ChildGuard) (*exec.Cmd, io.WriteCloser) {
	t.Helper()

	cmd := exec.Command(os.Args[0], "-test.run=^TestProcHelperProcess$")
	cmd.Env = helperEnv(mode, "")

	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatalf("StdinPipe: %v", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatalf("StdoutPipe: %v", err)
	}

	if guard != nil {
		guard.Prepare(cmd)
	}
	if err := cmd.Start(); err != nil {
		t.Fatalf("Start helper (%s): %v", mode, err)
	}
	if guard != nil {
		if err := guard.Track(cmd); err != nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
			t.Fatalf("Track helper (%s): %v", mode, err)
		}
	}

	// Wait for the helper to signal readiness so we know it is running.
	readyCh := make(chan string, 1)
	go func() {
		line, _ := bufio.NewReader(stdout).ReadString('\n')
		readyCh <- strings.TrimSpace(line)
	}()

	select {
	case line := <-readyCh:
		if line != "READY" {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
			t.Fatalf("helper (%s) unexpected readiness line: %q", mode, line)
		}
	case <-time.After(5 * time.Second):
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		t.Fatalf("timed out waiting for helper (%s) to become ready", mode)
	}

	return cmd, stdin
}

func startParentHelperProcess(t *testing.T, dataDir string) (*exec.Cmd, int) {
	t.Helper()

	cmd := exec.Command(os.Args[0], "-test.run=^TestProcHelperProcess$")
	cmd.Env = helperEnv("parent", dataDir)

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatalf("StdoutPipe: %v", err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatalf("Start parent helper: %v", err)
	}

	readyCh := make(chan string, 1)
	go func() {
		line, _ := bufio.NewReader(stdout).ReadString('\n')
		readyCh <- strings.TrimSpace(line)
	}()

	var line string
	select {
	case line = <-readyCh:
	case <-time.After(5 * time.Second):
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		t.Fatalf("timed out waiting for parent helper to become ready")
	}

	pidStr, ok := strings.CutPrefix(line, "READY ")
	if !ok {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		t.Fatalf("parent helper unexpected readiness line: %q", line)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(pidStr))
	if err != nil || pid <= 0 {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		t.Fatalf("parent helper invalid grandchild pid %q: %v", pidStr, err)
	}
	return cmd, pid
}

func TestChildKilledWhenParentDies(t *testing.T) {
	if runtime.GOOS != "windows" && runtime.GOOS != "linux" {
		t.Skipf("parent-death kernel signal not supported on %s; covered by CleanupOrphanedChildren", runtime.GOOS)
	}

	parentCmd, grandchildPID := startParentHelperProcess(t, t.TempDir())
	parentReaped := false
	t.Cleanup(func() {
		if !parentReaped {
			_ = parentCmd.Process.Kill()
			_ = parentCmd.Wait()
		}
	})

	waitDead := watchProcessExit(t, grandchildPID)

	start := time.Now()
	if err := parentCmd.Process.Kill(); err != nil {
		t.Fatalf("Kill parent helper: %v", err)
	}
	_ = parentCmd.Wait()
	parentReaped = true

	if err := waitDead(2 * time.Second); err != nil {
		t.Fatalf("grandchild survived parent death: %v", err)
	}
	if elapsed := time.Since(start); elapsed >= 2*time.Second {
		t.Fatalf("grandchild exited too slowly after parent death: %v", elapsed)
	}
}

func TestChildGuardCloseTerminatesChildren(t *testing.T) {
	guard, err := NewChildGuard(t.TempDir())
	if err != nil {
		t.Fatalf("NewChildGuard: %v", err)
	}

	if runtime.GOOS == "linux" {
		// On Linux, ChildGuard.Close is a no-op (Pdeathsig + StopProcess handle child termination).
		if err := guard.Close(); err != nil {
			t.Fatalf("guard.Close: %v", err)
		}
		if err := guard.Close(); err != nil {
			t.Fatalf("second guard.Close: %v", err)
		}
		return
	}

	cmd, stdin := startHelperProcess(t, "sleep", guard)
	defer func() { _ = stdin.Close() }()

	waitCh := make(chan error, 1)
	go func() {
		waitCh <- cmd.Wait()
	}()

	start := time.Now()
	if err := guard.Close(); err != nil {
		t.Fatalf("guard.Close: %v", err)
	}
	// Close must be idempotent.
	if err := guard.Close(); err != nil {
		t.Fatalf("second guard.Close: %v", err)
	}

	select {
	case <-waitCh:
		if elapsed := time.Since(start); elapsed >= 2*time.Second {
			t.Fatalf("child exited too slowly after guard.Close: %v", elapsed)
		}
	case <-time.After(2 * time.Second):
		_ = cmd.Process.Kill()
		<-waitCh
		t.Fatalf("child process did not terminate after guard.Close")
	}
}

type trackingCloser struct {
	closed bool
}

func (c *trackingCloser) Close() error {
	c.closed = true
	return nil
}

func TestStopProcessNilCmd(t *testing.T) {
	if err := StopProcess(nil, nil, nil, 0); err != nil {
		t.Fatalf("StopProcess(nil, nil, nil, 0) = %v, want nil", err)
	}

	stdin := &trackingCloser{}
	if err := StopProcess(nil, stdin, nil, 0); err != nil {
		t.Fatalf("StopProcess(nil, stdin, nil, 0) = %v, want nil", err)
	}
	if !stdin.closed {
		t.Fatalf("StopProcess(nil, stdin, nil, 0) did not close stdin")
	}
}

func TestStopProcessDefaultTimeout(t *testing.T) {
	cmd, stdin := startHelperProcess(t, "sleep", nil)

	start := time.Now()
	err := StopProcess(cmd, stdin, nil, 0)
	elapsed := time.Since(start)

	if err == nil {
		t.Fatalf("expected non-nil error when hung child is killed after DefaultStopTimeout")
	}
	if elapsed < 1800*time.Millisecond || elapsed >= 3500*time.Millisecond {
		t.Fatalf("StopProcess with timeout<=0 took %v, expected ~%v", elapsed, DefaultStopTimeout)
	}
}

func TestStopKillsHungChildWithinTwoSeconds(t *testing.T) {
	if DefaultStopTimeout != 2*time.Second {
		t.Fatalf("DefaultStopTimeout = %v, want 2s", DefaultStopTimeout)
	}

	cmd, stdin := startHelperProcess(t, "sleep", nil)

	start := time.Now()
	err := StopProcess(cmd, stdin, nil, 150*time.Millisecond)
	elapsed := time.Since(start)

	if err == nil {
		t.Fatalf("expected non-nil error when hung child is killed")
	}
	if elapsed >= time.Second {
		t.Fatalf("StopProcess took %v, expected < 1s", elapsed)
	}
}

func TestStopProcessCleanExit(t *testing.T) {
	cmd, stdin := startHelperProcess(t, "exit_on_eof", nil)

	start := time.Now()
	err := StopProcess(cmd, stdin, nil, 5*time.Second)
	elapsed := time.Since(start)

	if err != nil {
		t.Fatalf("expected nil error on clean exit, got: %v", err)
	}
	if elapsed >= 5*time.Second {
		t.Fatalf("clean StopProcess took %v, expected < 5s", elapsed)
	}
}

func TestStopProcessWithExistingWaitCh(t *testing.T) {
	cmd, stdin := startHelperProcess(t, "sleep", nil)

	waitCh := make(chan error, 1)
	go func() {
		waitCh <- cmd.Wait()
	}()

	start := time.Now()
	err := StopProcess(cmd, stdin, waitCh, 150*time.Millisecond)
	elapsed := time.Since(start)

	if err == nil {
		t.Fatalf("expected non-nil error when hung child is killed via waitCh")
	}
	if elapsed >= time.Second {
		t.Fatalf("StopProcess with waitCh took %v, expected < 1s", elapsed)
	}
}

func TestCleanupOrphanedChildrenNoOp(t *testing.T) {
	if err := CleanupOrphanedChildren(t.TempDir()); err != nil {
		t.Fatalf("CleanupOrphanedChildren: %v", err)
	}
}
