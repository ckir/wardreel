package ringbuf

import (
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
