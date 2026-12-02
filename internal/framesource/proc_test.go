package framesource

import (
	"bufio"
	"io"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"testing"
	"time"
)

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
	default:
		os.Exit(2)
	}
	os.Exit(0)
}

func startHelperProcess(t *testing.T, mode string, guard *ChildGuard) (*exec.Cmd, io.WriteCloser) {
	t.Helper()

	cmd := exec.Command(os.Args[0], "-test.run=^TestProcHelperProcess$")
	cmd.Env = append(os.Environ(), "WARDREEL_PROC_HELPER="+mode)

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

func TestChildKilledWhenParentDies(t *testing.T) {
	guard, err := NewChildGuard(t.TempDir())
	if err != nil {
		t.Fatalf("NewChildGuard: %v", err)
	}

	cmd, stdin := startHelperProcess(t, "sleep", guard)
	defer func() { _ = stdin.Close() }()

	if runtime.GOOS == "windows" {
		waitCh := make(chan error, 1)
		go func() {
			waitCh <- cmd.Wait()
		}()

		// Closing the Job Object handle simulates wardreel dying or exiting.
		if err := guard.Close(); err != nil {
			t.Fatalf("guard.Close: %v", err)
		}
		// Close must be idempotent.
		if err := guard.Close(); err != nil {
			t.Fatalf("second guard.Close: %v", err)
		}

		start := time.Now()
		select {
		case <-waitCh:
			// On Windows, JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE terminates job
			// members with exit code 0, so cmd.Wait() returns nil. The proof
			// that the kernel killed the 60s-sleeping child is that it exited
			// promptly after guard.Close().
			if elapsed := time.Since(start); elapsed >= 2*time.Second {
				t.Fatalf("child exited too slowly after Job Object close: %v", elapsed)
			}
		case <-time.After(2 * time.Second):
			_ = cmd.Process.Kill()
			<-waitCh
			t.Fatalf("child process did not terminate after Job Object close")
		}
		return
	}

	// On Linux/macOS/other, verify Untrack and Close work cleanly.
	guard.Untrack(cmd.Process.Pid)
	if err := cmd.Process.Kill(); err != nil {
		t.Fatalf("Kill helper: %v", err)
	}
	_ = cmd.Wait()
	if err := guard.Close(); err != nil {
		t.Fatalf("guard.Close: %v", err)
	}
	if err := guard.Close(); err != nil {
		t.Fatalf("second guard.Close: %v", err)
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
