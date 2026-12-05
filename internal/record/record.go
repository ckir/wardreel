// Package record runs one camera: it keeps the stream connected and writes
// what arrives to segment files, continuously.
package record

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"sync/atomic"
	"time"

	"github.com/ckir/wardreel/internal/ingest"
	"github.com/ckir/wardreel/internal/logging"
	"github.com/ckir/wardreel/internal/media"
	"github.com/ckir/wardreel/internal/ringbuf"
	"github.com/ckir/wardreel/internal/segment"
)

// Options configure Run.
type Options struct {
	URL         string
	UDP         bool
	Dir         string             // storage folder
	Camera      string             // letters, digits, '-' and '_' only
	SegmentLen  time.Duration      // default 60 s
	BufferSpan  time.Duration      // default 15 s
	BufferBytes int                // default 64 MiB
	Log         *slog.Logger       // default slog.Default()
	OnSegment   func(segment.Info) // called once each file's state is settled, one call at a time; may be nil
	RetryMin    time.Duration      // first reconnect delay, default 1 s
	RetryMax    time.Duration      // largest reconnect delay, default 60 s
}

var cameraName = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

// deviceName matches the names Windows reserves for devices. The camera name
// becomes a folder, and a storage folder may be moved between systems, so
// they are refused everywhere.
var deviceName = regexp.MustCompile(`(?i)^(con|prn|aux|nul|com[0-9]|lpt[0-9])$`)

// writeGroup writes one keyframe group. Tests replace it to make a write
// fail inside Run.
var writeGroup = func(w *segment.Writer, g ringbuf.GOP) error {
	return w.WriteGOPWithAudio(g.Params, g.AudioParams, g.Units, g.Audio, g.NextDTS, g.HasNext)
}

// openSegmentFile is set by tests to wrap segment files opened by Run.
var openSegmentFile func(path string) (segment.File, error)

// stableAfter is how long video must have been arriving for the reconnect
// delay to start again from RetryMin.
const stableAfter = 10 * time.Second

func (o *Options) defaults() error {
	if o.URL == "" {
		return fmt.Errorf("record: no stream address")
	}
	if o.Dir == "" {
		return fmt.Errorf("record: no storage folder")
	}
	if !cameraName.MatchString(o.Camera) {
		return fmt.Errorf("record: camera name %q must be 1 to 64 letters, digits, '-' or '_'", o.Camera)
	}
	if deviceName.MatchString(o.Camera) {
		return fmt.Errorf("record: camera name %q is a device name on Windows and cannot be a folder", o.Camera)
	}
	if o.SegmentLen <= 0 {
		o.SegmentLen = 60 * time.Second
	}
	if o.BufferSpan <= 0 {
		o.BufferSpan = 15 * time.Second
	}
	if o.BufferBytes <= 0 {
		o.BufferBytes = 64 << 20
	}
	if o.Log == nil {
		o.Log = slog.Default()
	}
	if o.RetryMin <= 0 {
		o.RetryMin = time.Second
	}
	if o.RetryMax < o.RetryMin {
		o.RetryMax = 60 * time.Second
	}
	return nil
}

// nextDelay decides how long to wait before reconnecting. cur is the delay
// that would apply now; streamed is how long video arrived on the connection
// that just ended. It returns the wait to use and the delay for next time.
// A connection that delivered video for stableAfter starts again from lo;
// one that failed sooner, however long it took to fail, doubles up to hi.
func nextDelay(cur, lo, hi, streamed time.Duration) (wait, next time.Duration) {
	if streamed >= stableAfter {
		cur = lo
	}
	return cur, min(cur*2, hi)
}

// session is the sink for one connection. It notes the arrival times of the
// first and the latest unit, on the server's monotonic clock, so a change to
// the system clock cannot distort them.
type session struct {
	*ringbuf.Buffer
	first atomic.Int64 // arrival of the first unit in nanoseconds, plus one; 0 if none
	last  atomic.Int64 // arrival of the latest unit in nanoseconds, plus one

	onFirst func() // called once, when the first unit arrives; may be nil
}

func (s *session) Push(u media.Unit) {
	at := int64(u.Arrival) + 1
	if s.first.CompareAndSwap(0, at) && s.onFirst != nil {
		s.onFirst()
	}
	s.last.Store(at)
	s.Buffer.Push(u)
}

