//go:build windows || linux

package framesource

import (
	"bufio"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"
)

func startParentHelperProcess(t *testing.T, dataDir string) (*exec.Cmd, int) {
	t.Helper()

	cmd := exec.Command(os.Args[0], "-test.run=^TestProcHelperProcess$")
	cmd.Env = helperEnv("parent", dataDir)

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatalf("StdoutPipe: %v", err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatalf("Start parent helper: %v", err)
	}

	readyCh := make(chan string, 1)
	go func() {
		line, _ := bufio.NewReader(stdout).ReadString('\n')
		readyCh <- strings.TrimSpace(line)
	}()

	var line string
	select {
	case line = <-readyCh:
	case <-time.After(5 * time.Second):
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		t.Fatalf("timed out waiting for parent helper to become ready")
	}

	pidStr, ok := strings.CutPrefix(line, "READY ")
	if !ok {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		t.Fatalf("parent helper unexpected readiness line: %q", line)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(pidStr))
	if err != nil || pid <= 0 {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		t.Fatalf("parent helper invalid grandchild pid %q: %v", pidStr, err)
	}
	return cmd, pid
}

func TestChildKilledWhenParentDies(t *testing.T) {
	parentCmd, grandchildPID := startParentHelperProcess(t, t.TempDir())
	parentReaped := false
	t.Cleanup(func() {
		if !parentReaped {
			_ = parentCmd.Process.Kill()
			_ = parentCmd.Wait()
		}
	})

	waitDead := watchProcessExit(t, grandchildPID)

	start := time.Now()
	if err := parentCmd.Process.Kill(); err != nil {
		t.Fatalf("Kill parent helper: %v", err)
	}
	_ = parentCmd.Wait()
	parentReaped = true

	if err := waitDead(2 * time.Second); err != nil {
		t.Fatalf("grandchild survived parent death: %v", err)
	}
	if elapsed := time.Since(start); elapsed >= 2*time.Second {
		t.Fatalf("grandchild exited too slowly after parent death: %v", elapsed)
	}
}
