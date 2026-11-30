package record

import (
	"bytes"
	"context"
	"log/slog"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ckir/wardreel/internal/media"
	"github.com/ckir/wardreel/internal/ringbuf"
	"github.com/ckir/wardreel/internal/rtsptest"
	"github.com/ckir/wardreel/internal/segment"
	"github.com/ckir/wardreel/internal/testclip"
)

func TestRejectsBadOptions(t *testing.T) {
	cases := map[string]Options{
		"no address":      {Dir: "x", Camera: "cam1"},
		"no folder":       {URL: "rtsp://h/s", Camera: "cam1"},
		"empty name":      {URL: "rtsp://h/s", Dir: "x"},
		"path in name":    {URL: "rtsp://h/s", Dir: "x", Camera: "../etc"},
		"space in name":   {URL: "rtsp://h/s", Dir: "x", Camera: "front door"},
		"too long a name": {URL: "rtsp://h/s", Dir: "x", Camera: strings.Repeat("a", 65)},
		"device name":     {URL: "rtsp://h/s", Dir: "x", Camera: "NUL"},
		"numbered device": {URL: "rtsp://h/s", Dir: "x", Camera: "com3"},
	}
	for name, o := range cases {
		// Options that are wrongly accepted would start recording; the time
		// limit turns that into a failure and not a hang.
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		if err := Run(ctx, o); err == nil {
			t.Errorf("%s: no error", name)
		}
		cancel()
	}
}

func TestNextDelay(t *testing.T) {
	const lo, hi = time.Second, 60 * time.Second
	// Repeated failures double the wait up to the limit.
	cur := lo
	var waits []time.Duration
	for i := 0; i < 8; i++ {
		var wait time.Duration
		wait, cur = nextDelay(cur, lo, hi, 0)
		waits = append(waits, wait)
	}
	want := []time.Duration{1, 2, 4, 8, 16, 32, 60, 60}
	for i, w := range want {
		if waits[i] != w*time.Second {
			t.Fatalf("waits = %v, want %v seconds", waits, want)
		}
	}
	// A connection that delivered video for long enough starts again from the minimum.
	if wait, next := nextDelay(32*time.Second, lo, hi, stableAfter); wait != lo || next != 2*lo {
		t.Fatalf("after a stable connection: wait %s, next %s; want %s and %s", wait, next, lo, 2*lo)
	}
	// One that took a long time to fail without delivering video does not.
	if wait, _ := nextDelay(32*time.Second, lo, hi, 0); wait != 32*time.Second {
		t.Fatalf("after a slow failure: wait %s, want 32s", wait)
	}
	if wait, _ := nextDelay(32*time.Second, lo, hi, stableAfter-time.Millisecond); wait != 32*time.Second {
		t.Fatalf("after a short-lived connection: wait %s, want 32s", wait)
	}
}

func TestSessionMeasuresHowLongVideoFlowed(t *testing.T) {
	s := &session{Buffer: ringbuf.New(time.Hour, 1<<20)}
	if got := s.streamed(); got != 0 {
		t.Fatalf("before any video: %s, want 0", got)
	}
	s.Push(media.Unit{Arrival: 5 * time.Second, Keyframe: true, NALUs: [][]byte{{1}}})
	if got := s.streamed(); got != 0 {
		t.Fatalf("after one picture: %s, want 0 (one picture is not a stream)", got)
	}
	s.Push(media.Unit{Arrival: 17 * time.Second, NALUs: [][]byte{{1}}})
	if got := s.streamed(); got != 12*time.Second {
		t.Fatalf("streamed = %s, want 12s", got)
	}
}

// collectSegments returns an OnSegment callback and a way to read what it has seen.
func collectSegments() (func(segment.Info), func() []segment.Info) {
	var mu sync.Mutex
	var infos []segment.Info
	add := func(i segment.Info) {
		mu.Lock()
		infos = append(infos, i)
		mu.Unlock()
	}
	get := func() []segment.Info {
		mu.Lock()
		defer mu.Unlock()
		return append([]segment.Info(nil), infos...)
	}
	return add, get
}

