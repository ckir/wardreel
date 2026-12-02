//go:build !windows && !linux

package framesource

import (
	"bufio"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func readPIDFile(t *testing.T, path string) []trackedPID {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read pid file: %v", err)
	}
	var entries []trackedPID
	if err := json.Unmarshal(data, &entries); err != nil {
		t.Fatalf("parse pid file %q: %v", data, err)
	}
	return entries
}

func containsPID(entries []trackedPID, pid int) bool {
	for _, entry := range entries {
		if entry.PID == pid {
			return true
		}
	}
	return false
}

func startFFmpegNamedHelperProcess(t *testing.T, guard *ChildGuard) (*exec.Cmd, io.WriteCloser, chan error) {
	t.Helper()

	ffmpegPath := filepath.Join(t.TempDir(), "ffmpeg")
	src, err := os.Open(os.Args[0])
	if err != nil {
		t.Fatalf("open test binary: %v", err)
	}
	dst, err := os.OpenFile(ffmpegPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o755)
	if err != nil {
		_ = src.Close()
		t.Fatalf("create ffmpeg copy: %v", err)
	}
	if _, err := io.Copy(dst, src); err != nil {
		_ = dst.Close()
		_ = src.Close()
		t.Fatalf("copy test binary: %v", err)
	}
	_ = src.Close()
	if err := dst.Close(); err != nil {
		t.Fatalf("close ffmpeg copy: %v", err)
	}

	cmd := exec.Command(ffmpegPath, "-test.run=^TestProcHelperProcess$")
	cmd.Env = helperEnv("sleep", "")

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
		t.Fatalf("Start ffmpeg helper: %v", err)
	}
	if guard != nil {
		if err := guard.Track(cmd); err != nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
			t.Fatalf("Track ffmpeg helper: %v", err)
		}
	}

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
			t.Fatalf("ffmpeg helper unexpected readiness line: %q", line)
		}
	case <-time.After(5 * time.Second):
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		t.Fatalf("timed out waiting for ffmpeg helper to become ready")
	}

	waitCh := make(chan error, 1)
	go func() {
		waitCh <- cmd.Wait()
	}()
	return cmd, stdin, waitCh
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

	if entries := readPIDFile(t, pidFile); !containsPID(entries, pid) {
		t.Fatalf("pid file %+v does not contain child pid %d", entries, pid)
	}

	guard.Untrack(pid)
	if _, err := os.Stat(pidFile); err == nil {
		if entries := readPIDFile(t, pidFile); containsPID(entries, pid) {
			t.Fatalf("pid file %+v still contains pid %d after Untrack", entries, pid)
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

	// Untracked helper: a live process whose name is not ffmpeg (legacy []int format).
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

func TestCleanupOrphanedChildrenKillsFFmpeg(t *testing.T) {
	dataDir := t.TempDir()
	pidFile := filepath.Join(dataDir, pidFileName)

	guard, err := NewChildGuard(dataDir)
	if err != nil {
		t.Fatalf("NewChildGuard: %v", err)
	}

	cmd, stdin, waitCh := startFFmpegNamedHelperProcess(t, guard)
	defer func() { _ = stdin.Close() }()

	entries := readPIDFile(t, pidFile)
	if !containsPID(entries, cmd.Process.Pid) {
		_ = cmd.Process.Kill()
		<-waitCh
		t.Fatalf("pid file %+v missing pid %d", entries, cmd.Process.Pid)
	}

	// Simulate parent crash: invoke CleanupOrphanedChildren without calling guard.Close().
	if err := CleanupOrphanedChildren(dataDir); err != nil {
		_ = cmd.Process.Kill()
		<-waitCh
		t.Fatalf("CleanupOrphanedChildren: %v", err)
	}
	if _, err := os.Stat(pidFile); !errors.Is(err, os.ErrNotExist) {
		_ = cmd.Process.Kill()
		<-waitCh
		t.Fatalf("stale pid file not removed (stat err=%v)", err)
	}

	select {
	case err := <-waitCh:
		if err == nil {
			t.Fatalf("expected non-nil signal error for killed ffmpeg child")
		}
	case <-time.After(2 * time.Second):
		_ = cmd.Process.Kill()
		<-waitCh
		t.Fatalf("orphaned ffmpeg helper was not killed by CleanupOrphanedChildren")
	}
}

func TestCleanupOrphanedChildrenSkipsMismatchedStartTime(t *testing.T) {
	dataDir := t.TempDir()
	pidFile := filepath.Join(dataDir, pidFileName)

	cmd, stdin, waitCh := startFFmpegNamedHelperProcess(t, nil)
	defer func() {
		_ = stdin.Close()
		_ = cmd.Process.Kill()
		<-waitCh
	}()

	entries := []trackedPID{{
		PID:       cmd.Process.Pid,
		StartTime: "Thu Jan  1 00:00:00 1970",
	}}
	data, err := json.Marshal(entries)
	if err != nil {
		t.Fatalf("marshal entries: %v", err)
	}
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
		waitCh <- err
		t.Fatalf("ffmpeg helper with mismatched StartTime was killed: %v", err)
	case <-time.After(300 * time.Millisecond):
		// Still alive, as expected.
	}
}

func TestCleanupOrphanedChildrenDeadAndInvalidPIDs(t *testing.T) {
	dataDir := t.TempDir()
	pidFile := filepath.Join(dataDir, pidFileName)

	cmd, stdin := startHelperProcess(t, "sleep", nil)
	_ = stdin.Close()
	_ = cmd.Process.Kill()
	_ = cmd.Wait()

	entries := []trackedPID{
		{PID: cmd.Process.Pid, StartTime: "Mon Dec  2 18:00:00 2026"},
		{PID: 0},
		{PID: -1},
	}
	data, err := json.Marshal(entries)
	if err != nil {
		t.Fatalf("marshal entries: %v", err)
	}
	if err := os.WriteFile(pidFile, data, 0o644); err != nil {
		t.Fatalf("write stale pid file: %v", err)
	}

	if err := CleanupOrphanedChildren(dataDir); err != nil {
		t.Fatalf("CleanupOrphanedChildren: %v", err)
	}
	if _, err := os.Stat(pidFile); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stale pid file not removed (stat err=%v)", err)
	}
}

