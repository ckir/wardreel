package record

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"sync"
	"time"

	"github.com/ckir/wardreel/internal/segment"
)

// shutdownLimit is how long a normal shutdown keeps finalising the segments
// it closes and those already waiting (spec section 6.8). What is not done by
// then is left in the open layout for recovery at the next start-up.
const shutdownLimit = 10 * time.Second

// finaliser turns closed segments into ordinary MP4s off the recording path,
// one at a time, so that the next segment starts, and ingest continues,
// without waiting (spec section 6.8, "How finalising is run").
type finaliser struct {
	queue  chan segment.Info
	report func(segment.Info)
	log    *slog.Logger
	done   chan struct{}
	free   segment.FreeSpace

	// ctx is cancelled when the shutdown limit passes, which abandons a
	// rewrite in progress.
	ctx    context.Context
	cancel context.CancelFunc

	mu      sync.Mutex
	abandon bool // set when the shutdown limit has passed

	// reporting makes report calls one at a time: the worker and the
	// caller of add both settle segments.
	reporting sync.Mutex

	// do finalises one segment; tests replace it.
	do func(ctx context.Context, path string, r *segment.Record, free segment.FreeSpace) error
}

// newFinaliser starts the worker. limit is how many segments may wait: twice
// the number of cameras. report receives every segment once its state is
// settled for this run; it is called from the worker, and for a segment that
// does not fit the queue, from the caller of add.
func newFinaliser(limit int, report func(segment.Info), log *slog.Logger) *finaliser {
	f := &finaliser{queue: make(chan segment.Info, limit), report: report, log: log, done: make(chan struct{}),
		free: segment.DiskFree, do: segment.FinaliseOrRewrite}
	f.ctx, f.cancel = context.WithCancel(context.Background())
	go f.run()
	return f
}

// add hands over a segment the writer has closed. A damaged segment is not
// finalised (spec section 6.8); it is reported as it is. A segment that
// finds the queue full becomes unfinalised at once and is left to later
// tries.
func (f *finaliser) add(info segment.Info) {
	if info.State == segment.Damaged || info.Record == nil {
		f.settle(info)
		return
	}
	select {
	case f.queue <- info:
	default:
		info.State = segment.Unfinalised
		f.log.Warn("segment left unfinalised: too many waiting", "path", info.Path, "waiting", cap(f.queue))
		f.settle(info)
	}
}

func (f *finaliser) run() {
	defer close(f.done)
	for info := range f.queue {
		f.mu.Lock()
		abandon, do := f.abandon, f.do
		f.mu.Unlock()
		if abandon {
			// Left in the open layout; the next start-up recovers it.
			f.log.Warn("segment left open at shutdown", "path", info.Path)
			f.settle(info)
			continue
		}
		f.finalise(&info, do)
		f.settle(info)
	}
}

func (f *finaliser) finalise(info *segment.Info, do func(context.Context, string, *segment.Record, segment.FreeSpace) error) {
	err := do(f.ctx, info.Path, info.Record, f.free)
	if err != nil && errors.Is(err, context.Canceled) && f.ctx.Err() != nil {
		// Abandoned at the shutdown limit: the file is as it was, in the
		// open layout, and is recovered at the next start-up. No try failed.
		// The error also carries a temporary file that could not be removed.
		f.log.Warn("segment left open at shutdown", "path", info.Path, "err", err)
		return
	}
	if err != nil {
		info.State, info.Err = segment.Unfinalised, err
		f.log.Warn("segment could not be finalised", "path", info.Path, "err", err)
		return
	}
	info.State = segment.Closed
	// A rewrite changes the file's size, which is recorded again (spec
	// section 6.8).
	if st, err := os.Stat(info.Path); err == nil {
		info.Bytes = st.Size()
	} else {
		f.log.Warn("finalised segment could not be measured", "path", info.Path, "err", err)
	}
}

func (f *finaliser) settle(info segment.Info) {
	info.Record = nil // the record is not needed once the state is settled
	if f.report != nil {
		f.reporting.Lock()
		defer f.reporting.Unlock()
		f.report(info)
	}
}

// stop finishes the queue: it waits up to limit for the worker, then tells
// it to leave whatever is still waiting.
func (f *finaliser) stop(limit time.Duration) {
	close(f.queue)
	select {
	case <-f.done:
	case <-time.After(limit):
		f.mu.Lock()
		f.abandon = true
		f.mu.Unlock()
		f.cancel()
		<-f.done
	}
	f.cancel()
}
