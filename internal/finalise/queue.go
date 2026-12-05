package finalise

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ckir/wardreel/internal/logging"
	"github.com/ckir/wardreel/internal/segment"
	"github.com/ckir/wardreel/internal/store"
)

const (
	// DefaultShutdownLimit is how long Stop waits for queued newly closed
	// segments to finish finalising before abandoning the active try and
	// leaving remaining segments open for the next start-up (spec section 6.8).
	DefaultShutdownLimit = 10 * time.Second

	// DefaultRetryBase is the initial backoff wait after a failed finalise try.
	DefaultRetryBase = time.Minute
)

// Options configures a Queue.
type Options struct {
	Store        *store.Store
	Leases       *LeaseManager
	Limit        int
	CheckStorage func() error
	FreeSpace    segment.FreeSpace
	RetryBase    time.Duration
	Now          func() time.Time
	Log          *slog.Logger

	// Optional hooks for testing; nil uses the real segment package functions.
	FinaliseFresh func(ctx context.Context, path string, r *segment.Record, free segment.FreeSpace) error
	Classify      func(path string) (segment.Classification, error)
	Repair        func(ctx context.Context, path string, c segment.Classification, free segment.FreeSpace) (segment.Outcome, error)
}

// Queue runs one-at-a-time finalising, recovery, and exponential-backoff
// retries for segment files (spec section 6.8).
type Queue struct {
	opts   Options
	leases *LeaseManager

	mu            sync.Mutex
	notify        chan struct{}
	fresh         []segment.Info
	background    []string
	bgSet         map[string]struct{}
	activePath    string
	stopping      bool
	cancelCurrent context.CancelFunc

	shutdownCancelled atomic.Bool
	mismatches        atomic.Int64
	done              chan struct{}
}

