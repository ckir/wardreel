package finalise

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ckir/wardreel/internal/segment"
	"github.com/ckir/wardreel/internal/store"
)

func openTestStore(t *testing.T) *store.Store {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "wardreel.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := st.CreateCamera(store.Camera{ID: "cam1", Name: "Cam 1", Enabled: true}, nil); err != nil {
		t.Fatalf("CreateCamera: %v", err)
	}
	return st
}

func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func writeDummyFile(t *testing.T, dir, name string, size int) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, make([]byte, size), 0o644); err != nil {
		t.Fatalf("WriteFile(%s): %v", p, err)
	}
	return p
}

func insertOpenSegment(t *testing.T, st *store.Store, path string, start time.Time, bytes int64) {
	t.Helper()
	_, err := st.InsertSegment(store.Segment{
		CameraID: "cam1",
		Path:     path,
		Start:    start,
		Bytes:    bytes,
		State:    segment.Open,
	})
	if err != nil {
		t.Fatalf("InsertSegment(%s): %v", path, err)
	}
}

func isDeleting(lm *LeaseManager, path string) bool {
	key := filepath.Clean(path)
	lm.mu.Lock()
	defer lm.mu.Unlock()
	e, ok := lm.entries[key]
	return ok && e.deleting
}

func waitForCondition(t *testing.T, timeout time.Duration, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", desc)
}

func TestLeasePreventsOverlapWithServe(t *testing.T) {
	lm := NewLeaseManager()
	p := filepath.Join(t.TempDir(), "seg.mp4")

	// Recovery list blocks serving.
	lm.MarkRecovery(p)
	if !lm.IsOnRecoveryList(p) {
		t.Fatalf("IsOnRecoveryList = false, want true")
	}
	if _, err := lm.AcquireServe(p); !errors.Is(err, ErrBusy) {
		t.Fatalf("AcquireServe on recovery path = %v, want ErrBusy", err)
	}
	lm.ClearRecovery(p)
	if lm.IsOnRecoveryList(p) {
		t.Fatalf("IsOnRecoveryList = true after ClearRecovery, want false")
	}

	// Multiple concurrent readers are allowed and block finalising.
	rel1, err := lm.AcquireServe(p)
	if err != nil {
		t.Fatalf("AcquireServe #1: %v", err)
	}
	rel2, err := lm.AcquireServe(p)
	if err != nil {
		t.Fatalf("AcquireServe #2: %v", err)
	}
	if _, _, ok := lm.TryBeginFinalise(p); ok {
		t.Fatalf("TryBeginFinalise succeeded while readers active")
	}

	// Idempotent release of reader 1 still leaves reader 2 active.
	rel1()
	rel1()
	if _, _, ok := lm.TryBeginFinalise(p); ok {
		t.Fatalf("TryBeginFinalise succeeded while reader #2 active")
	}
	rel2()

	// Now finalising succeeds and blocks serving and a second finaliser.
	_, relFin, ok := lm.TryBeginFinalise(p)
	if !ok {
		t.Fatalf("TryBeginFinalise failed after readers released")
	}
	if _, err := lm.AcquireServe(p); !errors.Is(err, ErrBusy) {
		t.Fatalf("AcquireServe while finalising = %v, want ErrBusy", err)
	}
	if _, _, ok2 := lm.TryBeginFinalise(p); ok2 {
		t.Fatalf("second TryBeginFinalise succeeded while already finalising")
	}

	// Releasing finalise allows serving again.
	relFin()
	relFin() // idempotent
	rel3, err := lm.AcquireServe(p)
	if err != nil {
		t.Fatalf("AcquireServe after finalise release: %v", err)
	}
	rel3()
}