// streamed reports for how long video arrived on this connection: the time
// from its first unit to its latest. A connection that delivered one picture
// and then went silent has streamed for no time at all.
func (s *session) streamed() time.Duration {
	first := s.first.Load()
	if first == 0 {
		return 0
	}
	return time.Duration(s.last.Load() - first)
}

// wallClock returns the function that gives the wall-clock time of something
// that arrived at monotonic time a. now and clock read the two clocks at the
// same moment.
func wallClock(now func() time.Time, clock func() time.Duration) func(time.Duration) time.Time {
	return func(a time.Duration) time.Time { return now().Add(a - clock()) }
}

// Run records until ctx ends. It returns nil on a clean stop.
func Run(ctx context.Context, o Options) error {
	if err := o.defaults(); err != nil {
		return err
	}
	log := o.Log.With(logging.KeyComponent, "record", logging.KeyCamera, o.Camera)

	start := time.Now()
	clock := func() time.Duration { return time.Since(start) }
	buf := ringbuf.New(o.BufferSpan, o.BufferBytes)
	gops, cancelSub := buf.Subscribe(16)
	// One camera: at most twice that many segments wait to be finalised.
	fin := newFinaliser(2, o.OnSegment, log)
	w := &segment.Writer{Dir: o.Dir, Camera: o.Camera, MaxLen: o.SegmentLen, OnClose: fin.add,
		Wall: wallClock(time.Now, clock), OpenFile: openSegmentFile}

	// failure is the most recent write or close that failed, kept until a
	// later group is written. What is left of it when the recorder stops is
	// Run's error: the end of the recording was lost. The file a failure
	// closes is reported through OnSegment like any other: finalised when the
	// writer took the failed fragment out, damaged when it could not (spec
	// section 6.8). A failure followed by groups written normally is not
	// Run's error.
	var failure error
	write := func(g ringbuf.GOP) {
		if err := writeGroup(w, g); err != nil {
			log.Error("segment write failed; closing the file", "err", err)
			cerr := w.Close()
			if cerr != nil {
				log.Error("segment close failed", "err", cerr)
			}
			failure = errors.Join(err, cerr)
			return
		}
		failure = nil
	}

	rotate := make(chan chan struct{})
	writerDone := make(chan error, 1)
	go func() {
		for {
			select {
			case g, ok := <-gops:
				if !ok {
					writerDone <- errors.Join(failure, w.Close())
					return
				}
				write(g)
			case ack := <-rotate:
				// Write whatever is already queued, then end the file: the
				// camera session is over and its clock will start again.
			drain:
				for {
					select {
					case g, ok := <-gops:
						if !ok {
							break drain
						}
						write(g)
					default:
						break drain
					}
				}
				if err := w.Close(); err != nil {
					log.Error("segment close failed", "err", err)
					failure = err
				}
				close(ack)
			}
		}
	}()

	delay := o.RetryMin
	for ctx.Err() == nil {
		s := &session{Buffer: buf, onFirst: func() { log.Info("receiving video") }}
		drops, lastDrop := 0, ""
		err := ingest.RunOnce(ctx, ingest.Config{
			URL: o.URL, UDP: o.UDP, Clock: clock,
			OnDrop:         func(reason string) { drops++; lastDrop = reason },
			OnAudioSkipped: func(reason string) { log.Info(reason) },
		}, s)

		buf.Flush()
		ack := make(chan struct{})
		rotate <- ack
		<-ack

		if drops > 0 {
			log.Warn("pictures were discarded on this connection", "count", drops, "last_reason", lastDrop)
		}
		if ctx.Err() != nil {
			break
		}
		var wait time.Duration
		wait, delay = nextDelay(delay, o.RetryMin, o.RetryMax, s.streamed())
		if s.first.Load() == 0 {
			log.Warn("no video received; trying again", "err", err, "retry_in", wait)
		} else {
			log.Warn("stream ended; reconnecting", "err", err, "retry_in", wait)
		}
		select {
		case <-ctx.Done():
		case <-time.After(wait):
		}
	}

	cancelSub()
	err := <-writerDone
	fin.stop(shutdownLimit)
	if st := buf.Stats(); st.Dropped > 0 || st.Aborted > 0 {
		log.Warn("video was lost in the buffer", "groups_writer_missed", st.Dropped, "groups_over_byte_cap", st.Aborted)
	}
	if err != nil {
		return fmt.Errorf("record: %w", err)
	}
	return nil
}
