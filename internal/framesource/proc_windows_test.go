//go:build windows

package framesource

import (
	"fmt"
	"os"
	"os/exec"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

func watchProcessExit(t *testing.T, pid int) func(timeout time.Duration) error {
	t.Helper()

	h, err := windows.OpenProcess(windows.SYNCHRONIZE|windows.PROCESS_TERMINATE, false, uint32(pid))
	if err != nil {
		t.Fatalf("OpenProcess(%d): %v", pid, err)
	}

	var closeOnce sync.Once
	closeHandle := func() {
		closeOnce.Do(func() {
			_ = windows.CloseHandle(h)
		})
	}
	t.Cleanup(closeHandle)

	return func(timeout time.Duration) error {
		defer closeHandle()

		if timeout < 0 {
			timeout = 0
		}
		event, err := windows.WaitForSingleObject(h, uint32(timeout.Milliseconds()))
		if err != nil {
			return fmt.Errorf("WaitForSingleObject(%d): %w", pid, err)
		}
		if event != windows.WAIT_OBJECT_0 {
			_ = windows.TerminateProcess(h, 1)
			return fmt.Errorf("process %d did not exit within %v (wait status=%d)", pid, timeout, event)
		}
		return nil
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