func TestLeaseDeleteCancelsRewriteAndWaitsForInPlace(t *testing.T) {
	lm := NewLeaseManager()
	dir := t.TempDir()

	t.Run("rewrite is cancelled and delete waits for release", func(t *testing.T) {
		p := filepath.Join(dir, "rewrite.mp4")
		setMode, relFin, ok := lm.TryBeginFinalise(p)
		if !ok {
			t.Fatalf("TryBeginFinalise failed")
		}
		var cancelled atomic.Bool
		setMode(false, func() { cancelled.Store(true) })

		delDone := make(chan func(), 1)
		delErr := make(chan error, 1)
		go func() {
			rel, err := lm.BeginDelete(context.Background(), p)
			if err != nil {
				delErr <- err
				return
			}
			delDone <- rel
		}()

		waitForCondition(t, time.Second, "rewrite cancel called", cancelled.Load)

		// Delete must still be waiting for relFin.
		select {
		case <-delDone:
			t.Fatalf("BeginDelete returned before finalise released")
		case err := <-delErr:
			t.Fatalf("BeginDelete failed: %v", err)
		case <-time.After(20 * time.Millisecond):
		}

		// While deleting is pending, new serve and finalise must be rejected.
		if _, err := lm.AcquireServe(p); !errors.Is(err, ErrBusy) {
			t.Fatalf("AcquireServe while deleting = %v, want ErrBusy", err)
		}

		relFin()

		var relDel func()
		select {
		case relDel = <-delDone:
		case err := <-delErr:
			t.Fatalf("BeginDelete failed: %v", err)
		case <-time.After(time.Second):
			t.Fatalf("BeginDelete did not complete after finalise released")
		}

		// While delete lease is held, serve and finalise are blocked.
		if _, err := lm.AcquireServe(p); !errors.Is(err, ErrBusy) {
			t.Fatalf("AcquireServe during delete = %v, want ErrBusy", err)
		}
		if _, _, ok := lm.TryBeginFinalise(p); ok {
			t.Fatalf("TryBeginFinalise succeeded during delete")
		}
		if _, err := lm.BeginDelete(context.Background(), p); !errors.Is(err, ErrBusy) {
			t.Fatalf("second BeginDelete = %v, want ErrBusy", err)
		}

		relDel()
		relDel() // idempotent
	})

	t.Run("delete racing before setMode cancels rewrite immediately", func(t *testing.T) {
		p := filepath.Join(dir, "race.mp4")
		setMode, relFin, ok := lm.TryBeginFinalise(p)
		if !ok {
			t.Fatalf("TryBeginFinalise failed")
		}

		delDone := make(chan func(), 1)
		go func() {
			rel, err := lm.BeginDelete(context.Background(), p)
			if err == nil {
				delDone <- rel
			}
		}()

		waitForCondition(t, time.Second, "BeginDelete active", func() bool {
			return isDeleting(lm, p)
		})

		var cancelled atomic.Bool
		setMode(false, func() { cancelled.Store(true) })
		if !cancelled.Load() {
			t.Fatalf("setMode(false, cancel) did not immediately cancel when deleting already set")
		}

		relFin()
		select {
		case relDel := <-delDone:
			relDel()
		case <-time.After(time.Second):
			t.Fatalf("BeginDelete did not return after relFin")
		}
	})

	t.Run("in-place finalise is not cancelled and delete waits", func(t *testing.T) {
		p := filepath.Join(dir, "inplace.mp4")
		setMode, relFin, ok := lm.TryBeginFinalise(p)
		if !ok {
			t.Fatalf("TryBeginFinalise failed")
		}
		var cancelled atomic.Bool
		setMode(true, func() { cancelled.Store(true) })

		delDone := make(chan func(), 1)
		go func() {
			rel, err := lm.BeginDelete(context.Background(), p)
			if err == nil {
				delDone <- rel
			}
		}()

		waitForCondition(t, time.Second, "BeginDelete waiting", func() bool {
			return isDeleting(lm, p)
		})
		time.Sleep(20 * time.Millisecond)

		if cancelled.Load() {
			t.Fatalf("in-place finalise was cancelled by BeginDelete")
		}
		select {
		case <-delDone:
			t.Fatalf("BeginDelete returned before in-place finalise finished")
		default:
		}

		relFin()
		select {
		case relDel := <-delDone:
			relDel()
		case <-time.After(time.Second):
			t.Fatalf("BeginDelete did not return after in-place finalise released")
		}
	})

	t.Run("BeginDelete context cancellation clears deleting flag", func(t *testing.T) {
		p := filepath.Join(dir, "ctx-cancel.mp4")
		setMode, relFin, ok := lm.TryBeginFinalise(p)
		if !ok {
			t.Fatalf("TryBeginFinalise failed")
		}
		setMode(true, nil)

		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		defer cancel()
		if _, err := lm.BeginDelete(ctx, p); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("BeginDelete = %v, want DeadlineExceeded", err)
		}

		relFin()
		// After relFin and failed BeginDelete, AcquireServe must succeed.
		rel, err := lm.AcquireServe(p)
		if err != nil {
			t.Fatalf("AcquireServe after cancelled BeginDelete: %v", err)
		}
		rel()
	})
}

