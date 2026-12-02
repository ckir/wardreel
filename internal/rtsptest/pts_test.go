package rtsptest_test

import (
	"context"
	"errors"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/ckir/wardreel/internal/ingest"
	"github.com/ckir/wardreel/internal/media"
	"github.com/ckir/wardreel/internal/rtsptest"
	"github.com/ckir/wardreel/internal/testclip"
)

type sink struct {
	mu    sync.Mutex
	units []media.Unit
}

func (s *sink) SetParams(media.Params) {}
func (s *sink) Push(u media.Unit) {
	s.mu.Lock()
	s.units = append(s.units, u)
	s.mu.Unlock()
}
func (s *sink) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.units)
}

func ptsOf(c testclip.Coded) []int64 {
	out := make([]int64, len(c.Times))
	for i, x := range c.Times {
		out[i] = x.PTS
	}
	return out
}

func TestPresentationTimesReachTheClientOutOfOrder(t *testing.T) {
	c := testclip.MakeCoded(t, media.H264, testclip.CodedOptions{Seconds: 2, BFrames: 2})
	srv, err := rtsptest.StartWith(rtsptest.Options{
		Addr: "127.0.0.1:0", Path: c.Path, Codec: media.H264, FPS: 10, PTS: ptsOf(c),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	got := &sink{}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	go func() {
		for got.count() < len(c.Times) && ctx.Err() == nil {
			time.Sleep(50 * time.Millisecond)
		}
		cancel()
	}()
	start := time.Now()
	err = ingest.RunOnce(ctx, ingest.Config{URL: srv.URL(), Clock: func() time.Duration { return time.Since(start) }}, got)
	if !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("RunOnce = %v", err)
	}
	// The first pass of the clip is the first len(Times) units; the loop that
	// follows would add pictures whose neighbours in presentation order have
	// not arrived yet.
	if len(got.units) < len(c.Times) {
		t.Fatalf("units = %d, want at least %d", len(got.units), len(c.Times))
	}
	first := got.units[:len(c.Times)]
	constant, pts := true, make([]int64, len(first))
	for i, u := range first {
		pts[i] = u.PTS
		if u.PTS-u.DTS != first[0].PTS-first[0].DTS {
			constant = false
		}
	}
	if constant {
		t.Errorf("PTS - DTS is the same for every unit; B-frames were not delivered out of order")
	}
	sort.Slice(pts, func(i, j int) bool { return pts[i] < pts[j] })
	for i := 1; i < len(pts); i++ {
		if pts[i]-pts[i-1] != media.ClockRate/10 {
			t.Fatalf("sorted presentation times step by %d at %d, want %d: %v", pts[i]-pts[i-1], i, media.ClockRate/10, pts)
		}
	}
}

func TestPresentationTimesMustMatchTheClip(t *testing.T) {
	c := testclip.MakeCoded(t, media.H264, testclip.CodedOptions{Seconds: 1})
	short := ptsOf(c)[1:]
	if srv, err := rtsptest.StartWith(rtsptest.Options{Addr: "127.0.0.1:0", Path: c.Path, Codec: media.H264, FPS: 10, PTS: short}); err == nil {
		srv.Close()
		t.Error("a PTS list one entry short was accepted")
	}
	if srv, err := rtsptest.StartWith(rtsptest.Options{Addr: "127.0.0.1:0", Path: c.Path, Codec: media.H264, FPS: 10, PTS: ptsOf(c), SkipKeyframes: true}); err == nil {
		srv.Close()
		t.Error("PTS together with SkipKeyframes was accepted")
	}
}
