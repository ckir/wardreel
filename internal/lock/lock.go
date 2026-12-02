package lock

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
)

const lockFileName = "wardreel.lock"

// ErrLocked is returned by Acquire when another wardreel process already holds
// the exclusive lock on the data folder.
var ErrLocked = errors.New("lock: data folder is already in use by another wardreel process")

// Lock represents an exclusive OS-level file lock on the data folder.
type Lock struct {
	mu sync.Mutex
	f  *os.File
}

// Acquire creates dir if necessary, opens <dir>/wardreel.lock, and acquires a
// non-blocking exclusive OS file lock on it. If another process (or handle)
// already holds the lock, Acquire closes the file and returns ErrLocked.
func Acquire(dir string) (*Lock, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("lock: create data dir %q: %w", dir, err)
	}

	path := filepath.Join(dir, lockFileName)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("lock: open %q: %w", path, err)
	}

	if err := lockFile(f); err != nil {
		_ = f.Close()
		return nil, err
	}

	return &Lock{f: f}, nil
}

// Release unlocks and closes the lock file. It is safe to call on a nil or
// already-released Lock.
func (l *Lock) Release() error {
	if l == nil {
		return nil
	}

	l.mu.Lock()
	defer l.mu.Unlock()

	if l.f == nil {
		return nil
	}
	f := l.f
	l.f = nil

	return errors.Join(unlockFile(f), f.Close())
}