func TestQueuePriorityAndOverflow(t *testing.T) {
	st := openTestStore(t)
	dir := t.TempDir()
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

	bg1 := writeDummyFile(t, dir, "bg1.mp4", 100)
	bg2 := writeDummyFile(t, dir, "bg2.mp4", 100)
	fr1 := writeDummyFile(t, dir, "fr1.mp4", 200)
	fr2 := writeDummyFile(t, dir, "fr2.mp4", 200)
	frOverflow := writeDummyFile(t, dir, "fr3.mp4", 200)

	insertOpenSegment(t, st, bg1, now, 100)
	insertOpenSegment(t, st, bg2, now.Add(time.Second), 100)
	insertOpenSegment(t, st, fr1, now.Add(2*time.Second), 200)
	insertOpenSegment(t, st, fr2, now.Add(3*time.Second), 200)
	insertOpenSegment(t, st, frOverflow, now.Add(4*time.Second), 200)

	bg1Started := make(chan struct{})
	releaseBG1 := make(chan struct{})

	var mu sync.Mutex
	var order []string
	recordOrder := func(name string) {
		mu.Lock()
		order = append(order, name)
		mu.Unlock()
	}

	q := New(Options{
		Store:     st,
		Limit:     2,
		RetryBase: time.Minute,
		Now:       func() time.Time { return now },
		Log:       discardLogger(),
		FinaliseFresh: func(ctx context.Context, path string, r *segment.Record, free segment.FreeSpace) error {
			recordOrder(filepath.Base(path))
			return nil
		},
		Classify: func(path string) (segment.Classification, error) {
			if path == bg1 {
				close(bg1Started)
				<-releaseBG1
			}
			recordOrder(filepath.Base(path))
			return segment.Classification{
				Class:         segment.ClassOpen,
				Rule:          3,
				Record:        &segment.Record{},
				Duration:      10 * time.Second,
				DurationKnown: true,
			}, nil
		},
		Repair: func(ctx context.Context, path string, c segment.Classification, free segment.FreeSpace) (segment.Outcome, error) {
			return segment.Finalised, nil
		},
	})
	defer q.Stop(time.Second)

	// Start bg1 and block the worker inside it.
	q.EnqueueRecovery([]string{bg1, bg2})
	<-bg1Started

	// Enqueue 2 fresh items (fills Limit=2) and 1 overflow fresh item.
	q.AddFresh(segment.Info{Path: fr1, Duration: 5 * time.Second, Bytes: 200, Record: &segment.Record{}, State: segment.Open})
	q.AddFresh(segment.Info{Path: fr2, Duration: 5 * time.Second, Bytes: 200, Record: &segment.Record{}, State: segment.Open})
	q.AddFresh(segment.Info{Path: frOverflow, Duration: 5 * time.Second, Bytes: 200, Record: &segment.Record{}, State: segment.Open})

	// Overflow item must be immediately marked unfinalised with NotClassified=false.
	ov, err := st.GetSegmentByPath(frOverflow)
	if err != nil {
		t.Fatalf("GetSegmentByPath(overflow): %v", err)
	}
	if ov.State != segment.Unfinalised {
		t.Errorf("overflow State = %v, want unfinalised", ov.State)
	}
	if ov.NotClassified {
		t.Errorf("overflow NotClassified = true, want false")
	}
	if ov.RetryCount != 1 {
		t.Errorf("overflow RetryCount = %d, want 1", ov.RetryCount)
	}

	// Unblock worker and wait for bg2 (last) to finish.
	close(releaseBG1)
	waitForCondition(t, 2*time.Second, "all queued items processed", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(order) == 4
	})

	mu.Lock()
	gotOrder := append([]string(nil), order...)
	mu.Unlock()
	wantOrder := []string{"bg1.mp4", "fr1.mp4", "fr2.mp4", "bg2.mp4"}
	for i := range wantOrder {
		if gotOrder[i] != wantOrder[i] {
			t.Fatalf("processing order = %v, want %v", gotOrder, wantOrder)
		}
	}

	// Verify DB states.
	for _, p := range []string{bg1, bg2, fr1, fr2} {
		seg, err := st.GetSegmentByPath(p)
		if err != nil {
			t.Fatalf("GetSegmentByPath(%s): %v", p, err)
		}
		if seg.State != segment.Closed {
			t.Errorf("%s state = %v, want closed", filepath.Base(p), seg.State)
		}
	}
}

func TestQueueShutdownLimitLeavesOpen(t *testing.T) {
	st := openTestStore(t)
	dir := t.TempDir()
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

	fr1 := writeDummyFile(t, dir, "fr1.mp4", 100)
	fr2 := writeDummyFile(t, dir, "fr2.mp4", 100)
	insertOpenSegment(t, st, fr1, now, 100)
	insertOpenSegment(t, st, fr2, now.Add(time.Second), 100)

	started := make(chan struct{})
	q := New(Options{
		Store: st,
		Limit: 4,
		Now:   func() time.Time { return now },
		Log:   discardLogger(),
		FinaliseFresh: func(ctx context.Context, path string, r *segment.Record, free segment.FreeSpace) error {
			if path == fr1 {
				close(started)
				<-ctx.Done()
				return ctx.Err()
			}
			return nil
		},
	})

	q.AddFresh(segment.Info{Path: fr1, Duration: 5 * time.Second, Bytes: 100, Record: &segment.Record{}, State: segment.Open})
	q.AddFresh(segment.Info{Path: fr2, Duration: 5 * time.Second, Bytes: 100, Record: &segment.Record{}, State: segment.Open})
	<-started

	start := time.Now()
	q.Stop(50 * time.Millisecond)
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("Stop took %v, expected prompt cancellation", elapsed)
	}

	// Both segments must remain open in SQLite.
	for _, p := range []string{fr1, fr2} {
		seg, err := st.GetSegmentByPath(p)
		if err != nil {
			t.Fatalf("GetSegmentByPath(%s): %v", p, err)
		}
		if seg.State != segment.Open {
			t.Errorf("%s state = %v, want open", filepath.Base(p), seg.State)
		}
	}
}

func TestQueueSkipsTryWhenStorageMarkerMissing(t *testing.T) {
	st := openTestStore(t)
	dir := t.TempDir()
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

	fr1 := writeDummyFile(t, dir, "fr1.mp4", 100)
	bg1 := writeDummyFile(t, dir, "bg1.mp4", 100)
	insertOpenSegment(t, st, fr1, now, 100)
	insertOpenSegment(t, st, bg1, now.Add(time.Second), 100)

	var storageChecks atomic.Int32
	var freshCalls, classifyCalls, repairCalls atomic.Int32

	q := New(Options{
		Store: st,
		Limit: 4,
		Now:   func() time.Time { return now },
		Log:   discardLogger(),
		CheckStorage: func() error {
			storageChecks.Add(1)
			return errors.New("storage marker missing")
		},
		FinaliseFresh: func(ctx context.Context, path string, r *segment.Record, free segment.FreeSpace) error {
			freshCalls.Add(1)
			return nil
		},
		Classify: func(path string) (segment.Classification, error) {
			classifyCalls.Add(1)
			return segment.Classification{Class: segment.ClassClosed}, nil
		},
		Repair: func(ctx context.Context, path string, c segment.Classification, free segment.FreeSpace) (segment.Outcome, error) {
			repairCalls.Add(1)
			return segment.Untouched, nil
		},
	})
	defer q.Stop(time.Second)

	q.Leases().MarkRecovery(bg1)
	q.AddFresh(segment.Info{Path: fr1, Duration: 5 * time.Second, Bytes: 100, Record: &segment.Record{}, State: segment.Open})
	q.EnqueueRecovery([]string{bg1})

	waitForCondition(t, time.Second, "both items checked against storage", func() bool {
		return storageChecks.Load() >= 2
	})

	if freshCalls.Load() != 0 || classifyCalls.Load() != 0 || repairCalls.Load() != 0 {
		t.Fatalf("unexpected calls with missing storage: fresh=%d classify=%d repair=%d",
			freshCalls.Load(), classifyCalls.Load(), repairCalls.Load())
	}
	if !q.Leases().IsOnRecoveryList(bg1) {
		t.Errorf("recovery mark was cleared despite missing storage")
	}

	for _, p := range []string{fr1, bg1} {
		seg, err := st.GetSegmentByPath(p)
		if err != nil {
			t.Fatalf("GetSegmentByPath(%s): %v", p, err)
		}
		if seg.State != segment.Open {
			t.Errorf("%s state = %v, want open (unchanged)", filepath.Base(p), seg.State)
		}
		if seg.Version != 1 {
			t.Errorf("%s version = %d, want 1 (unchanged)", filepath.Base(p), seg.Version)
		}
	}
}

