package framesource

import (
	"sync"
	"sync/atomic"
	"time"

	"github.com/ckir/wardreel/internal/media"
	"github.com/ckir/wardreel/internal/ringbuf"
)

type unitQueue struct {
	mu                 sync.Mutex
	items              []ringbuf.UnitEvent
	waitingForKeyframe bool
	needReset          bool
	queueSpan          time.Duration
	keyframeOnly       bool
	framesDropped      *atomic.Uint64
	notify             chan struct{}
}

func (q *unitQueue) signal() {
	select {
	case q.notify <- struct{}{}:
	default:
	}
}

func (q *unitQueue) onRingbufDrop(delta uint64) {
	q.mu.Lock()
	dropped := uint64(len(q.items)) + delta
	clear(q.items)
	q.items = q.items[:0]
	q.waitingForKeyframe = true
	q.needReset = true
	q.mu.Unlock()
	q.framesDropped.Add(dropped)
}

func (q *unitQueue) enqueue(ev ringbuf.UnitEvent) {
	if q.keyframeOnly && !ev.Unit.Keyframe {
		return
	}

	q.mu.Lock()
	if q.waitingForKeyframe {
		if !ev.Unit.Keyframe {
			q.mu.Unlock()
			q.framesDropped.Add(1)
			return
		}
		q.waitingForKeyframe = false
	} else if len(q.items) > 0 &&
		(ev.Unit.Arrival-q.items[0].Unit.Arrival > q.queueSpan || len(q.items) >= maxQueueUnits) {
		dropped := uint64(len(q.items))
		clear(q.items)
		q.items = q.items[:0]
		q.waitingForKeyframe = true
		q.needReset = true
		if !ev.Unit.Keyframe {
			q.mu.Unlock()
			q.framesDropped.Add(dropped + 1)
			return
		}
		q.waitingForKeyframe = false
		q.framesDropped.Add(dropped)
	}

	q.items = append(q.items, ev)
	q.mu.Unlock()
	q.signal()
}

// popIfParams pops the front item only if its Params match activeParams.
// If the front item has different Params, it stays in place and paramChanged
// is reported as true.
func (q *unitQueue) popIfParams(activeParams media.Params) (ev ringbuf.UnitEvent, needReset bool, paramChanged bool, ok bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.items) == 0 {
		return ringbuf.UnitEvent{}, false, false, false
	}
	if !q.items[0].Params.Equal(activeParams) {
		return ringbuf.UnitEvent{}, false, true, false
	}
	ev = q.items[0]
	needReset = q.needReset
	q.needReset = false
	copy(q.items, q.items[1:])
	q.items[len(q.items)-1] = ringbuf.UnitEvent{}
	q.items = q.items[:len(q.items)-1]
	return ev, needReset, false, true
}

func (q *unitQueue) peekReadyParams() (media.Params, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	for len(q.items) > 0 && !q.items[0].Params.Complete() {
		copy(q.items, q.items[1:])
		q.items[len(q.items)-1] = ringbuf.UnitEvent{}
		q.items = q.items[:len(q.items)-1]
	}
	if len(q.items) == 0 {
		return media.Params{}, false
	}
	return q.items[0].Params, true
}

func (q *unitQueue) discardUntilSupported(isSupported func(media.Params) bool) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	for len(q.items) > 0 && (!q.items[0].Params.Complete() || !isSupported(q.items[0].Params)) {
		copy(q.items, q.items[1:])
		q.items[len(q.items)-1] = ringbuf.UnitEvent{}
		q.items = q.items[:len(q.items)-1]
	}
	return len(q.items) > 0
}

func drainSubCh(ch <-chan ringbuf.UnitEvent) (uint64, bool) {
	var drained uint64
	for {
		select {
		case _, ok := <-ch:
			if !ok {
				return drained, true
			}
			drained++
		default:
			return drained, false
		}
	}
}
