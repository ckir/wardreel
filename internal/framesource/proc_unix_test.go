//go:build !windows

package framesource

import (
	"errors"
	"fmt"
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