func TestRetryBackoffDoublesUpToOneHour(t *testing.T) {
	st := openTestStore(t)
	dir := t.TempDir()

	var clockMu sync.Mutex
	clock := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	getNow := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return clock
	}
	setNow := func(tm time.Time) {
		clockMu.Lock()
		clock = tm
		clockMu.Unlock()
	}

	p := writeDummyFile(t, dir, "retry.mp4", 150)
	insertOpenSegment(t, st, p, clock, 150)

	var shouldSucceed atomic.Bool
	q := New(Options{
		Store:     st,
		Limit:     4,
		RetryBase: time.Minute,
		Now:       getNow,
		Log:       discardLogger(),
		FinaliseFresh: func(ctx context.Context, path string, r *segment.Record, free segment.FreeSpace) error {
			return segment.ErrNoSpace
		},
		Classify: func(path string) (segment.Classification, error) {
			return segment.Classification{
				Class:         segment.ClassOpen,
				Rule:          3,
				Record:        &segment.Record{},
				Duration:      12 * time.Second,
				DurationKnown: true,
			}, nil
		},
		Repair: func(ctx context.Context, path string, c segment.Classification, free segment.FreeSpace) (segment.Outcome, error) {
			if shouldSucceed.Load() {
				return segment.Finalised, nil
			}
			return segment.Untouched, segment.RepairError{Err: segment.ErrNoSpace}
		},
	})
	defer q.Stop(time.Second)

	// Initial fresh attempt fails -> retry_count=1, wait=1m.
	q.AddFresh(segment.Info{Path: p, Duration: 12 * time.Second, Bytes: 150, Record: &segment.Record{}, State: segment.Open})

	wantDelays := []time.Duration{
		1 * time.Minute,
		2 * time.Minute,
		4 * time.Minute,
		8 * time.Minute,
		16 * time.Minute,
		32 * time.Minute,
		60 * time.Minute,
		60 * time.Minute,
	}

	for i, wantDelay := range wantDelays {
		wantCount := i + 1
		waitForCondition(t, time.Second, "retry_count update", func() bool {
			seg, err := st.GetSegmentByPath(p)
			return err == nil && seg.RetryCount == wantCount
		})
		seg, err := st.GetSegmentByPath(p)
		if err != nil {
			t.Fatalf("GetSegmentByPath at step %d: %v", wantCount, err)
		}
		if seg.State != segment.Unfinalised {
			t.Fatalf("step %d: state = %v, want unfinalised", wantCount, seg.State)
		}
		if !seg.HasNextRetry {
			t.Fatalf("step %d: HasNextRetry = false", wantCount)
		}
		gotDelay := seg.NextRetryAt.Sub(getNow())
		if gotDelay != wantDelay {
			t.Fatalf("step %d: backoff delay = %v, want %v", wantCount, gotDelay, wantDelay)
		}

		// Triggering 1 second before NextRetryAt must enqueue 0 items.
		if n := q.TriggerRetries(seg.NextRetryAt.Add(-time.Second)); n != 0 {
			t.Fatalf("step %d: TriggerRetries before due = %d, want 0", wantCount, n)
		}

		// Advance clock to NextRetryAt and trigger retry (for next iteration, or final success).
		setNow(seg.NextRetryAt)
		if i == len(wantDelays)-1 {
			shouldSucceed.Store(true)
		}
		if n := q.TriggerRetries(getNow()); n != 1 {
			t.Fatalf("step %d: TriggerRetries at due = %d, want 1", wantCount, n)
		}
	}

	// Final retry succeeds -> Closed, RetryCount=0, HasNextRetry=false.
	waitForCondition(t, time.Second, "segment closed on final retry", func() bool {
		seg, err := st.GetSegmentByPath(p)
		return err == nil && seg.State == segment.Closed
	})
	seg, err := st.GetSegmentByPath(p)
	if err != nil {
		t.Fatalf("GetSegmentByPath after success: %v", err)
	}
	if seg.RetryCount != 0 || seg.HasNextRetry {
		t.Errorf("after close: RetryCount=%d HasNextRetry=%v, want 0/false", seg.RetryCount, seg.HasNextRetry)
	}
}

