//go:build linux

package framesource

import (
	"os/exec"
	"syscall"
	"testing"
)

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
