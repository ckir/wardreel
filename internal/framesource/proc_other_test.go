//go:build !windows && !linux

package framesource

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"
)

func readPIDFile(t *testing.T, path string) []int {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read pid file: %v", err)
	}
	var pids []int
	if err := json.Unmarshal(data, &pids); err != nil {
		t.Fatalf("parse pid file %q: %v", data, err)
	}
	return pids
}

func containsPID(pids []int, pid int) bool {
	for _, p := range pids {
		if p == pid {
			return true
		}
	}
	return false
}

func TestChildGuardTrackUntrackClose(t *testing.T) {
	dataDir := t.TempDir()
	pidFile := filepath.Join(dataDir, pidFileName)

	guard, err := NewChildGuard(dataDir)
	if err != nil {
		t.Fatalf("NewChildGuard: %v", err)
	}

	// startHelperProcess calls guard.Prepare and guard.Track.
	cmd, stdin := startHelperProcess(t, "sleep", guard)
	defer func() {
		_ = stdin.Close()
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	}()
	pid := cmd.Process.Pid

	if pids := readPIDFile(t, pidFile); !containsPID(pids, pid) {
		t.Fatalf("pid file %v does not contain child pid %d", pids, pid)
	}

	guard.Untrack(pid)
	if _, err := os.Stat(pidFile); err == nil {
		if pids := readPIDFile(t, pidFile); containsPID(pids, pid) {
			t.Fatalf("pid file %v still contains pid %d after Untrack", pids, pid)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stat pid file: %v", err)
	}

	// Re-track so Close has a file to remove.
	if err := guard.Track(cmd); err != nil {
		t.Fatalf("re-Track: %v", err)
	}
	if _, err := os.Stat(pidFile); err != nil {
		t.Fatalf("pid file missing after re-Track: %v", err)
	}

	if err := guard.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := os.Stat(pidFile); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("pid file still present after Close (stat err=%v)", err)
	}

	if err := guard.Track(cmd); err == nil {
		t.Fatalf("Track after Close returned nil error")
	}
	if _, err := os.Stat(pidFile); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("Track after Close recreated pid file (stat err=%v)", err)
	}
}

func TestCleanupOrphanedChildrenRemovesCorruptFile(t *testing.T) {
	dataDir := t.TempDir()
	pidFile := filepath.Join(dataDir, pidFileName)
	if err := os.WriteFile(pidFile, []byte("{not json"), 0o644); err != nil {
		t.Fatalf("write corrupt pid file: %v", err)
	}

	if err := CleanupOrphanedChildren(dataDir); err == nil {
		t.Fatalf("expected parse error for corrupt pid file")
	}
	if _, err := os.Stat(pidFile); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("corrupt pid file not removed (stat err=%v)", err)
	}
}

func TestCleanupOrphanedChildrenSkipsNonFFmpeg(t *testing.T) {
	dataDir := t.TempDir()
	pidFile := filepath.Join(dataDir, pidFileName)

	// Untracked helper: a live process whose name is not ffmpeg.
	cmd, stdin := startHelperProcess(t, "sleep", nil)
	waitCh := make(chan error, 1)
	go func() { waitCh <- cmd.Wait() }()
	defer func() {
		_ = stdin.Close()
		_ = cmd.Process.Kill()
		<-waitCh
	}()

	data := []byte("[" + strconv.Itoa(cmd.Process.Pid) + "]")
	if err := os.WriteFile(pidFile, data, 0o644); err != nil {
		t.Fatalf("write stale pid file: %v", err)
	}

	if err := CleanupOrphanedChildren(dataDir); err != nil {
		t.Fatalf("CleanupOrphanedChildren: %v", err)
	}
	if _, err := os.Stat(pidFile); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stale pid file not removed (stat err=%v)", err)
	}

	select {
	case err := <-waitCh:
		waitCh <- err // let the deferred cleanup drain it
		t.Fatalf("non-ffmpeg helper was killed by cleanup: %v", err)
	case <-time.After(300 * time.Millisecond):
		// Still alive, as expected.
	}
}