func TestQueueBackgroundOutcomesAndMismatches(t *testing.T) {
	st := openTestStore(t)
	dir := t.TempDir()
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

	pMissing := filepath.Join(dir, "missing.mp4")
	pReadErr := writeDummyFile(t, dir, "readerr.mp4", 100)
	pStub := writeDummyFile(t, dir, "stub.mp4", 50)
	pClosed := writeDummyFile(t, dir, "closed.mp4", 200)
	pDamaged := writeDummyFile(t, dir, "damaged.mp4", 200)
	pCutFin := writeDummyFile(t, dir, "cutfin.mp4", 300)
	pCutErr := writeDummyFile(t, dir, "cuterr.mp4", 300)

	for i, p := range []string{pMissing, pReadErr, pStub, pClosed, pDamaged, pCutFin, pCutErr} {
		insertOpenSegment(t, st, p, now.Add(time.Duration(i)*time.Second), 100)
	}

	q := New(Options{
		Store: st,
		Now:   func() time.Time { return now },
		Log:   discardLogger(),
		Classify: func(path string) (segment.Classification, error) {
			switch path {
			case pReadErr:
				return segment.Classification{}, errors.New("i/o error")
			case pStub:
				return segment.Classification{Class: segment.ClassStub, Rule: 2}, nil
			case pClosed:
				return segment.Classification{Class: segment.ClassClosed, Rule: 1, Duration: 20 * time.Second, DurationKnown: true}, nil
			case pDamaged:
				return segment.Classification{Class: segment.ClassDamaged, Rule: 5, Reason: "bad header"}, nil
			case pCutFin:
				return segment.Classification{
					Class:         segment.ClassOpen,
					Rule:          3,
					CutTo:         240,
					Mismatches:    []int{1, 5, 9},
					Duration:      15 * time.Second,
					DurationKnown: true,
				}, nil
			case pCutErr:
				return segment.Classification{
					Class:      segment.ClassOpen,
					Rule:       3,
					CutTo:      250,
					Mismatches: []int{2},
				}, nil
			default:
				return segment.Classification{}, errors.New("unexpected path")
			}
		},
		Repair: func(ctx context.Context, path string, c segment.Classification, free segment.FreeSpace) (segment.Outcome, error) {
			switch path {
			case pStub:
				return segment.Deleted, nil
			case pClosed, pDamaged:
				return segment.Untouched, nil
			case pCutFin:
				return segment.Finalised, nil
			case pCutErr:
				return segment.Cut, segment.RepairError{Err: segment.ErrNoSpace}
			default:
				return segment.Untouched, errors.New("unexpected")
			}
		},
	})
	defer q.Stop(time.Second)

	paths := []string{pMissing, pReadErr, pStub, pClosed, pDamaged, pCutFin, pCutErr}
	for _, p := range paths {
		q.Leases().MarkRecovery(p)
	}
	q.EnqueueRecovery(paths)

	waitForCondition(t, 2*time.Second, "all background items processed", func() bool {
		seg, err := st.GetSegmentByPath(pCutErr)
		return err == nil && seg.State == segment.Unfinalised
	})

	// Missing and Stub should be deleted from store.
	if _, err := st.GetSegmentByPath(pMissing); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("pMissing = %v, want ErrNotFound", err)
	}
	if _, err := st.GetSegmentByPath(pStub); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("pStub = %v, want ErrNotFound", err)
	}

	// ReadErr -> Unfinalised with NotClassified=true, DurationKnown=false.
	sReadErr, err := st.GetSegmentByPath(pReadErr)
	if err != nil {
		t.Fatalf("GetSegmentByPath(pReadErr): %v", err)
	}
	if sReadErr.State != segment.Unfinalised || !sReadErr.NotClassified || sReadErr.DurationKnown {
		t.Errorf("pReadErr = %+v, want unfinalised/notClassified/unknown duration", sReadErr)
	}

	// Closed -> Closed with duration.
	sClosed, err := st.GetSegmentByPath(pClosed)
	if err != nil {
		t.Fatalf("GetSegmentByPath(pClosed): %v", err)
	}
	if sClosed.State != segment.Closed || sClosed.Duration != 20*time.Second || !sClosed.DurationKnown {
		t.Errorf("pClosed = %+v, want closed 20s", sClosed)
	}

	// Damaged -> Damaged.
	sDamaged, err := st.GetSegmentByPath(pDamaged)
	if err != nil {
		t.Fatalf("GetSegmentByPath(pDamaged): %v", err)
	}
	if sDamaged.State != segment.Damaged {
		t.Errorf("pDamaged state = %v, want damaged", sDamaged.State)
	}

	// CutFin -> Closed.
	sCutFin, err := st.GetSegmentByPath(pCutFin)
	if err != nil {
		t.Fatalf("GetSegmentByPath(pCutFin): %v", err)
	}
	if sCutFin.State != segment.Closed || sCutFin.Duration != 15*time.Second {
		t.Errorf("pCutFin = %+v, want closed 15s", sCutFin)
	}

	// CutErr -> Unfinalised with NotClassified=false.
	sCutErr, err := st.GetSegmentByPath(pCutErr)
	if err != nil {
		t.Fatalf("GetSegmentByPath(pCutErr): %v", err)
	}
	if sCutErr.State != segment.Unfinalised || sCutErr.NotClassified {
		t.Errorf("pCutErr = %+v, want unfinalised/classified", sCutErr)
	}

	// Keyframe mismatches: 3 from pCutFin + 1 from pCutErr = 4.
	if got := q.KeyframeMismatches(); got != 4 {
		t.Errorf("KeyframeMismatches = %d, want 4", got)
	}

	// Recovery marks should all be cleared.
	for _, p := range paths {
		if q.Leases().IsOnRecoveryList(p) {
			t.Errorf("recovery mark not cleared for %s", filepath.Base(p))
		}
	}
}

