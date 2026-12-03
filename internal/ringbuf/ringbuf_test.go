package ringbuf

import (
	"strings"
	"testing"
	"time"

	"github.com/ckir/wardreel/internal/media"
)

// unit builds a unit arriving at ms milliseconds with a payload of size bytes.
func unit(ms int, key bool, size int) media.Unit {
	return media.Unit{Arrival: time.Duration(ms) * time.Millisecond, Keyframe: key, NALUs: [][]byte{make([]byte, size)}}
}

// pushGroups pushes n groups of 1 second each (a keyframe and one more unit), starting at second from.
func pushGroups(b *Buffer, from, n, size int) {
	for i := from; i < from+n; i++ {
		b.Push(unit(i*1000, true, size))
		b.Push(unit(i*1000+500, false, size))
	}
}

func TestDiscardsUnitsBeforeFirstKeyframe(t *testing.T) {
	b := New(10*time.Second, 1<<20)
	b.Push(unit(0, false, 10))
	b.Push(unit(100, false, 10))
	if s := b.Stats(); s.Bytes != 0 {
		t.Fatalf("bytes = %d, want 0", s.Bytes)
	}
}

func TestClosedGroupIsDeliveredWithParams(t *testing.T) {
	b := New(10*time.Second, 1<<20)
	p := media.Params{Codec: media.H264, SPS: []byte{1}, PPS: []byte{2}}
	b.SetParams(p)
	ch, cancel := b.Subscribe(4)
	defer cancel()
	pushGroups(b, 0, 1, 10)
	select {
	case <-ch:
		t.Fatal("group delivered before it closed")
	default:
	}
	b.Push(unit(1000, true, 10))
	g := <-ch
	if len(g.Units) != 2 || !g.Units[0].Keyframe || g.Bytes != 20 {
		t.Fatalf("group = %d units, %d bytes", len(g.Units), g.Bytes)
	}
	if !g.Params.Equal(p) {
		t.Fatal("group does not carry the parameters set before it started")
	}
}

func TestKeepsTwoGroupsEvenWhenLongerThanSpan(t *testing.T) {
	b := New(1*time.Second, 1<<20)
	// Two groups of 5 seconds each, far longer than the 1 second span.
	b.Push(unit(0, true, 10))
	b.Push(unit(5000, true, 10))
	b.Push(unit(10000, true, 10))
	if s := b.Stats(); s.Groups != 2 {
		t.Fatalf("groups = %d, want 2", s.Groups)
	}
}

func TestEvictsBySpan(t *testing.T) {
	b := New(3*time.Second, 1<<20)
	pushGroups(b, 0, 10, 10)
	s := b.Stats()
	if s.Span < 3*time.Second || s.Span >= 5*time.Second {
		t.Fatalf("span = %s, want at least 3 s and under 5 s", s.Span)
	}
	if s.CapHit {
		t.Fatal("byte cap reported although only the span limit applied")
	}
}

func TestByteCapDropsGroupsAndReportsIt(t *testing.T) {
	b := New(time.Hour, 100)
	pushGroups(b, 0, 10, 20) // 40 bytes per group
	s := b.Stats()
	if s.Bytes > 100+40 {
		t.Fatalf("bytes = %d, want at most the cap plus the open group", s.Bytes)
	}
	if !s.CapHit {
		t.Fatal("CapHit not set")
	}
}

// A camera that stops sending keyframes must not grow the buffer without limit.
func TestOpenGroupBeyondByteCapIsAbandoned(t *testing.T) {
	b := New(time.Hour, 100)
	ch, cancel := b.Subscribe(4)
	defer cancel()
	b.Push(unit(0, true, 30))
	for i := 1; i <= 10; i++ {
		b.Push(unit(i*100, false, 30))
	}
	s := b.Stats()
	if s.Bytes > 100 {
		t.Fatalf("bytes = %d, want at most the 100 byte cap", s.Bytes)
	}
	if s.Aborted != 1 || !s.CapHit {
		t.Fatalf("aborted = %d, capHit = %v, want 1 and true", s.Aborted, s.CapHit)
	}
	// Buffering resumes at the next keyframe, and the abandoned group is never delivered.
	b.Push(unit(2000, true, 10))
	b.Push(unit(3000, true, 10))
	g := <-ch
	if g.Start() != 2*time.Second {
		t.Fatalf("first delivered group starts at %v, want 2s", g.Start())
	}
}

