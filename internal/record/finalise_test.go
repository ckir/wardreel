package record

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ckir/wardreel/internal/segment"
)

// reports collects what the finaliser reports, in order.
type reports struct {
	mu  sync.Mutex
	got []segment.Info
}

func (r *reports) add(i segment.Info) { r.mu.Lock(); r.got = append(r.got, i); r.mu.Unlock() }

func (r *reports) states() map[string]segment.State {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := map[string]segment.State{}
	for _, i := range r.got {
		out[i.Path] = i.State
	}
	return out
}

func quiet() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// waiting is a segment as the writer hands it over: written, not finalised.
func waiting(path string) segment.Info {
	return segment.Info{Path: path, State: segment.Open, Record: &segment.Record{}}
}

func TestFinalisedSegmentIsReportedClosed(t *testing.T) {
	r := &reports{}
	f := newFinaliser(2, r.add, quiet())
	f.do = func(context.Context, string, *segment.Record, segment.FreeSpace) error { return nil }
	f.add(waiting("a"))
	f.stop(time.Second)
	if got := r.states()["a"]; got != segment.Closed {
		t.Fatalf("state %v, want closed", got)
	}
}

// A try that fails leaves the segment unfinalised (spec section 6.8).
func TestFailedTryLeavesTheSegmentUnfinalised(t *testing.T) {
	r := &reports{}
	f := newFinaliser(2, r.add, quiet())
	f.do = func(context.Context, string, *segment.Record, segment.FreeSpace) error { return segment.ErrNoSpace }
	f.add(waiting("a"))
	f.stop(time.Second)
	if got := r.states()["a"]; got != segment.Unfinalised {
		t.Fatalf("state %v, want unfinalised", got)
	}
}

// A segment that had a write error is not finalised (spec section 6.8).
func TestDamagedSegmentIsNotFinalised(t *testing.T) {
	r := &reports{}
	f := newFinaliser(2, r.add, quiet())
	called := false
	f.do = func(context.Context, string, *segment.Record, segment.FreeSpace) error { called = true; return nil }
	f.add(segment.Info{Path: "d", State: segment.Damaged})
	f.stop(time.Second)
	if called || r.states()["d"] != segment.Damaged {
		t.Fatalf("finalised: %v, state %v", called, r.states()["d"])
	}
}

// More waiting segments than twice the number of cameras: further ones
// become unfinalised at once (spec section 6.8).
func TestOverflowingTheQueueLeavesSegmentsUnfinalised(t *testing.T) {
	r := &reports{}
	f := newFinaliser(2, r.add, quiet())
	started, release := make(chan struct{}, 1), make(chan struct{})
	f.do = func(context.Context, string, *segment.Record, segment.FreeSpace) error {
		select {
		case started <- struct{}{}:
		default:
		}
		<-release
		return nil
	}
	f.add(waiting("busy"))
	<-started // the worker holds "busy"; the queue is empty again
	f.add(waiting("q1"))
	f.add(waiting("q2"))
	// A full queue must never hold up the writer, which calls add.
	added := make(chan struct{})
	go func() { f.add(waiting("over")); close(added) }()
	select {
	case <-added:
	case <-time.After(2 * time.Second):
		t.Fatal("add blocked on a full queue")
	}
	if got := r.states()["over"]; got != segment.Unfinalised {
		t.Fatalf("segment beyond the queue: state %v, want unfinalised at once", got)
	}
	close(release)
	f.stop(time.Second)
	for _, p := range []string{"busy", "q1", "q2"} {
		if got := r.states()[p]; got != segment.Closed {
			t.Errorf("%s: state %v, want closed", p, got)
		}
	}
}

// A normal shutdown keeps finalising for a limited time; what is not done by
// then is left in the open layout for recovery at the next start-up, and is
// not called unfinalised: no try failed (spec section 6.8).
func TestShutdownLimitLeavesUnfinishedSegmentsOpen(t *testing.T) {
	r := &reports{}
	f := newFinaliser(2, r.add, quiet())
	f.do = func(ctx context.Context, _ string, _ *segment.Record, _ segment.FreeSpace) error {
		<-ctx.Done() // a rewrite that does not finish in time
		return ctx.Err()
	}
	f.add(waiting("running"))
	f.add(waiting("queued"))
	began := time.Now()
	f.stop(100 * time.Millisecond)
	if took := time.Since(began); took > 2*time.Second {
		t.Fatalf("stop took %v", took)
	}
	for _, p := range []string{"running", "queued"} {
		if got := r.states()[p]; got != segment.Open {
			t.Errorf("%s: state %v, want open", p, got)
		}
	}
	if len(r.got) != 2 {
		t.Fatalf("%d reports, want 2", len(r.got))
	}
}

// A finalised segment reports the size its file has after finalising, which
// a rewrite changes (spec section 6.8).
func TestFinalisedSegmentReportsItsNewSize(t *testing.T) {
	path := filepath.Join(t.TempDir(), "a.mp4")
	if err := os.WriteFile(path, make([]byte, 100), 0o644); err != nil {
		t.Fatal(err)
	}
	r := &reports{}
	f := newFinaliser(2, r.add, quiet())
	f.do = func(_ context.Context, p string, _ *segment.Record, _ segment.FreeSpace) error {
		return os.WriteFile(p, make([]byte, 150), 0o644) // as a rewrite might leave it
	}
	in := waiting(path)
	in.Bytes = 100
	f.add(in)
	f.stop(time.Second)
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.got) != 1 || r.got[0].State != segment.Closed || r.got[0].Bytes != 150 {
		t.Fatalf("reports %+v, want one closed segment of 150 bytes", r.got)
	}
}

// Reports are made one at a time, although both the worker and the caller
// of add settle segments.
func TestReportsAreNeverConcurrent(t *testing.T) {
	var inside, most atomic.Int32
	entered := make(chan struct{}, 2)
	report := func(segment.Info) {
		n := inside.Add(1)
		for m := most.Load(); n > m && !most.CompareAndSwap(m, n); m = most.Load() {
		}
		entered <- struct{}{}
		time.Sleep(200 * time.Millisecond)
		inside.Add(-1)
	}
	f := newFinaliser(2, report, quiet())
	f.do = func(context.Context, string, *segment.Record, segment.FreeSpace) error { return nil }
	f.add(waiting("a")) // settled by the worker
	<-entered
	f.add(segment.Info{Path: "b", State: segment.Damaged}) // settled here, while "a" is being reported
	f.stop(time.Second)
	if most.Load() != 1 {
		t.Fatalf("%d reports at once, want 1", most.Load())
	}
}