func TestQueueRemovePending(t *testing.T) {
	st := openTestStore(t)
	dir := t.TempDir()
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

	blocker := writeDummyFile(t, dir, "blocker.mp4", 100)
	frKeep := writeDummyFile(t, dir, "fr-keep.mp4", 100)
	frDrop := writeDummyFile(t, dir, "fr-drop.mp4", 100)
	bgKeep := writeDummyFile(t, dir, "bg-keep.mp4", 100)
	bgDrop := writeDummyFile(t, dir, "bg-drop.mp4", 100)

	for i, p := range []string{blocker, frKeep, frDrop, bgKeep, bgDrop} {
		insertOpenSegment(t, st, p, now.Add(time.Duration(i)*time.Second), 100)
	}

	blockerStarted := make(chan struct{})
	releaseBlocker := make(chan struct{})

	var mu sync.Mutex
	seen := make(map[string]int)
	markSeen := func(p string) {
		mu.Lock()
		seen[p]++
		mu.Unlock()
	}

	q := New(Options{
		Store: st,
		Limit: 4,
		Now:   func() time.Time { return now },
		Log:   discardLogger(),
		FinaliseFresh: func(ctx context.Context, path string, r *segment.Record, free segment.FreeSpace) error {
			if path == blocker {
				close(blockerStarted)
				<-releaseBlocker
			}
			markSeen(path)
			return nil
		},
		Classify: func(path string) (segment.Classification, error) {
			markSeen(path)
			return segment.Classification{Class: segment.ClassClosed, Rule: 1, Duration: 5 * time.Second, DurationKnown: true}, nil
		},
		Repair: func(ctx context.Context, path string, c segment.Classification, free segment.FreeSpace) (segment.Outcome, error) {
			return segment.Untouched, nil
		},
	})
	defer q.Stop(time.Second)

	q.AddFresh(segment.Info{Path: blocker, Duration: 5 * time.Second, Bytes: 100, Record: &segment.Record{}, State: segment.Open})
	<-blockerStarted

	q.AddFresh(segment.Info{Path: frDrop, Duration: 5 * time.Second, Bytes: 100, Record: &segment.Record{}, State: segment.Open})
	q.AddFresh(segment.Info{Path: frKeep, Duration: 5 * time.Second, Bytes: 100, Record: &segment.Record{}, State: segment.Open})
	q.EnqueueRecovery([]string{bgDrop, bgKeep})

	q.RemovePending(frDrop)
	q.RemovePending(bgDrop)

	close(releaseBlocker)
	waitForCondition(t, 2*time.Second, "kept items processed", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return seen[frKeep] == 1 && seen[bgKeep] == 1
	})

	mu.Lock()
	if seen[frDrop] != 0 || seen[bgDrop] != 0 {
		mu.Unlock()
		t.Fatalf("removed items were processed: frDrop=%d bgDrop=%d", seen[frDrop], seen[bgDrop])
	}
	mu.Unlock()

	// Verify bgSet cleanup allows re-enqueueing bgDrop.
	q.EnqueueRecovery([]string{bgDrop})
	waitForCondition(t, 2*time.Second, "re-enqueued bgDrop processed", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return seen[bgDrop] == 1
	})
}

func TestQueueStopDrainsFreshSkipsBackground(t *testing.T) {
	st := openTestStore(t)
	dir := t.TempDir()
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

	fr1 := writeDummyFile(t, dir, "fr1.mp4", 100)
	fr2 := writeDummyFile(t, dir, "fr2.mp4", 100)
	bg1 := writeDummyFile(t, dir, "bg1.mp4", 100)
	for i, p := range []string{fr1, fr2, bg1} {
		insertOpenSegment(t, st, p, now.Add(time.Duration(i)*time.Second), 100)
	}

	fr1Started := make(chan struct{})
	releaseFR1 := make(chan struct{})
	var bgCalls atomic.Int32

	q := New(Options{
		Store: st,
		Limit: 4,
		Now:   func() time.Time { return now },
		Log:   discardLogger(),
		FinaliseFresh: func(ctx context.Context, path string, r *segment.Record, free segment.FreeSpace) error {
			if path == fr1 {
				close(fr1Started)
				<-releaseFR1
			}
			return nil
		},
		Classify: func(path string) (segment.Classification, error) {
			bgCalls.Add(1)
			return segment.Classification{Class: segment.ClassClosed, Rule: 1}, nil
		},
	})

	q.AddFresh(segment.Info{Path: fr1, Duration: 5 * time.Second, Bytes: 100, Record: &segment.Record{}, State: segment.Open})
	<-fr1Started
	q.AddFresh(segment.Info{Path: fr2, Duration: 5 * time.Second, Bytes: 100, Record: &segment.Record{}, State: segment.Open})
	q.EnqueueRecovery([]string{bg1})

	stopDone := make(chan struct{})
	go func() {
		q.Stop(2 * time.Second)
		close(stopDone)
	}()

	time.Sleep(20 * time.Millisecond)
	close(releaseFR1)

	select {
	case <-stopDone:
	case <-time.After(2 * time.Second):
		t.Fatalf("Stop did not finish draining fresh items")
	}

	for _, p := range []string{fr1, fr2} {
		seg, err := st.GetSegmentByPath(p)
		if err != nil {
			t.Fatalf("GetSegmentByPath(%s): %v", p, err)
		}
		if seg.State != segment.Closed {
			t.Errorf("%s state = %v, want closed", filepath.Base(p), seg.State)
		}
	}
	if bgCalls.Load() != 0 {
		t.Errorf("background item was processed during Stop: calls=%d", bgCalls.Load())
	}
	bgSeg, err := st.GetSegmentByPath(bg1)
	if err != nil {
		t.Fatalf("GetSegmentByPath(bg1): %v", err)
	}
	if bgSeg.State != segment.Open {
		t.Errorf("bg1 state = %v, want open", bgSeg.State)
	}
}

