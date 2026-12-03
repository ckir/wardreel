package finalise

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
)

// ErrBusy is returned when a segment cannot be served or deleted because
// another mutually exclusive operation is in progress on that path.
var ErrBusy = errors.New("finalise: segment is busy")

type leaseEntry struct {
	onRecoveryList bool
	readers        int
	finalising     bool
	inPlace        bool
	cancelRewrite  context.CancelFunc
	finaliseDone   chan struct{}
	deleting       bool
}

func (e *leaseEntry) isIdle() bool {
	return !e.onRecoveryList && e.readers == 0 && !e.finalising && !e.deleting
}

// LeaseManager coordinates concurrent serving, finalising/recovery, and
// deletion on individual segment paths (spec sections 6.5 & 6.8).
type LeaseManager struct {
	mu      sync.Mutex
	entries map[string]*leaseEntry
}

// NewLeaseManager creates a new per-segment lease manager.
func NewLeaseManager() *LeaseManager {
	return &LeaseManager{
		entries: make(map[string]*leaseEntry),
	}
}

func (m *LeaseManager) getOrCreateLocked(key string) *leaseEntry {
	e, ok := m.entries[key]
	if !ok {
		e = &leaseEntry{}
		m.entries[key] = e
	}
	return e
}

func (m *LeaseManager) cleanupLocked(key string, e *leaseEntry) {
	if e.isIdle() && m.entries[key] == e {
		delete(m.entries, key)
	}
}

// MarkRecovery marks path as pending recovery so serving refuses it with
// ErrBusy until ClearRecovery is called.
func (m *LeaseManager) MarkRecovery(path string) {
	key := filepath.Clean(path)
	m.mu.Lock()
	defer m.mu.Unlock()
	m.getOrCreateLocked(key).onRecoveryList = true
}

// ClearRecovery clears the recovery mark on path and removes the entry if idle.
func (m *LeaseManager) ClearRecovery(path string) {
	key := filepath.Clean(path)
	m.mu.Lock()
	defer m.mu.Unlock()
	e, ok := m.entries[key]
	if !ok {
		return
	}
	e.onRecoveryList = false
	m.cleanupLocked(key, e)
}

// IsOnRecoveryList reports whether path is currently marked on the recovery list.
func (m *LeaseManager) IsOnRecoveryList(path string) bool {
	key := filepath.Clean(path)
	m.mu.Lock()
	defer m.mu.Unlock()
	e, ok := m.entries[key]
	return ok && e.onRecoveryList
}

// IsFinalising reports whether path is currently being finalised or repaired.
func (m *LeaseManager) IsFinalising(path string) bool {
	key := filepath.Clean(path)
	m.mu.Lock()
	defer m.mu.Unlock()
	e, ok := m.entries[key]
	return ok && e.finalising
}

// IsDeleting reports whether path currently holds an active deletion lease.
func (m *LeaseManager) IsDeleting(path string) bool {
	key := filepath.Clean(path)
	m.mu.Lock()
	defer m.mu.Unlock()
	e, ok := m.entries[key]
	return ok && e.deleting
}

// AcquireServe acquires a shared reader lease for serving path over HTTP.
// It returns ErrBusy if the segment is being finalised, on the recovery list,
// or being deleted. The returned release function is idempotent.
func (m *LeaseManager) AcquireServe(path string) (release func(), err error) {
	key := filepath.Clean(path)
	m.mu.Lock()
	defer m.mu.Unlock()

	if e, ok := m.entries[key]; ok {
		if e.finalising || e.onRecoveryList || e.deleting {
			return nil, ErrBusy
		}
	}
	e := m.getOrCreateLocked(key)
	e.readers++

	var once sync.Once
	return func() {
		once.Do(func() {
			m.mu.Lock()
			e.readers--
			m.cleanupLocked(key, e)
			m.mu.Unlock()
		})
	}, nil
}

