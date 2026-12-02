//go:build windows

package framesource

import (
	"errors"
	"fmt"
	"os/exec"
	"runtime"
	"sync"
	"unsafe"

	"golang.org/x/sys/windows"
)

// ChildGuard ensures spawned child processes cannot outlive wardreel.
// On Windows it uses a Job Object configured with JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
// so the OS kernel immediately terminates every assigned child when the handle is
// closed or the parent process crashes.
//
// Callers must share a single ChildGuard per dataDir (owned by Manager), call
// Track(cmd) synchronously after cmd.Start() before launching any cmd.Wait()/Untrack
// goroutine, and kill cmd if Track returns an error.
type ChildGuard struct {
	mu  sync.Mutex
	job windows.Handle
}

// NewChildGuard creates a Windows Job Object with KILL_ON_JOB_CLOSE enabled.
// Callers must share a single ChildGuard instance per dataDir.
func NewChildGuard(_ string) (*ChildGuard, error) {
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return nil, fmt.Errorf("create job object: %w", err)
	}

	var info windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
	info.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	_, err = windows.SetInformationJobObject(
		job,
		windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&info)),
		uint32(unsafe.Sizeof(info)),
	)
	runtime.KeepAlive(&info)
	if err != nil {
		_ = windows.CloseHandle(job)
		return nil, fmt.Errorf("configure job object: %w", err)
	}

	return &ChildGuard{job: job}, nil
}

// Prepare configures platform-specific command attributes before cmd.Start().
// On Windows no pre-start attributes are needed.
func (g *ChildGuard) Prepare(_ *exec.Cmd) {}

// Track assigns a started child process to the Windows Job Object.
func (g *ChildGuard) Track(cmd *exec.Cmd) error {
	if g == nil || cmd == nil || cmd.Process == nil {
		return nil
	}

	g.mu.Lock()
	defer g.mu.Unlock()

	if g.job == 0 {
		return errors.New("child guard is closed")
	}
	if cmd.Process.Pid <= 0 {
		return fmt.Errorf("invalid child pid %d", cmd.Process.Pid)
	}

	pid := uint32(cmd.Process.Pid)
	proc, err := windows.OpenProcess(windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE, false, pid)
	if err != nil {
		return fmt.Errorf("open child process %d: %w", pid, err)
	}
	defer func() { _ = windows.CloseHandle(proc) }()

	if err := windows.AssignProcessToJobObject(g.job, proc); err != nil {
		return fmt.Errorf("assign child process %d to job object: %w", pid, err)
	}
	return nil
}

// Untrack is a no-op on Windows because the OS removes exited processes from
// the Job Object automatically.
func (g *ChildGuard) Untrack(_ int) {}

// Close closes the underlying Job Object handle, immediately terminating any
// child processes still assigned to it. Close is idempotent.
func (g *ChildGuard) Close() error {
	if g == nil {
		return nil
	}

	g.mu.Lock()
	defer g.mu.Unlock()

	if g.job == 0 {
		return nil
	}
	job := g.job
	g.job = 0
	return windows.CloseHandle(job)
}

// CleanupOrphanedChildren is a no-op on Windows because the kernel terminates
// all Job Object members automatically when wardreel exits or crashes.
func CleanupOrphanedChildren(_ string) error {
	return nil
}