func TestQueueLeaseIntegrationBusyFreshAndDeleteCancel(t *testing.T) {
	t.Run("active reader marks fresh segment unfinalised instead of leaving open", func(t *testing.T) {
		st := openTestStore(t)
		dir := t.TempDir()
		now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

		p := writeDummyFile(t, dir, "busy.mp4", 120)
		insertOpenSegment(t, st, p, now, 120)

		var freshCalls atomic.Int32
		q := New(Options{
			Store: st,
			Now:   func() time.Time { return now },
			Log:   discardLogger(),
			FinaliseFresh: func(ctx context.Context, path string, r *segment.Record, free segment.FreeSpace) error {
				freshCalls.Add(1)
				return nil
			},
		})
		defer q.Stop(time.Second)

		releaseServe, err := q.Leases().AcquireServe(p)
		if err != nil {
			t.Fatalf("AcquireServe: %v", err)
		}
		defer releaseServe()

		q.AddFresh(segment.Info{Path: p, Duration: 5 * time.Second, Bytes: 120, Record: &segment.Record{}, State: segment.Open})

		waitForCondition(t, time.Second, "busy fresh segment marked unfinalised", func() bool {
			seg, err := st.GetSegmentByPath(p)
			return err == nil && seg.State == segment.Unfinalised
		})

		if freshCalls.Load() != 0 {
			t.Errorf("FinaliseFresh called while serve lease held")
		}
		seg, err := st.GetSegmentByPath(p)
		if err != nil {
			t.Fatalf("GetSegmentByPath: %v", err)
		}
		if seg.RetryCount != 1 || seg.NotClassified {
			t.Errorf("busy segment = {RetryCount:%d NotClassified:%v}, want {1 false}", seg.RetryCount, seg.NotClassified)
		}
	})

	t.Run("BeginDelete cancels active rewrite without recording failure", func(t *testing.T) {
		st := openTestStore(t)
		dir := t.TempDir()
		now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

		p := writeDummyFile(t, dir, "del-cancel.mp4", 120)
		insertOpenSegment(t, st, p, now, 120)

		started := make(chan struct{})
		q := New(Options{
			Store: st,
			Now:   func() time.Time { return now },
			Log:   discardLogger(),
			FinaliseFresh: func(ctx context.Context, path string, r *segment.Record, free segment.FreeSpace) error {
				close(started)
				<-ctx.Done()
				return ctx.Err()
			},
		})
		defer q.Stop(time.Second)

		q.AddFresh(segment.Info{Path: p, Duration: 5 * time.Second, Bytes: 120, Record: &segment.Record{}, State: segment.Open})
		<-started

		relDel, err := q.Leases().BeginDelete(context.Background(), p)
		if err != nil {
			t.Fatalf("BeginDelete: %v", err)
		}
		relDel()

		// Confirm SQLite row was NOT marked unfinalised (no failure recorded).
		seg, err := st.GetSegmentByPath(p)
		if err != nil {
			t.Fatalf("GetSegmentByPath: %v", err)
		}
		if seg.State != segment.Open || seg.RetryCount != 0 || seg.Version != 1 {
			t.Errorf("after delete-cancelled rewrite: state=%v retry=%d version=%d, want open/0/1",
				seg.State, seg.RetryCount, seg.Version)
		}
	})
}

func TestLeaseIsFinalisingAndTryBeginDelete(t *testing.T) {
	lm := NewLeaseManager()
	dir := t.TempDir()
	p := filepath.Join(dir, "seg.mp4")

	if lm.IsFinalising(p) {
		t.Fatalf("IsFinalising = true on idle path")
	}

	// Active reader must NOT block TryBeginDelete, while TryBeginDelete blocks
	// concurrent AcquireServe, TryBeginFinalise, BeginDelete, and another TryBeginDelete.
	relServe, err := lm.AcquireServe(p)
	if err != nil {
		t.Fatalf("AcquireServe: %v", err)
	}
	relDel, ok := lm.TryBeginDelete(p)
	if !ok {
		t.Fatalf("TryBeginDelete failed with active reader; want ok=true")
	}
	if _, err := lm.AcquireServe(p); !errors.Is(err, ErrBusy) {
		t.Fatalf("AcquireServe during TryBeginDelete = %v, want ErrBusy", err)
	}
	if _, _, ok := lm.TryBeginFinalise(p); ok {
		t.Fatalf("TryBeginFinalise succeeded during TryBeginDelete")
	}
	if _, err := lm.BeginDelete(context.Background(), p); !errors.Is(err, ErrBusy) {
		t.Fatalf("BeginDelete during TryBeginDelete = %v, want ErrBusy", err)
	}
	if _, ok := lm.TryBeginDelete(p); ok {
		t.Fatalf("second TryBeginDelete succeeded while already deleting")
	}
	// Release must be idempotent and clean up.
	relDel()
	relDel()
	relServe()

	// Recovery list rejects TryBeginDelete.
	lm.MarkRecovery(p)
	if _, ok := lm.TryBeginDelete(p); ok {
		t.Fatalf("TryBeginDelete succeeded while on recovery list")
	}
	lm.ClearRecovery(p)

	// Finalising rejects TryBeginDelete and reports IsFinalising=true.
	_, relFin, ok := lm.TryBeginFinalise(p)
	if !ok {
		t.Fatalf("TryBeginFinalise failed")
	}
	if !lm.IsFinalising(p) {
		t.Fatalf("IsFinalising = false while finalising")
	}
	if _, ok := lm.TryBeginDelete(p); ok {
		t.Fatalf("TryBeginDelete succeeded while finalising")
	}
	relFin()
	if lm.IsFinalising(p) {
		t.Fatalf("IsFinalising = true after release")
	}
}

