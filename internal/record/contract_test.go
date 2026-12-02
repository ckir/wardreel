package record

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"strings"
	"sync"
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

// failAfterWrites wraps an *os.File so that the Nth Write call (1-based)
// writes a partial fragment and fails, and Truncate fails too.
type failAfterWrites struct {
	*os.File
	writes int
	failAt int
}

func (f *failAfterWrites) Write(b []byte) (int, error) {
	f.writes++
	if f.writes == f.failAt {
		n := min(20, len(b))
		_, _ = f.File.Write(b[:n])
		return n, errors.New("disc write failed")
	}
	return f.File.Write(b)
}

func (f *failAfterWrites) Truncate(size int64) error {
	if f.writes >= f.failAt {
		return errors.New("disc truncate failed")
	}
	return f.File.Truncate(size)
}

// A write failure inside segment.Writer whose partial fragment cannot be taken
// out causes Run to log the error, close the file, report it as damaged (not
// finalised), and continue recording subsequent segments normally.
func TestRunMarksFileDamagedWhenWriterCannotTakeFragmentOut(t *testing.T) {
	var opened atomic.Int32
	prev := openSegmentFile
	openSegmentFile = func(path string) (segment.File, error) {
		f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o644)
		if err != nil {
			return nil, err
		}
		// On the first file, write 1 = head, write 2 = fragment 1 (succeeds),
		// write 3 = fragment 2 (partial write + truncate error -> damaged).
		if opened.Add(1) == 1 {
			return &failAfterWrites{File: f, failAt: 3}, nil
		}
		return f, nil
	}
	t.Cleanup(func() { openSegmentFile = prev })

	clip := testclip.Make(t, media.H264)
	srv, err := rtsptest.Start(clip, media.H264, 10)
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	var logBuf bytes.Buffer
	var logMu sync.Mutex
	lw := &lockedWriter{w: &logBuf, mu: &logMu}

	add, get := collectSegments()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, Options{
			URL:        srv.URL(),
			Dir:        t.TempDir(),
			Camera:     "cam1",
			SegmentLen: 3 * time.Second, // >1 fragment per segment so write 3 hits the same file
			Log:        slog.New(slog.NewTextHandler(lw, nil)),
			OnSegment:  add,
		})
	}()
	// Wait until we have seen the damaged file and at least one healthy closed file after it.
	waitFor(t, 20*time.Second, "damaged then closed segments", func() bool {
		var sawDamaged, sawClosed bool
		for _, i := range get() {
			if i.State == segment.Damaged && i.Damaged {
				sawDamaged = true
			}
			if sawDamaged && i.State == segment.Closed && !i.Damaged {
				sawClosed = true
			}
		}
		return sawDamaged && sawClosed
	})
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Run: %v, want nil after recovering on later segments", err)
	}
	var damagedCount int
	for _, i := range get() {
		if i.State == segment.Damaged {
			damagedCount++
			if !i.Damaged || i.Err == nil {
				t.Errorf("damaged segment missing flags: %+v", i)
			}
		}
	}
	if damagedCount != 1 {
		t.Fatalf("damaged segments = %d, want 1", damagedCount)
	}
	logMu.Lock()
	logs := logBuf.String()
	logMu.Unlock()
	if !strings.Contains(logs, "segment write failed; closing the file") {
		t.Errorf("expected write failure log, got:\n%s", logs)
	}
}

type lockedWriter struct {
	mu *sync.Mutex
	w  io.Writer
}

func (l *lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}
