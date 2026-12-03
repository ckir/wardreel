// Package ringbuf keeps the most recent video of one stream in memory,
// grouped by keyframe, and hands closed groups to subscribers.
package ringbuf

import (
	"fmt"
	"sync"
	"time"

	"github.com/ckir/wardreel/internal/media"
)

// GOP is one keyframe group: a keyframe and every unit up to the next keyframe,
// along with any audio units that arrived during the group.
type GOP struct {
	Params      media.Params
	AudioParams media.AudioParams
	Units       []media.Unit
	Audio       []media.AudioUnit
	Bytes       int

	// NextDTS is the decode time of the keyframe that ended this group, which
	// is when its last picture stops being shown. HasNext is false when the
	// group was ended by Flush and no such keyframe exists.
	NextDTS int64
	HasNext bool
}

// Start is the arrival time of the group's keyframe.
func (g GOP) Start() time.Duration { return g.Units[0].Arrival }

// UnitEvent is one live video unit delivered to unit subscribers, stamped
// with a monotonic per-buffer sequence number and the stream parameter sets
// active when it arrived.
type UnitEvent struct {
	Seq    uint64
	Params media.Params
	Unit   media.Unit
}

// AudioUnitEvent is one live audio unit delivered to audio subscribers, stamped
// with the stream audio parameter sets active when it arrived.
type AudioUnitEvent struct {
	Params media.AudioParams
	Unit   media.AudioUnit
}

// Stats describes the buffer's current contents.
type Stats struct {
	Groups       int           // closed groups held
	Bytes        int           // bytes held, open group included
	Span         time.Duration // arrival time covered, open group included
	CapHit       bool          // the byte cap forced a drop below the wanted span
	Dropped      uint64        // groups not delivered to a slow subscriber
	UnitDropped  uint64        // units not delivered to a slow unit subscriber
	AudioDropped uint64        // audio units not delivered to a slow audio subscriber
	Aborted      uint64        // open groups discarded because one group alone exceeded the byte cap
}

// Buffer is safe for one writer and any number of readers.
type Buffer struct {
	mu                  sync.Mutex
	maxSpan             time.Duration
	maxBytes            int
	params              media.Params
	audioParams         media.AudioParams
	closed              []GOP
	open                *GOP
	bytes               int
	capHit              bool
	dropped             uint64
	unitDropped         uint64
	audioDropped        uint64
	aborted             uint64
	subs                map[int]chan GOP
	unitSubs            map[int]chan UnitEvent
	audioSubs           map[int]chan AudioUnitEvent
	nextSub             int
	nextUnitSeq         uint64
	latestKeyframe      media.Unit
	latestKeyframeParam media.Params
	hasLatestKeyframe   bool
	hasSessionKeyframe  bool
	lastKeyframeArrival time.Duration
	keyframeInterval    time.Duration
	hasKeyframeInterval bool
}

// New returns a buffer that keeps at least maxSpan of video and at most maxBytes.
func New(maxSpan time.Duration, maxBytes int) *Buffer {
	return &Buffer{
		maxSpan:   maxSpan,
		maxBytes:  maxBytes,
		subs:      map[int]chan GOP{},
		unitSubs:  map[int]chan UnitEvent{},
		audioSubs: map[int]chan AudioUnitEvent{},
	}
}

// SetParams records the parameter sets stamped onto every group that starts afterwards.
func (b *Buffer) SetParams(p media.Params) {
	b.mu.Lock()
	b.params = p
	b.mu.Unlock()
}

// SetAudioParams records the audio parameters stamped onto every group that starts afterwards.
func (b *Buffer) SetAudioParams(p media.AudioParams) {
	b.mu.Lock()
	b.audioParams = p
	b.mu.Unlock()
}

// PushAudio adds one audio unit to the currently open keyframe group and
// forwards it non-blockingly to any live audio subscribers. Audio before the
// first keyframe is discarded from the GOP ring.
func (b *Buffer) PushAudio(u media.AudioUnit) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.audioSubs) > 0 {
		ev := AudioUnitEvent{Params: b.audioParams, Unit: u}
		for _, ch := range b.audioSubs {
			select {
			case ch <- ev:
			default:
				b.audioDropped++
			}
		}
	}
	if b.open == nil {
		return
	}
	b.open.Audio = append(b.open.Audio, u)
	b.open.Bytes += u.Size()
	b.bytes += u.Size()
	if b.open.Bytes > b.maxBytes {
		b.bytes -= b.open.Bytes
		b.open = nil
		b.aborted++
		b.capHit = true
		return
	}
	b.evict()
}