func TestClosedGroupKnowsWhenItsLastPictureEnds(t *testing.T) {
	b := New(time.Hour, 1<<20)
	ch, cancel := b.Subscribe(4)
	defer cancel()
	b.Push(media.Unit{DTS: 0, Keyframe: true, NALUs: [][]byte{{1}}})
	b.Push(media.Unit{DTS: 3000, NALUs: [][]byte{{1}}})
	b.Push(media.Unit{DTS: 9000, Keyframe: true, NALUs: [][]byte{{1}}})
	if g := <-ch; !g.HasNext || g.NextDTS != 9000 {
		t.Fatalf("NextDTS = %d, HasNext = %v, want 9000 and true", g.NextDTS, g.HasNext)
	}
	b.Flush()
	if g := <-ch; g.HasNext {
		t.Fatal("a group ended by Flush claims to know the next keyframe")
	}
}

func TestSlowSubscriberLosesGroupsWithoutBlocking(t *testing.T) {
	b := New(time.Hour, 1<<20)
	_, cancel := b.Subscribe(1)
	defer cancel()
	done := make(chan struct{})
	go func() { pushGroups(b, 0, 5, 10); close(done) }()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Push blocked on a subscriber that is not reading")
	}
	if s := b.Stats(); s.Dropped != 3 {
		t.Fatalf("dropped = %d, want 3 (4 closed groups, 1 buffered)", s.Dropped)
	}
}

func TestSinceStartsAtGroupContainingTime(t *testing.T) {
	b := New(time.Hour, 1<<20)
	pushGroups(b, 0, 5, 10) // closed groups start at 0, 1, 2, 3 s; the group at 4 s is open
	got := b.Since(2500 * time.Millisecond)
	if len(got) != 2 || got[0].Start() != 2*time.Second {
		t.Fatalf("got %d groups starting at %v, want 2 starting at 2s", len(got), got[0].Start())
	}
	if all := b.Since(-time.Second); len(all) != 4 {
		t.Fatalf("Since(before everything) = %d groups, want all 4", len(all))
	}
}

func TestFlushClosesOpenGroup(t *testing.T) {
	b := New(time.Hour, 1<<20)
	ch, cancel := b.Subscribe(4)
	defer cancel()
	pushGroups(b, 0, 1, 10)
	b.Flush()
	select {
	case g := <-ch:
		if len(g.Units) != 2 {
			t.Fatalf("units = %d, want 2", len(g.Units))
		}
	default:
		t.Fatal("Flush did not deliver the open group")
	}
}

func TestCancelClosesChannel(t *testing.T) {
	b := New(time.Hour, 1<<20)
	ch, cancel := b.Subscribe(1)
	cancel()
	cancel() // a second call is harmless
	if _, ok := <-ch; ok {
		t.Fatal("channel still open after cancel")
	}
}

// Over the byte cap, old groups go until one closed group is left; that one
// stays even when it and the open group together exceed the cap.
func TestByteCapKeepsExactlyOneClosedGroup(t *testing.T) {
	b := New(time.Hour, 100)
	pushGroups(b, 0, 10, 20) // 40 bytes per group; the tenth is still open
	if s := b.Stats(); s.Groups != 1 || s.Bytes != 80 {
		t.Fatalf("after many small groups: %d closed groups, %d bytes; want 1 and 80", s.Groups, s.Bytes)
	}

	b = New(time.Hour, 100)
	pushGroups(b, 0, 2, 30) // 60 bytes per group: one closed and one open exceed the cap
	if s := b.Stats(); s.Groups != 1 || s.Bytes != 120 {
		t.Fatalf("one closed group and the open one: %d closed groups, %d bytes; want 1 and 120", s.Groups, s.Bytes)
	}
}

