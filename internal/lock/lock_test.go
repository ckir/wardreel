package lock

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"
)

const helperDirEnv = "WARDREEL_LOCK_HELPER_DIR"

func TestLockExclusiveAndRelease(t *testing.T) {
	dir := t.TempDir()

	l, err := Acquire(dir)
	if err != nil {
		t.Fatalf("first Acquire(%q) failed: %v", dir, err)
	}

	if _, err := Acquire(dir); !errors.Is(err, ErrLocked) {
		t.Fatalf("second Acquire(%q) err = %v, want ErrLocked", dir, err)
	}

	if err := l.Release(); err != nil {
		t.Fatalf("Release() failed: %v", err)
	}

	// Releasing an already-released or nil lock should be safe.
	if err := l.Release(); err != nil {
		t.Fatalf("second Release() failed: %v", err)
	}
	var nilLock *Lock
	if err := nilLock.Release(); err != nil {
		t.Fatalf("nil Release() failed: %v", err)
	}

	l2, err := Acquire(dir)
	if err != nil {
		t.Fatalf("Acquire(%q) after Release failed: %v", dir, err)
	}
	if err := l2.Release(); err != nil {
		t.Fatalf("second lock Release() failed: %v", err)
	}
}

func TestLockRefusesSecondProcessAndReleasesOnKill(t *testing.T) {
	dir := t.TempDir()

	cmd := exec.Command(os.Args[0], "-test.run=^TestLockHelperProcess$")
	cmd.Env = append(os.Environ(), helperDirEnv+"="+dir)

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatalf("StdoutPipe failed: %v", err)
	}
	cmd.Stderr = os.Stderr

	if err := cmd.Start(); err != nil {
		t.Fatalf("helper Start failed: %v", err)
	}
	t.Cleanup(func() {
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
	})

	reader := bufio.NewReader(stdout)
	line, err := reader.ReadString('\n')
	if err != nil {
		t.Fatalf("reading helper stdout failed: %v", err)
	}
	if strings.TrimSpace(line) != "LOCKED" {
		t.Fatalf("helper stdout = %q, want %q", line, "LOCKED")
	}

	if _, err := Acquire(dir); !errors.Is(err, ErrLocked) {
		t.Fatalf("Acquire(%q) while helper holds lock: err = %v, want ErrLocked", dir, err)
	}

	if err := cmd.Process.Kill(); err != nil {
		t.Fatalf("helper Kill failed: %v", err)
	}
	_ = cmd.Wait()

	l, err := Acquire(dir)
	if err != nil {
		t.Fatalf("Acquire(%q) after helper killed failed: %v", dir, err)
	}
	if err := l.Release(); err != nil {
		t.Fatalf("Release() failed: %v", err)
	}
}

func TestLockHelperProcess(t *testing.T) {
	dir := os.Getenv(helperDirEnv)
	if dir == "" {
		return
	}

	l, err := Acquire(dir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "helper Acquire(%q) failed: %v\n", dir, err)
		os.Exit(2)
	}
	defer l.Release()

	fmt.Println("LOCKED")
	select {}
}