func TestChildGuardClosePIDReuseSafety(t *testing.T) {
	origInspect := inspectProcess
	origKill := killPID
	t.Cleanup(func() {
		inspectProcess = origInspect
		killPID = origKill
	})

	var killed []int
	killPID = func(pid int) error {
		killed = append(killed, pid)
		if pid == 106 {
			return syscall.ESRCH
		}
		return nil
	}

	guard, err := NewChildGuard(t.TempDir())
	if err != nil {
		t.Fatalf("NewChildGuard: %v", err)
	}

	// Seed tracked entries directly to simulate different PID reuse scenarios:
	// 101: matching StartTime + matching Comm (even non-ffmpeg test binary) -> killed
	// 102: mismatched StartTime + matching Comm -> reused PID, must NOT be killed
	// 103: empty StartTime + empty Comm, live ffmpeg comm -> killed
	// 104: empty StartTime + empty Comm, live non-ffmpeg comm -> must NOT be killed
	// 105: dead process (ok=false) -> must NOT be killed
	// 106: matching StartTime + matching Comm, kill returns ESRCH -> ignored, no error
	// 107: matching StartTime + mismatched Comm (same-second reuse) -> must NOT be killed
	guard.mu.Lock()
	guard.pids[101] = trackedPID{PID: 101, Comm: "framesource.test", StartTime: "Mon Dec  2 18:00:00 2026"}
	guard.pids[102] = trackedPID{PID: 102, Comm: "/usr/bin/ffmpeg", StartTime: "Mon Dec  2 18:00:00 2026"}
	guard.pids[103] = trackedPID{PID: 103}
	guard.pids[104] = trackedPID{PID: 104}
	guard.pids[105] = trackedPID{PID: 105, Comm: "ffmpeg", StartTime: "Mon Dec  2 18:00:00 2026"}
	guard.pids[106] = trackedPID{PID: 106, Comm: "ffmpeg", StartTime: "Mon Dec  2 18:00:00 2026"}
	guard.pids[107] = trackedPID{PID: 107, Comm: "ffmpeg", StartTime: "Mon Dec  2 18:00:00 2026"}
	guard.mu.Unlock()

	inspectProcess = func(pid int) (string, string, bool) {
		switch pid {
		case 101:
			return "/tmp/framesource.test", "Mon Dec  2 18:00:00 2026", true
		case 102:
			return "/usr/bin/ffmpeg", "Mon Dec  2 18:05:00 2026", true
		case 103:
			return "ffmpeg", "", true
		case 104:
			return "python3", "", true
		case 106:
			return "/usr/bin/ffmpeg", "Mon Dec  2 18:00:00 2026", true
		case 107:
			return "/bin/sleep", "Mon Dec  2 18:00:00 2026", true
		default:
			return "", "", false
		}
	}

	if err := guard.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	if len(killed) != 3 {
		t.Fatalf("killed PIDs = %v, want [101 103 106]", killed)
	}
	got := map[int]bool{}
	for _, pid := range killed {
		got[pid] = true
	}
	if !got[101] || !got[103] || !got[106] {
		t.Fatalf("killed PIDs = %v, want 101, 103, and 106", killed)
	}
}