func TestQueueIsPendingAndActiveFinalisePath(t *testing.T) {
	st := openTestStore(t)
	dir := t.TempDir()
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

	pFresh1 := writeDummyFile(t, dir, "fresh1.mp4", 100)
	pFresh2 := writeDummyFile(t, dir, "fresh2.mp4", 100)
	pBg := writeDummyFile(t, dir, "bg.mp4", 100)
	insertOpenSegment(t, st, pFresh1, now, 100)
	insertOpenSegment(t, st, pFresh2, now.Add(time.Second), 100)
	insertOpenSegment(t, st, pBg, now.Add(2*time.Second), 100)

	freshStarted := make(chan struct{})
	releaseFresh := make(chan struct{})
	bgStarted := make(chan struct{})
	releaseBg := make(chan struct{})

	q := New(Options{
		Store: st,
		Limit: 10,
		Now:   func() time.Time { return now },
		Log:   discardLogger(),
		FinaliseFresh: func(ctx context.Context, path string, r *segment.Record, free segment.FreeSpace) error {
			if path == pFresh1 {
				close(freshStarted)
				<-releaseFresh
			}
			return nil
		},
		Classify: func(path string) (segment.Classification, error) {
			return segment.Classification{Class: segment.ClassClosed, Duration: 5 * time.Second, DurationKnown: true}, nil
		},
		Repair: func(ctx context.Context, path string, c segment.Classification, free segment.FreeSpace) (segment.Outcome, error) {
			if path == pBg {
				close(bgStarted)
				<-releaseBg
			}
			return segment.Untouched, nil
		},
	})
	defer q.Stop(2 * time.Second)

	if ap, ok := q.ActiveFinalisePath(); ok || ap != "" {
		t.Fatalf("initial ActiveFinalisePath = (%q, %v), want (\"\", false)", ap, ok)
	}

	q.AddFresh(segment.Info{Path: pFresh1, Duration: 5 * time.Second, Bytes: 100, Record: &segment.Record{}, State: segment.Open})
	<-freshStarted

	q.AddFresh(segment.Info{Path: pFresh2, Duration: 5 * time.Second, Bytes: 100, Record: &segment.Record{}, State: segment.Open})
	q.EnqueueRecovery([]string{pBg})

	if ap, ok := q.ActiveFinalisePath(); !ok || ap != pFresh1 {
		t.Fatalf("ActiveFinalisePath during fresh = (%q, %v), want (%q, true)", ap, ok, pFresh1)
	}
	if !q.IsPending(pFresh1) || !q.IsPending(pFresh2) || !q.IsPending(pBg) {
		t.Fatalf("IsPending = (%v, %v, %v), want all true", q.IsPending(pFresh1), q.IsPending(pFresh2), q.IsPending(pBg))
	}

	close(releaseFresh)
	<-bgStarted

	if ap, ok := q.ActiveFinalisePath(); !ok || ap != pBg {
		t.Fatalf("ActiveFinalisePath during background = (%q, %v), want (%q, true)", ap, ok, pBg)
	}
	if !q.IsPending(pBg) {
		t.Fatalf("IsPending(pBg) = false while active")
	}

	close(releaseBg)
	waitForCondition(t, time.Second, "queue idle after background finishes", func() bool {
		_, ok := q.ActiveFinalisePath()
		return !ok && !q.IsPending(pBg) && !q.Leases().IsFinalising(pBg)
	})
}

func TestLeaseIsDeleting(t *testing.T) {
	lm := NewLeaseManager()
	p := filepath.Join(t.TempDir(), "seg.mp4")

	if lm.IsDeleting(p) {
		t.Fatalf("IsDeleting = true on idle path, want false")
	}

	relDel, err := lm.BeginDelete(context.Background(), p)
	if err != nil {
		t.Fatalf("BeginDelete: %v", err)
	}
	if !lm.IsDeleting(p) {
		t.Fatalf("IsDeleting = false during BeginDelete, want true")
	}
	relDel()
	if lm.IsDeleting(p) {
		t.Fatalf("IsDeleting = true after BeginDelete release, want false")
	}

	relTry, ok := lm.TryBeginDelete(p)
	if !ok {
		t.Fatalf("TryBeginDelete = false, want true")
	}
	if !lm.IsDeleting(p) {
		t.Fatalf("IsDeleting = false during TryBeginDelete, want true")
	}
	relTry()
	if lm.IsDeleting(p) {
		t.Fatalf("IsDeleting = true after TryBeginDelete release, want false")
	}
}