// Push adds one unit. Units before the first keyframe are discarded.
func (b *Buffer) Push(u media.Unit) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if u.Keyframe {
		if b.hasSessionKeyframe && u.Arrival > b.lastKeyframeArrival {
			b.keyframeInterval = u.Arrival - b.lastKeyframeArrival
			b.hasKeyframeInterval = true
		}
		b.latestKeyframe = u
		b.latestKeyframeParam = b.params
		b.lastKeyframeArrival = u.Arrival
		b.hasLatestKeyframe = true
		b.hasSessionKeyframe = true
		b.closeOpen(&u)
		b.open = &GOP{Params: b.params, AudioParams: b.audioParams}
	}
	if b.open == nil {
		return
	}
	b.open.Units = append(b.open.Units, u)
	b.open.Bytes += u.Size()
	b.bytes += u.Size()
	// A camera that stops sending keyframes would grow the open group without
	// limit. Past the byte cap the group is abandoned, and buffering resumes
	// at the next keyframe.
	if b.open.Bytes > b.maxBytes {
		b.bytes -= b.open.Bytes
		b.open = nil
		b.aborted++
		b.capHit = true
		return
	}
	b.evict()
	if len(b.unitSubs) > 0 {
		b.nextUnitSeq++
		ev := UnitEvent{Seq: b.nextUnitSeq, Params: b.params, Unit: u}
		for _, ch := range b.unitSubs {
			select {
			case ch <- ev:
			default:
				b.unitDropped++
			}
		}
	}
}

// Flush closes the open group, for use when the stream ends.
func (b *Buffer) Flush() {
	b.mu.Lock()
	b.closeOpen(nil)
	b.hasSessionKeyframe = false
	b.mu.Unlock()
}

// closeOpen ends the open group. next is the keyframe that ends it, or nil.
func (b *Buffer) closeOpen(next *media.Unit) {
	if b.open == nil {
		return
	}
	g := *b.open
	b.open = nil
	if next != nil {
		g.NextDTS, g.HasNext = next.DTS, true
	}
	b.closed = append(b.closed, g)
	for _, ch := range b.subs {
		select {
		case ch <- g:
		default:
			b.dropped++
		}
	}
}

func (b *Buffer) span() time.Duration {
	var first, last time.Duration
	switch {
	case len(b.closed) > 0:
		first = b.closed[0].Start()
	case b.open != nil:
		first = b.open.Start()
	default:
		return 0
	}
	if b.open != nil {
		last = b.open.Units[len(b.open.Units)-1].Arrival
	} else {
		g := b.closed[len(b.closed)-1]
		last = g.Units[len(g.Units)-1].Arrival
	}
	return last - first
}

// evict drops the oldest closed groups. It always keeps two complete groups
// unless the byte cap is exceeded, in which case it keeps at least one.
func (b *Buffer) evict() {
	for len(b.closed) > 2 && b.span()-b.closed[0].duration(b.next(0)) >= b.maxSpan {
		b.drop()
	}
	for len(b.closed) > 1 && b.bytes > b.maxBytes {
		b.drop()
		b.capHit = true
	}
}

// next returns the arrival time at which the group after index i starts.
func (b *Buffer) next(i int) time.Duration {
	if i+1 < len(b.closed) {
		return b.closed[i+1].Start()
	}
	if b.open != nil {
		return b.open.Start()
	}
	g := b.closed[i]
	return g.Units[len(g.Units)-1].Arrival
}

func (g GOP) duration(nextStart time.Duration) time.Duration { return nextStart - g.Start() }

func (b *Buffer) drop() {
	b.bytes -= b.closed[0].Bytes
	b.closed[0] = GOP{} // release the video held by the slot the slice leaves behind
	b.closed = b.closed[1:]
}