// TryBeginFinalise attempts to acquire the exclusive finalise lease for path.
// It returns ok=false if readers are active, another finalise is running, or
// deletion is in progress.
//
// setMode informs the lease manager whether the current try is an in-place
// finalise (which deletion must wait for without cancelling) or a rewrite
// (which deletion may cancel via cancelRewrite). If BeginDelete has already
// started waiting before setMode(false, cancel) is called, setMode invokes
// cancel immediately.
//
// The returned release function is idempotent.
func (m *LeaseManager) TryBeginFinalise(path string) (setMode func(inPlace bool, cancelRewrite context.CancelFunc), release func(), ok bool) {
	key := filepath.Clean(path)
	m.mu.Lock()
	defer m.mu.Unlock()

	if e, exists := m.entries[key]; exists {
		if e.readers > 0 || e.finalising || e.deleting {
			return nil, nil, false
		}
	}

	e := m.getOrCreateLocked(key)
	done := make(chan struct{})
	e.finalising = true
	e.inPlace = false
	e.cancelRewrite = nil
	e.finaliseDone = done

	setMode = func(inPlace bool, cancelRewrite context.CancelFunc) {
		m.mu.Lock()
		if !e.finalising || e.finaliseDone != done {
			m.mu.Unlock()
			return
		}
		e.inPlace = inPlace
		e.cancelRewrite = cancelRewrite
		shouldCancel := e.deleting && !inPlace && cancelRewrite != nil
		m.mu.Unlock()

		if shouldCancel {
			cancelRewrite()
		}
	}

	var once sync.Once
	release = func() {
		once.Do(func() {
			m.mu.Lock()
			e.finalising = false
			e.inPlace = false
			e.cancelRewrite = nil
			e.finaliseDone = nil
			close(done)
			m.cleanupLocked(key, e)
			m.mu.Unlock()
		})
	}

	return setMode, release, true
}

// BeginDelete acquires the deletion lease for path, blocking new readers and
// finalisers. If a rewrite is in progress, it cancels the rewrite and waits
// for it to unwind; if an in-place finalise is in progress, it waits for it to
// finish. Returns ErrBusy if another deletion is already active on path, or
// ctx.Err() if ctx expires while waiting. The returned release function is
// idempotent.
func (m *LeaseManager) BeginDelete(ctx context.Context, path string) (release func(), err error) {
	key := filepath.Clean(path)
	m.mu.Lock()
	e := m.getOrCreateLocked(key)
	if e.deleting {
		m.mu.Unlock()
		return nil, ErrBusy
	}
	e.deleting = true

	var cancel context.CancelFunc
	var done chan struct{}
	if e.finalising {
		if !e.inPlace && e.cancelRewrite != nil {
			cancel = e.cancelRewrite
		}
		done = e.finaliseDone
	}
	m.mu.Unlock()

	if cancel != nil {
		cancel()
	}

	if done != nil {
		select {
		case <-done:
		case <-ctx.Done():
			m.mu.Lock()
			e.deleting = false
			m.cleanupLocked(key, e)
			m.mu.Unlock()
			return nil, ctx.Err()
		}
	}

	var once sync.Once
	return func() {
		once.Do(func() {
			m.mu.Lock()
			e.deleting = false
			m.cleanupLocked(key, e)
			m.mu.Unlock()
		})
	}, nil
}

// TryBeginDelete acquires a non-interrupting deletion lease for path, used by
// routine retention steps. It returns ok=false if the path is currently being
// finalised, is on the recovery list, or is already being deleted. Active
// readers do not block deletion (playback opens files with delete sharing on
// Windows). The returned release function is idempotent.
func (m *LeaseManager) TryBeginDelete(path string) (release func(), ok bool) {
	key := filepath.Clean(path)
	m.mu.Lock()
	defer m.mu.Unlock()

	if e, exists := m.entries[key]; exists {
		if e.finalising || e.onRecoveryList || e.deleting {
			return nil, false
		}
	}
	e := m.getOrCreateLocked(key)
	e.deleting = true

	var once sync.Once
	return func() {
		once.Do(func() {
			m.mu.Lock()
			e.deleting = false
			m.cleanupLocked(key, e)
			m.mu.Unlock()
		})
	}, true
}