func TestChildGuardCloseAggregatesKillErrors(t *testing.T) {
	origInspect := inspectProcess
	origKill := killPID
	t.Cleanup(func() {
		inspectProcess = origInspect
		killPID = origKill
	})

	inspectProcess = func(pid int) (string, string, bool) {
		return "ffmpeg", "Mon Dec  2 18:00:00 2026", true
	}
	killPID = func(pid int) error {
		return syscall.EPERM
	}

	guard, err := NewChildGuard(t.TempDir())
	if err != nil {
		t.Fatalf("NewChildGuard: %v", err)
	}
	guard.mu.Lock()
	guard.pids[201] = trackedPID{PID: 201, Comm: "ffmpeg", StartTime: "Mon Dec  2 18:00:00 2026"}
	guard.mu.Unlock()

	err = guard.Close()
	if !errors.Is(err, syscall.EPERM) {
		t.Fatalf("Close() err = %v, want EPERM", err)
	}
}

func TestTrackInvalidPID(t *testing.T) {
	guard, err := NewChildGuard(t.TempDir())
	if err != nil {
		t.Fatalf("NewChildGuard: %v", err)
	}
	defer func() { _ = guard.Close() }()

	if err := guard.Track(&exec.Cmd{Process: &os.Process{Pid: 0}}); err == nil {
		t.Fatalf("Track(pid=0) = nil, want error")
	}
	if err := guard.Track(&exec.Cmd{Process: &os.Process{Pid: -1}}); err == nil {
		t.Fatalf("Track(pid=-1) = nil, want error")
	}
}

func TestChildGuardTrackRollbackOnSaveError(t *testing.T) {
	origInspect := inspectProcess
	t.Cleanup(func() {
		inspectProcess = origInspect
	})
	inspectProcess = func(pid int) (string, string, bool) {
		return "ffmpeg", "Mon Dec  2 18:00:00 2026", true
	}

	// Point dataDir at an existing regular file so MkdirAll/saveLocked fails.
	blocker := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
		t.Fatalf("write blocker file: %v", err)
	}

	guard, err := NewChildGuard(blocker)
	if err != nil {
		t.Fatalf("NewChildGuard: %v", err)
	}

	if err := guard.Track(&exec.Cmd{Process: &os.Process{Pid: 555}}); err == nil {
		t.Fatalf("Track() = nil, want save error")
	}

	guard.mu.Lock()
	_, stillPresent := guard.pids[555]
	guard.mu.Unlock()
	if stillPresent {
		t.Fatalf("Track() left pid 555 in memory after saveLocked failure")
	}
}

func TestCleanupOrphanedChildrenKillErrors(t *testing.T) {
	origInspect := inspectProcess
	origKill := killPID
	t.Cleanup(func() {
		inspectProcess = origInspect
		killPID = origKill
	})

	inspectProcess = func(pid int) (string, string, bool) {
		return "ffmpeg", "Mon Dec  2 18:00:00 2026", true
	}

	dataDir := t.TempDir()
	pidFile := filepath.Join(dataDir, pidFileName)

	// ESRCH should be ignored and stale pid file removed.
	killPID = func(pid int) error {
		return syscall.ESRCH
	}
	data, err := json.Marshal([]trackedPID{{PID: 301, Comm: "ffmpeg", StartTime: "Mon Dec  2 18:00:00 2026"}})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if err := os.WriteFile(pidFile, data, 0o600); err != nil {
		t.Fatalf("write pid file: %v", err)
	}
	if err := CleanupOrphanedChildren(dataDir); err != nil {
		t.Fatalf("CleanupOrphanedChildren(ESRCH) = %v, want nil", err)
	}
	if _, err := os.Stat(pidFile); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stale pid file not removed after ESRCH (stat err=%v)", err)
	}

	// EPERM should be returned and stale pid file preserved for retry.
	killPID = func(pid int) error {
		return syscall.EPERM
	}
	if err := os.WriteFile(pidFile, data, 0o600); err != nil {
		t.Fatalf("write pid file: %v", err)
	}
	if err := CleanupOrphanedChildren(dataDir); !errors.Is(err, syscall.EPERM) {
		t.Fatalf("CleanupOrphanedChildren(EPERM) = %v, want EPERM", err)
	}
	if _, err := os.Stat(pidFile); err != nil {
		t.Fatalf("stale pid file should remain after EPERM (stat err=%v)", err)
	}
}
