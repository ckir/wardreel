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

type trackedPID struct {
	PID       int    `json:"pid"`
	Comm      string `json:"comm,omitempty"`
	StartTime string `json:"start_time,omitempty"`
}

var (
	inspectProcess = defaultInspectProcess
	killPID        = defaultKillPID
)

func psCmd(pidStr, field string) *exec.Cmd {
	cmd := exec.Command("ps", "-p", pidStr, "-o", field)
	env := make([]string, 0, len(os.Environ())+1)
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "LC_ALL=") || strings.HasPrefix(kv, "LANG=") {
			continue
		}
		env = append(env, kv)
	}
	cmd.Env = append(env, "LC_ALL=C")
	return cmd
}

func defaultInspectProcess(pid int) (comm, startTime string, ok bool) {
	pidStr := strconv.Itoa(pid)
	commOut, err := psCmd(pidStr, "comm=").Output()
	if err != nil {
		return "", "", false
	}
	comm = strings.TrimSpace(string(commOut))
	if comm == "" {
		return "", "", false
	}
	startOut, err := psCmd(pidStr, "lstart=").Output()
	if err != nil {
		return "", "", false
	}
	startTime = strings.TrimSpace(string(startOut))
	if startTime == "" {
		return "", "", false
	}
	return comm, startTime, true
}

func defaultKillPID(pid int) error {
	return syscall.Kill(pid, syscall.SIGKILL)
}

func isFFmpegComm(comm string) bool {
	base := strings.ToLower(filepath.Base(strings.TrimSpace(comm)))
	return strings.Contains(base, "ffmpeg")
}

// ChildGuard tracks spawned child PIDs on platforms without a kernel-enforced
// parent-death guarantee (such as macOS), persisting active PIDs, command names,
// and process start times to <dataDir>/ffmpeg-pids.json so Close() and
// CleanupOrphanedChildren can safely terminate survivors without PID reuse bugs.
//
// Callers must share a single ChildGuard per dataDir (owned by Manager), call
// Track(cmd) synchronously after cmd.Start() before launching any cmd.Wait()/Untrack
// goroutine, and kill cmd if Track returns an error.
type ChildGuard struct {
	mu      sync.Mutex
	pidFile string
	pids    map[int]trackedPID
	closed  bool
}

// NewChildGuard creates a PID-file-backed ChildGuard. If dataDir is empty,
// PID persistence is disabled. Callers must share a single ChildGuard instance
// per dataDir.
func NewChildGuard(dataDir string) (*ChildGuard, error) {
	var pidFile string
	if dataDir != "" {
		pidFile = filepath.Join(dataDir, pidFileName)
	}
	return &ChildGuard{
		pidFile: pidFile,
		pids:    make(map[int]trackedPID),
	}, nil
}

// Prepare is a no-op on non-Linux Unix platforms.
func (g *ChildGuard) Prepare(_ *exec.Cmd) {}

// Track records cmd's PID, command name, and start time in memory and
// atomically updates the PID file.
func (g *ChildGuard) Track(cmd *exec.Cmd) error {
	if g == nil || cmd == nil || cmd.Process == nil {
		return nil
	}
	if cmd.Process.Pid <= 0 {
		return fmt.Errorf("invalid child pid %d", cmd.Process.Pid)
	}

	g.mu.Lock()
	closed := g.closed
	g.mu.Unlock()
	if closed {
		return errors.New("child guard is closed")
	}

	pid := cmd.Process.Pid
	comm, startTime, ok := inspectProcess(pid)
	if !ok {
		comm = ""
		startTime = ""
	}

	g.mu.Lock()
	defer g.mu.Unlock()

	if g.closed {
		return errors.New("child guard is closed")
	}

	g.pids[pid] = trackedPID{PID: pid, Comm: comm, StartTime: startTime}
	if err := g.saveLocked(); err != nil {
		delete(g.pids, pid)
		return err
	}
	return nil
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

// Close kills any live tracked children (verifying both process start time and
// command name to avoid PID reuse), clears tracked PIDs, and removes the PID
// file. Close is idempotent.
func (g *ChildGuard) Close() error {
	if g == nil {
		return nil
	}

	g.mu.Lock()
	defer g.mu.Unlock()

	if g.closed {
		return nil
	}
	g.closed = true

	var errs []error
	entries := g.sortedEntriesLocked()
	for _, entry := range entries {
		if entry.PID <= 0 {
			continue
		}
		comm, liveStart, ok := inspectProcess(entry.PID)
		if !ok {
			continue
		}
		if entry.StartTime != "" && liveStart != entry.StartTime {
			continue
		}
		if entry.Comm != "" {
			if filepath.Base(strings.TrimSpace(comm)) != filepath.Base(strings.TrimSpace(entry.Comm)) {
				continue
			}
		} else if !isFFmpegComm(comm) {
			continue
		}
		if err := killPID(entry.PID); err != nil && !errors.Is(err, syscall.ESRCH) {
			errs = append(errs, fmt.Errorf("kill pid %d: %w", entry.PID, err))
		}
	}

	g.pids = make(map[int]trackedPID)
	if g.pidFile != "" {
		if err := os.Remove(g.pidFile); err != nil && !errors.Is(err, os.ErrNotExist) {
			errs = append(errs, fmt.Errorf("remove pid file: %w", err))
		}
	}
	return errors.Join(errs...)
}

func (g *ChildGuard) sortedEntriesLocked() []trackedPID {
	list := make([]trackedPID, 0, len(g.pids))
	for _, entry := range g.pids {
		list = append(list, entry)
	}
	sort.Slice(list, func(i, j int) bool {
		return list[i].PID < list[j].PID
	})
	return list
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
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create pid file directory: %w", err)
	}

	list := g.sortedEntriesLocked()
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

func parsePIDFile(data []byte) ([]trackedPID, error) {
	var entries []trackedPID
	err := json.Unmarshal(data, &entries)
	if err == nil {
		return entries, nil
	}

	var legacy []int
	if legacyErr := json.Unmarshal(data, &legacy); legacyErr == nil {
		entries = make([]trackedPID, 0, len(legacy))
		for _, pid := range legacy {
			entries = append(entries, trackedPID{PID: pid})
		}
		return entries, nil
	}

	return nil, err
}

// CleanupOrphanedChildren reads any stale <dataDir>/ffmpeg-pids.json left by a
// previous crashed wardreel process, verifies each still-running PID is an
// ffmpeg process with a matching start time (when recorded) via ps before
// killing it, and removes the stale PID file once all kills succeed or are
// already exited (ESRCH).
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

	entries, err := parsePIDFile(data)
	if err != nil {
		_ = os.Remove(pidFile)
		return fmt.Errorf("parse pid file: %w", err)
	}

	var errs []error
	for _, entry := range entries {
		if entry.PID <= 0 {
			continue
		}
		comm, liveStart, ok := inspectProcess(entry.PID)
		if !ok {
			continue
		}
		if !isFFmpegComm(comm) {
			continue
		}
		if entry.StartTime != "" && liveStart != entry.StartTime {
			continue
		}
		if err := killPID(entry.PID); err != nil && !errors.Is(err, syscall.ESRCH) {
			errs = append(errs, fmt.Errorf("kill orphaned pid %d: %w", entry.PID, err))
		}
	}

	if len(errs) == 0 {
		if err := os.Remove(pidFile); err != nil && !errors.Is(err, os.ErrNotExist) {
			errs = append(errs, fmt.Errorf("remove stale pid file: %w", err))
		}
	}
	return errors.Join(errs...)
}
