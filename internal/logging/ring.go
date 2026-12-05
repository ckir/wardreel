package logging

import (
	"context"
	"log/slog"
	"sync"
	"time"
)

// RingSize is how many records the in-memory ring keeps for the web UI.
const RingSize = 5000

// Query limits.
const (
	DefaultQueryLimit = 200
	MaxQueryLimit     = 1000
)

// Entry is one log record as served by the logs API.
type Entry struct {
	Seq       uint64            `json:"seq"`
	Time      time.Time         `json:"time"`
	Level     string            `json:"level"`
	Msg       string            `json:"msg"`
	Component string            `json:"component,omitempty"`
	Camera    string            `json:"camera,omitempty"`
	RequestID string            `json:"request_id,omitempty"`
	Attrs     map[string]string `json:"attrs,omitempty"`
}

// Query selects ring entries.
type Query struct {
	After     uint64     // entries with Seq > After
	MinLevel  slog.Level // entries at or above this level
	Camera    string     // "" = any
	Component string     // "" = any
	Limit     int        // 1..MaxQueryLimit; 0 = DefaultQueryLimit
}

// Ring is a fixed-size buffer of the most recent records. It is safe for
// concurrent use.
type Ring struct {
	mu    sync.Mutex
	buf   []Entry
	level []slog.Level
	next  int    // index the next entry is written to
	n     int    // entries held
	seq   uint64 // last Seq written
}

// NewRing returns a ring holding at most size entries.
func NewRing(size int) *Ring {
	return &Ring{buf: make([]Entry, size), level: make([]slog.Level, size)}
}

func (r *Ring) add(e Entry, lvl slog.Level) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.seq++
	e.Seq = r.seq
	r.buf[r.next] = e
	r.level[r.next] = lvl
	r.next = (r.next + 1) % len(r.buf)
	if r.n < len(r.buf) {
		r.n++
	}
}

// Query returns matching entries in ascending Seq order, the oldest Seq still
// held (0 when empty) and the last Seq written (0 when nothing was logged).
func (r *Ring) Query(q Query) (entries []Entry, oldest, last uint64) {
	limit := q.Limit
	if limit <= 0 {
		limit = DefaultQueryLimit
	}
	if limit > MaxQueryLimit {
		limit = MaxQueryLimit
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	entries = []Entry{}
	if r.n == 0 {
		return entries, 0, r.seq
	}
	start := (r.next - r.n + len(r.buf)) % len(r.buf)
	oldest = r.buf[start].Seq
	for i := 0; i < r.n && len(entries) < limit; i++ {
		idx := (start + i) % len(r.buf)
		e := r.buf[idx]
		if e.Seq <= q.After || r.level[idx] < q.MinLevel {
			continue
		}
		if q.Camera != "" && e.Camera != q.Camera {
			continue
		}
		if q.Component != "" && e.Component != q.Component {
			continue
		}
		entries = append(entries, e)
	}
	return entries, oldest, r.seq
}

// ringHandler receives flat records from fanout (no WithAttrs/WithGroup).
type ringHandler struct{ r *Ring }

func (h ringHandler) Enabled(context.Context, slog.Level) bool { return true }
func (h ringHandler) WithAttrs([]slog.Attr) slog.Handler       { return h }
func (h ringHandler) WithGroup(string) slog.Handler            { return h }

func (h ringHandler) Handle(_ context.Context, rec slog.Record) error {
	e := Entry{Time: rec.Time, Level: rec.Level.String(), Msg: rec.Message}
	rec.Attrs(func(a slog.Attr) bool {
		switch a.Key {
		case KeyComponent:
			e.Component = a.Value.Resolve().String()
		case KeyCamera:
			e.Camera = a.Value.Resolve().String()
		case KeyRequestID:
			e.RequestID = a.Value.Resolve().String()
		default:
			if e.Attrs == nil {
				e.Attrs = map[string]string{}
			}
			flatten(e.Attrs, "", a)
		}
		return true
	})
	h.r.add(e, rec.Level)
	return nil
}

func flatten(dst map[string]string, prefix string, a slog.Attr) {
	v := a.Value.Resolve()
	key := a.Key
	if a.Key == "" {
		key = prefix // an inline group
	} else if prefix != "" {
		key = prefix + "." + a.Key
	}
	switch v.Kind() {
	case slog.KindGroup:
		for _, ga := range v.Group() {
			flatten(dst, key, ga)
		}
	case slog.KindTime:
		dst[key] = v.Time().Format(time.RFC3339Nano)
	case slog.KindAny:
		if err, ok := v.Any().(error); ok {
			dst[key] = err.Error()
			return
		}
		dst[key] = v.String()
	default:
		dst[key] = v.String()
	}
}
