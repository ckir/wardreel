package record

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ckir/wardreel/internal/media"
	"github.com/ckir/wardreel/internal/ringbuf"
	"github.com/ckir/wardreel/internal/rtsptest"
	"github.com/ckir/wardreel/internal/segment"
	"github.com/ckir/wardreel/internal/testclip"
)

// failWrites makes every group write fail while on is set, counting the
// failures, and restores the real write when the test ends.
func failWrites(t *testing.T, on *atomic.Bool) *atomic.Int32 {
	t.Helper()
	var failed atomic.Int32
	real := writeGroup
	writeGroup = func(w *segment.Writer, g ringbuf.GOP) error {
		if on.Load() {
			failed.Add(1)
			return errors.New("disc refused the write")
		}
		return real(w, g)
	}
	t.Cleanup(func() { writeGroup = real })
	return &failed
}

// runCamera records a test camera until stop is called, and returns the
// error Run returns.
func runCamera(t *testing.T, onSegment func(segment.Info)) (stop func() error) {
	t.Helper()
	clip := testclip.Make(t, media.H264)
	srv, err := rtsptest.Start(clip, media.H264, 10)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(srv.Close)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, Options{URL: srv.URL(), Dir: t.TempDir(), Camera: "cam1", SegmentLen: time.Second,
			Log: slog.New(slog.NewTextHandler(io.Discard, nil)), OnSegment: onSegment})
	}()
	return func() error { cancel(); return <-done }
}

// When the file open at shutdown cannot be written, Run says so: a caller
// must not take a recording that lost its end for a clean stop.
func TestRunReportsAWriteThatFailsAtTheEnd(t *testing.T) {
	var failing atomic.Bool
	failed := failWrites(t, &failing)
	add, get := collectSegments()
	stop := runCamera(t, add)
	waitFor(t, 20*time.Second, "a closed file", func() bool { return len(get()) >= 1 })
	failing.Store(true)
	waitFor(t, 20*time.Second, "a write that fails", func() bool { return failed.Load() >= 1 })
	if err := stop(); err == nil {
		t.Fatal("Run returned nil although the last writes failed")
	}
}

// A write that fails mid-run, followed by groups written normally, is not
// Run's error: the recording went on. The failure here is made above the
// writer, so the file it closes is whole, as one is after the writer has
// taken a failed fragment out: it is finalised like any other (spec section
// 6.8). How the writer takes the fragment out, and marks a file where it
// cannot, is tested in package segment.
func TestRunRecoversFromAWriteThatFailsMidRun(t *testing.T) {
	var failing atomic.Bool
	failed := failWrites(t, &failing)
	add, get := collectSegments()
	stop := runCamera(t, add)
	waitFor(t, 20*time.Second, "a closed file", func() bool { return len(get()) >= 1 })
	failing.Store(true)
	waitFor(t, 20*time.Second, "a write that fails", func() bool { return failed.Load() >= 1 })
	failing.Store(false)
	n := len(get())
	waitFor(t, 20*time.Second, "files after the failure", func() bool { return len(get()) >= n+2 })
	if err := stop(); err != nil {
		t.Fatalf("Run: %v, want nil after recovering", err)
	}
	for _, i := range get() {
		if i.State != segment.Closed || i.Damaged {
			t.Errorf("%s: state %v, damaged %v; want every file finalised", i.Path, i.State, i.Damaged)
		}
	}
}
