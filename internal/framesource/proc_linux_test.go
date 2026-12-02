//go:build linux

package framesource

import (
	"errors"
	"fmt"
	"os/exec"
	"syscall"
	"testing"
	"time"
)

func watchProcessExit(t *testing.T, pid int) func(timeout time.Duration) error {
	t.Helper()

	if err := syscall.Kill(pid, 0); err != nil {
		t.Fatalf("expected process %d to be alive before parent kill: %v", pid, err)
	}

	return func(timeout time.Duration) error {
		deadline := time.Now().Add(timeout)
		for {
			err := syscall.Kill(pid, 0)
			if errors.Is(err, syscall.ESRCH) {
				return nil
			}
			if time.Now().After(deadline) {
				_ = syscall.Kill(pid, syscall.SIGKILL)
				return fmt.Errorf("process %d still alive after %v (kill(0) err=%v)", pid, timeout, err)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
}

func TestPrepareSetsPdeathsigWhenSysProcAttrNil(t *testing.T) {
	guard, err := NewChildGuard("")
	if err != nil {
		t.Fatalf("NewChildGuard: %v", err)
	}

	cmd := exec.Command("true")
	guard.Prepare(cmd)

	if cmd.SysProcAttr == nil {
		t.Fatalf("Prepare left SysProcAttr nil")
	}
	if cmd.SysProcAttr.Pdeathsig != syscall.SIGKILL {
		t.Fatalf("Pdeathsig = %v, want SIGKILL", cmd.SysProcAttr.Pdeathsig)
	}
}

func TestPreparePreservesExistingSysProcAttr(t *testing.T) {
	guard, err := NewChildGuard("")
	if err != nil {
		t.Fatalf("NewChildGuard: %v", err)
	}

	cmd := exec.Command("true")
	attr := &syscall.SysProcAttr{Setpgid: true}
	cmd.SysProcAttr = attr
	guard.Prepare(cmd)

	if cmd.SysProcAttr != attr {
		t.Fatalf("Prepare replaced existing SysProcAttr")
	}
	if !cmd.SysProcAttr.Setpgid {
		t.Fatalf("Prepare cleared Setpgid")
	}
	if cmd.SysProcAttr.Pdeathsig != syscall.SIGKILL {
		t.Fatalf("Pdeathsig = %v, want SIGKILL", cmd.SysProcAttr.Pdeathsig)
	}
}

func TestPrepareNilCmd(t *testing.T) {
	guard, err := NewChildGuard("")
	if err != nil {
		t.Fatalf("NewChildGuard: %v", err)
	}
	guard.Prepare(nil) // must not panic
}