// waitFor polls until cond is true, failing the test after limit.
func waitFor(t *testing.T, limit time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(limit)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out after %s waiting for %s", limit, what)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// TestRecordsAcrossACameraRestart drops the camera mid-stream and brings it
// back on the same address. Recording must resume, and no file may span the gap.
func TestRecordsAcrossACameraRestart(t *testing.T) {
	clip := testclip.Make(t, media.H264)
	if _, err := exec.LookPath("ffprobe"); err != nil {
		t.Skip("ffprobe not found; skipping")
	}

	srv, err := rtsptest.Start(clip, media.H264, 10)
	if err != nil {
		t.Fatal(err)
	}
	addr, url := srv.Addr(), srv.URL()

	add, get := collectSegments()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	var logged bytes.Buffer // written only by Run, read only after it has returned
	go func() {
		done <- Run(ctx, Options{
			URL: url, Dir: t.TempDir(), Camera: "cam1", SegmentLen: time.Minute,
			Log:      slog.New(slog.NewTextHandler(&logged, nil)),
			RetryMin: 200 * time.Millisecond, RetryMax: 400 * time.Millisecond,
			OnSegment: add,
		})
	}()

	// Let the first session record for a while, then drop the camera. The
	// file for the first session is closed when the drop is noticed.
	time.Sleep(3 * time.Second)
	srv.Close()
	waitFor(t, 20*time.Second, "the first session's file to close", func() bool { return len(get()) == 1 })

	// Bring the camera back on the same address. Another process may hold the
	// port for a moment, so keep trying.
	var srv2 *rtsptest.Server
	waitFor(t, 10*time.Second, "the camera's address to be free again", func() bool {
		srv2, err = rtsptest.StartOn(addr, clip, media.H264, 10)
		return err == nil
	})
	defer srv2.Close()

	// Stop once the second session has been recording for a few seconds. Its
	// file closes on shutdown.
	time.Sleep(4 * time.Second)
	cancel()
	if err = <-done; err != nil {
		t.Fatalf("Run: %v", err)
	}

	infos := get()
	if len(infos) != 2 {
		t.Fatalf("files = %d, want 2 (one per camera session)", len(infos))
	}
	for n, i := range infos {
		codec, frames := testclip.Probe(t, i.Path)
		t.Logf("%s: %s, %d frames, %s", i.Path, codec, frames, i.Duration)
		if codec != "h264" || frames < 1 {
			t.Errorf("file %d: codec %q, %d frames", n, codec, frames)
		}
		if i.Damaged {
			t.Errorf("file %d is reported damaged", n)
		}
		// Each session lasted a few seconds. A file spanning the gap would be
		// longer than both together.
		if i.Duration > 6*time.Second {
			t.Errorf("file %d lasts %s: it spans the gap", n, i.Duration)
		}
	}
	if !infos[1].Start.After(infos[0].Start) {
		t.Errorf("the second file (%s) does not start after the first (%s)", infos[1].Start, infos[0].Start)
	}
	// The log tells an operator what happened: video twice, and its end once
	// before the reconnect.
	if n := strings.Count(logged.String(), "receiving video"); n != 2 {
		t.Errorf("\"receiving video\" logged %d times, want 2", n)
	}
	if !strings.Contains(logged.String(), "stream ended; reconnecting") {
		t.Errorf("the end of the first session is not in the log")
	}
}

func TestDefaults(t *testing.T) {
	o := Options{URL: "rtsp://h/s", Dir: "x", Camera: "cam1"}
	if err := o.defaults(); err != nil {
		t.Fatal(err)
	}
	if o.SegmentLen != time.Minute || o.BufferSpan != 15*time.Second || o.BufferBytes != 64<<20 ||
		o.RetryMin != time.Second || o.RetryMax != time.Minute || o.Log == nil {
		t.Fatalf("defaults = %+v", o)
	}
	o = Options{URL: "rtsp://h/s", Dir: "x", Camera: "cam1", RetryMin: 2 * time.Second, RetryMax: 5 * time.Second}
	if err := o.defaults(); err != nil || o.RetryMin != 2*time.Second || o.RetryMax != 5*time.Second {
		t.Fatalf("given delays not kept: %+v, %v", o, err)
	}
}

// A file is dated by when its first picture arrived, not by when it is written.
func TestWallClockDatesByArrival(t *testing.T) {
	now := time.Date(2026, 11, 30, 12, 0, 10, 0, time.UTC)
	wall := wallClock(func() time.Time { return now }, func() time.Duration { return 10 * time.Second })
	if got, want := wall(4*time.Second), now.Add(-6*time.Second); !got.Equal(want) {
		t.Fatalf("something that arrived 6 s ago is dated %s, want %s", got, want)
	}
}

func TestSessionAnnouncesItsFirstPictureOnce(t *testing.T) {
	n := 0
	s := &session{Buffer: ringbuf.New(time.Second, 1<<20), onFirst: func() { n++ }}
	s.Push(media.Unit{Arrival: time.Second, Keyframe: true, NALUs: [][]byte{{0x65}}})
	s.Push(media.Unit{Arrival: 2 * time.Second, NALUs: [][]byte{{0x41}}})
	if n != 1 {
		t.Fatalf("announced %d times, want once", n)
	}
}

// A camera that was never reached has not had a stream that could end.
func TestLogSaysWhenNoVideoWasReceived(t *testing.T) {
	var out bytes.Buffer
	ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer cancel()
	err := Run(ctx, Options{URL: "rtsp://127.0.0.1:1/none", Dir: t.TempDir(), Camera: "cam1",
		Log: slog.New(slog.NewTextHandler(&out, nil)), RetryMin: 100 * time.Millisecond, RetryMax: 100 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	if got := out.String(); !strings.Contains(got, "no video received") || strings.Contains(got, "stream ended") || strings.Contains(got, "receiving video") {
		t.Fatalf("log = %s", got)
	}
}

// lockedBuffer is a log destination that can be read while Run is writing.
type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// A camera that stays unreachable is tried less and less often.
func TestRunWaitsLongerAfterEachFailure(t *testing.T) {
	var out lockedBuffer
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, Options{URL: "rtsp://127.0.0.1:1/none", Dir: t.TempDir(), Camera: "cam1",
			Log: slog.New(slog.NewTextHandler(&out, nil)), RetryMin: 50 * time.Millisecond, RetryMax: 150 * time.Millisecond})
	}()
	retry := regexp.MustCompile(`retry_in=(\S+)`)
	var waits []string
	waitFor(t, 30*time.Second, "four failed attempts", func() bool {
		waits = waits[:0]
		for _, m := range retry.FindAllStringSubmatch(out.String(), -1) {
			waits = append(waits, m[1])
		}
		return len(waits) >= 4
	})
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if got, want := strings.Join(waits[:4], " "), "50ms 100ms 150ms 150ms"; got != want {
		t.Fatalf("waits = %s, want %s", got, want)
	}
}

func TestAcceptsEveryAllowedCameraName(t *testing.T) {
	for _, name := range []string{strings.Repeat("a", 64), "front-door_2", "console", "com10", "A"} {
		o := Options{URL: "rtsp://h/s", Dir: "x", Camera: name}
		if err := o.defaults(); err != nil {
			t.Errorf("%q refused: %v", name, err)
		}
	}
}