func TestRingbufUnitSubscribeAndSlowConsumerDrop(t *testing.T) {
	b := New(time.Hour, 1<<20)
	p := media.Params{Codec: media.H264, SPS: []byte{1}, PPS: []byte{2}}
	b.SetParams(p)

	fastCh, fastCancel := b.SubscribeUnits(8)
	defer fastCancel()
	slowCh, slowCancel := b.SubscribeUnits(1)
	defer slowCancel()

	// Pre-keyframe units must be ignored.
	b.Push(unit(100, false, 10))
	b.Push(unit(200, false, 10))
	select {
	case ev := <-fastCh:
		t.Fatalf("unexpected pre-keyframe unit event: %+v", ev)
	default:
	}

	// Push 4 units starting with a keyframe; slowCh has depth 1 and is never read.
	pushed := []media.Unit{
		unit(1000, true, 10),
		unit(1500, false, 10),
		unit(2000, true, 10),
		unit(2500, false, 10),
	}
	done := make(chan struct{})
	go func() {
		for _, u := range pushed {
			b.Push(u)
		}
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Push blocked on slow unit subscriber")
	}

	// Fast subscriber receives every unit stamped with Params.
	for i, want := range pushed {
		select {
		case got := <-fastCh:
			if !got.Params.Equal(p) {
				t.Fatalf("unit %d: params mismatch", i)
			}
			if got.Unit.Arrival != want.Arrival || got.Unit.Keyframe != want.Keyframe {
				t.Fatalf("unit %d: got arrival=%v key=%v, want arrival=%v key=%v",
					i, got.Unit.Arrival, got.Unit.Keyframe, want.Arrival, want.Keyframe)
			}
		default:
			t.Fatalf("unit %d: missing from fast subscriber", i)
		}
	}

	// Slow subscriber buffered 1 unit and dropped 3.
	if s := b.Stats(); s.UnitDropped != 3 {
		t.Fatalf("UnitDropped = %d, want 3", s.UnitDropped)
	}

	// Cancel is idempotent and closes the channel.
	slowCancel()
	slowCancel()
	// Drain the 1 buffered item then verify closed.
	<-slowCh
	if _, ok := <-slowCh; ok {
		t.Fatal("slow unit channel still open after cancel")
	}
}

func TestRingbufLatestKeyframeAndInterval(t *testing.T) {
	b := New(time.Hour, 1<<20)
	p := media.Params{Codec: media.H264, SPS: []byte{7}, PPS: []byte{8}}
	b.SetParams(p)

	if _, _, ok := b.LatestKeyframe(); ok {
		t.Fatal("LatestKeyframe() = true before any keyframe")
	}
	if _, ok := b.KeyframeInterval(); ok {
		t.Fatal("KeyframeInterval() = true before any keyframe")
	}

	// Non-keyframe before first keyframe does not change state.
	b.Push(unit(500, false, 10))
	if _, _, ok := b.LatestKeyframe(); ok {
		t.Fatal("LatestKeyframe() = true after non-keyframe")
	}

	// 1st keyframe at t=1s.
	kf1 := unit(1000, true, 10)
	b.Push(kf1)
	b.Push(unit(1500, false, 10))
	gotP, gotU, ok := b.LatestKeyframe()
	if !ok || !gotP.Equal(p) || gotU.Arrival != kf1.Arrival {
		t.Fatalf("after 1st keyframe: ok=%v arrival=%v, want true and %v", ok, gotU.Arrival, kf1.Arrival)
	}
	if _, ok := b.KeyframeInterval(); ok {
		t.Fatal("KeyframeInterval() = true after only 1 keyframe")
	}

	// 2nd keyframe at t=3s -> interval 2s.
	kf2 := unit(3000, true, 10)
	b.Push(kf2)
	gotP, gotU, ok = b.LatestKeyframe()
	if !ok || !gotP.Equal(p) || gotU.Arrival != kf2.Arrival {
		t.Fatalf("after 2nd keyframe: ok=%v arrival=%v, want true and %v", ok, gotU.Arrival, kf2.Arrival)
	}
	if iv, ok := b.KeyframeInterval(); !ok || iv != 2*time.Second {
		t.Fatalf("KeyframeInterval() = %v, %v; want 2s, true", iv, ok)
	}

	// 3rd keyframe at t=6s -> interval 3s.
	kf3 := unit(6000, true, 10)
	b.Push(kf3)
	if iv, ok := b.KeyframeInterval(); !ok || iv != 3*time.Second {
		t.Fatalf("KeyframeInterval() = %v, %v; want 3s, true", iv, ok)
	}

	// Still available after Flush().
	b.Flush()
	if _, gotU, ok := b.LatestKeyframe(); !ok || gotU.Arrival != kf3.Arrival {
		t.Fatalf("after Flush: ok=%v arrival=%v, want true and %v", ok, gotU.Arrival, kf3.Arrival)
	}
}