// Subscribe returns a channel that receives each group as it closes. A
// subscriber that falls more than depth groups behind loses groups; the loss
// is counted in Stats.Dropped. Call cancel to stop.
func (b *Buffer) Subscribe(depth int) (<-chan GOP, func()) {
	b.mu.Lock()
	defer b.mu.Unlock()
	id := b.nextSub
	b.nextSub++
	ch := make(chan GOP, depth)
	b.subs[id] = ch
	return ch, func() {
		b.mu.Lock()
		if _, ok := b.subs[id]; ok {
			delete(b.subs, id)
			close(ch)
		}
		b.mu.Unlock()
	}
}

// SubscribeUnits returns a channel that receives every video unit pushed to the
// buffer once an open group exists, stamped with the active parameter sets.
// A subscriber that falls more than depth units behind loses units; the loss is
// counted in Stats.UnitDropped and never blocks Push. Call cancel to stop.
func (b *Buffer) SubscribeUnits(depth int) (<-chan UnitEvent, func()) {
	b.mu.Lock()
	defer b.mu.Unlock()
	id := b.nextSub
	b.nextSub++
	ch := make(chan UnitEvent, max(1, depth))
	b.unitSubs[id] = ch
	return ch, func() {
		b.mu.Lock()
		if _, ok := b.unitSubs[id]; ok {
			delete(b.unitSubs, id)
			close(ch)
		}
		b.mu.Unlock()
	}
}

// SubscribeAudio returns a channel that receives every audio unit pushed to the
// buffer, stamped with the active audio parameter sets. A subscriber that falls
// more than depth units behind loses units; the loss is counted in
// Stats.AudioDropped and never blocks PushAudio. Call cancel to stop.
func (b *Buffer) SubscribeAudio(depth int) (<-chan AudioUnitEvent, func()) {
	b.mu.Lock()
	defer b.mu.Unlock()
	id := b.nextSub
	b.nextSub++
	ch := make(chan AudioUnitEvent, max(1, depth))
	b.audioSubs[id] = ch
	return ch, func() {
		b.mu.Lock()
		if _, ok := b.audioSubs[id]; ok {
			delete(b.audioSubs, id)
			close(ch)
		}
		b.mu.Unlock()
	}
}

// LatestParams returns the most recently configured video and audio parameter sets.
func (b *Buffer) LatestParams() (media.Params, media.AudioParams) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.params, b.audioParams
}

// LatestKeyframe returns the most recently pushed keyframe and its parameter
// sets, or zero values and false if no keyframe has been pushed yet.
func (b *Buffer) LatestKeyframe() (media.Params, media.Unit, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.hasLatestKeyframe {
		return media.Params{}, media.Unit{}, false
	}
	return b.latestKeyframeParam, b.latestKeyframe, true
}

// KeyframeInterval returns the latest measured arrival-clock interval between
// consecutive keyframes, or 0 and false until at least two keyframes with
// increasing arrival times have arrived.
func (b *Buffer) KeyframeInterval() (time.Duration, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.hasKeyframeInterval {
		return 0, false
	}
	return b.keyframeInterval, true
}

// ValidateBufferSpan reports an error if the configured buffer span is shorter
// than preTrigger + startDelay + lagBound (spec section 6.1).
func ValidateBufferSpan(span, preTrigger, startDelay, lagBound time.Duration) error {
	minSpan := preTrigger + startDelay + lagBound
	if span < minSpan {
		return fmt.Errorf("ring buffer span %s is less than required minimum %s (pre-trigger %s + start delay %s + lag bound %s)",
			span, minSpan, preTrigger, startDelay, lagBound)
	}
	return nil
}

// Since returns the closed groups needed to replay from time t: the group
// whose keyframe is at or before t, and every later one.
func (b *Buffer) Since(t time.Duration) []GOP {
	b.mu.Lock()
	defer b.mu.Unlock()
	from := 0
	for i, g := range b.closed {
		if g.Start() <= t {
			from = i
		}
	}
	out := make([]GOP, len(b.closed)-from)
	copy(out, b.closed[from:])
	return out
}

// Stats returns a snapshot of the buffer's contents.
func (b *Buffer) Stats() Stats {
	b.mu.Lock()
	defer b.mu.Unlock()
	return Stats{
		Groups:       len(b.closed),
		Bytes:        b.bytes,
		Span:         b.span(),
		CapHit:       b.capHit,
		Dropped:      b.dropped,
		UnitDropped:  b.unitDropped,
		AudioDropped: b.audioDropped,
		Aborted:      b.aborted,
	}
}
