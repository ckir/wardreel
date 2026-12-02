//go:build linux

package framesource

import (
	"os/exec"
	"syscall"
)

// ChildGuard ensures spawned child processes cannot outlive wardreel.
// On Linux it sets Pdeathsig to SIGKILL so the kernel terminates every child
// if the parent dies.
type ChildGuard struct{}

// NewChildGuard returns a Linux ChildGuard.
func NewChildGuard(_ string) (*ChildGuard, error) {
	return &ChildGuard{}, nil
}

// Prepare sets Pdeathsig = SIGKILL on cmd.SysProcAttr before cmd.Start(),
// preserving any existing SysProcAttr fields.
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