func TestRingbufFlushPreventsOutageInflatingKeyframeInterval(t *testing.T) {
	b := New(time.Hour, 1<<20)
	b.SetParams(media.Params{Codec: media.H264, SPS: []byte{7}, PPS: []byte{8}})

	// Pre-outage session: 2s keyframe interval.
	b.Push(unit(1000, true, 10))
	b.Push(unit(3000, true, 10))
	if iv, ok := b.KeyframeInterval(); !ok || iv != 2*time.Second {
		t.Fatalf("initial KeyframeInterval() = %v, %v; want 2s, true", iv, ok)
	}

	// Stream disconnects for 60s and flushes.
	b.Flush()

	// LatestKeyframe remains available for snapshots across Flush().
	if _, u, ok := b.LatestKeyframe(); !ok || u.Arrival != 3*time.Second {
		t.Fatalf("LatestKeyframe after Flush = ok=%v arrival=%v, want true and 3s", ok, u.Arrival)
	}

	// First keyframe after reconnect at t=63s must NOT measure a 60s interval.
	b.Push(unit(63000, true, 10))
	if iv, ok := b.KeyframeInterval(); !ok || iv != 2*time.Second {
		t.Fatalf("KeyframeInterval after first post-flush keyframe = %v, %v; want 2s, true", iv, ok)
	}

	// Second keyframe after reconnect at t=65s measures the new 2s session interval.
	b.Push(unit(65000, true, 10))
	if iv, ok := b.KeyframeInterval(); !ok || iv != 2*time.Second {
		t.Fatalf("KeyframeInterval after second post-flush keyframe = %v, %v; want 2s, true", iv, ok)
	}
}

func TestValidateBufferSpan(t *testing.T) {
	pre := 5 * time.Second
	delay := 2 * time.Second
	lag := 3 * time.Second
	min := pre + delay + lag // 10s

	if err := ValidateBufferSpan(min, pre, delay, lag); err != nil {
		t.Fatalf("exact minimum span rejected: %v", err)
	}
	if err := ValidateBufferSpan(min+time.Second, pre, delay, lag); err != nil {
		t.Fatalf("larger span rejected: %v", err)
	}
	err := ValidateBufferSpan(min-time.Millisecond, pre, delay, lag)
	if err == nil {
		t.Fatal("span below minimum accepted, want error")
	}
	msg := err.Error()
	if !strings.Contains(msg, (min-time.Millisecond).String()) || !strings.Contains(msg, min.String()) {
		t.Fatalf("error %q should name configured span %s and required minimum %s", msg, min-time.Millisecond, min)
	}
}

