package logging

import (
	"context"
	"io"
	"sync"
	"sync/atomic"
)

// asyncWriter decouples log producers from a slow or blocked destination.
// slog's Text and JSON handlers call Write once per record, so each queued
// buffer is one whole line. Write never blocks: when the queue is full, or
// the destination returns an error, the line is counted as dropped.
type asyncWriter struct {
	dst     io.Writer
	ch      chan []byte
	stop    chan struct{}
	done    chan struct{}
	closed  atomic.Bool
	dropped atomic.Uint64
	once    sync.Once
}

func newAsyncWriter(dst io.Writer, queueLen int) *asyncWriter {
	w := &asyncWriter{
		dst:  dst,
		ch:   make(chan []byte, queueLen),
		stop: make(chan struct{}),
		done: make(chan struct{}),
	}
	go w.run()
	return w
}

func (w *asyncWriter) Write(p []byte) (int, error) {
	if w.closed.Load() {
		return len(p), nil
	}
	b := make([]byte, len(p))
	copy(b, p)
	select {
	case w.ch <- b:
	default:
		w.dropped.Add(1)
	}
	return len(p), nil
}

func (w *asyncWriter) write(b []byte) {
	if _, err := w.dst.Write(b); err != nil {
		w.dropped.Add(1)
	}
}

func (w *asyncWriter) run() {
	defer close(w.done)
	for {
		select {
		case b := <-w.ch:
			w.write(b)
		case <-w.stop:
			for {
				select {
				case b := <-w.ch:
					w.write(b)
				default:
					return
				}
			}
		}
	}
}

// Dropped returns the number of lines lost so far.
func (w *asyncWriter) Dropped() uint64 { return w.dropped.Load() }

// Close stops accepting lines and drains the queue until ctx ends. A
// destination that stays blocked past ctx is abandoned with its goroutine.
func (w *asyncWriter) Close(ctx context.Context) error {
	w.once.Do(func() {
		w.closed.Store(true)
		close(w.stop)
	})
	select {
	case <-w.done:
		return nil
	case <-ctx.Done():
		// select picks at random when both are ready; a finished drain wins.
		select {
		case <-w.done:
			return nil
		default:
			return ctx.Err()
		}
	}
}
