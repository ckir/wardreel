package ingest

import (
	"bytes"
	"context"
	"errors"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ckir/wardreel/internal/media"
	"github.com/ckir/wardreel/internal/rtsptest"
	"github.com/ckir/wardreel/internal/testclip"
)

// collector is a Sink that keeps everything it is given.
type collector struct {
	mu     sync.Mutex
	params []media.Params
	units  []media.Unit
}

func (c *collector) SetParams(p media.Params) {
	c.mu.Lock()
	c.params = append(c.params, p)
	c.mu.Unlock()
}

func (c *collector) Push(u media.Unit) {
	c.mu.Lock()
	c.units = append(c.units, u)
	c.mu.Unlock()
}

func collect(t *testing.T, codec media.Codec) *collector {
	t.Helper()
	clip := testclip.Make(t, codec)
	srv, err := rtsptest.Start(clip, codec, 10)
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	c := &collector{}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	start := time.Now()
	err = RunOnce(ctx, Config{URL: srv.URL(), Clock: func() time.Duration { return time.Since(start) }}, c)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("RunOnce = %v, want the context deadline", err)
	}
	return c
}

func checkStream(t *testing.T, codec media.Codec) {
	c := collect(t, codec)
	if len(c.params) == 0 || !c.params[0].Complete() || c.params[0].Codec != codec {
		t.Fatalf("parameters = %+v", c.params)
	}
	if len(c.units) < 15 {
		t.Fatalf("units = %d, want at least 15 in 3 s at 10 frames per second", len(c.units))
	}
	if !c.units[0].Keyframe {
		t.Fatal("the first unit is not a keyframe")
	}
	keyframes := 0
	for i, u := range c.units {
		if u.Keyframe {
			keyframes++
		}
		if len(u.NALUs) == 0 {
			t.Fatalf("unit %d has no NAL units", i)
		}
		if i == 0 {
			continue
		}
		prev := c.units[i-1]
		if u.DTS <= prev.DTS {
			t.Fatalf("unit %d: decode time %d does not follow %d", i, u.DTS, prev.DTS)
		}
		if u.Arrival < prev.Arrival {
			t.Fatalf("unit %d: arrival went backwards", i)
		}
		// The test camera sends 10 frames per second with no B-frames.
		if step := u.DTS - prev.DTS; step != media.ClockRate/10 {
			t.Fatalf("unit %d: decode time step %d, want %d", i, step, media.ClockRate/10)
		}
		if u.PTS != u.DTS {
			t.Fatalf("unit %d: presentation time %d differs from decode time %d without B-frames", i, u.PTS, u.DTS)
		}
	}
	if keyframes < 2 {
		t.Fatalf("keyframes = %d, want at least 2", keyframes)
	}
}