func TestRingbufAudioSubscribeNonBlocking(t *testing.T) {
	b := New(time.Hour, 1<<20)
	vp := media.Params{Codec: media.H264, SPS: []byte{7}, PPS: []byte{8}}
	ap := media.AudioParams{Codec: media.Opus, SampleRate: 48000, Channels: 2}
	b.SetParams(vp)
	b.SetAudioParams(ap)

	gotVP, gotAP := b.LatestParams()
	if !gotVP.Equal(vp) || !gotAP.Equal(ap) {
		t.Fatalf("LatestParams() = (%+v, %+v), want (%+v, %+v)", gotVP, gotAP, vp, ap)
	}

	fastCh, fastCancel := b.SubscribeAudio(8)
	defer fastCancel()
	slowCh, slowCancel := b.SubscribeAudio(1)
	defer slowCancel()
	clampedCh, clampedCancel := b.SubscribeAudio(0)
	defer clampedCancel()

	b.Push(unit(1000, true, 16))
	pushed := []media.AudioUnit{
		{Arrival: 1000 * time.Millisecond, PTS: 48000, Payload: []byte{1, 2}},
		{Arrival: 1020 * time.Millisecond, PTS: 48960, Payload: []byte{3, 4}},
		{Arrival: 1040 * time.Millisecond, PTS: 49920, Payload: []byte{5, 6}},
		{Arrival: 1060 * time.Millisecond, PTS: 50880, Payload: []byte{7, 8}},
	}

	done := make(chan struct{})
	go func() {
		for _, au := range pushed {
			b.PushAudio(au)
		}
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("PushAudio blocked on slow audio subscriber")
	}

	for i, want := range pushed {
		select {
		case ev := <-fastCh:
			if !ev.Params.Equal(ap) {
				t.Fatalf("audio unit %d: params = %+v, want %+v", i, ev.Params, ap)
			}
			if ev.Unit.Arrival != want.Arrival || ev.Unit.PTS != want.PTS || string(ev.Unit.Payload) != string(want.Payload) {
				t.Fatalf("audio unit %d: got %+v, want %+v", i, ev.Unit, want)
			}
		default:
			t.Fatalf("audio unit %d: missing from fast subscriber", i)
		}
	}

	// slowCh (depth 1) and clampedCh (depth clamped to 1) each buffered 1 and dropped 3.
	if s := b.Stats(); s.AudioDropped != 6 {
		t.Fatalf("AudioDropped = %d, want 6", s.AudioDropped)
	}

	slowCancel()
	slowCancel() // idempotent
	<-slowCh
	if _, ok := <-slowCh; ok {
		t.Fatal("slow audio channel still open after cancel")
	}
	clampedCancel()
	<-clampedCh
	if _, ok := <-clampedCh; ok {
		t.Fatal("clamped audio channel still open after cancel")
	}
}

func TestRingbufUnitEventSeqIsolation(t *testing.T) {
	b := New(time.Hour, 1<<20)
	b.SetParams(media.Params{Codec: media.H264, SPS: []byte{7}, PPS: []byte{8}})

	fastCh, fastCancel := b.SubscribeUnits(16)
	defer fastCancel()
	slowCh, slowCancel := b.SubscribeUnits(1)
	defer slowCancel()

	const total = 10
	for i := range total {
		b.Push(unit(i*33, i == 0, 16))
	}

	if s := b.Stats(); s.UnitDropped != total-1 {
		t.Fatalf("UnitDropped = %d, want %d", s.UnitDropped, total-1)
	}

	for i := range total {
		select {
		case ev := <-fastCh:
			wantSeq := uint64(i + 1)
			if ev.Seq != wantSeq {
				t.Fatalf("fastCh unit %d: Seq = %d, want %d", i, ev.Seq, wantSeq)
			}
		default:
			t.Fatalf("fastCh unit %d missing", i)
		}
	}

	// Slow subscriber only retained unit 1 and missed 2..10; next unit carries Seq 11.
	slowEv := <-slowCh
	if slowEv.Seq != 1 {
		t.Fatalf("slowCh first buffered Seq = %d, want 1", slowEv.Seq)
	}
	b.Push(unit(total*33, false, 16))
	slowNext := <-slowCh
	if slowNext.Seq != total+1 {
		t.Fatalf("slowCh post-drop Seq = %d, want %d", slowNext.Seq, total+1)
	}
	fastNext := <-fastCh
	if fastNext.Seq != total+1 {
		t.Fatalf("fastCh next Seq = %d, want %d", fastNext.Seq, total+1)
	}
}
