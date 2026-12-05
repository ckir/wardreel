package logging

import (
	"bytes"
	"context"
	"errors"
	"sync"
	"testing"
	"time"
)

// blockingWriter blocks every Write until release is closed.
type blockingWriter struct {
	release chan struct{}
	mu      sync.Mutex
	n       int
}

func (b *blockingWriter) Write(p []byte) (int, error) {
	<-b.release
	b.mu.Lock()
	b.n++
	b.mu.Unlock()
	return len(p), nil
}

func TestAsyncWriterNeverBlocksAndCountsDrops(t *testing.T) {
	bw := &blockingWriter{release: make(chan struct{})}
	w := newAsyncWriter(bw, 8)
	start := time.Now()
	const total = 10000
	for i := 0; i < total; i++ {
		_, _ = w.Write([]byte("line\n"))
	}
	if d := time.Since(start); d > time.Second {
		t.Fatalf("10000 writes took %v with a blocked destination", d)
	}
	close(bw.release)
	if err := w.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	bw.mu.Lock()
	delivered := bw.n
	bw.mu.Unlock()
	if got := int(w.Dropped()); got+delivered != total {
		t.Fatalf("dropped %d + delivered %d != %d", got, delivered, total)
	}
	if w.Dropped() == 0 {
		t.Fatal("expected drops with a queue of 8")
	}
}

func TestAsyncWriterPreservesOrder(t *testing.T) {
	var buf bytes.Buffer
	w := newAsyncWriter(&buf, 100)
	for _, s := range []string{"a\n", "b\n", "c\n"} {
		_, _ = w.Write([]byte(s))
	}
	if err := w.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	if buf.String() != "a\nb\nc\n" {
		t.Fatalf("got %q", buf.String())
	}
}

func TestAsyncWriterCopiesInput(t *testing.T) {
	var buf bytes.Buffer
	w := newAsyncWriter(&buf, 10)
	p := []byte("one\n")
	_, _ = w.Write(p)
	copy(p, "two\n")
	_ = w.Close(context.Background())
	if buf.String() != "one\n" {
		t.Fatalf("queued line aliased caller buffer: %q", buf.String())
	}
}

type errWriter struct{}

func (errWriter) Write([]byte) (int, error) { return 0, errors.New("disk full") }

func TestAsyncWriterCountsDestinationErrors(t *testing.T) {
	w := newAsyncWriter(errWriter{}, 10)
	_, _ = w.Write([]byte("x\n"))
	_, _ = w.Write([]byte("y\n"))
	_ = w.Close(context.Background())
	if w.Dropped() != 2 {
		t.Fatalf("dropped = %d, want 2", w.Dropped())
	}
}

func TestAsyncWriterCloseRespectsDeadline(t *testing.T) {
	bw := &blockingWriter{release: make(chan struct{})}
	defer close(bw.release)
	w := newAsyncWriter(bw, 10)
	_, _ = w.Write([]byte("x\n"))
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	if err := w.Close(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Close err = %v", err)
	}
	if time.Since(start) > time.Second {
		t.Fatal("Close ignored its deadline")
	}
	// Writes after Close are discarded without counting.
	_, _ = w.Write([]byte("late\n"))
	if w.Dropped() != 0 {
		t.Fatalf("late write counted as dropped")
	}
}

func TestAsyncWriterCloseAfterDrainIgnoresDoneCtx(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	for i := 0; i < 200; i++ {
		var buf bytes.Buffer
		w := newAsyncWriter(&buf, 4)
		_, _ = w.Write([]byte("x\n"))
		if err := w.Close(context.Background()); err != nil {
			t.Fatal(err)
		}
		if err := w.Close(ctx); err != nil {
			t.Fatalf("iteration %d: Close after drain with done ctx = %v", i, err)
		}
	}
}