// Some cameras announce their parameter sets only in the session description
// and never repeat them in the stream. The stream must still be read.
func checkParamsInSDPOnly(t *testing.T, codec media.Codec) {
	clip := testclip.Make(t, codec)
	srv, err := rtsptest.StartWith(rtsptest.Options{Addr: "127.0.0.1:0", Path: clip, Codec: codec, FPS: 10, ParamsInSDPOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	c := &collector{}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	start := time.Now()
	_ = RunOnce(ctx, Config{URL: srv.URL(), Clock: func() time.Duration { return time.Since(start) }}, c)
	if len(c.params) == 0 || !c.params[0].Complete() {
		t.Fatalf("parameters = %+v", c.params)
	}
	if len(c.units) < 10 {
		t.Fatalf("units = %d, want at least 10", len(c.units))
	}
}

// Some cameras send parameter sets as a unit of their own, apart from the
// keyframe they belong to, and do not announce them in the session
// description. They must still be picked up.
func checkParamsInOwnUnit(t *testing.T, codec media.Codec) {
	clip := testclip.Make(t, codec)
	srv, err := rtsptest.StartWith(rtsptest.Options{Addr: "127.0.0.1:0", Path: clip, Codec: codec, FPS: 10, ParamsInOwnUnit: true})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	c := &collector{}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	start := time.Now()
	_ = RunOnce(ctx, Config{URL: srv.URL(), Clock: func() time.Duration { return time.Since(start) }}, c)
	if len(c.params) == 0 || !c.params[0].Complete() {
		t.Fatalf("parameters = %+v", c.params)
	}
	if len(c.units) < 10 {
		t.Fatalf("units = %d, want at least 10", len(c.units))
	}
	for i, u := range c.units {
		if !hasPicture(u.NALUs, codec) {
			t.Fatalf("unit %d holds no picture", i)
		}
	}
}

func TestReadsH264WithParametersInTheirOwnUnit(t *testing.T) { checkParamsInOwnUnit(t, media.H264) }
func TestReadsH265WithParametersInTheirOwnUnit(t *testing.T) { checkParamsInOwnUnit(t, media.H265) }

func TestReadsH264WithParametersOnlyInSDP(t *testing.T) { checkParamsInSDPOnly(t, media.H264) }
func TestReadsH265WithParametersOnlyInSDP(t *testing.T) { checkParamsInSDPOnly(t, media.H265) }

func TestReadsH264(t *testing.T) { checkStream(t, media.H264) }
func TestReadsH265(t *testing.T) { checkStream(t, media.H265) }

func TestUnreachableCameraFails(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err := RunOnce(ctx, Config{URL: "rtsp://127.0.0.1:1/none", Clock: func() time.Duration { return 0 }}, &collector{})
	if err == nil {
		t.Fatal("no error for an address nothing listens on")
	}
}

// A camera that never sends a keyframe must be reported, not waited on forever.
func TestStreamWithoutKeyframesTimesOut(t *testing.T) {
	clip := testclip.Make(t, media.H264)
	srv, err := rtsptest.StartWith(rtsptest.Options{Addr: "127.0.0.1:0", Path: clip, Codec: media.H264, FPS: 10, SkipKeyframes: true})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	began := time.Now()
	err = RunOnce(context.Background(), Config{URL: srv.URL(), StartTimeout: time.Second,
		Clock: func() time.Duration { return time.Since(began) }}, &collector{})
	if !errors.Is(err, ErrNoPicture) {
		t.Fatalf("RunOnce = %v, want ErrNoPicture", err)
	}
	if took := time.Since(began); took > 5*time.Second {
		t.Fatalf("took %s to give up with a 1 s limit", took)
	}
}

// Stopping must not wait for a camera that accepted the connection and then
// said nothing.
func TestStopsPromptlyWhenCameraNeverAnswers(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			conn, aerr := ln.Accept()
			if aerr != nil {
				return
			}
			defer conn.Close() // held open, never answered
		}
	}()

	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(300*time.Millisecond, cancel)
	began := time.Now()
	err = RunOnce(ctx, Config{URL: "rtsp://" + ln.Addr().String() + "/s", Clock: func() time.Duration { return 0 }}, &collector{})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("RunOnce = %v, want context.Canceled", err)
	}
	if took := time.Since(began); took > 3*time.Second {
		t.Fatalf("took %s to stop; the library's own timeout is 10 s", took)
	}
}

// countingContext counts the cancellation hooks registered on it and how many
// of them were released. context.AfterFunc calls a context's own AfterFunc
// method when it has one, but only if it cannot find a standard cancellable
// context underneath, which it checks by comparing Done channels. So this
// type has a Done channel of its own.
type countingContext struct {
	context.Context
	done       chan struct{}
	mu         sync.Mutex
	registered int
	released   int
}

// newCountingContext returns a live context and the function that ends it.
func newCountingContext() (*countingContext, context.CancelFunc) {
	inner, cancel := context.WithCancel(context.Background())
	c := &countingContext{Context: inner, done: make(chan struct{})}
	go func() {
		<-inner.Done()
		close(c.done)
	}()
	return c, cancel
}

func (c *countingContext) Done() <-chan struct{} { return c.done }

func (c *countingContext) AfterFunc(f func()) (stop func() bool) {
	c.mu.Lock()
	c.registered++
	c.mu.Unlock()
	inner := context.AfterFunc(c.Context, f)
	var once sync.Once
	return func() bool {
		once.Do(func() {
			c.mu.Lock()
			c.released++
			c.mu.Unlock()
		})
		return inner()
	}
}

