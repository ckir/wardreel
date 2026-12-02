//go:build !windows && !linux

package framesource

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
)

const pidFileName = "ffmpeg-pids.json"

// ChildGuard tracks spawned child PIDs on platforms without a kernel-enforced
// parent-death guarantee (such as macOS), persisting active PIDs to
// <dataDir>/ffmpeg-pids.json so CleanupOrphanedChildren can reap any survivors
// on the next startup.
type ChildGuard struct {
	mu      sync.Mutex
	pidFile string
	pids    map[int]struct{}
	closed  bool
}

// NewChildGuard creates a PID-file-backed ChildGuard. If dataDir is empty,
// PID persistence is disabled.
func NewChildGuard(dataDir string) (*ChildGuard, error) {
	var pidFile string
	if dataDir != "" {
		pidFile = filepath.Join(dataDir, pidFileName)
	}
	return &ChildGuard{
		pidFile: pidFile,
		pids:    make(map[int]struct{}),
	}, nil
}

// Prepare is a no-op on non-Linux Unix platforms.
func (g *ChildGuard) Prepare(_ *exec.Cmd) {}

// Track records cmd's PID in memory and atomically updates the PID file.
func (g *ChildGuard) Track(cmd *exec.Cmd) error {
	if g == nil || cmd == nil || cmd.Process == nil {
		return nil
	}

	g.mu.Lock()
	defer g.mu.Unlock()

	if g.closed {
		return errors.New("child guard is closed")
	}

	g.pids[cmd.Process.Pid] = struct{}{}
	return g.saveLocked()
}

// Untrack removes a cleanly exited child's PID and updates the PID file.
func (g *ChildGuard) Untrack(pid int) {
	if g == nil || pid <= 0 {
		return
	}

	g.mu.Lock()
	defer g.mu.Unlock()

	if _, ok := g.pids[pid]; !ok {
		return
	}
	delete(g.pids, pid)
	_ = g.saveLocked()
}

// Close clears tracked PIDs and removes the PID file. Close is idempotent.
func (g *ChildGuard) Close() error {
	if g == nil {
		return nil
	}

	g.mu.Lock()
	defer g.mu.Unlock()

	g.closed = true
	g.pids = make(map[int]struct{})
	if g.pidFile == "" {
		return nil
	}
	if err := os.Remove(g.pidFile); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove pid file: %w", err)
	}
	return nil
}

func (g *ChildGuard) saveLocked() error {
	if g.pidFile == "" {
		return nil
	}
	if len(g.pids) == 0 {
		if err := os.Remove(g.pidFile); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("remove empty pid file: %w", err)
		}
		return nil
	}

	dir := filepath.Dir(g.pidFile)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("create pid file directory: %w", err)
	}

	list := make([]int, 0, len(g.pids))
	for pid := range g.pids {
		list = append(list, pid)
	}
	sort.Ints(list)

	data, err := json.Marshal(list)
	if err != nil {
		return fmt.Errorf("marshal pids: %w", err)
	}

	tmp, err := os.CreateTemp(dir, "ffmpeg-pids-*.tmp")
	if err != nil {
		return fmt.Errorf("create temp pid file: %w", err)
	}
	tmpPath := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return fmt.Errorf("write temp pid file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("close temp pid file: %w", err)
	}
	if err := os.Rename(tmpPath, g.pidFile); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("rename temp pid file: %w", err)
	}
	return nil
}

// CleanupOrphanedChildren reads any stale <dataDir>/ffmpeg-pids.json left by a
// previous crashed wardreel process, verifies each still-running PID is an
// ffmpeg process via ps before killing it, and removes the stale PID file.
func CleanupOrphanedChildren(dataDir string) error {
	if dataDir == "" {
		return nil
	}

	pidFile := filepath.Join(dataDir, pidFileName)
	data, err := os.ReadFile(pidFile)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read pid file: %w", err)
	}

	var pids []int
	if err := json.Unmarshal(data, &pids); err != nil {
		_ = os.Remove(pidFile)
		return fmt.Errorf("parse pid file: %w", err)
	}

	for _, pid := range pids {
		if pid <= 0 {
			continue
		}
		out, err := exec.Command("ps", "-p", strconv.Itoa(pid), "-o", "comm=").Output()
		if err != nil {
			continue
		}
		comm := strings.ToLower(strings.TrimSpace(string(out)))
		if !strings.Contains(filepath.Base(comm), "ffmpeg") {
			continue
		}
		_ = syscall.Kill(pid, syscall.SIGKILL)
	}

	if err := os.Remove(pidFile); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove stale pid file: %w", err)
	}
	return nil
}
