//go:build linux

package framesource

import (
	"os/exec"
	"syscall"
)

// ChildGuard ensures spawned child processes cannot outlive wardreel.
// On Linux it sets Pdeathsig to SIGKILL so the kernel terminates every child
// if the parent dies.
//
// Callers must share a single ChildGuard per dataDir (owned by Manager), call
// Track(cmd) synchronously after cmd.Start() before launching any cmd.Wait()/Untrack
// goroutine, and kill cmd if Track returns an error.
type ChildGuard struct{}

// NewChildGuard returns a Linux ChildGuard.
// Callers must share a single ChildGuard instance per dataDir.
func NewChildGuard(_ string) (*ChildGuard, error) {
	return &ChildGuard{}, nil
}

// Prepare sets Pdeathsig = SIGKILL on cmd.SysProcAttr before cmd.Start(),
// preserving any existing SysProcAttr fields.
//
// Note: On Linux, PR_SET_PDEATHSIG delivers the signal when the parent OS thread
// that created the child exits (not only when the entire process exits). Callers
// spawning long-lived children from a goroutine that calls runtime.LockOSThread
// and exits should keep that thread alive or spawn from an unlocked goroutine.
func (g *ChildGuard) Prepare(cmd *exec.Cmd) {
	if cmd == nil {
		return
	}
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Pdeathsig = syscall.SIGKILL
}

// Track is a no-op on Linux because Pdeathsig is enforced by the kernel.
func (g *ChildGuard) Track(_ *exec.Cmd) error {
	return nil
}

// Untrack is a no-op on Linux.
func (g *ChildGuard) Untrack(_ int) {}

// Close is a no-op on Linux.
func (g *ChildGuard) Close() error {
	return nil
}

// CleanupOrphanedChildren is a no-op on Linux because Pdeathsig guarantees
// children are killed by the kernel when the parent dies.
func CleanupOrphanedChildren(_ string) error {
	return nil
}
