// Package logging builds wardreel's root logger: one level shared by every
// sink, reserved context keys emitted once per line, and fan-out to stderr,
// a rotating JSON file and an in-memory ring for the web UI.
package logging

import (
	"context"
	"errors"
	"log/slog"
	"slices"
)

// Reserved attribute keys. The fan-out handler emits each at most once per
// line, at top level, last value wins.
const (
	KeyComponent = "component"
	KeyCamera    = "camera"
	KeyRequestID = "request_id"
)

var reservedKeys = []string{KeyComponent, KeyCamera, KeyRequestID}

func reservedIndex(key string) int {
	return slices.Index(reservedKeys, key)
}

type requestIDKey struct{}

// WithRequestID returns ctx carrying id. Records logged with a ...Context call
// on that ctx get a request_id attribute unless one is already set.
func WithRequestID(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, requestIDKey{}, id)
}

// RequestID returns the request id stored in ctx, or "".
func RequestID(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	id, _ := ctx.Value(requestIDKey{}).(string)
	return id
}

// fanout gates on a shared level, lifts reserved keys out of the attribute
// tree, rebuilds each record with groups made explicit, and hands the flat
// record to every child. Children never see WithAttrs or WithGroup.
type fanout struct {
	level    slog.Leveler
	children []slog.Handler
	reserved [3]slog.Value // indexed like reservedKeys; zero Value = unset
	set      [3]bool
	groups   []string      // open groups, outermost first
	attrs    [][]slog.Attr // attrs[0] = top level, attrs[i] = inside groups[i-1]
}

func newFanout(level slog.Leveler, children ...slog.Handler) *fanout {
	return &fanout{level: level, children: children, attrs: [][]slog.Attr{nil}}
}

func (h *fanout) Enabled(_ context.Context, level slog.Level) bool {
	return level >= h.level.Level()
}

func (h *fanout) clone() *fanout {
	c := *h
	c.groups = slices.Clone(h.groups)
	c.attrs = make([][]slog.Attr, len(h.attrs))
	for i, a := range h.attrs {
		c.attrs[i] = slices.Clip(a)
	}
	return &c
}

func (h *fanout) WithAttrs(attrs []slog.Attr) slog.Handler {
	if len(attrs) == 0 {
		return h
	}
	c := h.clone()
	depth := len(c.attrs) - 1
	for _, a := range attrs {
		if i := reservedIndex(a.Key); i >= 0 {
			c.reserved[i] = a.Value.Resolve()
			c.set[i] = true
			continue
		}
		c.attrs[depth] = append(c.attrs[depth], a)
	}
	return c
}

func (h *fanout) WithGroup(name string) slog.Handler {
	if name == "" {
		return h
	}
	c := h.clone()
	c.groups = append(c.groups, name)
	c.attrs = append(c.attrs, nil)
	return c
}

func (h *fanout) Handle(ctx context.Context, r slog.Record) error {
	reserved := h.reserved
	set := h.set
	var own []slog.Attr
	r.Attrs(func(a slog.Attr) bool {
		if i := reservedIndex(a.Key); i >= 0 {
			reserved[i] = a.Value.Resolve()
			set[i] = true
			return true
		}
		own = append(own, a)
		return true
	})
	if !set[2] {
		if id := RequestID(ctx); id != "" {
			reserved[2] = slog.StringValue(id)
			set[2] = true
		}
	}

	// Rebuild the group tree innermost first.
	inner := own
	for i := len(h.groups); i >= 1; i-- {
		level := append(slices.Clip(h.attrs[i]), inner...)
		inner = []slog.Attr{{Key: h.groups[i-1], Value: slog.GroupValue(level...)}}
	}
	top := append(slices.Clip(h.attrs[0]), inner...)

	nr := slog.NewRecord(r.Time, r.Level, r.Message, r.PC)
	for i, key := range reservedKeys {
		if set[i] {
			nr.AddAttrs(slog.Attr{Key: key, Value: reserved[i]})
		}
	}
	nr.AddAttrs(top...)

	var errs []error
	for _, c := range h.children {
		if err := c.Handle(ctx, nr.Clone()); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}