// The supervisor calls RunOnce again and again on one long-lived context.
// Every hook RunOnce registers on that context must be released when it
// returns, or each failed connection would leave one behind for good.
func TestReleasesItsCancellationHooksOnEveryReturn(t *testing.T) {
	check := func(name string, ctx *countingContext) {
		t.Helper()
		ctx.mu.Lock()
		defer ctx.mu.Unlock()
		if ctx.registered == 0 {
			t.Fatalf("%s: no hook was registered, so the test proves nothing", name)
		}
		if ctx.released != ctx.registered {
			t.Fatalf("%s: %d hooks registered, %d released", name, ctx.registered, ctx.released)
		}
	}

	// A camera that accepts the connection and hangs up at once: RunOnce
	// returns early, after its first hook is in place.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			conn, aerr := ln.Accept()
			if aerr != nil {
				return
			}
			conn.Close()
		}
	}()
	hungUp, cancelHungUp := newCountingContext()
	defer cancelHungUp()
	if err = RunOnce(hungUp, Config{URL: "rtsp://" + ln.Addr().String() + "/s", Clock: func() time.Duration { return 0 }}, &collector{}); err == nil {
		t.Fatal("no error from a camera that hangs up")
	}
	check("camera that hangs up", hungUp)

	// A camera that plays but sends nothing decodable: RunOnce returns after playing.
	clip := testclip.Make(t, media.H264)
	srv, err := rtsptest.StartWith(rtsptest.Options{Addr: "127.0.0.1:0", Path: clip, Codec: media.H264, FPS: 10, SkipKeyframes: true})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	silent, cancelSilent := newCountingContext()
	defer cancelSilent()
	began := time.Now()
	err = RunOnce(silent, Config{URL: srv.URL(), StartTimeout: time.Second, Clock: func() time.Duration { return time.Since(began) }}, &collector{})
	if !errors.Is(err, ErrNoPicture) {
		t.Fatalf("RunOnce = %v, want ErrNoPicture", err)
	}
	check("stream without keyframes", silent)
}

func TestHasPicture(t *testing.T) {
	if hasPicture([][]byte{{0x67, 1}, {0x68, 2}}, media.H264) {
		t.Fatal("parameter sets alone reported as a picture")
	}
	if !hasPicture([][]byte{{0x67, 1}, {0x65, 2}}, media.H264) {
		t.Fatal("an IDR slice not reported as a picture")
	}
	if hasPicture([][]byte{{33 << 1, 0}}, media.H265) {
		t.Fatal("an H265 SPS alone reported as a picture")
	}
	if !hasPicture([][]byte{{19 << 1, 0}}, media.H265) {
		t.Fatal("an H265 IDR slice not reported as a picture")
	}
}

func TestWithParamsAddsThemOnlyWhenMissing(t *testing.T) {
	p := media.Params{Codec: media.H264, SPS: []byte{0x67, 1}, PPS: []byte{0x68, 2}}
	idr := []byte{0x65, 3}
	if got := withParams(p, [][]byte{idr}); len(got) != 3 || got[0][0] != 0x67 || got[2][0] != 0x65 {
		t.Fatalf("got %x", got)
	}
	if got := withParams(p, [][]byte{{0x67, 9}, idr}); len(got) != 2 {
		t.Fatalf("parameter sets added although the unit has its own: %x", got)
	}
}

func TestBadAddressFails(t *testing.T) {
	err := RunOnce(context.Background(), Config{URL: "not a url", Clock: func() time.Duration { return 0 }}, &collector{})
	if err == nil {
		t.Fatal("no error for a malformed address")
	}
}

func TestMergeParamsH264(t *testing.T) {
	p := media.Params{Codec: media.H264}
	sps, pps, idr := []byte{0x67, 1}, []byte{0x68, 2}, []byte{0x65, 3}
	p, changed := mergeParams(p, [][]byte{sps, pps, idr})
	if !changed || !bytes.Equal(p.SPS, sps) || !bytes.Equal(p.PPS, pps) {
		t.Fatalf("params = %+v, changed = %v", p, changed)
	}
	if _, changed = mergeParams(p, [][]byte{sps, pps, idr}); changed {
		t.Fatal("identical parameter sets reported as a change")
	}
	if _, changed = mergeParams(p, [][]byte{{0x67, 9}}); !changed {
		t.Fatal("a new SPS was not reported")
	}
}

func TestMergeParamsH265(t *testing.T) {
	p := media.Params{Codec: media.H265}
	vps, sps, pps := []byte{32 << 1, 0, 1}, []byte{33 << 1, 0, 2}, []byte{34 << 1, 0, 3}
	p, changed := mergeParams(p, [][]byte{vps, sps, pps})
	if !changed || !p.Complete() {
		t.Fatalf("params = %+v, changed = %v", p, changed)
	}
}