// New creates a Queue and starts its single background worker goroutine.
func New(opts Options) *Queue {
	if opts.Leases == nil {
		opts.Leases = NewLeaseManager()
	}
	if opts.Limit <= 0 {
		opts.Limit = 2
	}
	if opts.FreeSpace == nil {
		opts.FreeSpace = segment.DiskFree
	}
	if opts.RetryBase <= 0 {
		opts.RetryBase = DefaultRetryBase
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.Log == nil {
		opts.Log = slog.Default()
	}
	opts.Log = opts.Log.With(logging.KeyComponent, "finalise")
	if opts.FinaliseFresh == nil {
		opts.FinaliseFresh = segment.FinaliseOrRewrite
	}
	if opts.Classify == nil {
		opts.Classify = segment.Classify
	}
	if opts.Repair == nil {
		opts.Repair = segment.Repair
	}

	q := &Queue{
		opts:   opts,
		leases: opts.Leases,
		notify: make(chan struct{}, 1),
		bgSet:  make(map[string]struct{}),
		done:   make(chan struct{}),
	}
	go q.run()
	return q
}

// Leases returns the per-segment LeaseManager used by this queue.
func (q *Queue) Leases() *LeaseManager {
	return q.leases
}

// KeyframeMismatches returns the total number of picture keyframe flag
// disagreements logged during recovery and retries.
func (q *Queue) KeyframeMismatches() int64 {
	return q.mismatches.Load()
}

func (q *Queue) signal() {
	select {
	case q.notify <- struct{}{}:
	default:
	}
}

// AddFresh enqueues a newly closed segment for priority finalisation.
// If the fresh queue is already at its limit, the segment is immediately
// marked unfinalised in SQLite (with notClassified=false) and not queued.
func (q *Queue) AddFresh(info segment.Info) {
	if info.State == segment.Damaged || info.Damaged || info.Record == nil {
		return
	}

	q.mu.Lock()
	if q.stopping {
		q.mu.Unlock()
		return
	}
	if len(q.fresh) >= q.opts.Limit {
		q.mu.Unlock()
		size := statSizeOr(info.Path, info.Bytes)
		if err := q.opts.Store.RecordFinaliseFailure(info.Path, size, false, q.opts.Now(), q.opts.RetryBase); err != nil && !errors.Is(err, store.ErrNotFound) {
			q.opts.Log.Error("failed to mark overflow segment unfinalised", "path", info.Path, "err", err)
		}
		q.opts.Log.Warn("segment left unfinalised: too many waiting", "path", info.Path)
		return
	}
	q.fresh = append(q.fresh, info)
	q.mu.Unlock()
	q.signal()
}

// EnqueueRecovery appends deduplicated paths to the background recovery/retry queue.
func (q *Queue) EnqueueRecovery(paths []string) {
	q.mu.Lock()
	if q.stopping {
		q.mu.Unlock()
		return
	}
	added := false
	for _, p := range paths {
		key := filepath.Clean(p)
		if _, exists := q.bgSet[key]; exists {
			continue
		}
		q.bgSet[key] = struct{}{}
		q.background = append(q.background, p)
		added = true
	}
	q.mu.Unlock()
	if added {
		q.signal()
	}
}

// TriggerRetries queries SQLite for due unfinalised retries at now, enqueues
// deduplicated paths to the background queue, and returns how many were added.
func (q *Queue) TriggerRetries(now time.Time) int {
	segs, err := q.opts.Store.ListDueRetries(now)
	if err != nil {
		q.opts.Log.Error("failed to list due retries", "err", err)
		return 0
	}

	q.mu.Lock()
	if q.stopping {
		q.mu.Unlock()
		return 0
	}
	added := 0
	for _, seg := range segs {
		key := filepath.Clean(seg.Path)
		if _, exists := q.bgSet[key]; exists {
			continue
		}
		q.bgSet[key] = struct{}{}
		q.background = append(q.background, seg.Path)
		added++
	}
	q.mu.Unlock()
	if added > 0 {
		q.signal()
	}
	return added
}

// RemovePending removes path from both the fresh and background pending queues.
func (q *Queue) RemovePending(path string) {
	target := filepath.Clean(path)
	q.mu.Lock()
	defer q.mu.Unlock()

	if len(q.fresh) > 0 {
		kept := q.fresh[:0]
		for _, item := range q.fresh {
			if filepath.Clean(item.Path) != target {
				kept = append(kept, item)
			}
		}
		clear(q.fresh[len(kept):])
		if len(kept) == 0 {
			q.fresh = nil
		} else {
			q.fresh = kept
		}
	}

	if _, exists := q.bgSet[target]; exists {
		delete(q.bgSet, target)
		kept := q.background[:0]
		for _, p := range q.background {
			if filepath.Clean(p) != target {
				kept = append(kept, p)
			}
		}
		clear(q.background[len(kept):])
		if len(kept) == 0 {
			q.background = nil
		} else {
			q.background = kept
		}
	}
}

// IsPending reports whether path is currently active or queued for
// finalisation or recovery.
func (q *Queue) IsPending(path string) bool {
	target := filepath.Clean(path)
	q.mu.Lock()
	defer q.mu.Unlock()

	if q.activePath != "" && filepath.Clean(q.activePath) == target {
		return true
	}
	for _, item := range q.fresh {
		if filepath.Clean(item.Path) == target {
			return true
		}
	}
	_, exists := q.bgSet[target]
	return exists
}

// ActiveFinalisePath returns the path of the segment currently being finalised
// or repaired, if any.
func (q *Queue) ActiveFinalisePath() (string, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.activePath, q.activePath != ""
}

// Stop stops accepting new work and drains queued newly closed segments for up
// to limit (ignoring remaining background items). If limit expires while a try
// is running, it cancels the active try context, waits for the worker to exit,
// and leaves remaining segments open in SQLite.
func (q *Queue) Stop(limit time.Duration) {
	if limit < 0 {
		limit = DefaultShutdownLimit
	}

	q.mu.Lock()
	if !q.stopping {
		q.stopping = true
	}
	q.mu.Unlock()
	q.signal()

	timer := time.NewTimer(limit)
	defer timer.Stop()

	select {
	case <-q.done:
		return
	case <-timer.C:
		q.shutdownCancelled.Store(true)
		q.mu.Lock()
		cancel := q.cancelCurrent
		q.mu.Unlock()
		if cancel != nil {
			cancel()
		}
		<-q.done
	}
}

func (q *Queue) run() {
	defer close(q.done)

	for {
		q.mu.Lock()
		if q.shutdownCancelled.Load() {
			q.mu.Unlock()
			return
		}
		if len(q.fresh) > 0 {
			item := q.fresh[0]
			q.fresh[0] = segment.Info{}
			q.fresh = q.fresh[1:]
			if len(q.fresh) == 0 {
				q.fresh = nil
			}
			q.activePath = item.Path
			q.mu.Unlock()
			q.processFresh(item)
			continue
		}
		if q.stopping {
			q.mu.Unlock()
			return
		}
		if len(q.background) > 0 {
			path := q.background[0]
			q.background[0] = ""
			q.background = q.background[1:]
			if len(q.background) == 0 {
				q.background = nil
			}
			delete(q.bgSet, filepath.Clean(path))
			q.activePath = path
			q.mu.Unlock()
			q.processBackground(path)
			continue
		}
		q.mu.Unlock()

		<-q.notify
	}
}

func (q *Queue) newTryContext() (ctx context.Context, cancel context.CancelFunc, cleanup func()) {
	ctx, cancel = context.WithCancel(context.Background())
	q.mu.Lock()
	if q.shutdownCancelled.Load() {
		q.mu.Unlock()
		cancel()
		return ctx, cancel, func() {}
	}
	q.cancelCurrent = cancel
	q.mu.Unlock()

	cleanup = func() {
		q.mu.Lock()
		q.cancelCurrent = nil
		q.mu.Unlock()
		cancel()
	}
	return ctx, cancel, cleanup
}

func (q *Queue) clearActivePath() {
	q.mu.Lock()
	q.activePath = ""
	q.mu.Unlock()
}

func (q *Queue) processFresh(info segment.Info) {
	var clearOnce sync.Once
	clearActive := func() {
		clearOnce.Do(q.clearActivePath)
	}
	defer clearActive()

	if q.opts.CheckStorage != nil {
		if err := q.opts.CheckStorage(); err != nil {
			q.opts.Log.Warn("storage missing; skipping finalise", "path", info.Path, "err", err)
			return
		}
	}

	setMode, release, ok := q.leases.TryBeginFinalise(info.Path)
	if !ok {
		size := statSizeOr(info.Path, info.Bytes)
		if serr := q.opts.Store.RecordFinaliseFailure(info.Path, size, false, q.opts.Now(), q.opts.RetryBase); serr != nil && !errors.Is(serr, store.ErrNotFound) {
			q.opts.Log.Error("failed to mark busy segment unfinalised", "path", info.Path, "err", serr)
		}
		q.opts.Log.Warn("segment busy; left unfinalised for retry", "path", info.Path)
		return
	}
	defer release()
	defer clearActive()

	tryCtx, cancelTry, cleanupTry := q.newTryContext()
	defer cleanupTry()
	if q.shutdownCancelled.Load() {
		return
	}
	var deleteCancelled atomic.Bool
	setMode(false, func() {
		deleteCancelled.Store(true)
		cancelTry()
	})

	err := q.opts.FinaliseFresh(tryCtx, info.Path, info.Record, q.opts.FreeSpace)
	if err != nil {
		if errors.Is(err, context.Canceled) && deleteCancelled.Load() {
			q.opts.Log.Debug("segment finalise cancelled for deletion", "path", info.Path)
			return
		}
		if errors.Is(err, context.Canceled) && q.shutdownCancelled.Load() {
			q.opts.Log.Warn("segment left open at shutdown", "path", info.Path)
			return
		}
		size := statSizeOr(info.Path, info.Bytes)
		if serr := q.opts.Store.RecordFinaliseFailure(info.Path, size, false, q.opts.Now(), q.opts.RetryBase); serr != nil && !errors.Is(serr, store.ErrNotFound) {
			q.opts.Log.Error("failed to record finalise failure", "path", info.Path, "err", serr)
		}
		q.opts.Log.Warn("segment could not be finalised", "path", info.Path, "err", err)
		return
	}

	size := statSizeOr(info.Path, info.Bytes)
	if serr := q.opts.Store.UpdateSegment(info.Path, segment.Closed, info.Duration, true, size, false); serr != nil && !errors.Is(serr, store.ErrNotFound) {
		q.opts.Log.Error("failed to update finalised segment", "path", info.Path, "err", serr)
	}
	q.opts.Log.Info("segment finalised", "path", info.Path, "bytes", size, "duration", info.Duration)
}

func (q *Queue) processBackground(path string) {
	var clearOnce sync.Once
	clearActive := func() {
		clearOnce.Do(q.clearActivePath)
	}
	defer clearActive()

	if q.opts.CheckStorage != nil {
		if err := q.opts.CheckStorage(); err != nil {
			q.opts.Log.Warn("storage missing; skipping recovery", "path", path, "err", err)
			return
		}
	}

	setMode, release, ok := q.leases.TryBeginFinalise(path)
	if !ok {
		q.opts.Log.Debug("segment busy; skipping recovery", "path", path)
		return
	}
	defer release()
	defer clearActive()

	if q.shutdownCancelled.Load() {
		return
	}
	clearRecovery := true
	defer func() {
		if clearRecovery {
			q.leases.ClearRecovery(path)
		}
	}()

	st, err := os.Stat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			if derr := q.opts.Store.DeleteSegmentByPath(path); derr != nil {
				q.opts.Log.Error("failed to remove missing segment row", "path", path, "err", derr)
			}
			q.opts.Log.Info("segment file missing; removed row", "path", path)
			return
		}
		if serr := q.opts.Store.RecordFinaliseFailure(path, 0, true, q.opts.Now(), q.opts.RetryBase); serr != nil && !errors.Is(serr, store.ErrNotFound) {
			q.opts.Log.Error("failed to record stat failure", "path", path, "err", serr)
		}
		q.opts.Log.Warn("segment could not be read; left unfinalised", "path", path, "err", err)
		return
	}
	size := st.Size()

	c, err := q.opts.Classify(path)
	if err != nil {
		if serr := q.opts.Store.RecordFinaliseFailure(path, size, true, q.opts.Now(), q.opts.RetryBase); serr != nil && !errors.Is(serr, store.ErrNotFound) {
			q.opts.Log.Error("failed to record classify failure", "path", path, "err", serr)
		}
		q.opts.Log.Warn("segment could not be read; left unfinalised", "path", path, "err", err)
		return
	}

	if len(c.Mismatches) > 0 {
		q.mismatches.Add(int64(len(c.Mismatches)))
		q.opts.Log.Warn("picture keyframe flag mismatch", "path", path, "pictures", c.Mismatches)
	}

	tryCtx, cancelTry, cleanupTry := q.newTryContext()
	defer cleanupTry()
	if q.shutdownCancelled.Load() {
		clearRecovery = false
		return
	}
	var deleteCancelled atomic.Bool
	setMode(false, func() {
		deleteCancelled.Store(true)
		cancelTry()
	})

	outcome, rerr := q.opts.Repair(tryCtx, path, c, q.opts.FreeSpace)
	if rerr != nil {
		if errors.Is(rerr, context.Canceled) && deleteCancelled.Load() {
			q.opts.Log.Debug("segment repair cancelled for deletion", "path", path)
			return
		}
		if errors.Is(rerr, context.Canceled) && q.shutdownCancelled.Load() {
			clearRecovery = false
			q.opts.Log.Warn("segment repair interrupted at shutdown", "path", path)
			return
		}
		if outcome == segment.Cut {
			q.opts.Log.Info("segment cut back to last complete fragment", "path", path, "rule", c.Rule, "bytes_removed", size-c.CutTo)
		}
		newSize := statSizeOr(path, size)
		if serr := q.opts.Store.RecordFinaliseFailure(path, newSize, false, q.opts.Now(), q.opts.RetryBase); serr != nil && !errors.Is(serr, store.ErrNotFound) {
			q.opts.Log.Error("failed to record repair failure", "path", path, "err", serr)
		}
		q.opts.Log.Warn("segment could not be repaired", "path", path, "rule", c.Rule, "class", c.Class.String(), "err", rerr)
		return
	}

	switch outcome {
	case segment.Deleted:
		if derr := q.opts.Store.DeleteSegmentByPath(path); derr != nil {
			q.opts.Log.Error("failed to delete segment row", "path", path, "err", derr)
		}
		q.opts.Log.Info("segment deleted during recovery", "path", path, "rule", c.Rule, "class", c.Class.String())
	case segment.Untouched:
		switch c.Class {
		case segment.ClassClosed:
			if serr := q.opts.Store.UpdateSegment(path, segment.Closed, c.Duration, c.DurationKnown, size, false); serr != nil && !errors.Is(serr, store.ErrNotFound) {
				q.opts.Log.Error("failed to update closed segment", "path", path, "err", serr)
			}
			q.opts.Log.Info("segment already closed", "path", path, "rule", c.Rule, "bytes", size)
		case segment.ClassDamaged:
			if serr := q.opts.Store.UpdateSegment(path, segment.Damaged, 0, false, size, false); serr != nil && !errors.Is(serr, store.ErrNotFound) {
				q.opts.Log.Error("failed to update damaged segment", "path", path, "err", serr)
			}
			q.opts.Log.Warn("segment marked damaged", "path", path, "rule", c.Rule, "reason", c.Reason)
		}
	case segment.Finalised:
		newSize := statSizeOr(path, size)
		if c.CutTo > 0 {
			q.opts.Log.Info("segment cut back to last complete fragment", "path", path, "rule", c.Rule, "bytes_removed", size-c.CutTo)
		}
		if serr := q.opts.Store.UpdateSegment(path, segment.Closed, c.Duration, c.DurationKnown, newSize, false); serr != nil && !errors.Is(serr, store.ErrNotFound) {
			q.opts.Log.Error("failed to update repaired segment", "path", path, "err", serr)
		}
		q.opts.Log.Info("segment repaired and finalised", "path", path, "rule", c.Rule, "class", c.Class.String(), "bytes", newSize)
	}
}

func statSizeOr(path string, fallback int64) int64 {
	if st, err := os.Stat(path); err == nil {
		return st.Size()
	}
	return fallback
}