func TestMergeParamsCopiesTheBytes(t *testing.T) {
	sps := []byte{0x67, 1}
	p, _ := mergeParams(media.Params{Codec: media.H264}, [][]byte{sps})
	sps[1] = 99
	if p.SPS[1] != 1 {
		t.Fatal("the stored SPS shares memory with the packet buffer")
	}
}

// Only coded slices are pictures: a unit holding just supplemental data or a
// delimiter is not one.
func TestHasPictureIgnoresUnitsWithoutSlices(t *testing.T) {
	if hasPicture([][]byte{{0x06, 1}}, media.H264) {
		t.Fatal("supplemental data alone reported as a picture")
	}
	if hasPicture([][]byte{{0x09, 0xf0}}, media.H264) {
		t.Fatal("a delimiter alone reported as a picture")
	}
}

// A camera may send an empty unit; it is skipped, not read.
func TestEmptyNALUsAreSkipped(t *testing.T) {
	if !hasPicture([][]byte{{}, {0x65, 2}}, media.H264) {
		t.Fatal("a picture after an empty unit was not found")
	}
	if hasPicture([][]byte{{}}, media.H264) {
		t.Fatal("an empty unit reported as a picture")
	}
	p, changed := mergeParams(media.Params{Codec: media.H264}, [][]byte{{}, {0x67, 1}})
	if !changed || !bytes.Equal(p.SPS, []byte{0x67, 1}) {
		t.Fatalf("params = %+v, changed = %v", p, changed)
	}
	sets := media.Params{Codec: media.H264, SPS: []byte{0x67, 1}, PPS: []byte{0x68, 2}}
	if got := withParams(sets, [][]byte{{}, {0x65, 3}}); len(got) != 4 {
		t.Fatalf("got %x", got)
	}
}

// An H.265 picture needs all three parameter sets in front of it.
func TestWithParamsAddsAllThreeForH265(t *testing.T) {
	p := media.Params{Codec: media.H265, VPS: []byte{32 << 1, 0}, SPS: []byte{33 << 1, 0}, PPS: []byte{34 << 1, 0}}
	idr := []byte{19 << 1, 0}
	got := withParams(p, [][]byte{idr})
	if len(got) != 4 || !bytes.Equal(got[0], p.VPS) || !bytes.Equal(got[1], p.SPS) || !bytes.Equal(got[2], p.PPS) || !bytes.Equal(got[3], idr) {
		t.Fatalf("got %x", got)
	}
	if got = withParams(p, [][]byte{{33 << 1, 9}, idr}); len(got) != 2 {
		t.Fatalf("parameter sets added although the unit has its own: %x", got)
	}
}

// Ingest decides keyframes by the shared rule, not by mediacommon's own
// test: an H.265 BLA picture is a keyframe, which mediacommon does not
// accept (spec section 6.8).
func TestPictureKindFollowsTheSharedRule(t *testing.T) {
	cases := []struct {
		name         string
		codec        media.Codec
		au           [][]byte
		picture, key bool
	}{
		{"H.264 IDR slice", media.H264, [][]byte{{0x65, 0xAA}}, true, true},
		{"H.264 non-IDR slice", media.H264, [][]byte{{0x41, 0xAA}}, true, false},
		{"H.264 parameter sets only", media.H264, [][]byte{{0x67, 0xAA}, {0x68, 0xAA}}, false, false},
		{"H.265 BLA_W_LP", media.H265, [][]byte{{16 << 1, 1, 0xAA}}, true, true},
		{"H.265 CRA", media.H265, [][]byte{{21 << 1, 1, 0xAA}}, true, true},
		{"H.265 trailing picture", media.H265, [][]byte{{1 << 1, 1, 0xAA}}, true, false},
	}
	for _, c := range cases {
		if p, k := pictureKind(c.au, c.codec); p != c.picture || k != c.key {
			t.Errorf("%s: picture %v, key %v; want %v, %v", c.name, p, k, c.picture, c.key)
		}
	}
}

// A stream that offers neither H.264 nor H.265 video fails at once with ErrNoVideo.
func TestNoVideoReturnsErrNoVideo(t *testing.T) {
	srv, err := rtsptest.StartWith(rtsptest.Options{NoVideo: true})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	c := &collector{}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err = RunOnce(ctx, Config{URL: srv.URL(), Clock: func() time.Duration { return 0 }}, c)
	if !errors.Is(err, ErrNoVideo) {
		t.Fatalf("RunOnce = %v, want ErrNoVideo", err)
	}
	if len(c.units) != 0 {
		t.Fatalf("pushed %d units for a stream with no video", len(c.units))
	}
}

// A decode-time error in mid-stream reports the drop through OnDrop, discards
// pictures until the next keyframe, and then resumes cleanly.
func TestDecodeTimeErrorMidStreamDropsAndRecovers(t *testing.T) {
	clip := testclip.Make(t, media.H264)
	// Clip is 10 fps with a keyframe every 10 frames. Corrupt frame 15 so at
	// least one clean group arrives before the error and another after it.
	srv, err := rtsptest.StartWith(rtsptest.Options{
		Path:         clip,
		Codec:        media.H264,
		FPS:          10,
		CorruptDTSAt: 15,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	c := &collector{}
	var mu sync.Mutex
	var drops []string
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	start := time.Now()
	err = RunOnce(ctx, Config{
		URL:   srv.URL(),
		Clock: func() time.Duration { return time.Since(start) },
		OnDrop: func(reason string) {
			mu.Lock()
			drops = append(drops, reason)
			mu.Unlock()
		},
	}, c)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("RunOnce = %v, want deadline", err)
	}
	mu.Lock()
	gotDrops := append([]string(nil), drops...)
	mu.Unlock()
	if len(gotDrops) == 0 || !strings.HasPrefix(gotDrops[0], "decode time:") {
		t.Fatalf("drops = %v, want at least one 'decode time:' drop", gotDrops)
	}
	// After the drop, playback must resume on a keyframe and keep delivering units.
	keyframes := 0
	for _, u := range c.units {
		if u.Keyframe {
			keyframes++
		}
	}
	if keyframes < 2 || len(c.units) < 15 {
		t.Fatalf("got %d units and %d keyframes; want recovery after drop", len(c.units), keyframes)
	}
}

// Keyframes that arrive before the parameter sets are complete are skipped;
// delivery begins only once both parameter sets and a keyframe have arrived.
func TestKeyframeBeforeParamsCompleteIsSkipped(t *testing.T) {
	clip := testclip.Make(t, media.H264)
	// Strip parameter sets from the first 12 frames (covering the first keyframe).
	srv, err := rtsptest.StartWith(rtsptest.Options{
		Path:        clip,
		Codec:       media.H264,
		FPS:         10,
		DelayParams: 12,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	c := &collector{}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	start := time.Now()
	err = RunOnce(ctx, Config{URL: srv.URL(), Clock: func() time.Duration { return time.Since(start) }}, c)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("RunOnce = %v, want deadline", err)
	}
	if len(c.params) == 0 || !c.params[0].Complete() {
		t.Fatalf("params = %+v, want complete params", c.params)
	}
	if len(c.units) == 0 || !c.units[0].Keyframe {
		t.Fatalf("units = %d, first keyframe = %v", len(c.units), len(c.units) > 0 && c.units[0].Keyframe)
	}
	// First delivered picture must arrive after the delayed-params window (~1.2 s).
	if c.units[0].Arrival < 900*time.Millisecond {
		t.Fatalf("first unit arrived at %v, before parameter sets were sent", c.units[0].Arrival)
	}
}

// A session over UDP delivers pictures cleanly.
func TestSessionOverUDPDeliversPictures(t *testing.T) {
	clip := testclip.Make(t, media.H264)
	srv, err := rtsptest.StartWith(rtsptest.Options{
		Path:  clip,
		Codec: media.H264,
		FPS:   10,
		UDP:   true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	c := &collector{}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	start := time.Now()
	err = RunOnce(ctx, Config{
		URL:   srv.URL(),
		UDP:   true,
		Clock: func() time.Duration { return time.Since(start) },
	}, c)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("RunOnce = %v, want deadline", err)
	}
	if len(c.units) < 10 || !c.units[0].Keyframe {
		t.Fatalf("UDP delivered %d units (first keyframe %v), want at least 10", len(c.units), len(c.units) > 0 && c.units[0].Keyframe)
	}
}
