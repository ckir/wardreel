# wardreel Structured Logging Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** JSON/text console logs with a level flag, a rotating JSON log file, `component`/`camera`/`request_id` on every line, an HTTP access log, and a web UI to read recent logs and change the level at runtime.

**Architecture:** A new stdlib-only package `internal/logging` builds the root `slog.Logger`: a fan-out handler gated by one shared `slog.LevelVar` feeds an in-memory ring (web UI), stderr and a rotating file, the last two through non-blocking async queues. Redaction (`store.NewRedactHandler`) wraps the fan-out at the root, so every sink sees redacted records. Packages tag their own loggers with `component`; the API adds request ids and an access log; the level is persisted in the settings row (schema 2).

**Tech Stack:** Go (go.mod `go 1.26.0`), `log/slog`, `modernc.org/sqlite` (existing), vanilla JS web UI (existing, no build step).

**Spec:** `docs/superpowers/specs/2026-12-05-wardreel-structured-logging-design.md` (approved by the owner 2026-12-05; section 11 decision: DB migration 2). The spec is the oracle: if a test and the code disagree, the test (and the spec line it cites) wins. Surface the conflict; do not edit a test to match code.

**Base:** every block below was generated from a prototype built on commit `c3214e3` and replayed against it. Each "In `<file>`, replace:" block occurs exactly once in the file at the point its step runs. If a block does not match, STOP and report the mismatch; do not adapt the code.

**How this plan was verified:** a dry run applied every block of this document, in order, to a clean checkout of `c3214e3`, ran each task's "see them fail" command (it failed as quoted) and its "see them pass" command (it passed), and compared the final tree with the prototype (identical). The prototype also passed `gofmt`, `go vet ./...` and `go test ./... -race`, except for the pre-existing load-sensitive test handled by Task 12.

## Conventions

- Run every command from the repository root, in Git Bash, with `CGO_ENABLED=1` exported (the race detector needs cgo): `export CGO_ENABLED=1`.
- The repository gate (CI, `.github/workflows/ci.yml`) is: `gofmt -l .` prints nothing; `go vet ./...`; `go test ./... -count=1 -v` with no `--- SKIP`; `go test ./... -count=1 -race`. Do not add stricter flags.
- Code blocks are fenced with four backticks because some Go and JS sources contain backticks. Copy the text between the fences exactly, tabs included.
- Commits use the repository-local identity already configured; end each commit message with the attribution trailer the session requires.

## File map

| File | Responsibility |
|---|---|
| `internal/logging/handler.go` | fan-out handler: level gate, reserved keys, request id from context |
| `internal/logging/ring.go` | in-memory ring and `Query` for the web UI |
| `internal/logging/async.go` | non-blocking queued writer with drop counter |
| `internal/logging/rotate.go` | rotating `wardreel.log` with health state and test seams |
| `internal/logging/logging.go` | `New`, `Config`, `ParseLevel`/`ParseFormat`/`LevelName`, drop reporter, `Close` |
| `internal/store/migrate.go`, `config.go` | schema 2 `log_level` column, `Settings.LogLevel`, `SetLogLevel` |
| `internal/manager/manager.go` + 6 packages | `component` tags; `manager.Options.Secrets` |
| `internal/api/logs.go` | request ids, status writer, access log, log endpoints |
| `internal/api/server.go`, `system.go`, handlers | middleware wiring, `Options.Logging`, `log_level` in system settings, `...Context` log calls |
| `cmd/wardreel/main.go` | flags, level precedence, startup window, wiring |
| `internal/webui/static/logs.js`, `app.js`, `styles.css` | Logs view, System Logging card |
| `README.md` | user-facing options and upgrade note |

---


### Task 1: Fan-out handler: shared level, reserved keys, request ids

The heart of `internal/logging`: one handler gates on a shared `slog.LevelVar`, lifts `component`, `camera` and `request_id` out of the attribute tree so each appears once per line (last value wins), rebuilds groups explicitly and hands the flat record to every sink. Spec sections 3.2 and 4.

**Files:**
- Create: `internal/logging/handler_test.go`
- Create: `internal/logging/handler.go`

- [ ] **Step 1: Write the tests** (already written; copy them exactly)

Create `internal/logging/handler_test.go`:

````go
package logging

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"testing"
)

// jsonLogger returns a logger whose output is one JSON object per line.
func jsonLogger(t *testing.T, lv slog.Leveler) (*slog.Logger, *bytes.Buffer) {
	t.Helper()
	var buf bytes.Buffer
	h := slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})
	return slog.New(newFanout(lv, h)), &buf
}

func lines(t *testing.T, buf *bytes.Buffer) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, ln := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
		if ln == "" {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(ln), &m); err != nil {
			t.Fatalf("invalid JSON line %q: %v", ln, err)
		}
		out = append(out, m)
	}
	return out
}

func TestFanoutReservedKeysOnceLastWins(t *testing.T) {
	log, buf := jsonLogger(t, slog.LevelDebug)
	log = log.With(KeyComponent, "manager", KeyCamera, "cam1").
		WithGroup("g").With("a", 1).
		With(KeyComponent, "record")
	log.Info("hello", "b", 2)

	raw := buf.String()
	if n := strings.Count(raw, `"component"`); n != 1 {
		t.Fatalf("component appears %d times: %s", n, raw)
	}
	m := lines(t, buf)[0]
	if m[KeyComponent] != "record" || m[KeyCamera] != "cam1" {
		t.Fatalf("reserved keys wrong: %v", m)
	}
	g, ok := m["g"].(map[string]any)
	if !ok || g["a"] != float64(1) || g["b"] != float64(2) {
		t.Fatalf("group not preserved: %v", m)
	}
}

func TestFanoutPerCallReservedKeyWins(t *testing.T) {
	log, buf := jsonLogger(t, slog.LevelDebug)
	log.With(KeyCamera, "old").Info("x", KeyCamera, "new")
	raw := buf.String()
	if strings.Count(raw, `"camera"`) != 1 || !strings.Contains(raw, `"camera":"new"`) {
		t.Fatalf("per-call camera did not win once: %s", raw)
	}
}

func TestFanoutReservedKeysPrecedeOtherAttrs(t *testing.T) {
	log, buf := jsonLogger(t, slog.LevelDebug)
	log.With("z", 1).Info("x", KeyComponent, "api")
	raw := buf.String()
	if strings.Index(raw, `"component"`) > strings.Index(raw, `"z"`) {
		t.Fatalf("component not before other attrs: %s", raw)
	}
}

func TestFanoutRequestIDFromContext(t *testing.T) {
	log, buf := jsonLogger(t, slog.LevelDebug)
	ctx := WithRequestID(context.Background(), "abc123")
	log.InfoContext(ctx, "with ctx")
	log.Info("without ctx")
	log.InfoContext(ctx, "explicit", KeyRequestID, "override")
	got := lines(t, buf)
	if got[0][KeyRequestID] != "abc123" {
		t.Fatalf("ctx request id missing: %v", got[0])
	}
	if _, ok := got[1][KeyRequestID]; ok {
		t.Fatalf("request id without ctx: %v", got[1])
	}
	if got[2][KeyRequestID] != "override" {
		t.Fatalf("explicit request id did not win: %v", got[2])
	}
}

func TestFanoutLevelVarAppliesToNextRecord(t *testing.T) {
	lv := new(slog.LevelVar)
	lv.Set(slog.LevelInfo)
	log, buf := jsonLogger(t, lv)
	log.Debug("hidden")
	lv.Set(slog.LevelDebug)
	log.Debug("shown")
	got := lines(t, buf)
	if len(got) != 1 || got[0]["msg"] != "shown" {
		t.Fatalf("got %v", got)
	}
}

func TestFanoutEmptyGroupOmitted(t *testing.T) {
	log, buf := jsonLogger(t, slog.LevelDebug)
	log.WithGroup("empty").Info("x")
	if strings.Contains(buf.String(), "empty") {
		t.Fatalf("empty group emitted: %s", buf.String())
	}
}
````

- [ ] **Step 2: Run them and see them fail**

```bash
go test -race -count=1 -run TestFanout ./internal/logging/
```

Expected: FAIL. First error lines (from the plan dry run):

```text
FAIL	github.com/ckir/wardreel/internal/logging [build failed]
FAIL
# github.com/ckir/wardreel/internal/logging [github.com/ckir/wardreel/internal/logging.test]
internal\logging\handler_test.go:17:18: undefined: newFanout
internal\logging\handler_test.go:38:17: undefined: KeyComponent
internal\logging\handler_test.go:38:42: undefined: KeyCamera
```

- [ ] **Step 3: Implement**

Create `internal/logging/handler.go`:

````go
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
````

- [ ] **Step 4: Run the tests and see them pass**

```bash
go test -race -count=1 -run TestFanout ./internal/logging/
```

Expected: PASS (`ok` for every package, exit code 0).

- [ ] **Step 5: Commit**

```bash
gofmt -l . && go vet ./...
git add internal/logging/handler_test.go internal/logging/handler.go
git commit -m "Add logging fan-out handler with reserved keys"
```

`gofmt -l .` must print nothing.

---

### Task 2: In-memory ring for the web UI

A fixed-size, mutex-guarded ring of the last 5000 records with a cursor query (`After`), level/camera/component filters and string-flattened attributes. Spec section 3.5. `Query{}` has `MinLevel` 0, which is `slog.LevelInfo`: callers wanting everything pass `slog.LevelDebug`.

**Files:**
- Create: `internal/logging/ring_test.go`
- Create: `internal/logging/ring.go`

- [ ] **Step 1: Write the tests** (already written; copy them exactly)

Create `internal/logging/ring_test.go`:

````go
package logging

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"testing"
	"time"
)

func ringLogger(size int) (*slog.Logger, *Ring) {
	r := NewRing(size)
	return slog.New(newFanout(slog.LevelDebug, ringHandler{r})), r
}

func TestRingEmpty(t *testing.T) {
	r := NewRing(3)
	entries, oldest, last := r.Query(Query{})
	if entries == nil || len(entries) != 0 || oldest != 0 || last != 0 {
		t.Fatalf("got %v %d %d", entries, oldest, last)
	}
}

func TestRingWrapsAndReportsOldestLast(t *testing.T) {
	log, r := ringLogger(3)
	for i := 1; i <= 5; i++ {
		log.Info(fmt.Sprintf("m%d", i))
	}
	entries, oldest, last := r.Query(Query{})
	if oldest != 3 || last != 5 || len(entries) != 3 || entries[0].Msg != "m3" || entries[2].Seq != 5 {
		t.Fatalf("got %+v oldest=%d last=%d", entries, oldest, last)
	}
}

func TestRingAfterCursorAndLimit(t *testing.T) {
	log, r := ringLogger(10)
	for i := 1; i <= 6; i++ {
		log.Info(fmt.Sprintf("m%d", i))
	}
	entries, _, _ := r.Query(Query{After: 2, Limit: 3})
	if len(entries) != 3 || entries[0].Seq != 3 || entries[2].Seq != 5 {
		t.Fatalf("got %+v", entries)
	}
	if e, _, _ := r.Query(Query{After: 6}); len(e) != 0 {
		t.Fatalf("after last returned %+v", e)
	}
}

func TestRingLimitBounds(t *testing.T) {
	log, r := ringLogger(RingSize)
	for i := 0; i < MaxQueryLimit+10; i++ {
		log.Info("x")
	}
	if e, _, _ := r.Query(Query{}); len(e) != DefaultQueryLimit {
		t.Fatalf("default limit gave %d", len(e))
	}
	if e, _, _ := r.Query(Query{Limit: 5000}); len(e) != MaxQueryLimit {
		t.Fatalf("over-max limit gave %d", len(e))
	}
}

func TestRingFilters(t *testing.T) {
	log, r := ringLogger(10)
	log.With(KeyComponent, "api").Debug("d")
	log.With(KeyComponent, "manager", KeyCamera, "cam1").Warn("w")
	log.With(KeyComponent, "manager", KeyCamera, "cam2").Error("e")

	if e, _, _ := r.Query(Query{MinLevel: slog.LevelWarn}); len(e) != 2 || e[0].Level != "WARN" {
		t.Fatalf("level filter: %+v", e)
	}
	if e, _, _ := r.Query(Query{Camera: "cam2"}); len(e) != 1 || e[0].Msg != "e" {
		t.Fatalf("camera filter: %+v", e)
	}
	if e, _, _ := r.Query(Query{MinLevel: slog.LevelDebug, Component: "api"}); len(e) != 1 || e[0].Msg != "d" {
		t.Fatalf("component filter: %+v", e)
	}
}

func TestRingFieldsAndFlattening(t *testing.T) {
	log, r := ringLogger(10)
	ts := time.Date(2026, 12, 5, 1, 2, 3, 4, time.UTC)
	ctx := WithRequestID(context.Background(), "rid")
	log.With(KeyComponent, "api", KeyCamera, "c1").WithGroup("g").
		InfoContext(ctx, "m", "n", 7, "at", ts, "err", errors.New("bad"), slog.Group("", "inl", "v"))
	e, _, _ := r.Query(Query{})
	got := e[0]
	if got.Component != "api" || got.Camera != "c1" || got.RequestID != "rid" || got.Level != "INFO" {
		t.Fatalf("fields: %+v", got)
	}
	want := map[string]string{"g.n": "7", "g.at": "2026-12-05T01:02:03.000000004Z", "g.err": "bad", "g.inl": "v"}
	for k, v := range want {
		if got.Attrs[k] != v {
			t.Fatalf("attr %s = %q, want %q (all %v)", k, got.Attrs[k], v, got.Attrs)
		}
	}
	if len(got.Attrs) != len(want) {
		t.Fatalf("extra attrs: %v", got.Attrs)
	}
}
````

- [ ] **Step 2: Run them and see them fail**

```bash
go test -race -count=1 -run TestRing ./internal/logging/
```

Expected: FAIL. First error lines (from the plan dry run):

```text
FAIL	github.com/ckir/wardreel/internal/logging [build failed]
FAIL
# github.com/ckir/wardreel/internal/logging [github.com/ckir/wardreel/internal/logging.test]
internal\logging\ring_test.go:12:43: undefined: Ring
internal\logging\ring_test.go:13:7: undefined: NewRing
internal\logging\ring_test.go:14:45: undefined: ringHandler
```

- [ ] **Step 3: Implement**

Create `internal/logging/ring.go`:

````go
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
````

- [ ] **Step 4: Run the tests and see them pass**

```bash
go test -race -count=1 -run TestRing ./internal/logging/
```

Expected: PASS (`ok` for every package, exit code 0).

- [ ] **Step 5: Commit**

```bash
gofmt -l . && go vet ./...
git add internal/logging/ring_test.go internal/logging/ring.go
git commit -m "Add in-memory log ring with cursor queries"
```

`gofmt -l .` must print nothing.

---

### Task 3: Non-blocking async writer

Stderr and the file are written from a goroutine behind a bounded queue; a full queue or a destination error drops the line and counts it. `Write` never blocks a camera goroutine (on Windows a console in text-selection mode blocks stderr). Spec section 3.3.

**Files:**
- Create: `internal/logging/async_test.go`
- Create: `internal/logging/async.go`

- [ ] **Step 1: Write the tests** (already written; copy them exactly)

Create `internal/logging/async_test.go`:

````go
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
````

- [ ] **Step 2: Run them and see them fail**

```bash
go test -race -count=1 -run TestAsync ./internal/logging/
```

Expected: FAIL. First error lines (from the plan dry run):

```text
FAIL	github.com/ckir/wardreel/internal/logging [build failed]
FAIL
# github.com/ckir/wardreel/internal/logging [github.com/ckir/wardreel/internal/logging.test]
internal\logging\async_test.go:29:7: undefined: newAsyncWriter
internal\logging\async_test.go:55:7: undefined: newAsyncWriter
internal\logging\async_test.go:69:7: undefined: newAsyncWriter
```

- [ ] **Step 3: Implement**

Create `internal/logging/async.go`:

````go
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
		return ctx.Err()
	}
}
````

- [ ] **Step 4: Run the tests and see them pass**

```bash
go test -race -count=1 -run TestAsync ./internal/logging/
```

Expected: PASS (`ok` for every package, exit code 0).

- [ ] **Step 5: Commit**

```bash
gofmt -l . && go vet ./...
git add internal/logging/async_test.go internal/logging/async.go
git commit -m "Add non-blocking async log writer"
```

`gofmt -l .` must print nothing.

---

### Task 4: Rotating log file

`<data>/logs/wardreel.log`, rotated at 10 MiB to `.1`..`.4`. A failed rename (another process holding the file on Windows) keeps appending and retries no sooner than 1 s later; at 2x the limit the file is emptied by reopening with `O_TRUNC` (an `O_APPEND` handle cannot `Truncate` on Windows, measured). Open/write failures make the sink unhealthy and retry every 30 s. Spec section 3.4.

**Files:**
- Create: `internal/logging/rotate_test.go`
- Create: `internal/logging/rotate.go`

- [ ] **Step 1: Write the tests** (already written; copy them exactly)

Create `internal/logging/rotate_test.go`:

````go
package logging

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func readFile(t *testing.T, dir string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, FileName))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// smallFile returns a rotating file with a 100-byte limit.
func smallFile(t *testing.T, dir string, onState func(error)) *rotatingFile {
	t.Helper()
	f := newRotatingFile(dir, onState)
	f.maxSize = 100
	t.Cleanup(func() { _ = f.Close() })
	return f
}

// fakeClock replaces now for one test.
func fakeClock(t *testing.T) *time.Time {
	t.Helper()
	clock := time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)
	old := now
	now = func() time.Time { return clock }
	t.Cleanup(func() { now = old })
	return &clock
}

func line(c byte, n int) []byte {
	return []byte(strings.Repeat(string(c), n-1) + "\n")
}

func files(t *testing.T, dir string) []string {
	t.Helper()
	ents, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range ents {
		names = append(names, e.Name())
	}
	return names
}

func TestRotateBySizeKeepsCount(t *testing.T) {
	dir := t.TempDir()
	f := smallFile(t, dir, nil)
	for i := 0; i < 20; i++ {
		if _, err := f.Write(line(byte('a'+i), 60)); err != nil {
			t.Fatal(err)
		}
	}
	got := files(t, dir)
	if len(got) != FileCount {
		t.Fatalf("files = %v, want %d", got, FileCount)
	}
	// Newest line in the active file, the one before it in .1.
	if !strings.HasPrefix(readFile(t, dir), "t") {
		t.Fatalf("active file holds %q", readFile(t, dir))
	}
	b, _ := os.ReadFile(filepath.Join(dir, FileName+".1"))
	if !strings.HasPrefix(string(b), "s") {
		t.Fatalf(".1 holds %q", b)
	}
	for _, name := range got {
		st, _ := os.Stat(filepath.Join(dir, name))
		if st.Size() > 100 {
			t.Fatalf("%s is %d bytes", name, st.Size())
		}
	}
}

func TestRotateOversizeLineWrittenWhole(t *testing.T) {
	dir := t.TempDir()
	f := smallFile(t, dir, nil)
	_, _ = f.Write(line('a', 10))
	big := line('b', 250)
	if _, err := f.Write(big); err != nil {
		t.Fatal(err)
	}
	if readFile(t, dir) != string(big) {
		t.Fatal("oversize line not alone and whole in a fresh file")
	}
}

func TestRotateAtStartupWhenExistingFileFull(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, FileName), line('x', 100), 0o640); err != nil {
		t.Fatal(err)
	}
	f := smallFile(t, dir, nil)
	_, _ = f.Write(line('y', 10))
	if readFile(t, dir) != string(line('y', 10)) {
		t.Fatalf("active = %q", readFile(t, dir))
	}
	if _, err := os.Stat(filepath.Join(dir, FileName+".1")); err != nil {
		t.Fatal("previous file not rotated to .1")
	}
}

func TestRotateAppendsAcrossRestart(t *testing.T) {
	dir := t.TempDir()
	f := smallFile(t, dir, nil)
	_, _ = f.Write([]byte("first\n"))
	_ = f.Close()
	g := smallFile(t, dir, nil)
	_, _ = g.Write([]byte("second\n"))
	if readFile(t, dir) != "first\nsecond\n" {
		t.Fatalf("got %q", readFile(t, dir))
	}
}

func TestRotateRenameFailureKeepsWritingThenTruncates(t *testing.T) {
	dir := t.TempDir()
	clock := fakeClock(t)
	old := renameFile
	renameFile = func(from, to string) error {
		if from == filepath.Join(dir, FileName) {
			return errors.New("sharing violation")
		}
		return old(from, to)
	}
	t.Cleanup(func() { renameFile = old })

	f := smallFile(t, dir, nil)
	_, _ = f.Write(line('a', 60))
	_, _ = f.Write(line('b', 60)) // rotation fails, appended: 120 bytes
	if got := readFile(t, dir); got != string(line('a', 60))+string(line('b', 60)) {
		t.Fatalf("after failed rename: %q", got)
	}
	*clock = clock.Add(2 * time.Second) // retry allowed, fails again
	_, _ = f.Write(line('c', 60))       // 180 bytes
	_, _ = f.Write(line('d', 60))       // would be 240 > 200: truncate first
	got := readFile(t, dir)
	if !strings.HasPrefix(got, `{"time":`) || !strings.Contains(got, "log file truncated: rotation failed") {
		t.Fatalf("no truncation notice: %q", got)
	}
	if !strings.HasSuffix(got, string(line('d', 60))) || strings.Contains(got, "aaa") {
		t.Fatalf("after truncate: %q", got)
	}
}

func TestRotateOpenFailureRetriesAfterReopenEvery(t *testing.T) {
	dir := t.TempDir()
	clock := fakeClock(t)
	oldOpen := openFile
	fail := true
	openFile = func(path string, trunc bool) (fileHandle, int64, error) {
		if fail {
			return nil, 0, errors.New("permission denied")
		}
		return oldOpen(path, trunc)
	}
	t.Cleanup(func() { openFile = oldOpen })

	var states []error
	f := smallFile(t, dir, func(err error) { states = append(states, err) })
	if f.Err() != "permission denied" {
		t.Fatalf("Err = %q", f.Err())
	}
	if _, err := f.Write([]byte("x\n")); !errors.Is(err, errFileUnavailable) {
		t.Fatalf("write err = %v", err)
	}
	fail = false
	if _, err := f.Write([]byte("x\n")); err == nil {
		t.Fatal("reopened before ReopenEvery")
	}
	*clock = clock.Add(ReopenEvery)
	if _, err := f.Write([]byte("ok\n")); err != nil {
		t.Fatal(err)
	}
	if f.Err() != "" || readFile(t, dir) != "ok\n" {
		t.Fatalf("not recovered: err=%q file=%q", f.Err(), readFile(t, dir))
	}
	if len(states) != 2 || states[0] == nil || states[1] != nil {
		t.Fatalf("state transitions = %v, want [err, nil]", states)
	}
}

// failingHandle fails every write.
type failingHandle struct{}

func (failingHandle) Write([]byte) (int, error) { return 0, errors.New("disk full") }
func (failingHandle) Close() error              { return nil }

func TestRotateWriteFailureMarksUnhealthy(t *testing.T) {
	dir := t.TempDir()
	fakeClock(t)
	oldOpen := openFile
	openFile = func(string, bool) (fileHandle, int64, error) { return failingHandle{}, 0, nil }
	t.Cleanup(func() { openFile = oldOpen })

	var states []error
	f := smallFile(t, dir, func(err error) { states = append(states, err) })
	if _, err := f.Write([]byte("x\n")); err == nil {
		t.Fatal("write succeeded")
	}
	if f.Err() != "disk full" || len(states) != 1 || states[0] == nil {
		t.Fatalf("err=%q states=%v", f.Err(), states)
	}
}
````

- [ ] **Step 2: Run them and see them fail**

```bash
go test -race -count=1 -run TestRotate ./internal/logging/
```

Expected: FAIL. First error lines (from the plan dry run):

```text
FAIL	github.com/ckir/wardreel/internal/logging [build failed]
FAIL
# github.com/ckir/wardreel/internal/logging [github.com/ckir/wardreel/internal/logging.test]
internal\logging\rotate_test.go:14:43: undefined: FileName
internal\logging\rotate_test.go:22:64: undefined: rotatingFile
internal\logging\rotate_test.go:24:7: undefined: newRotatingFile
```

- [ ] **Step 3: Implement**

Create `internal/logging/rotate.go`:

````go
package logging

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// File budget: the active file plus FileCount-1 rotated files of at most
// FileMaxBytes each; if rotation keeps failing the active file is truncated
// at 2*FileMaxBytes.
const (
	FileName     = "wardreel.log"
	FileMaxBytes = 10 << 20
	FileCount    = 5
)

// ReopenEvery is how long an unhealthy file sink waits before trying to open
// the file again. A variable so tests can shorten it.
var ReopenEvery = 30 * time.Second

// renameRetryAfter is the minimum gap between rotation attempts after a
// failed rename.
const renameRetryAfter = time.Second

// fileHandle is the part of *os.File the writer uses.
type fileHandle interface {
	io.Writer
	io.Closer
}

// Test seams.
var (
	renameFile = os.Rename
	removeFile = os.Remove
	// openFile opens path for appending, emptying it first when trunc is
	// set. Truncation reopens rather than calling Truncate: on Windows an
	// O_APPEND handle has no write-data access and Truncate is denied.
	openFile = func(path string, trunc bool) (fileHandle, int64, error) {
		if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
			return nil, 0, err
		}
		flag := os.O_CREATE | os.O_WRONLY | os.O_APPEND
		if trunc {
			flag |= os.O_TRUNC
		}
		f, err := os.OpenFile(path, flag, 0o640)
		if err != nil {
			return nil, 0, err
		}
		st, err := f.Stat()
		if err != nil {
			_ = f.Close()
			return nil, 0, err
		}
		return f, st.Size(), nil
	}
	now = time.Now
)

var errFileUnavailable = errors.New("log file unavailable")

// rotatingFile is written by one goroutine (an asyncWriter) and read for
// health by others.
type rotatingFile struct {
	path    string
	maxSize int64
	count   int
	// onState is called outside the lock when the sink turns unhealthy
	// (err != nil) or recovers (err == nil).
	onState func(err error)

	mu          sync.Mutex
	fh          fileHandle
	size        int64
	errText     string
	nextReopen  time.Time
	renameAfter time.Time
}

func newRotatingFile(dir string, onState func(error)) *rotatingFile {
	f := &rotatingFile{
		path:    filepath.Join(dir, FileName),
		maxSize: FileMaxBytes,
		count:   FileCount,
		onState: onState,
	}
	f.mu.Lock()
	err := f.open()
	f.mu.Unlock()
	if err != nil && onState != nil {
		onState(err)
	}
	return f
}

// open must be called with mu held.
func (f *rotatingFile) open() error { return f.openMode(false) }

// openMode must be called with mu held.
func (f *rotatingFile) openMode(trunc bool) error {
	fh, size, err := openFile(f.path, trunc)
	if err != nil {
		f.fh = nil
		f.errText = err.Error()
		f.nextReopen = now().Add(ReopenEvery)
		return err
	}
	f.fh, f.size, f.errText = fh, size, ""
	return nil
}

func (f *rotatingFile) Write(p []byte) (int, error) {
	var stateErr error
	notify := false
	f.mu.Lock()
	n, err := f.writeLocked(p, &stateErr, &notify)
	f.mu.Unlock()
	if notify && f.onState != nil {
		f.onState(stateErr)
	}
	return n, err
}

func (f *rotatingFile) writeLocked(p []byte, stateErr *error, notify *bool) (int, error) {
	if f.fh == nil {
		if now().Before(f.nextReopen) {
			return 0, errFileUnavailable
		}
		if err := f.open(); err != nil {
			return 0, errFileUnavailable
		}
		*stateErr, *notify = nil, true
	}
	if f.size > 0 && f.size+int64(len(p)) > f.maxSize && !now().Before(f.renameAfter) {
		f.rotate()
		if f.fh == nil {
			*stateErr, *notify = errors.New(f.errText), true
			return 0, errFileUnavailable
		}
	}
	if f.size > 0 && f.size+int64(len(p)) > 2*f.maxSize {
		_ = f.fh.Close()
		if err := f.openMode(true); err != nil {
			*stateErr, *notify = err, true
			return 0, errFileUnavailable
		}
		line := fmt.Sprintf(`{"time":%q,"level":"WARN","msg":"log file truncated: rotation failed","component":"logging"}`+"\n",
			now().Format(time.RFC3339Nano))
		if n, err := io.WriteString(f.fh, line); err == nil {
			f.size += int64(n)
		}
	}
	n, err := f.fh.Write(p)
	f.size += int64(n)
	if err != nil {
		_ = f.fh.Close()
		f.fh = nil
		f.errText = err.Error()
		f.nextReopen = now().Add(ReopenEvery)
		*stateErr, *notify = err, true
		return n, err
	}
	return n, nil
}

// rotate shifts path.N to path.N+1, drops the oldest and reopens path. If the
// active file cannot be renamed it is reopened and appended to, and the next
// attempt waits renameRetryAfter. Must be called with mu held.
func (f *rotatingFile) rotate() {
	_ = f.fh.Close()
	f.fh = nil
	// Errors are ignored: a missing file is normal, and a stuck one is
	// replaced by the rename below.
	_ = removeFile(fmt.Sprintf("%s.%d", f.path, f.count-1))
	for i := f.count - 2; i >= 1; i-- {
		_ = renameFile(fmt.Sprintf("%s.%d", f.path, i), fmt.Sprintf("%s.%d", f.path, i+1))
	}
	if err := renameFile(f.path, f.path+".1"); err != nil {
		f.renameAfter = now().Add(renameRetryAfter)
	}
	_ = f.open()
}

// Err returns "" while the sink is healthy, else the last error text.
func (f *rotatingFile) Err() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.errText
}

// Path returns the active file's path.
func (f *rotatingFile) Path() string { return f.path }

// Close closes the active file.
func (f *rotatingFile) Close() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.fh == nil {
		return nil
	}
	err := f.fh.Close()
	f.fh = nil
	return err
}
````

- [ ] **Step 4: Run the tests and see them pass**

```bash
go test -race -count=1 -run TestRotate ./internal/logging/
```

Expected: PASS (`ok` for every package, exit code 0).

- [ ] **Step 5: Commit**

```bash
gofmt -l . && go vet ./...
git add internal/logging/rotate_test.go internal/logging/rotate.go
git commit -m "Add rotating log file writer"
```

`gofmt -l .` must print nothing.

---

### Task 5: logging.New: assemble the sinks

`New` wires ring, stderr (text or JSON) and file (JSON) under one level, applies the optional `Redact` wrapper at the root, reports dropped lines every 5 s and logs file-health transitions. The package imports only the standard library: importing `store` would link SQLite into `framesource`, `live` and `record` and doubled the run time of `TestFFmpegSourceBoundedQueueAndIsolation` in the prototype; `TestPackageImportsStandardLibraryOnly` pins that. Spec sections 3.1-3.3.

**Files:**
- Create: `internal/logging/logging_test.go`
- Create: `internal/logging/logging.go`

- [ ] **Step 1: Write the tests** (already written; copy them exactly)

Create `internal/logging/logging_test.go`:

````go
package logging

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"go/parser"
	"go/token"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ckir/wardreel/internal/store"
)

func TestParseLevelAndName(t *testing.T) {
	cases := map[string]slog.Level{
		"debug": slog.LevelDebug, "INFO": slog.LevelInfo, "warn": slog.LevelWarn,
		"Warning": slog.LevelWarn, "error": slog.LevelError,
	}
	for in, want := range cases {
		got, err := ParseLevel(in)
		if err != nil || got != want {
			t.Fatalf("ParseLevel(%q) = %v, %v", in, got, err)
		}
	}
	for _, bad := range []string{"", "trace", "fatal"} {
		if _, err := ParseLevel(bad); err == nil {
			t.Fatalf("ParseLevel(%q) accepted", bad)
		}
	}
	for l, want := range map[slog.Level]string{slog.LevelDebug: "debug", slog.LevelInfo: "info", slog.LevelWarn: "warn", slog.LevelError: "error"} {
		if LevelName(l) != want {
			t.Fatalf("LevelName(%v) = %q", l, LevelName(l))
		}
	}
}

func TestParseFormat(t *testing.T) {
	for _, ok := range []string{"text", "json"} {
		if _, err := ParseFormat(ok); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := ParseFormat("xml"); err == nil {
		t.Fatal("xml accepted")
	}
	if _, err := New(Config{Format: "xml", Stderr: &bytes.Buffer{}}); err == nil {
		t.Fatal("New accepted xml")
	}
}

func TestNewFileIsJSONStderrIsText(t *testing.T) {
	dir := t.TempDir()
	var stderr bytes.Buffer
	l, err := New(Config{Format: FormatText, Level: slog.LevelInfo, Dir: dir, Stderr: &stderr})
	if err != nil {
		t.Fatal(err)
	}
	l.Logger.With(KeyComponent, "main").Info("hello", "k", "v")
	l.Logger.Debug("hidden")
	_ = l.Close(context.Background())

	if !strings.Contains(stderr.String(), "component=main") || strings.Contains(stderr.String(), "hidden") {
		t.Fatalf("stderr: %q", stderr.String())
	}
	var buf bytes.Buffer
	buf.WriteString(readFile(t, dir))
	got := lines(t, &buf)
	if len(got) != 1 || got[0]["msg"] != "hello" || got[0][KeyComponent] != "main" {
		t.Fatalf("file: %v", got)
	}
	if l.FilePath() == "" || l.FileError() != "" {
		t.Fatalf("path=%q err=%q", l.FilePath(), l.FileError())
	}
}

func TestNewJSONStderr(t *testing.T) {
	var stderr bytes.Buffer
	l, _ := New(Config{Format: FormatJSON, Level: slog.LevelInfo, Stderr: &stderr})
	l.Logger.Info("hi")
	_ = l.Close(context.Background())
	if got := lines(t, &stderr); len(got) != 1 || got[0]["msg"] != "hi" {
		t.Fatalf("got %v", got)
	}
	if l.FilePath() != "" {
		t.Fatal("file sink enabled with empty Dir")
	}
}

func TestNewLevelChangeReachesAllSinks(t *testing.T) {
	dir := t.TempDir()
	var stderr bytes.Buffer
	l, _ := New(Config{Format: FormatText, Level: slog.LevelInfo, Dir: dir, Stderr: &stderr})
	l.Level.Set(slog.LevelDebug)
	l.Logger.Debug("dbg")
	_ = l.Close(context.Background())
	if !strings.Contains(stderr.String(), "dbg") || !strings.Contains(readFile(t, dir), "dbg") {
		t.Fatal("debug line missing from a sink")
	}
	if e, _, _ := l.Ring.Query(Query{MinLevel: slog.LevelDebug}); len(e) != 1 {
		t.Fatalf("ring: %+v", e)
	}
}

func TestNewUnopenableFileIsReported(t *testing.T) {
	old := openFile
	openFile = func(string, bool) (fileHandle, int64, error) { return nil, 0, errors.New("access denied") }
	t.Cleanup(func() { openFile = old })
	var stderr bytes.Buffer
	l, err := New(Config{Format: FormatText, Level: slog.LevelInfo, Dir: t.TempDir(), Stderr: &stderr})
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close(context.Background())
	if l.FileError() != "access denied" {
		t.Fatalf("FileError = %q", l.FileError())
	}
	e, _, _ := l.Ring.Query(Query{MinLevel: slog.LevelError})
	if len(e) != 1 || e[0].Msg != "log file unavailable" || e[0].Component != "logging" {
		t.Fatalf("ring: %+v", e)
	}
}

func TestNewReportsDrops(t *testing.T) {
	old := DropReportEvery
	DropReportEvery = 20 * time.Millisecond
	t.Cleanup(func() { DropReportEvery = old })
	bw := &blockingWriter{release: make(chan struct{})}
	l, _ := New(Config{Format: FormatText, Level: slog.LevelInfo, Stderr: bw})
	for i := 0; i < QueueLen+100; i++ {
		l.Logger.Info("flood")
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		e, _, _ := l.Ring.Query(Query{MinLevel: slog.LevelWarn})
		if len(e) > 0 {
			if e[0].Msg != "log lines dropped" || e[0].Attrs["sink"] != "stderr" {
				t.Fatalf("got %+v", e[0])
			}
			close(bw.release)
			_ = l.Close(context.Background())
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	close(bw.release)
	t.Fatal("no drop report")
}

func TestRedactionCoversEverySink(t *testing.T) {
	dir := t.TempDir()
	var stderr bytes.Buffer
	secrets := &store.SecretRegistry{}
	secrets.Set([]string{"hunter2"})
	l, err := New(Config{Format: FormatJSON, Level: slog.LevelDebug, Dir: dir, Stderr: &stderr,
		Redact: func(h slog.Handler) slog.Handler { return store.NewRedactHandler(h, secrets) }})
	if err != nil {
		t.Fatal(err)
	}
	l.Logger.WithGroup("g").Info("msg hunter2",
		"attr", "x hunter2",
		"err", errors.New("boom hunter2"),
		"url", "rtsp://admin:pw@cam/stream",
	)
	if err := l.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	file := readFile(t, dir)
	entries, _, _ := l.Ring.Query(Query{})
	ringJSON, _ := json.Marshal(entries)
	for name, out := range map[string]string{"stderr": stderr.String(), "file": file, "ring": string(ringJSON)} {
		if strings.Contains(out, "hunter2") || strings.Contains(out, "admin:pw") {
			t.Errorf("%s leaked a secret: %s", name, out)
		}
		if !strings.Contains(out, "***") {
			t.Errorf("%s shows no redaction marker: %s", name, out)
		}
	}
}

// TestPackageImportsStandardLibraryOnly pins the dependency rule: importing
// store would link SQLite into every package that tags its logger.
func TestPackageImportsStandardLibraryOnly(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		src, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		af, err := parser.ParseFile(fset, f, src, parser.ImportsOnly)
		if err != nil {
			t.Fatal(err)
		}
		for _, imp := range af.Imports {
			path := strings.Trim(imp.Path.Value, `"`)
			if strings.Contains(path, ".") {
				t.Errorf("%s imports %s; internal/logging must use the standard library only", f, path)
			}
		}
	}
}
````

- [ ] **Step 2: Run them and see them fail**

```bash
go test -race -count=1 ./internal/logging/
```

Expected: FAIL. First error lines (from the plan dry run):

```text
FAIL	github.com/ckir/wardreel/internal/logging [build failed]
FAIL
# github.com/ckir/wardreel/internal/logging [github.com/ckir/wardreel/internal/logging.test]
internal\logging\logging_test.go:26:15: undefined: ParseLevel
internal\logging\logging_test.go:32:16: undefined: ParseLevel
internal\logging\logging_test.go:37:6: undefined: LevelName
```

- [ ] **Step 3: Implement**

Create `internal/logging/logging.go`:

````go
package logging

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"time"
)

// Format selects the stderr encoding. The file is always JSON.
type Format string

// Supported formats.
const (
	FormatText Format = "text"
	FormatJSON Format = "json"
)

// QueueLen is the number of lines each async sink buffers before dropping.
const QueueLen = 4096

// DropReportEvery is how often dropped-line counts are reported. A variable
// so tests can shorten it.
var DropReportEvery = 5 * time.Second

// ParseFormat parses "text" or "json".
func ParseFormat(s string) (Format, error) {
	switch Format(s) {
	case FormatText, FormatJSON:
		return Format(s), nil
	}
	return "", fmt.Errorf("invalid log format %q (want text or json)", s)
}

// ParseLevel parses debug, info, warn (or warning) and error, case-insensitively.
func ParseLevel(s string) (slog.Level, error) {
	switch strings.ToLower(s) {
	case "debug":
		return slog.LevelDebug, nil
	case "info":
		return slog.LevelInfo, nil
	case "warn", "warning":
		return slog.LevelWarn, nil
	case "error":
		return slog.LevelError, nil
	}
	return 0, fmt.Errorf("invalid log level %q (want debug, info, warn or error)", s)
}

// LevelName returns the lower-case name ParseLevel accepts for l.
func LevelName(l slog.Level) string {
	switch {
	case l < slog.LevelInfo:
		return "debug"
	case l < slog.LevelWarn:
		return "info"
	case l < slog.LevelError:
		return "warn"
	}
	return "error"
}

// Config configures New.
type Config struct {
	Format Format
	Level  slog.Level
	Dir    string // "" disables the file sink
	Stderr io.Writer
	// Redact, when set, wraps the fan-out handler so every sink sees the
	// same redacted records. It is a function rather than a registry so this
	// package stays free of the store (and SQLite) dependency.
	Redact func(slog.Handler) slog.Handler
}

// Logging owns the root logger and its sinks.
type Logging struct {
	Logger *slog.Logger
	Level  *slog.LevelVar
	Ring   *Ring

	stderr *asyncWriter
	file   *asyncWriter
	rf     *rotatingFile

	stop      chan struct{}
	done      chan struct{}
	closeOnce sync.Once
}

// New builds the root logger. It fails only for an invalid Format; a log file
// that cannot be opened leaves the file sink unhealthy (see FileError).
func New(cfg Config) (*Logging, error) {
	if _, err := ParseFormat(string(cfg.Format)); err != nil {
		return nil, err
	}
	l := &Logging{
		Level: new(slog.LevelVar),
		Ring:  NewRing(RingSize),
		stop:  make(chan struct{}),
		done:  make(chan struct{}),
	}
	l.Level.Set(cfg.Level)
	all := &slog.HandlerOptions{Level: slog.LevelDebug}

	l.stderr = newAsyncWriter(cfg.Stderr, QueueLen)
	var stderrH slog.Handler = slog.NewTextHandler(l.stderr, all)
	if cfg.Format == FormatJSON {
		stderrH = slog.NewJSONHandler(l.stderr, all)
	}
	children := []slog.Handler{ringHandler{l.Ring}, stderrH}

	// The file sink reports its health through the logger it feeds, which
	// exists only after the handlers are built.
	var self *slog.Logger
	var selfMu sync.Mutex
	onState := func(err error) {
		selfMu.Lock()
		lg := self
		selfMu.Unlock()
		if lg == nil {
			return
		}
		if err != nil {
			lg.Error("log file unavailable", "err", err)
		} else {
			lg.Info("log file available again")
		}
	}
	if cfg.Dir != "" {
		l.rf = newRotatingFile(cfg.Dir, onState)
		l.file = newAsyncWriter(l.rf, QueueLen)
		children = append(children, slog.NewJSONHandler(l.file, all))
	}

	var root slog.Handler = newFanout(l.Level, children...)
	if cfg.Redact != nil {
		root = cfg.Redact(root)
	}
	l.Logger = slog.New(root)
	selfMu.Lock()
	self = l.Logger.With(KeyComponent, "logging")
	selfMu.Unlock()
	if l.rf != nil {
		if msg := l.rf.Err(); msg != "" {
			self.Error("log file unavailable", "err", errors.New(msg))
		}
	}
	go l.reportDrops(self)
	return l, nil
}

func (l *Logging) reportDrops(lg *slog.Logger) {
	defer close(l.done)
	t := time.NewTicker(DropReportEvery)
	defer t.Stop()
	var lastStderr, lastFile uint64
	for {
		select {
		case <-l.stop:
			return
		case <-t.C:
			s, f := l.Dropped()
			if s > lastStderr {
				lg.Warn("log lines dropped", "sink", "stderr", "count", s-lastStderr)
				lastStderr = s
			}
			if f > lastFile {
				lg.Warn("log lines dropped", "sink", "file", "count", f-lastFile)
				lastFile = f
			}
		}
	}
}

// Dropped returns the lines lost so far by the stderr and file sinks.
func (l *Logging) Dropped() (stderr, file uint64) {
	stderr = l.stderr.Dropped()
	if l.file != nil {
		file = l.file.Dropped()
	}
	return stderr, file
}

// FilePath returns the active log file path, or "" when the file sink is
// disabled.
func (l *Logging) FilePath() string {
	if l.rf == nil {
		return ""
	}
	return l.rf.Path()
}

// FileError returns "" while the file sink is healthy or disabled, else the
// last open or write error.
func (l *Logging) FileError() string {
	if l.rf == nil {
		return ""
	}
	return l.rf.Err()
}

// Close stops the drop reporter, drains both sinks until ctx ends and closes
// the log file. Lines logged after Close are discarded.
func (l *Logging) Close(ctx context.Context) error {
	var errs []error
	l.closeOnce.Do(func() {
		close(l.stop)
		<-l.done
		errs = append(errs, l.stderr.Close(ctx))
		if l.file != nil {
			err := l.file.Close(ctx)
			errs = append(errs, err)
			if err == nil {
				// Only once drained: a still-blocked write holds rf's lock.
				errs = append(errs, l.rf.Close())
			}
		}
	})
	return errors.Join(errs...)
}
````

- [ ] **Step 4: Run the tests and see them pass**

```bash
go test -race -count=1 ./internal/logging/
```

Expected: PASS (`ok` for every package, exit code 0).

- [ ] **Step 5: Commit**

```bash
gofmt -l . && go vet ./...
git add internal/logging/logging_test.go internal/logging/logging.go
git commit -m "Add logging.New assembling stderr, file and ring sinks"
```

`gofmt -l .` must print nothing.

---

### Task 6: Schema migration 2: persisted log level

Adds `settings.log_level` (`''` = not set). `Store.SetLogLevel` is its only writer: `UpdateSettings` leaves the column alone, because `Manager.UpdateSettings` reads, edits and writes back the whole row and would otherwise overwrite a concurrent level change with a stale value. Spec section 5.

**Files:**
- Create: `internal/store/migrate_test.go`
- Modify: `internal/store/migrate.go`
- Modify: `internal/store/config.go`

- [ ] **Step 1: Write the tests** (already written; copy them exactly)

Create `internal/store/migrate_test.go`:

````go
package store

import (
	"database/sql"
	"path/filepath"
	"testing"
)

// TestMigrateV1ToV2AddsLogLevel builds a v0.1.0 (schema 1) database, then
// opens it with this build.
func TestMigrateV1ToV2AddsLogLevel(t *testing.T) {
	path := filepath.Join(t.TempDir(), "wardreel.db")
	dsn, err := buildDSN(path)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatal(err)
	}
	if err := applyMigration(raw, migrations[0]); err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec("UPDATE settings SET storage_dir = 'D:/rec' WHERE id = 1"); err != nil {
		t.Fatal(err)
	}
	if err := raw.Close(); err != nil {
		t.Fatal(err)
	}

	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	cfg, err := s.GetSettings()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.SchemaVersion != 2 || cfg.LogLevel != "" || cfg.StorageDir != "D:/rec" {
		t.Fatalf("after migration: %+v", cfg)
	}
}

func TestSettingsLogLevelRoundTrip(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "wardreel.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.SetLogLevel("debug"); err != nil {
		t.Fatal(err)
	}
	cfg, err := s.GetSettings()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.LogLevel != "debug" {
		t.Fatalf("LogLevel = %q", cfg.LogLevel)
	}

	// UpdateSettings never writes log_level, even from a stale copy.
	cfg.LogLevel = "error"
	cfg.MinFreeBytes = 42
	if err := s.UpdateSettings(cfg); err != nil {
		t.Fatal(err)
	}
	got, err := s.GetSettings()
	if err != nil {
		t.Fatal(err)
	}
	if got.LogLevel != "debug" || got.MinFreeBytes != 42 {
		t.Fatalf("after UpdateSettings: %+v", got)
	}
}
````

- [ ] **Step 2: Run them and see them fail**

```bash
go test -race -count=1 ./internal/store/
```

Expected: FAIL. First error lines (from the plan dry run):

```text
FAIL	github.com/ckir/wardreel/internal/store [build failed]
FAIL
# github.com/ckir/wardreel/internal/store [github.com/ckir/wardreel/internal/store.test]
internal\store\migrate_test.go:40:35: cfg.LogLevel undefined (type Settings has no field or method LogLevel)
internal\store\migrate_test.go:51:14: s.SetLogLevel undefined (type *Store has no field or method SetLogLevel)
internal\store\migrate_test.go:58:9: cfg.LogLevel undefined (type Settings has no field or method LogLevel)
```

- [ ] **Step 3: Implement**

In `internal/store/migrate.go`, replace:

````go

// CurrentSchemaVersion is the latest database schema version supported by this
// build of wardreel.
const CurrentSchemaVersion = 1

type migration struct {
	version    int
````

with:

````go

// CurrentSchemaVersion is the latest database schema version supported by this
// build of wardreel.
const CurrentSchemaVersion = 2

type migration struct {
	version    int
````

In `internal/store/migrate.go`, replace:

````go
			`CREATE INDEX idx_events_camera_start ON events(camera_id, start_utc);`,
		},
	},
}

func migrate(db *sql.DB) error {
````

with:

````go
			`CREATE INDEX idx_events_camera_start ON events(camera_id, start_utc);`,
		},
	},
	{
		// 2: runtime log level set from the web UI; '' = not set.
		version: 2,
		statements: []string{
			`ALTER TABLE settings ADD COLUMN log_level TEXT NOT NULL DEFAULT '';`,
		},
	},
}

func migrate(db *sql.DB) error {
````

In `internal/store/config.go`, replace:

````go
	SegmentLenSec int
	SlotBytes     int64
	AdminHash     string
}

// Camera mirrors a row in the cameras table.
````

with:

````go
	SegmentLenSec int
	SlotBytes     int64
	AdminHash     string
	LogLevel      string // read-only here; written by SetLogLevel. "" = not set
}

// Camera mirrors a row in the cameras table.
````

In `internal/store/config.go`, replace:

````go
	var cfg Settings
	err := s.db.QueryRow(`
		SELECT schema_version, storage_dir, storage_marker, min_free_bytes,
		       segment_len_sec, slot_bytes, admin_hash
		FROM settings
		WHERE id = 1`,
	).Scan(
````

with:

````go
	var cfg Settings
	err := s.db.QueryRow(`
		SELECT schema_version, storage_dir, storage_marker, min_free_bytes,
		       segment_len_sec, slot_bytes, admin_hash, log_level
		FROM settings
		WHERE id = 1`,
	).Scan(
````

In `internal/store/config.go`, replace:

````go
		&cfg.SegmentLenSec,
		&cfg.SlotBytes,
		&cfg.AdminHash,
	)
	if err != nil {
		return Settings{}, fmt.Errorf("store: get settings: %w", err)
````

with:

````go
		&cfg.SegmentLenSec,
		&cfg.SlotBytes,
		&cfg.AdminHash,
		&cfg.LogLevel,
	)
	if err != nil {
		return Settings{}, fmt.Errorf("store: get settings: %w", err)
````

In `internal/store/config.go`, replace:

````go
}

// UpdateSettings updates all mutable columns on the singleton settings row
// without modifying schema_version.
func (s *Store) UpdateSettings(cfg Settings) error {
	_, err := s.db.Exec(`
		UPDATE settings
````

with:

````go
}

// UpdateSettings updates all mutable columns on the singleton settings row
// except log_level (see SetLogLevel), without modifying schema_version.
func (s *Store) UpdateSettings(cfg Settings) error {
	_, err := s.db.Exec(`
		UPDATE settings
````

In `internal/store/config.go`, replace:

````go
	)
	if err != nil {
		return fmt.Errorf("store: update settings: %w", err)
	}
	return nil
}
````

with:

````go
	)
	if err != nil {
		return fmt.Errorf("store: update settings: %w", err)
	}
	return nil
}

// SetLogLevel stores the runtime log level ("" clears it). It is the only
// writer of log_level: UpdateSettings leaves the column alone, so a
// concurrent settings update cannot write back a stale level.
func (s *Store) SetLogLevel(level string) error {
	if _, err := s.db.Exec("UPDATE settings SET log_level = ? WHERE id = 1", level); err != nil {
		return fmt.Errorf("store: set log level: %w", err)
	}
	return nil
}
````

- [ ] **Step 4: Run the tests and see them pass**

```bash
go test -race -count=1 ./internal/store/
```

Expected: PASS (`ok` for every package, exit code 0).

- [ ] **Step 5: Commit**

```bash
gofmt -l . && go vet ./...
git add internal/store/migrate_test.go internal/store/migrate.go internal/store/config.go
git commit -m "Add schema migration 2 for the persisted log level"
```

`gofmt -l .` must print nothing.

---

### Task 7: Component tags and the manager's shared secret registry

Every package entry point that receives a logger tags it with `component`: `manager.New`, `finalise.New`, `retention.New`, `framesource.NewFFmpegSource`, `live.NewService`, `record.Run` (which also sets `camera`), `recovery.Reconcile` and `recovery.Reindex`. (`api.NewServer` is tagged in Task 8 with the rest of the api changes.) `manager.Options.Secrets` lets `main` own the registry that the root redaction uses; with it set the manager fills the registry and does not wrap the logger again. Spec sections 3.2 and 4.

**Files:**
- Create: `internal/manager/logging_test.go`
- Modify: `internal/manager/manager.go`
- Modify: `internal/finalise/queue.go`
- Modify: `internal/retention/retention.go`
- Modify: `internal/framesource/ffmpeg.go`
- Modify: `internal/live/live.go`
- Modify: `internal/record/record.go`
- Modify: `internal/recovery/reconcile.go`

- [ ] **Step 1: Write the tests** (already written; copy them exactly)

Create `internal/manager/logging_test.go`:

````go
package manager

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"

	"github.com/ckir/wardreel/internal/logging"
	"github.com/ckir/wardreel/internal/store"
)

// TestManagerUsesProvidedSecrets checks the serve wiring: main owns the
// registry and the redacting root logger; the manager fills the registry,
// does not wrap again and tags its lines component=manager.
func TestManagerUsesProvidedSecrets(t *testing.T) {
	st, _, _ := openTestEnv(t, true)
	if err := st.CreateCamera(store.Camera{
		ID: "cam1", Name: "Cam", Enabled: false, RecordMode: "continuous",
		FallbackMode: "continuous", MotionMode: "full",
	}, []store.Stream{{Role: "main", RTSPURL: "rtsp://127.0.0.1:1/main", Username: "u", Password: "MainSecretPass123", Transport: "tcp"}}); err != nil {
		t.Fatalf("CreateCamera: %v", err)
	}

	reg := &store.SecretRegistry{}
	var out bytes.Buffer
	lg, err := logging.New(logging.Config{Format: logging.FormatJSON, Level: slog.LevelDebug, Stderr: &out,
		Redact: func(h slog.Handler) slog.Handler { return store.NewRedactHandler(h, reg) }})
	if err != nil {
		t.Fatal(err)
	}
	mgr, err := New(Options{Store: st, DataDir: t.TempDir(), Log: lg.Logger, Secrets: reg})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if mgr.secrets != reg {
		t.Fatal("manager did not adopt the provided registry")
	}
	mgr.log.Info("probe MainSecretPass123")
	_ = lg.Close(context.Background())

	got := out.String()
	if strings.Contains(got, "MainSecretPass123") || !strings.Contains(got, "probe ***") {
		t.Fatalf("not redacted: %s", got)
	}
	if strings.Count(got, `"component":"manager"`) != 1 {
		t.Fatalf("component tag: %s", got)
	}
}
````

- [ ] **Step 2: Run them and see them fail**

```bash
go test -race -count=1 -run TestManagerUsesProvidedSecrets ./internal/manager/
```

Expected: FAIL. First error lines (from the plan dry run):

```text
FAIL	github.com/ckir/wardreel/internal/manager [build failed]
FAIL
# github.com/ckir/wardreel/internal/manager [github.com/ckir/wardreel/internal/manager.test]
internal\manager\logging_test.go:33:75: unknown field Secrets in struct literal of type Options
```

- [ ] **Step 3: Implement**

In `internal/manager/manager.go`, replace:

````go

	"github.com/ckir/wardreel/internal/finalise"
	"github.com/ckir/wardreel/internal/framesource"
	"github.com/ckir/wardreel/internal/motion"
	"github.com/ckir/wardreel/internal/recorder"
	"github.com/ckir/wardreel/internal/recovery"
````

with:

````go

	"github.com/ckir/wardreel/internal/finalise"
	"github.com/ckir/wardreel/internal/framesource"
	"github.com/ckir/wardreel/internal/logging"
	"github.com/ckir/wardreel/internal/motion"
	"github.com/ckir/wardreel/internal/recorder"
	"github.com/ckir/wardreel/internal/recovery"
````

In `internal/manager/manager.go`, replace:

````go

// Options configures a Manager.
type Options struct {
	Store               *store.Store
	Log                 *slog.Logger
	DataDir             string
	FFmpegPath          string
	ProbeFFmpeg         func(ctx context.Context, explicitPath string) (framesource.FFmpegInfo, error)
````

with:

````go

// Options configures a Manager.
type Options struct {
	Store *store.Store
	Log   *slog.Logger
	// Secrets receives the stream passwords to redact. When set, Log is
	// assumed to redact through it already; when nil, the manager creates a
	// registry and wraps Log itself.
	Secrets             *store.SecretRegistry
	DataDir             string
	FFmpegPath          string
	ProbeFFmpeg         func(ctx context.Context, explicitPath string) (framesource.FFmpegInfo, error)
````

In `internal/manager/manager.go`, replace:

````go
	if baseLog == nil {
		baseLog = slog.Default()
	}
	secrets := &store.SecretRegistry{}
	log := slog.New(store.NewRedactHandler(baseLog.Handler(), secrets))

	m := &Manager{
		opts:          opts,
````

with:

````go
	if baseLog == nil {
		baseLog = slog.Default()
	}
	secrets := opts.Secrets
	log := baseLog
	if secrets == nil {
		secrets = &store.SecretRegistry{}
		log = slog.New(store.NewRedactHandler(baseLog.Handler(), secrets))
	}
	log = log.With(logging.KeyComponent, "manager")

	m := &Manager{
		opts:          opts,
````

In `internal/finalise/queue.go`, replace:

````go
	"sync/atomic"
	"time"

	"github.com/ckir/wardreel/internal/segment"
	"github.com/ckir/wardreel/internal/store"
)
````

with:

````go
	"sync/atomic"
	"time"

	"github.com/ckir/wardreel/internal/logging"
	"github.com/ckir/wardreel/internal/segment"
	"github.com/ckir/wardreel/internal/store"
)
````

In `internal/finalise/queue.go`, replace:

````go
	if opts.Log == nil {
		opts.Log = slog.Default()
	}
	if opts.FinaliseFresh == nil {
		opts.FinaliseFresh = segment.FinaliseOrRewrite
	}
````

with:

````go
	if opts.Log == nil {
		opts.Log = slog.Default()
	}
	opts.Log = opts.Log.With(logging.KeyComponent, "finalise")
	if opts.FinaliseFresh == nil {
		opts.FinaliseFresh = segment.FinaliseOrRewrite
	}
````

In `internal/retention/retention.go`, replace:

````go
	"time"

	"github.com/ckir/wardreel/internal/finalise"
	"github.com/ckir/wardreel/internal/segment"
	"github.com/ckir/wardreel/internal/store"
)
````

with:

````go
	"time"

	"github.com/ckir/wardreel/internal/finalise"
	"github.com/ckir/wardreel/internal/logging"
	"github.com/ckir/wardreel/internal/segment"
	"github.com/ckir/wardreel/internal/store"
)
````

In `internal/retention/retention.go`, replace:

````go
	if opts.Log == nil {
		opts.Log = slog.Default()
	}

	return &Runner{
		store:              opts.Store,
````

with:

````go
	if opts.Log == nil {
		opts.Log = slog.Default()
	}
	opts.Log = opts.Log.With(logging.KeyComponent, "retention")

	return &Runner{
		store:              opts.Store,
````

In `internal/framesource/ffmpeg.go`, replace:

````go
	"sync/atomic"
	"time"

	"github.com/ckir/wardreel/internal/media"
	"github.com/ckir/wardreel/internal/ringbuf"
)
````

with:

````go
	"sync/atomic"
	"time"

	"github.com/ckir/wardreel/internal/logging"
	"github.com/ckir/wardreel/internal/media"
	"github.com/ckir/wardreel/internal/ringbuf"
)
````

In `internal/framesource/ffmpeg.go`, replace:

````go
	if log == nil {
		log = slog.Default()
	}
	ffmpegPath := opts.FFmpegPath
	if ffmpegPath == "" && opts.FFmpegInfo != nil {
		ffmpegPath = opts.FFmpegInfo.Path
````

with:

````go
	if log == nil {
		log = slog.Default()
	}
	log = log.With(logging.KeyComponent, "framesource")
	ffmpegPath := opts.FFmpegPath
	if ffmpegPath == "" && opts.FFmpegInfo != nil {
		ffmpegPath = opts.FFmpegInfo.Path
````

In `internal/live/live.go`, replace:

````go
	"sync/atomic"
	"time"

	"github.com/ckir/wardreel/internal/media"
	"github.com/ckir/wardreel/internal/ringbuf"
	"github.com/pion/webrtc/v4"
````

with:

````go
	"sync/atomic"
	"time"

	"github.com/ckir/wardreel/internal/logging"
	"github.com/ckir/wardreel/internal/media"
	"github.com/ckir/wardreel/internal/ringbuf"
	"github.com/pion/webrtc/v4"
````

In `internal/live/live.go`, replace:

````go
	if log == nil {
		log = slog.Default()
	}

	return &Service{
		opts:              opts,
````

with:

````go
	if log == nil {
		log = slog.Default()
	}
	log = log.With(logging.KeyComponent, "live")

	return &Service{
		opts:              opts,
````

In `internal/record/record.go`, replace:

````go
	"time"

	"github.com/ckir/wardreel/internal/ingest"
	"github.com/ckir/wardreel/internal/media"
	"github.com/ckir/wardreel/internal/ringbuf"
	"github.com/ckir/wardreel/internal/segment"
````

with:

````go
	"time"

	"github.com/ckir/wardreel/internal/ingest"
	"github.com/ckir/wardreel/internal/logging"
	"github.com/ckir/wardreel/internal/media"
	"github.com/ckir/wardreel/internal/ringbuf"
	"github.com/ckir/wardreel/internal/segment"
````

In `internal/record/record.go`, replace:

````go
	if err := o.defaults(); err != nil {
		return err
	}
	log := o.Log.With("camera", o.Camera)

	start := time.Now()
	clock := func() time.Duration { return time.Since(start) }
````

with:

````go
	if err := o.defaults(); err != nil {
		return err
	}
	log := o.Log.With(logging.KeyComponent, "record", logging.KeyCamera, o.Camera)

	start := time.Now()
	clock := func() time.Duration { return time.Since(start) }
````

In `internal/recovery/reconcile.go`, replace:

````go
	"time"

	"github.com/ckir/wardreel/internal/finalise"
	"github.com/ckir/wardreel/internal/segment"
	"github.com/ckir/wardreel/internal/storage"
	"github.com/ckir/wardreel/internal/store"
````

with:

````go
	"time"

	"github.com/ckir/wardreel/internal/finalise"
	"github.com/ckir/wardreel/internal/logging"
	"github.com/ckir/wardreel/internal/segment"
	"github.com/ckir/wardreel/internal/storage"
	"github.com/ckir/wardreel/internal/store"
````

In `internal/recovery/reconcile.go`, replace:

````go
	leases *finalise.LeaseManager,
	log *slog.Logger,
) (ReconcileSummary, error) {
	var summary ReconcileSummary
	if log == nil {
		log = slog.Default()
````

with:

````go
	leases *finalise.LeaseManager,
	log *slog.Logger,
) (ReconcileSummary, error) {
	log = log.With(logging.KeyComponent, "recovery")
	var summary ReconcileSummary
	if log == nil {
		log = slog.Default()
````

In `internal/recovery/reconcile.go`, replace:

````go
	free segment.FreeSpace,
	log *slog.Logger,
) (ReindexReport, error) {
	var report ReindexReport
	if log == nil {
		log = slog.Default()
````

with:

````go
	free segment.FreeSpace,
	log *slog.Logger,
) (ReindexReport, error) {
	log = log.With(logging.KeyComponent, "recovery")
	var report ReindexReport
	if log == nil {
		log = slog.Default()
````

- [ ] **Step 4: Run the tests and see them pass**

```bash
go vet ./... && go test -race -count=1 -run TestManagerUsesProvidedSecrets ./internal/manager/
```

Expected: PASS (`ok` for every package, exit code 0).

- [ ] **Step 5: Commit**

```bash
gofmt -l . && go vet ./...
git add internal/manager/logging_test.go internal/manager/manager.go internal/finalise/queue.go internal/retention/retention.go internal/framesource/ffmpeg.go internal/live/live.go internal/record/record.go internal/recovery/reconcile.go
git commit -m "Tag loggers by component and let main own the secret registry"
```

`gofmt -l .` must print nothing.

---

### Task 8: API: request ids, access log, log endpoints, runtime level

`ServeHTTP` gives each request a 16-hex-character id (response header `X-Request-Id`, request context), serves it through a status-recording writer (`Unwrap` keeps `http.ResponseController` working for SSE; `ReadFrom` keeps the sendfile path), then logs one `http request` line: Debug normally, Info for 4xx, Warn for 5xx or a first byte later than 1 s, never Debug for polling `GET /api/v1/logs`. Handler log calls become `...Context(r.Context(), ...)` so errors carry the id. New `GET /api/v1/logs` and `GET /api/v1/logs/file`; `PUT /api/v1/system/settings` accepts `log_level`; `GET /api/v1/system` reports `log_level`, `log_file`, `log_file_error`. `Options.Logging` is a concrete `*logging.Logging` and may be nil (then the log endpoints answer 404 and `log_level` 503). Spec sections 5-7.

**Files:**
- Modify: `internal/api/api_test.go`
- Create: `internal/api/logs_test.go`
- Modify: `internal/api/server.go`
- Create: `internal/api/logs.go`
- Modify: `internal/api/system.go`
- Modify: `internal/api/auth.go`
- Modify: `internal/api/cameras.go`
- Modify: `internal/api/playback.go`
- Modify: `internal/api/sse.go`

- [ ] **Step 1: Write the tests** (already written; copy them exactly)

In `internal/api/api_test.go`, replace:

````go
	"github.com/ckir/wardreel/internal/auth"
	"github.com/ckir/wardreel/internal/framesource"
	"github.com/ckir/wardreel/internal/live"
	"github.com/ckir/wardreel/internal/manager"
	"github.com/ckir/wardreel/internal/media"
	"github.com/ckir/wardreel/internal/rtsptest"
````

with:

````go
	"github.com/ckir/wardreel/internal/auth"
	"github.com/ckir/wardreel/internal/framesource"
	"github.com/ckir/wardreel/internal/live"
	"github.com/ckir/wardreel/internal/logging"
	"github.com/ckir/wardreel/internal/manager"
	"github.com/ckir/wardreel/internal/media"
	"github.com/ckir/wardreel/internal/rtsptest"
````

In `internal/api/api_test.go`, replace:

````go
	ts         *httptest.Server
	storageDir string
	logBuf     *safeBuffer
	nowMu      sync.Mutex
	now        time.Time
}
````

with:

````go
	ts         *httptest.Server
	storageDir string
	logBuf     *safeBuffer
	logs       *logging.Logging
	nowMu      sync.Mutex
	now        time.Time
}
````

In `internal/api/api_test.go`, replace:

````go
	rtspTimeout     time.Duration
	startManager    bool
	storageMarker   bool
}

func newTestEnv(t *testing.T, opts envOpts) *testEnv {
````

with:

````go
	rtspTimeout     time.Duration
	startManager    bool
	storageMarker   bool
	// logDir, when set, routes every logger through logging.New with the
	// file sink in logDir and wires Options.Logging.
	logDir string
}

func newTestEnv(t *testing.T, opts envOpts) *testEnv {
````

In `internal/api/api_test.go`, replace:

````go

	logBuf := &safeBuffer{}
	logger := slog.New(slog.NewTextHandler(logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	env := &testEnv{
		st:         st,
		storageDir: storageDir,
		logBuf:     logBuf,
		now:        time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC),
	}

````

with:

````go

	logBuf := &safeBuffer{}
	logger := slog.New(slog.NewTextHandler(logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	var logs *logging.Logging
	if opts.logDir != "" {
		logs, err = logging.New(logging.Config{Format: logging.FormatText, Level: slog.LevelDebug, Dir: opts.logDir, Stderr: logBuf})
		if err != nil {
			t.Fatalf("logging.New: %v", err)
		}
		t.Cleanup(func() { _ = logs.Close(context.Background()) })
		logger = logs.Logger
	}

	env := &testEnv{
		st:         st,
		storageDir: storageDir,
		logBuf:     logBuf,
		logs:       logs,
		now:        time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC),
	}

````

In `internal/api/api_test.go`, replace:

````go
		Live:            liveSvc,
		UI:              opts.ui,
		Log:             logger,
		Version:         "0.1.0-test",
		FreeSpace:       opts.freeSpace,
		SSEHeartbeat:    hb,
````

with:

````go
		Live:            liveSvc,
		UI:              opts.ui,
		Log:             logger,
		Logging:         logs,
		Version:         "0.1.0-test",
		FreeSpace:       opts.freeSpace,
		SSEHeartbeat:    hb,
````

In `internal/api/api_test.go`, replace:

````go
		{http.MethodGet, "/api/v1/cameras/c1/snapshot", nil},
		{http.MethodPost, "/api/v1/cameras/c1/live/offer", map[string]any{"sdp": "v=0"}},
		{http.MethodGet, "/api/v1/events/stream", nil},
		{http.MethodGet, "/api/v1/does-not-exist", nil},
	}
	for _, tc := range protectedRoutes {
````

with:

````go
		{http.MethodGet, "/api/v1/cameras/c1/snapshot", nil},
		{http.MethodPost, "/api/v1/cameras/c1/live/offer", map[string]any{"sdp": "v=0"}},
		{http.MethodGet, "/api/v1/events/stream", nil},
		{http.MethodGet, "/api/v1/logs", nil},
		{http.MethodGet, "/api/v1/logs/file", nil},
		{http.MethodGet, "/api/v1/does-not-exist", nil},
	}
	for _, tc := range protectedRoutes {
````

Create `internal/api/logs_test.go`:

````go
package api

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/ckir/wardreel/internal/framesource"
	"github.com/ckir/wardreel/internal/logging"
)

var hex16 = regexp.MustCompile(`^[0-9a-f]{16}$`)

func noFFmpeg(context.Context, string) (framesource.FFmpegInfo, error) {
	return framesource.FFmpegInfo{}, errors.New("not needed")
}

func newLoggingEnv(t *testing.T) *testEnv {
	t.Helper()
	return newTestEnv(t, envOpts{probeFFmpeg: noFFmpeg, logDir: filepath.Join(t.TempDir(), "logs")})
}

func getLogs(t *testing.T, client *http.Client, env *testEnv, query string) logsResponse {
	t.Helper()
	r, b := doJSON(t, client, http.MethodGet, env.ts.URL+"/api/v1/logs"+query, nil, nil)
	if r.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/v1/logs%s = %d; body=%s", query, r.StatusCode, b)
	}
	var resp logsResponse
	if err := json.Unmarshal(b, &resp); err != nil {
		t.Fatalf("decode: %v; body=%s", err, b)
	}
	return resp
}

func TestAPIRequestIDHeader(t *testing.T) {
	env := newLoggingEnv(t)
	r, _ := doJSON(t, newCookieClient(t), http.MethodGet, env.ts.URL+"/api/v1/auth/status", nil, nil)
	if id := r.Header.Get("X-Request-Id"); !hex16.MatchString(id) {
		t.Fatalf("X-Request-Id = %q", id)
	}
	// A client-supplied id is ignored.
	r, _ = doJSON(t, newCookieClient(t), http.MethodGet, env.ts.URL+"/api/v1/auth/status", nil,
		map[string]string{"X-Request-Id": "client-chosen"})
	if id := r.Header.Get("X-Request-Id"); id == "client-chosen" || !hex16.MatchString(id) {
		t.Fatalf("X-Request-Id = %q", id)
	}
}

func TestAPILogsEndpoint(t *testing.T) {
	env := newLoggingEnv(t)
	client := setupAndLoginClient(t, env)

	resp := getLogs(t, client, env, "?component=api")
	var setup *logging.Entry
	for i, e := range resp.Entries {
		if e.Msg == "http request" && e.Attrs["path"] == "/api/v1/auth/setup" {
			setup = &resp.Entries[i]
		}
	}
	if setup == nil {
		t.Fatalf("no access-log line for setup: %+v", resp.Entries)
	}
	if setup.Level != "DEBUG" || setup.Attrs["status"] != "200" || !hex16.MatchString(setup.RequestID) {
		t.Fatalf("setup line: %+v", *setup)
	}
	if resp.LastSeq == 0 || resp.OldestSeq != 1 {
		t.Fatalf("seq bounds: oldest=%d last=%d", resp.OldestSeq, resp.LastSeq)
	}

	// The cursor returns only newer entries.
	next := getLogs(t, client, env, "?after="+jsonNumber(resp.LastSeq))
	for _, e := range next.Entries {
		if e.Seq <= resp.LastSeq {
			t.Fatalf("entry %d not after cursor %d", e.Seq, resp.LastSeq)
		}
	}

	// Polling the logs endpoint is never access-logged at Debug.
	for _, e := range getLogs(t, client, env, "").Entries {
		if e.Attrs["path"] == "/api/v1/logs" {
			t.Fatalf("logs endpoint logged itself: %+v", e)
		}
	}

	// No match gives [] not null.
	_, b := doJSON(t, client, http.MethodGet, env.ts.URL+"/api/v1/logs?camera=nope", nil, nil)
	if !strings.Contains(string(b), `"entries":[]`) {
		t.Fatalf("empty entries body: %s", b)
	}

	for _, q := range []string{"?after=x", "?after=-1", "?level=trace", "?limit=0", "?limit=1001", "?limit=x"} {
		r, b := doJSON(t, client, http.MethodGet, env.ts.URL+"/api/v1/logs"+q, nil, nil)
		if r.StatusCode != http.StatusBadRequest {
			t.Fatalf("GET /api/v1/logs%s = %d; body=%s", q, r.StatusCode, b)
		}
	}
	if got := getLogs(t, client, env, "?level=warn&limit=1000"); len(got.Entries) != 0 {
		t.Fatalf("warn filter returned %+v", got.Entries)
	}
}

func TestAPIAccessLogStatusLevels(t *testing.T) {
	env := newLoggingEnv(t)
	client := setupAndLoginClient(t, env)
	doJSON(t, client, http.MethodGet, env.ts.URL+"/api/v1/does-not-exist", nil, nil)
	got := getLogs(t, client, env, "?level=info&component=api")
	found := false
	for _, e := range got.Entries {
		if e.Msg == "http request" && e.Attrs["status"] == "404" {
			found = e.Level == "INFO"
		}
	}
	if !found {
		t.Fatalf("404 not logged at INFO: %+v", got.Entries)
	}
}

func TestLogRequestLevels(t *testing.T) {
	env := newLoggingEnv(t)
	cases := []struct {
		name   string
		method string
		path   string
		status int
		ttfb   time.Duration
		want   string // "" = not logged at all
	}{
		{"ok", http.MethodGet, "/api/v1/system", 200, 0, "DEBUG"},
		{"unwritten defaults to 200", http.MethodGet, "/x", 0, 0, "DEBUG"},
		{"client error", http.MethodGet, "/api/v1/system", 404, 0, "INFO"},
		{"server error", http.MethodGet, "/api/v1/system", 503, 0, "WARN"},
		{"slow", http.MethodGet, "/api/v1/system", 200, 2 * time.Second, "WARN"},
		{"logs poll", http.MethodGet, "/api/v1/logs", 200, 0, ""},
		{"logs poll error", http.MethodGet, "/api/v1/logs", 400, 0, "INFO"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, _, before := env.logs.Ring.Query(logging.Query{})
			start := time.Now().Add(-tc.ttfb)
			sw := &statusWriter{ResponseWriter: httptest.NewRecorder(), start: start, status: tc.status}
			if tc.status != 0 {
				sw.firstAt = time.Now()
			}
			req := httptest.NewRequest(tc.method, tc.path, nil)
			env.srv.logRequest(sw, req)
			entries, _, _ := env.logs.Ring.Query(logging.Query{After: before, MinLevel: slog.LevelDebug})
			if tc.want == "" {
				if len(entries) != 0 {
					t.Fatalf("logged: %+v", entries)
				}
				return
			}
			if len(entries) != 1 || entries[0].Level != tc.want || entries[0].Attrs["path"] != tc.path {
				t.Fatalf("got %+v, want one %s line", entries, tc.want)
			}
			wantStatus := tc.status
			if wantStatus == 0 {
				wantStatus = 200
			}
			if entries[0].Attrs["status"] != jsonNumber(uint64(wantStatus)) {
				t.Fatalf("status attr %q", entries[0].Attrs["status"])
			}
		})
	}
}

func TestAPILogFileDownload(t *testing.T) {
	env := newLoggingEnv(t)
	client := setupAndLoginClient(t, env)
	var body []byte
	waitForCondition(t, 5*time.Second, "log file has content", func() bool {
		r, b := doJSON(t, client, http.MethodGet, env.ts.URL+"/api/v1/logs/file", nil, nil)
		if r.StatusCode != http.StatusOK {
			return false
		}
		if r.Header.Get("Content-Type") != "application/x-ndjson" ||
			r.Header.Get("Content-Disposition") != `attachment; filename="wardreel.log"` {
			t.Fatalf("headers: %v", r.Header)
		}
		body = b
		return len(b) > 0
	})
	first := strings.SplitN(string(body), "\n", 2)[0]
	var m map[string]any
	if err := json.Unmarshal([]byte(first), &m); err != nil {
		t.Fatalf("first line not JSON: %q", first)
	}
}

func TestAPILogFileDisabledAndUnavailable(t *testing.T) {
	env := newTestEnv(t, envOpts{probeFFmpeg: noFFmpeg})
	client := setupAndLoginClient(t, env)
	r, b := doJSON(t, client, http.MethodGet, env.ts.URL+"/api/v1/logs/file", nil, nil)
	if r.StatusCode != http.StatusNotFound {
		t.Fatalf("no logging: %d %s", r.StatusCode, b)
	}
	r, b = doJSON(t, client, http.MethodGet, env.ts.URL+"/api/v1/logs", nil, nil)
	if r.StatusCode != http.StatusNotFound {
		t.Fatalf("logs without logging: %d %s", r.StatusCode, b)
	}

	// A log directory under a regular file can never be created.
	blocker := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(blocker, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	env2 := newTestEnv(t, envOpts{probeFFmpeg: noFFmpeg, logDir: filepath.Join(blocker, "logs")})
	client2 := setupAndLoginClient(t, env2)
	r, b = doJSON(t, client2, http.MethodGet, env2.ts.URL+"/api/v1/logs/file", nil, nil)
	if r.StatusCode != http.StatusServiceUnavailable || env2.logs.FileError() == "" {
		t.Fatalf("unopenable file: %d %s (FileError %q)", r.StatusCode, b, env2.logs.FileError())
	}
	_, b = doJSON(t, client2, http.MethodGet, env2.ts.URL+"/api/v1/system", nil, nil)
	var sys systemResponse
	if err := json.Unmarshal(b, &sys); err != nil || sys.LogFileError == "" {
		t.Fatalf("system log_file_error: %s", b)
	}
}

func TestAPISystemLogLevel(t *testing.T) {
	env := newLoggingEnv(t)
	client := setupAndLoginClient(t, env)

	_, b := doJSON(t, client, http.MethodGet, env.ts.URL+"/api/v1/system", nil, nil)
	var sys systemResponse
	if err := json.Unmarshal(b, &sys); err != nil {
		t.Fatal(err)
	}
	if sys.LogLevel != "debug" || sys.LogFile != env.logs.FilePath() || sys.LogFileError != "" {
		t.Fatalf("system: %s", b)
	}

	r, b := doJSON(t, client, http.MethodPut, env.ts.URL+"/api/v1/system/settings", map[string]any{"log_level": "WARN"}, nil)
	if r.StatusCode != http.StatusOK {
		t.Fatalf("PUT warn = %d %s", r.StatusCode, b)
	}
	if err := json.Unmarshal(b, &sys); err != nil || sys.LogLevel != "warn" {
		t.Fatalf("response: %s", b)
	}
	if env.logs.Level.Level() != slog.LevelWarn {
		t.Fatalf("runtime level %v", env.logs.Level.Level())
	}
	cfg, err := env.st.GetSettings()
	if err != nil || cfg.LogLevel != "warn" {
		t.Fatalf("persisted %q %v", cfg.LogLevel, err)
	}
	// The very next Info record is filtered.
	_, _, before := env.logs.Ring.Query(logging.Query{})
	env.logs.Logger.Info("should be filtered")
	if e, _, _ := env.logs.Ring.Query(logging.Query{After: before, MinLevel: slog.LevelDebug}); len(e) != 0 {
		t.Fatalf("info logged at warn level: %+v", e)
	}

	for _, bad := range []any{"trace", "", 3} {
		r, b := doJSON(t, client, http.MethodPut, env.ts.URL+"/api/v1/system/settings", map[string]any{"log_level": bad}, nil)
		if r.StatusCode != http.StatusBadRequest {
			t.Fatalf("PUT log_level %v = %d %s", bad, r.StatusCode, b)
		}
	}
	if cfg, _ := env.st.GetSettings(); cfg.LogLevel != "warn" || env.logs.Level.Level() != slog.LevelWarn {
		t.Fatalf("bad PUT changed the level: %q", cfg.LogLevel)
	}
}

func TestAPISystemLogLevelChangeIsLogged(t *testing.T) {
	env := newLoggingEnv(t)
	client := setupAndLoginClient(t, env)
	r, b := doJSON(t, client, http.MethodPut, env.ts.URL+"/api/v1/system/settings", map[string]any{"log_level": "info"}, nil)
	if r.StatusCode != http.StatusOK {
		t.Fatalf("PUT = %d %s", r.StatusCode, b)
	}
	got := getLogs(t, client, env, "?level=info&component=api")
	for _, e := range got.Entries {
		if e.Msg == "log level changed" && e.Attrs["from"] == "debug" && e.Attrs["to"] == "info" && hex16.MatchString(e.RequestID) {
			return
		}
	}
	t.Fatalf("no change line: %+v", got.Entries)
}

func TestAPISystemLogLevelWithoutLogging(t *testing.T) {
	env := newTestEnv(t, envOpts{probeFFmpeg: noFFmpeg})
	client := setupAndLoginClient(t, env)
	r, b := doJSON(t, client, http.MethodPut, env.ts.URL+"/api/v1/system/settings", map[string]any{"log_level": "debug"}, nil)
	if r.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("PUT = %d %s", r.StatusCode, b)
	}
}

func jsonNumber(n uint64) string {
	b, _ := json.Marshal(n)
	return string(b)
}
````

- [ ] **Step 2: Run them and see them fail**

```bash
go vet ./internal/api/
```

Expected: FAIL. First error lines (from the plan dry run):

```text
# github.com/ckir/wardreel/internal/api
# [github.com/ckir/wardreel/internal/api]
vet.exe: internal\api\logs_test.go:32:77: undefined: logsResponse
```

- [ ] **Step 3: Implement**

In `internal/api/server.go`, replace:

````go

	"github.com/ckir/wardreel/internal/auth"
	"github.com/ckir/wardreel/internal/live"
	"github.com/ckir/wardreel/internal/manager"
	"github.com/ckir/wardreel/internal/segment"
	"github.com/ckir/wardreel/internal/store"
````

with:

````go

	"github.com/ckir/wardreel/internal/auth"
	"github.com/ckir/wardreel/internal/live"
	"github.com/ckir/wardreel/internal/logging"
	"github.com/ckir/wardreel/internal/manager"
	"github.com/ckir/wardreel/internal/segment"
	"github.com/ckir/wardreel/internal/store"
````

In `internal/api/server.go`, replace:

````go

// Options configures an HTTP API Server.
type Options struct {
	Store           *store.Store
	Auth            *auth.Service
	Manager         *manager.Manager
	Live            *live.Service
	UI              http.Handler
	Log             *slog.Logger
	Version         string
	FreeSpace       segment.FreeSpace
	SSEHeartbeat    time.Duration
````

with:

````go

// Options configures an HTTP API Server.
type Options struct {
	Store   *store.Store
	Auth    *auth.Service
	Manager *manager.Manager
	Live    *live.Service
	UI      http.Handler
	Log     *slog.Logger
	// Logging serves the log endpoints and the runtime log level. Optional:
	// when nil those endpoints answer 404 and log_level cannot be changed.
	Logging         *logging.Logging
	Version         string
	FreeSpace       segment.FreeSpace
	SSEHeartbeat    time.Duration
````

In `internal/api/server.go`, replace:

````go
	live            *live.Service
	ui              http.Handler
	log             *slog.Logger
	version         string
	freeSpace       segment.FreeSpace
	sseHeartbeat    time.Duration
````

with:

````go
	live            *live.Service
	ui              http.Handler
	log             *slog.Logger
	logs            *logging.Logging
	slowTTFB        time.Duration
	version         string
	freeSpace       segment.FreeSpace
	sseHeartbeat    time.Duration
````

In `internal/api/server.go`, replace:

````go
	if log == nil {
		log = slog.Default()
	}
	freeSpace := opts.FreeSpace
	if freeSpace == nil {
		freeSpace = segment.DiskFree
````

with:

````go
	if log == nil {
		log = slog.Default()
	}
	log = log.With(logging.KeyComponent, "api")
	freeSpace := opts.FreeSpace
	if freeSpace == nil {
		freeSpace = segment.DiskFree
````

In `internal/api/server.go`, replace:

````go
		live:            opts.Live,
		ui:              opts.UI,
		log:             log,
		version:         opts.Version,
		freeSpace:       freeSpace,
		sseHeartbeat:    sseHeartbeat,
````

with:

````go
		live:            opts.Live,
		ui:              opts.UI,
		log:             log,
		logs:            opts.Logging,
		slowTTFB:        defaultSlowTTFB,
		version:         opts.Version,
		freeSpace:       freeSpace,
		sseHeartbeat:    sseHeartbeat,
````

In `internal/api/server.go`, replace:

````go

	s.mux.HandleFunc("GET /api/v1/events/stream", s.handleEventsStream)

	s.mux.HandleFunc("/api", s.handleAPINotFound)
	s.mux.HandleFunc("/api/", s.handleAPINotFound)
}

// ServeHTTP enforces Origin CSRF checks, session authentication on protected
// API routes, and delegates non-API paths to the UI handler.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	cleanPath := path.Clean("/" + r.URL.Path)
	if isAPIPath(r.URL.Path) || isAPIPath(cleanPath) {
		if !auth.CheckOrigin(r) {
````

with:

````go

	s.mux.HandleFunc("GET /api/v1/events/stream", s.handleEventsStream)

	s.mux.HandleFunc("GET "+logsPath, s.handleGetLogs)
	s.mux.HandleFunc("GET "+logsPath+"/file", s.handleGetLogFile)

	s.mux.HandleFunc("/api", s.handleAPINotFound)
	s.mux.HandleFunc("/api/", s.handleAPINotFound)
}

// ServeHTTP gives every request an id (X-Request-Id header and request
// context), serves it, then writes the access-log line.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	id := newRequestID()
	w.Header().Set("X-Request-Id", id)
	r = r.WithContext(logging.WithRequestID(r.Context(), id))
	sw := &statusWriter{ResponseWriter: w, start: time.Now()}
	s.serve(sw, r)
	s.logRequest(sw, r)
}

// serve enforces Origin CSRF checks, session authentication on protected
// API routes, and delegates non-API paths to the UI handler.
func (s *Server) serve(w http.ResponseWriter, r *http.Request) {
	cleanPath := path.Clean("/" + r.URL.Path)
	if isAPIPath(r.URL.Path) || isAPIPath(cleanPath) {
		if !auth.CheckOrigin(r) {
````

In `internal/api/server.go`, replace:

````go
		if !isPublicAuthRoute(r.Method, r.URL.Path, cleanPath) {
			ok, err := s.auth.Authenticate(r)
			if err != nil {
				s.log.Error("session authentication failed", "err", err)
				writeError(w, http.StatusInternalServerError, "authentication error")
				return
			}
````

with:

````go
		if !isPublicAuthRoute(r.Method, r.URL.Path, cleanPath) {
			ok, err := s.auth.Authenticate(r)
			if err != nil {
				s.log.ErrorContext(r.Context(), "session authentication failed", "err", err)
				writeError(w, http.StatusInternalServerError, "authentication error")
				return
			}
````

Create `internal/api/logs.go`:

````go
package api

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"strconv"
	"time"

	"github.com/ckir/wardreel/internal/logging"
)

// defaultSlowTTFB is the time-to-first-byte above which a request is logged at
// Warn as slow. Measured to the first byte, so long-lived streams are not slow.
const defaultSlowTTFB = time.Second

const logsPath = "/api/v1/logs"

func newRequestID() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// statusWriter records the status, the bytes written and when the header went
// out. Unwrap lets http.ResponseController reach Flush and SetWriteDeadline on
// the writer underneath.
type statusWriter struct {
	http.ResponseWriter
	status  int
	bytes   int64
	start   time.Time
	firstAt time.Time
}

func (w *statusWriter) WriteHeader(code int) {
	if w.status == 0 {
		w.status = code
		w.firstAt = time.Now()
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusWriter) Write(p []byte) (int, error) {
	if w.status == 0 {
		w.WriteHeader(http.StatusOK)
	}
	n, err := w.ResponseWriter.Write(p)
	w.bytes += int64(n)
	return n, err
}

// ReadFrom keeps the underlying writer's sendfile path for http.ServeContent.
func (w *statusWriter) ReadFrom(src io.Reader) (int64, error) {
	if w.status == 0 {
		w.WriteHeader(http.StatusOK)
	}
	n, err := io.Copy(w.ResponseWriter, src)
	w.bytes += n
	return n, err
}

func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// logRequest writes the access-log line for one finished request.
func (s *Server) logRequest(w *statusWriter, r *http.Request) {
	status := w.status
	if status == 0 {
		status = http.StatusOK
	}
	end := time.Now()
	ttfb := end.Sub(w.start)
	if !w.firstAt.IsZero() {
		ttfb = w.firstAt.Sub(w.start)
	}
	level := slog.LevelDebug
	switch {
	case status >= 500:
		level = slog.LevelWarn
	case status >= 400:
		level = slog.LevelInfo
	case ttfb > s.slowTTFB:
		level = slog.LevelWarn
	}
	if level == slog.LevelDebug && r.Method == http.MethodGet && r.URL.Path == logsPath {
		return // a polling log viewer must not log itself
	}
	s.log.LogAttrs(r.Context(), level, "http request",
		slog.String("method", r.Method),
		slog.String("path", r.URL.Path),
		slog.Int("status", status),
		slog.Int64("bytes", w.bytes),
		slog.Int64("ttfb_ms", ttfb.Milliseconds()),
		slog.Int64("duration_ms", end.Sub(w.start).Milliseconds()),
	)
}

type logsResponse struct {
	Entries   []logging.Entry `json:"entries"`
	OldestSeq uint64          `json:"oldest_seq"`
	LastSeq   uint64          `json:"last_seq"`
	Dropped   droppedView     `json:"dropped"`
}

type droppedView struct {
	Stderr uint64 `json:"stderr"`
	File   uint64 `json:"file"`
}

func (s *Server) handleGetLogs(w http.ResponseWriter, r *http.Request) {
	if s.logs == nil {
		writeError(w, http.StatusNotFound, "logs unavailable")
		return
	}
	q := logging.Query{MinLevel: slog.LevelDebug}
	v := r.URL.Query()
	if raw := v.Get("after"); raw != "" {
		after, err := strconv.ParseUint(raw, 10, 64)
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid after")
			return
		}
		q.After = after
	}
	if raw := v.Get("level"); raw != "" {
		lvl, err := logging.ParseLevel(raw)
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid level")
			return
		}
		q.MinLevel = lvl
	}
	if raw := v.Get("limit"); raw != "" {
		limit, err := strconv.Atoi(raw)
		if err != nil || limit < 1 || limit > logging.MaxQueryLimit {
			writeError(w, http.StatusBadRequest, "invalid limit")
			return
		}
		q.Limit = limit
	}
	q.Camera = v.Get("camera")
	q.Component = v.Get("component")

	entries, oldest, last := s.logs.Ring.Query(q)
	stderr, file := s.logs.Dropped()
	writeJSON(w, http.StatusOK, logsResponse{
		Entries:   entries,
		OldestSeq: oldest,
		LastSeq:   last,
		Dropped:   droppedView{Stderr: stderr, File: file},
	})
}

func (s *Server) handleGetLogFile(w http.ResponseWriter, r *http.Request) {
	if s.logs == nil || s.logs.FilePath() == "" {
		writeError(w, http.StatusNotFound, "log file disabled")
		return
	}
	f, err := os.Open(s.logs.FilePath())
	if err != nil {
		msg := s.logs.FileError()
		if msg == "" {
			msg = err.Error()
		}
		if errors.Is(err, fs.ErrNotExist) {
			msg = "log file not created yet"
		}
		writeError(w, http.StatusServiceUnavailable, msg)
		return
	}
	defer f.Close()
	w.Header().Set("Content-Type", "application/x-ndjson")
	w.Header().Set("Content-Disposition", `attachment; filename="`+logging.FileName+`"`)
	w.Header().Set("Cache-Control", "no-store")
	_, _ = io.Copy(w, f)
}
````

In `internal/api/system.go`, replace:

````go
import (
	"context"
	"errors"
	"net/http"
	"path/filepath"
)

const ffmpegInstallHintText = "Install FFmpeg with H.264/H.265 decoders and ensure 'ffmpeg' is in PATH, or pass --ffmpeg <path> at startup."
````

with:

````go
import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"path/filepath"

	"github.com/ckir/wardreel/internal/logging"
)

const ffmpegInstallHintText = "Install FFmpeg with H.264/H.265 decoders and ensure 'ffmpeg' is in PATH, or pass --ffmpeg <path> at startup."
````

In `internal/api/system.go`, replace:

````go
	FFmpegError        string         `json:"ffmpeg_error"`
	FFmpegInstallHint  string         `json:"ffmpeg_install_hint,omitempty"`
	Version            string         `json:"version"`
}

type updateSystemSettingsRequest struct {
````

with:

````go
	FFmpegError        string         `json:"ffmpeg_error"`
	FFmpegInstallHint  string         `json:"ffmpeg_install_hint,omitempty"`
	Version            string         `json:"version"`
	LogLevel           string         `json:"log_level"`
	LogFile            string         `json:"log_file"`
	LogFileError       string         `json:"log_file_error"`
}

type updateSystemSettingsRequest struct {
````

In `internal/api/system.go`, replace:

````go
	MinFreeBytes  *int64  `json:"min_free_bytes"`
	SegmentLenSec *int    `json:"segment_len_sec"`
	SlotBytes     *int64  `json:"slot_bytes"`
}

func (s *Server) buildSystemResponse() (systemResponse, error) {
````

with:

````go
	MinFreeBytes  *int64  `json:"min_free_bytes"`
	SegmentLenSec *int    `json:"segment_len_sec"`
	SlotBytes     *int64  `json:"slot_bytes"`
	LogLevel      *string `json:"log_level"`
}

func (s *Server) buildSystemResponse() (systemResponse, error) {
````

In `internal/api/system.go`, replace:

````go
		installHint = ffmpegInstallHintText
	}

	return systemResponse{
		StorageDir:         cfg.StorageDir,
		MinFreeBytes:       cfg.MinFreeBytes,
````

with:

````go
		installHint = ffmpegInstallHintText
	}

	var logLevel, logFile, logFileErr string
	if s.logs != nil {
		logLevel = logging.LevelName(s.logs.Level.Level())
		logFile = s.logs.FilePath()
		logFileErr = s.logs.FileError()
	}

	return systemResponse{
		StorageDir:         cfg.StorageDir,
		MinFreeBytes:       cfg.MinFreeBytes,
````

In `internal/api/system.go`, replace:

````go
		FFmpegError:       st.FFmpegError,
		FFmpegInstallHint: installHint,
		Version:           s.version,
	}, nil
}

func (s *Server) handleGetSystem(w http.ResponseWriter, _ *http.Request) {
	resp, err := s.buildSystemResponse()
	if err != nil {
		s.log.Error("failed to read system status", "err", err)
		writeError(w, http.StatusInternalServerError, "failed to load system status")
		return
	}
````

with:

````go
		FFmpegError:       st.FFmpegError,
		FFmpegInstallHint: installHint,
		Version:           s.version,
		LogLevel:          logLevel,
		LogFile:           logFile,
		LogFileError:      logFileErr,
	}, nil
}

func (s *Server) handleGetSystem(w http.ResponseWriter, r *http.Request) {
	resp, err := s.buildSystemResponse()
	if err != nil {
		s.log.ErrorContext(r.Context(), "failed to read system status", "err", err)
		writeError(w, http.StatusInternalServerError, "failed to load system status")
		return
	}
````

In `internal/api/system.go`, replace:

````go
		return
	}

	cfg, err := s.store.GetSettings()
	if err != nil {
		s.log.Error("failed to read settings", "err", err)
		writeError(w, http.StatusInternalServerError, "failed to load settings")
		return
	}
````

with:

````go
		return
	}

	// Validate log_level before anything is written.
	var newLevel slog.Level
	if req.LogLevel != nil {
		if s.logs == nil {
			writeError(w, http.StatusServiceUnavailable, "logging unavailable")
			return
		}
		lvl, err := logging.ParseLevel(*req.LogLevel)
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid log_level")
			return
		}
		newLevel = lvl
	}
	onlyLogLevel := req.LogLevel != nil && req.StorageDir == nil && req.MinFreeBytes == nil &&
		req.SegmentLenSec == nil && req.SlotBytes == nil

	cfg, err := s.store.GetSettings()
	if err != nil {
		s.log.ErrorContext(r.Context(), "failed to read settings", "err", err)
		writeError(w, http.StatusInternalServerError, "failed to load settings")
		return
	}
````

In `internal/api/system.go`, replace:

````go
	needRestart := (storageDir != "" && (filepath.Clean(storageDir) != cfg.StorageDir || cfg.StorageMarker == "")) ||
		segmentLenSec != cfg.SegmentLenSec || slotBytes != cfg.SlotBytes

	if err := s.mgr.UpdateSettings(r.Context(), storageDir, minFreeBytes, segmentLenSec, slotBytes); err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			writeError(w, http.StatusRequestTimeout, "request canceled")
			return
		}
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	if needRestart && s.live != nil {
		s.live.DisconnectAll()
	}

	resp, err := s.buildSystemResponse()
	if err != nil {
		s.log.Error("failed to read updated system status", "err", err)
		writeError(w, http.StatusInternalServerError, "failed to load updated system status")
		return
	}
````

with:

````go
	needRestart := (storageDir != "" && (filepath.Clean(storageDir) != cfg.StorageDir || cfg.StorageMarker == "")) ||
		segmentLenSec != cfg.SegmentLenSec || slotBytes != cfg.SlotBytes

	if !onlyLogLevel {
		if err := s.mgr.UpdateSettings(r.Context(), storageDir, minFreeBytes, segmentLenSec, slotBytes); err != nil {
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				writeError(w, http.StatusRequestTimeout, "request canceled")
				return
			}
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		if needRestart && s.live != nil {
			s.live.DisconnectAll()
		}
	}

	if req.LogLevel != nil {
		name := logging.LevelName(newLevel)
		if err := s.store.SetLogLevel(name); err != nil {
			s.log.ErrorContext(r.Context(), "failed to save log level", "err", err)
			writeError(w, http.StatusInternalServerError, "failed to save log level")
			return
		}
		old := logging.LevelName(s.logs.Level.Level())
		s.logs.Level.Set(newLevel)
		s.log.InfoContext(r.Context(), "log level changed", "from", old, "to", name)
	}

	resp, err := s.buildSystemResponse()
	if err != nil {
		s.log.ErrorContext(r.Context(), "failed to read updated system status", "err", err)
		writeError(w, http.StatusInternalServerError, "failed to load updated system status")
		return
	}
````

In `internal/api/auth.go`, replace:

````go
func (s *Server) handleAuthStatus(w http.ResponseWriter, r *http.Request) {
	authenticated, err := s.auth.Authenticate(r)
	if err != nil {
		s.log.Error("auth status check failed", "err", err)
		writeError(w, http.StatusInternalServerError, "authentication error")
		return
	}
````

with:

````go
func (s *Server) handleAuthStatus(w http.ResponseWriter, r *http.Request) {
	authenticated, err := s.auth.Authenticate(r)
	if err != nil {
		s.log.ErrorContext(r.Context(), "auth status check failed", "err", err)
		writeError(w, http.StatusInternalServerError, "authentication error")
		return
	}
````

In `internal/api/auth.go`, replace:

````go

	token, err := s.auth.Setup(r.Context(), r, req.Code, req.Password)
	if err != nil {
		s.writeAuthError(w, err)
		return
	}
	s.auth.SetSessionCookie(w, token)
````

with:

````go

	token, err := s.auth.Setup(r.Context(), r, req.Code, req.Password)
	if err != nil {
		s.writeAuthError(w, r, err)
		return
	}
	s.auth.SetSessionCookie(w, token)
````

In `internal/api/auth.go`, replace:

````go

	token, err := s.auth.Login(r.Context(), r, req.Password)
	if err != nil {
		s.writeAuthError(w, err)
		return
	}
	s.auth.SetSessionCookie(w, token)
````

with:

````go

	token, err := s.auth.Login(r.Context(), r, req.Password)
	if err != nil {
		s.writeAuthError(w, r, err)
		return
	}
	s.auth.SetSessionCookie(w, token)
````

In `internal/api/auth.go`, replace:

````go

func (s *Server) handleAuthLogout(w http.ResponseWriter, r *http.Request) {
	if err := s.auth.Logout(r); err != nil {
		s.log.Error("logout failed", "err", err)
		writeError(w, http.StatusInternalServerError, "logout failed")
		return
	}
````

with:

````go

func (s *Server) handleAuthLogout(w http.ResponseWriter, r *http.Request) {
	if err := s.auth.Logout(r); err != nil {
		s.log.ErrorContext(r.Context(), "logout failed", "err", err)
		writeError(w, http.StatusInternalServerError, "logout failed")
		return
	}
````

In `internal/api/auth.go`, replace:

````go
	writeJSON(w, http.StatusOK, okResponse{OK: true})
}

func (s *Server) writeAuthError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, auth.ErrRateLimited):
		w.Header().Set("Retry-After", "60")
````

with:

````go
	writeJSON(w, http.StatusOK, okResponse{OK: true})
}

func (s *Server) writeAuthError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, auth.ErrRateLimited):
		w.Header().Set("Retry-After", "60")
````

In `internal/api/auth.go`, replace:

````go
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		writeError(w, http.StatusRequestTimeout, "request canceled")
	default:
		s.log.Error("auth operation failed", "err", err)
		writeError(w, http.StatusInternalServerError, "internal error")
	}
}
````

with:

````go
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		writeError(w, http.StatusRequestTimeout, "request canceled")
	default:
		s.log.ErrorContext(r.Context(), "auth operation failed", "err", err)
		writeError(w, http.StatusInternalServerError, "internal error")
	}
}
````

In `internal/api/cameras.go`, replace:

````go
		return
	}
	cams, streamMap, err := s.store.ListCameras(includeRemoved)
	if err != nil {
		s.log.Error("list cameras failed", "err", err)
		writeError(w, http.StatusInternalServerError, "failed to list cameras")
		return
	}
	mgrStatus, err := s.mgr.Status()
	if err != nil {
		s.log.Error("manager status failed", "err", err)
		writeError(w, http.StatusInternalServerError, "failed to read camera status")
		return
	}

````

with:

````go
		return
	}
	cams, streamMap, err := s.store.ListCameras(includeRemoved)
	if err != nil {
		s.log.ErrorContext(r.Context(), "list cameras failed", "err", err)
		writeError(w, http.StatusInternalServerError, "failed to list cameras")
		return
	}
	mgrStatus, err := s.mgr.Status()
	if err != nil {
		s.log.ErrorContext(r.Context(), "manager status failed", "err", err)
		writeError(w, http.StatusInternalServerError, "failed to read camera status")
		return
	}

````

In `internal/api/cameras.go`, replace:

````go
	if _, _, err := s.store.GetCamera(cam.ID); err == nil {
		writeError(w, http.StatusConflict, "camera already exists")
		return
	} else if !errors.Is(err, store.ErrNotFound) {
		s.log.Error("lookup camera failed", "camera", cam.ID, "err", err)
		writeError(w, http.StatusInternalServerError, "failed to check camera")
		return
	}

````

with:

````go
	if _, _, err := s.store.GetCamera(cam.ID); err == nil {
		writeError(w, http.StatusConflict, "camera already exists")
		return
	} else if !errors.Is(err, store.ErrNotFound) {
		s.log.ErrorContext(r.Context(), "lookup camera failed", "camera", cam.ID, "err", err)
		writeError(w, http.StatusInternalServerError, "failed to check camera")
		return
	}

````

In `internal/api/cameras.go`, replace:

````go
	}

	mgrStatus, err := s.mgr.Status()
	if err != nil {
		s.log.Error("manager status failed", "err", err)
		writeError(w, http.StatusInternalServerError, "failed to read camera status")
		return
	}
	writeJSON(w, http.StatusOK, toCameraView(cam, streams, cameraStatusFrom(mgrStatus, id)))
````

with:

````go
	}

	mgrStatus, err := s.mgr.Status()
	if err != nil {
		s.log.ErrorContext(r.Context(), "manager status failed", "err", err)
		writeError(w, http.StatusInternalServerError, "failed to read camera status")
		return
	}
	writeJSON(w, http.StatusOK, toCameraView(cam, streams, cameraStatusFrom(mgrStatus, id)))
````

In `internal/api/cameras.go`, replace:

````go
			writeError(w, http.StatusRequestTimeout, "request canceled")
		case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
			writeError(w, http.StatusGatewayTimeout, "remove camera timed out")
		default:
			s.log.Error("remove camera failed", "camera", id, "err", err)
			writeError(w, http.StatusInternalServerError, "failed to remove camera")
		}
		return
	}
````

with:

````go
			writeError(w, http.StatusRequestTimeout, "request canceled")
		case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
			writeError(w, http.StatusGatewayTimeout, "remove camera timed out")
		default:
			s.log.ErrorContext(r.Context(), "remove camera failed", "camera", id, "err", err)
			writeError(w, http.StatusInternalServerError, "failed to remove camera")
		}
		return
	}
````

In `internal/api/cameras.go`, replace:

````go
	}

	zones, err := s.store.ListZones(id)
	if err != nil {
		s.log.Error("list zones failed", "camera", id, "err", err)
		writeError(w, http.StatusInternalServerError, "failed to list zones")
		return
	}
	writeJSON(w, http.StatusOK, toZoneViews(zones))
````

with:

````go
	}

	zones, err := s.store.ListZones(id)
	if err != nil {
		s.log.ErrorContext(r.Context(), "list zones failed", "camera", id, "err", err)
		writeError(w, http.StatusInternalServerError, "failed to list zones")
		return
	}
	writeJSON(w, http.StatusOK, toZoneViews(zones))
````

In `internal/api/cameras.go`, replace:

````go
	}

	saved, err := s.store.ListZones(id)
	if err != nil {
		s.log.Error("list saved zones failed", "camera", id, "err", err)
		writeError(w, http.StatusInternalServerError, "failed to load updated zones")
		return
	}
	writeJSON(w, http.StatusOK, toZoneViews(saved))
````

with:

````go
	}

	saved, err := s.store.ListZones(id)
	if err != nil {
		s.log.ErrorContext(r.Context(), "list saved zones failed", "camera", id, "err", err)
		writeError(w, http.StatusInternalServerError, "failed to load updated zones")
		return
	}
	writeJSON(w, http.StatusOK, toZoneViews(saved))
````

In `internal/api/cameras.go`, replace:

````go
			writeError(w, http.StatusServiceUnavailable, err.Error())
		case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
			writeError(w, http.StatusRequestTimeout, "live offer canceled")
		default:
			s.log.Error("live offer failed", "camera", id, "err", err)
			writeError(w, http.StatusInternalServerError, "live offer failed")
		}
		return
	}
````

with:

````go
			writeError(w, http.StatusServiceUnavailable, err.Error())
		case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
			writeError(w, http.StatusRequestTimeout, "live offer canceled")
		default:
			s.log.ErrorContext(r.Context(), "live offer failed", "camera", id, "err", err)
			writeError(w, http.StatusInternalServerError, "live offer failed")
		}
		return
	}
````

In `internal/api/playback.go`, replace:

````go
		return
	}
	if err != nil {
		s.log.Error("lookup camera failed", "camera", id, "err", err)
		writeError(w, http.StatusInternalServerError, "failed to load camera")
		return
	}
````

with:

````go
		return
	}
	if err != nil {
		s.log.ErrorContext(r.Context(), "lookup camera failed", "camera", id, "err", err)
		writeError(w, http.StatusInternalServerError, "failed to load camera")
		return
	}
````

In `internal/api/playback.go`, replace:

````go

	segs, err := s.store.ListSegmentsForRange(id, from, to, false)
	if err != nil {
		s.log.Error("list timeline segments failed", "camera", id, "err", err)
		writeError(w, http.StatusInternalServerError, "failed to load timeline segments")
		return
	}

	events, err := s.store.ListEventsForRange(id, from, to)
	if err != nil {
		s.log.Error("list timeline events failed", "camera", id, "err", err)
		writeError(w, http.StatusInternalServerError, "failed to load timeline events")
		return
	}
````

with:

````go

	segs, err := s.store.ListSegmentsForRange(id, from, to, false)
	if err != nil {
		s.log.ErrorContext(r.Context(), "list timeline segments failed", "camera", id, "err", err)
		writeError(w, http.StatusInternalServerError, "failed to load timeline segments")
		return
	}

	events, err := s.store.ListEventsForRange(id, from, to)
	if err != nil {
		s.log.ErrorContext(r.Context(), "list timeline events failed", "camera", id, "err", err)
		writeError(w, http.StatusInternalServerError, "failed to load timeline events")
		return
	}
````

In `internal/api/playback.go`, replace:

````go
		return
	}
	if err != nil {
		s.log.Error("lookup segment failed", "segment_id", segID, "err", err)
		writeError(w, http.StatusInternalServerError, "failed to load segment")
		return
	}
````

with:

````go
		return
	}
	if err != nil {
		s.log.ErrorContext(r.Context(), "lookup segment failed", "segment_id", segID, "err", err)
		writeError(w, http.StatusInternalServerError, "failed to load segment")
		return
	}
````

In `internal/api/playback.go`, replace:

````go
				writeError(w, http.StatusServiceUnavailable, "segment is busy")
				return
			}
			s.log.Error("acquire serve lease failed", "segment_id", segID, "err", err)
			writeError(w, http.StatusInternalServerError, "failed to serve segment")
			return
		}
````

with:

````go
				writeError(w, http.StatusServiceUnavailable, "segment is busy")
				return
			}
			s.log.ErrorContext(r.Context(), "acquire serve lease failed", "segment_id", segID, "err", err)
			writeError(w, http.StatusInternalServerError, "failed to serve segment")
			return
		}
````

In `internal/api/playback.go`, replace:

````go
		return
	}
	if err != nil {
		s.log.Error("re-fetch segment failed", "segment_id", segID, "err", err)
		writeError(w, http.StatusInternalServerError, "failed to load segment")
		return
	}
````

with:

````go
		return
	}
	if err != nil {
		s.log.ErrorContext(r.Context(), "re-fetch segment failed", "segment_id", segID, "err", err)
		writeError(w, http.StatusInternalServerError, "failed to load segment")
		return
	}
````

In `internal/api/playback.go`, replace:

````go
				return
			}
		}
		s.log.Error("open segment failed", "segment_id", segID, "err", err)
		writeError(w, http.StatusInternalServerError, "failed to open segment")
		return
	}
````

with:

````go
				return
			}
		}
		s.log.ErrorContext(r.Context(), "open segment failed", "segment_id", segID, "err", err)
		writeError(w, http.StatusInternalServerError, "failed to open segment")
		return
	}
````

In `internal/api/playback.go`, replace:

````go

	fi, err := f.Stat()
	if err != nil {
		s.log.Error("stat segment failed", "segment_id", segID, "err", err)
		writeError(w, http.StatusInternalServerError, "failed to stat segment")
		return
	}
````

with:

````go

	fi, err := f.Stat()
	if err != nil {
		s.log.ErrorContext(r.Context(), "stat segment failed", "segment_id", segID, "err", err)
		writeError(w, http.StatusInternalServerError, "failed to stat segment")
		return
	}
````

In `internal/api/sse.go`, replace:

````go

	initial, err := s.mgr.Status()
	if err != nil {
		s.log.Error("sse initial status failed", "err", err)
		writeError(w, http.StatusInternalServerError, "failed to load status")
		return
	}
````

with:

````go

	initial, err := s.mgr.Status()
	if err != nil {
		s.log.ErrorContext(r.Context(), "sse initial status failed", "err", err)
		writeError(w, http.StatusInternalServerError, "failed to load status")
		return
	}
````

- [ ] **Step 4: Run the tests and see them pass**

```bash
go test -race -count=1 ./internal/api/
```

Expected: PASS (`ok` for every package, exit code 0).

- [ ] **Step 5: Commit**

```bash
gofmt -l . && go vet ./...
git add internal/api/api_test.go internal/api/logs_test.go internal/api/server.go internal/api/logs.go internal/api/system.go internal/api/auth.go internal/api/cameras.go internal/api/playback.go internal/api/sse.go
git commit -m "Add request ids, access log, log endpoints and runtime log level to the API"
```

`gofmt -l .` must print nothing.

---

### Task 9: serve: flags, level precedence, wiring

`--log-format text|json` and `--log-level`; an explicit flag beats the saved level, which beats `info`. `serve` runs at no stricter than Info until it has logged `wardreel listening`, then applies the resolved level, so a saved `error` level cannot hide the listen address. The startup line uses `log_level=` because `level` is slog's built-in key. Spec sections 5 and 9.

**Files:**
- Create: `cmd/wardreel/logging_test.go`
- Modify: `cmd/wardreel/main.go`

- [ ] **Step 1: Write the tests** (already written; copy them exactly)

Create `cmd/wardreel/logging_test.go`:

````go
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ckir/wardreel/internal/store"
)

func TestResolveLogLevel(t *testing.T) {
	cases := []struct {
		flagSet   bool
		flagLevel slog.Level
		saved     string
		want      slog.Level
		source    string
	}{
		{true, slog.LevelDebug, "error", slog.LevelDebug, "flag"},
		{false, slog.LevelInfo, "error", slog.LevelError, "settings"},
		{false, slog.LevelInfo, "", slog.LevelInfo, "default"},
		{false, slog.LevelInfo, "bogus", slog.LevelInfo, "default"},
	}
	for _, tc := range cases {
		got, src := resolveLogLevel(tc.flagSet, tc.flagLevel, tc.saved)
		if got != tc.want || src != tc.source {
			t.Errorf("resolveLogLevel(%v, %v, %q) = %v, %q; want %v, %q",
				tc.flagSet, tc.flagLevel, tc.saved, got, src, tc.want, tc.source)
		}
	}
}

func TestServeRejectsInvalidLogFlags(t *testing.T) {
	for _, args := range [][]string{
		{"serve", "--data", t.TempDir(), "--log-format", "xml"},
		{"serve", "--data", t.TempDir(), "--log-level", "trace"},
	} {
		var stderr bytes.Buffer
		if code := run(context.Background(), args, &stderr); code != 2 {
			t.Errorf("%v: exit %d, want 2; stderr: %s", args, code, stderr.String())
		}
		if !strings.Contains(stderr.String(), "usage:") {
			t.Errorf("%v: no usage text", args)
		}
	}
}

// waitForLine polls stderr until it contains sub.
func waitForLine(t *testing.T, stderr *syncBuffer, exitCh <-chan int, sub string) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case code := <-exitCh:
			t.Fatalf("serve exited with %d; stderr:\n%s", code, stderr.String())
		default:
		}
		if strings.Contains(stderr.String(), sub) {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %q; stderr:\n%s", sub, stderr.String())
}

func TestServeJSONLogsAndLogFile(t *testing.T) {
	dataDir := filepath.Join(t.TempDir(), "data")
	cancel, exitCh, stderr := startServe(t, []string{"serve", "--data", dataDir, "--listen", "127.0.0.1:0",
		"--log-format", "json", "--log-level", "debug"})
	waitForLine(t, stderr, exitCh, `"msg":"wardreel listening"`)
	stopServeAndWait(t, cancel, exitCh, stderr)

	for _, ln := range strings.Split(strings.TrimSpace(stderr.String()), "\n") {
		if strings.HasPrefix(ln, "First-run setup required") {
			continue // printed directly, not a log record
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(ln), &m); err != nil {
			t.Fatalf("stderr line not JSON: %q", ln)
		}
		if _, ok := m["component"]; !ok {
			t.Fatalf("stderr line without component: %q", ln)
		}
	}

	file, err := os.ReadFile(filepath.Join(dataDir, "logs", "wardreel.log"))
	if err != nil {
		t.Fatal(err)
	}
	var started map[string]any
	for _, ln := range strings.Split(strings.TrimSpace(string(file)), "\n") {
		var m map[string]any
		if err := json.Unmarshal([]byte(ln), &m); err != nil {
			t.Fatalf("file line not JSON: %q", ln)
		}
		if strings.Count(ln, `"level":`) != 1 || strings.Count(ln, `"msg":`) != 1 {
			t.Fatalf("duplicate built-in key: %q", ln)
		}
		if m["msg"] == "logging started" {
			started = m
		}
	}
	if started == nil || started["log_level"] != "debug" || started["level"] != "INFO" || started["level_source"] != "flag" ||
		started["format"] != "json" || started["component"] != "main" {
		t.Fatalf("logging started line: %v", started)
	}
}

func TestServeUsesSavedLevelButKeepsStartupLines(t *testing.T) {
	dataDir := filepath.Join(t.TempDir(), "data")
	st, err := store.Open(filepath.Join(dataDir, "wardreel.db"))
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SetLogLevel("error"); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}

	cancel, exitCh, stderr := startServe(t, []string{"serve", "--data", dataDir, "--listen", "127.0.0.1:0"})
	addr, _ := waitForServeReady(t, stderr, exitCh)
	if addr == "" {
		t.Fatal("no listen address")
	}
	out := stderr.String()
	if !strings.Contains(out, "log_level=error") || !strings.Contains(out, "level_source=settings") {
		t.Fatalf("startup line: %s", out)
	}
	stopServeAndWait(t, cancel, exitCh, stderr)
}
````

- [ ] **Step 2: Run them and see them fail**

```bash
go vet ./cmd/wardreel/
```

Expected: FAIL. First error lines (from the plan dry run):

```text
# github.com/ckir/wardreel/cmd/wardreel
# [github.com/ckir/wardreel/cmd/wardreel]
vet.exe: cmd\wardreel\logging_test.go:31:15: undefined: resolveLogLevel
```

- [ ] **Step 3: Implement**

In `cmd/wardreel/main.go`, replace:

````go
	"github.com/ckir/wardreel/internal/auth"
	"github.com/ckir/wardreel/internal/live"
	"github.com/ckir/wardreel/internal/lock"
	"github.com/ckir/wardreel/internal/manager"
	"github.com/ckir/wardreel/internal/recovery"
	"github.com/ckir/wardreel/internal/segment"
````

with:

````go
	"github.com/ckir/wardreel/internal/auth"
	"github.com/ckir/wardreel/internal/live"
	"github.com/ckir/wardreel/internal/lock"
	"github.com/ckir/wardreel/internal/logging"
	"github.com/ckir/wardreel/internal/manager"
	"github.com/ckir/wardreel/internal/recovery"
	"github.com/ckir/wardreel/internal/segment"
````

In `cmd/wardreel/main.go`, replace:

````go
)

const usage = `usage: wardreel [serve] --data <folder> [--listen <addr>] [--ffmpeg <path>]
       wardreel reindex --data <folder> [--new-database --storage <folder>]
       wardreel reset-admin --data <folder>
       wardreel version
````

with:

````go
)

const usage = `usage: wardreel [serve] --data <folder> [--listen <addr>] [--ffmpeg <path>]
                       [--log-format text|json] [--log-level debug|info|warn|error]
       wardreel reindex --data <folder> [--new-database --storage <folder>]
       wardreel reset-admin --data <folder>
       wardreel version
````

In `cmd/wardreel/main.go`, replace:

````go
    --data <folder>     data folder for wardreel.db and lock file (required)
    --listen <addr>     HTTP listen address (default "0.0.0.0:8710")
    --ffmpeg <path>     path to ffmpeg executable (optional)

  reindex      Rebuilds the segment index from recordings on disc.
    --data <folder>     data folder containing wardreel.db (required)
````

with:

````go
    --data <folder>     data folder for wardreel.db and lock file (required)
    --listen <addr>     HTTP listen address (default "0.0.0.0:8710")
    --ffmpeg <path>     path to ffmpeg executable (optional)
    --log-format <f>    stderr log format: text or json (default "text");
                        <data>/logs/wardreel.log is always JSON
    --log-level <l>     debug, info, warn or error; overrides the level saved
                        from the web UI (default: the saved level, else info)

  reindex      Rebuilds the segment index from recordings on disc.
    --data <folder>     data folder containing wardreel.db (required)
````

In `cmd/wardreel/main.go`, replace:

````go
	data := fs.String("data", "", "")
	listen := fs.String("listen", "0.0.0.0:8710", "")
	ffmpeg := fs.String("ffmpeg", "", "")
	if err := fs.Parse(args); err != nil {
		return 2
	}
````

with:

````go
	data := fs.String("data", "", "")
	listen := fs.String("listen", "0.0.0.0:8710", "")
	ffmpeg := fs.String("ffmpeg", "", "")
	logFormatFlag := fs.String("log-format", "text", "")
	logLevelFlag := fs.String("log-level", "info", "")
	if err := fs.Parse(args); err != nil {
		return 2
	}
````

In `cmd/wardreel/main.go`, replace:

````go
		fmt.Fprint(stderr, usage)
		return 2
	}

	out := &syncWriter{w: stderr}

````

with:

````go
		fmt.Fprint(stderr, usage)
		return 2
	}
	logFormat, err := logging.ParseFormat(*logFormatFlag)
	if err != nil {
		fmt.Fprintln(stderr, "wardreel:", err)
		fmt.Fprint(stderr, usage)
		return 2
	}
	flagLevel, err := logging.ParseLevel(*logLevelFlag)
	if err != nil {
		fmt.Fprintln(stderr, "wardreel:", err)
		fmt.Fprint(stderr, usage)
		return 2
	}
	levelFlagSet := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "log-level" {
			levelFlagSet = true
		}
	})

	out := &syncWriter{w: stderr}

````

In `cmd/wardreel/main.go`, replace:

````go
		return 1
	}

	log := slog.New(slog.NewTextHandler(out, nil))
	mgr, err := manager.New(manager.Options{
		Store:      st,
		Log:        log,
		DataDir:    *data,
		FFmpegPath: *ffmpeg,
	})
````

with:

````go
		return 1
	}

	settings, err := st.GetSettings()
	if err != nil {
		fmt.Fprintln(out, "wardreel:", err)
		return 1
	}
	level, levelSource := resolveLogLevel(levelFlagSet, flagLevel, settings.LogLevel)
	// Startup lines are Info; run at no stricter than Info until listening.
	secrets := &store.SecretRegistry{}
	logs, err := logging.New(logging.Config{
		Format: logFormat,
		Level:  min(level, slog.LevelInfo),
		Dir:    filepath.Join(*data, "logs"),
		Stderr: out,
		Redact: func(h slog.Handler) slog.Handler {
			return store.NewRedactHandler(h, secrets)
		},
	})
	if err != nil {
		fmt.Fprintln(out, "wardreel:", err)
		return 1
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = logs.Close(ctx)
	}()
	log := logs.Logger.With(logging.KeyComponent, "main")
	log.Info("logging started",
		"log_level", logging.LevelName(level),
		"level_source", levelSource,
		"format", string(logFormat),
		"file", logs.FilePath(),
	)

	mgr, err := manager.New(manager.Options{
		Store:      st,
		Log:        logs.Logger,
		Secrets:    secrets,
		DataDir:    *data,
		FFmpegPath: *ffmpeg,
	})
````

In `cmd/wardreel/main.go`, replace:

````go

	liveSvc := live.NewService(live.Options{
		BufferLookup: mgr.MainBuffer,
		Log:          log,
	})
	mgr.SetOnCameraStopped(liveSvc.DisconnectCamera)

````

with:

````go

	liveSvc := live.NewService(live.Options{
		BufferLookup: mgr.MainBuffer,
		Log:          logs.Logger,
	})
	mgr.SetOnCameraStopped(liveSvc.DisconnectCamera)

````

In `cmd/wardreel/main.go`, replace:

````go
		Manager: mgr,
		Live:    liveSvc,
		UI:      webui.Handler(),
		Log:     log,
		Version: version,
	})
	if err != nil {
````

with:

````go
		Manager: mgr,
		Live:    liveSvc,
		UI:      webui.Handler(),
		Log:     logs.Logger,
		Logging: logs,
		Version: version,
	})
	if err != nil {
````

In `cmd/wardreel/main.go`, replace:

````go

	httpServer := &http.Server{
		Handler:           apiSrv,
		ErrorLog:          slog.NewLogLogger(log.Handler(), slog.LevelError),
		ReadHeaderTimeout: 10 * time.Second,
		WriteTimeout:      0,
	}
````

with:

````go

	httpServer := &http.Server{
		Handler:           apiSrv,
		ErrorLog:          slog.NewLogLogger(logs.Logger.With(logging.KeyComponent, "api").Handler(), slog.LevelError),
		ReadHeaderTimeout: 10 * time.Second,
		WriteTimeout:      0,
	}
````

In `cmd/wardreel/main.go`, replace:

````go
		fmt.Fprintf(out, "First-run setup required. One-time setup code: %s\n", code)
	}
	log.Info("wardreel listening", "addr", ln.Addr().String())

	serveErrCh := make(chan error, 1)
	go func() {
````

with:

````go
		fmt.Fprintf(out, "First-run setup required. One-time setup code: %s\n", code)
	}
	log.Info("wardreel listening", "addr", ln.Addr().String())
	logs.Level.Set(level)

	serveErrCh := make(chan error, 1)
	go func() {
````

In `cmd/wardreel/main.go`, replace:

````go
		return 1
	}
	return 0
}

func runReindex(ctx context.Context, args []string, stderr io.Writer) int {
````

with:

````go
		return 1
	}
	return 0
}

// resolveLogLevel picks the startup level: an explicit --log-level, else the
// level saved from the web UI, else the flag default (info).
func resolveLogLevel(flagSet bool, flagLevel slog.Level, saved string) (slog.Level, string) {
	if flagSet {
		return flagLevel, "flag"
	}
	if saved != "" {
		if lvl, err := logging.ParseLevel(saved); err == nil {
			return lvl, "settings"
		}
	}
	return flagLevel, "default"
}

func runReindex(ctx context.Context, args []string, stderr io.Writer) int {
````

- [ ] **Step 4: Run the tests and see them pass**

```bash
go test -race -count=1 ./cmd/wardreel/
```

Expected: PASS (`ok` for every package, exit code 0).

- [ ] **Step 5: Commit**

```bash
gofmt -l . && go vet ./...
git add cmd/wardreel/logging_test.go cmd/wardreel/main.go
git commit -m "Add log flags and wire structured logging into serve"
```

`gofmt -l .` must print nothing.

---

### Task 10: Web UI: Logs view and Logging card

A `/logs` route (new module `logs.js`) polling `/api/v1/logs` every 2 s with a cursor, filters by level/camera/component, a gap marker, pause, a 2000-row cap, text-only rendering and a download link. The System page gains a Logging card whose level select saves immediately. Spec section 8.

**Files:**
- Modify: `internal/webui/webui_test.go`
- Create: `internal/webui/static/logs.js`
- Modify: `internal/webui/static/app.js`
- Modify: `internal/webui/static/styles.css`

- [ ] **Step 1: Write the tests** (already written; copy them exactly)

In `internal/webui/webui_test.go`, replace:

````go
		{"/live.js", isJSMime, "application/javascript or text/javascript"},
		{"/timeline.js", isJSMime, "application/javascript or text/javascript"},
		{"/zones.js", isJSMime, "application/javascript or text/javascript"},
	}
	for _, asset := range assets {
		req := httptest.NewRequest(http.MethodGet, asset.path, nil)
````

with:

````go
		{"/live.js", isJSMime, "application/javascript or text/javascript"},
		{"/timeline.js", isJSMime, "application/javascript or text/javascript"},
		{"/zones.js", isJSMime, "application/javascript or text/javascript"},
		{"/logs.js", isJSMime, "application/javascript or text/javascript"},
	}
	for _, asset := range assets {
		req := httptest.NewRequest(http.MethodGet, asset.path, nil)
````

In `internal/webui/webui_test.go`, replace:

````go
	}

	// 3. Extensionless SPA routes fall back to index.html with 200 for GET and HEAD.
	spaRoutes := []string{"/live", "/cameras", "/cameras/cam1", "/zones/cam1", "/system"}
	for _, route := range spaRoutes {
		for _, method := range []string{http.MethodGet, http.MethodHead} {
			req := httptest.NewRequest(method, route, nil)
````

with:

````go
	}

	// 3. Extensionless SPA routes fall back to index.html with 200 for GET and HEAD.
	spaRoutes := []string{"/live", "/cameras", "/cameras/cam1", "/zones/cam1", "/system", "/logs"}
	for _, route := range spaRoutes {
		for _, method := range []string{http.MethodGet, http.MethodHead} {
			req := httptest.NewRequest(method, route, nil)
````

In `internal/webui/webui_test.go`, replace:

````go
	}
}

func isJSMime(ct string) bool {
	return strings.HasPrefix(ct, "application/javascript") ||
		strings.HasPrefix(ct, "text/javascript")
````

with:

````go
	}
}

// TestWebUILoggingAssets pins the logging UI to the API it calls.
func TestWebUILoggingAssets(t *testing.T) {
	read := func(name string) string {
		t.Helper()
		b, err := fs.ReadFile(staticFS, "static/"+name)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	logsJS := read("logs.js")
	for _, want := range []string{"export async function mountLogsView", "/api/v1/logs?", "/api/v1/logs/file", "oldest_seq", "last_seq"} {
		if !strings.Contains(logsJS, want) {
			t.Errorf("logs.js lacks %q", want)
		}
	}
	if strings.Contains(logsJS, "innerHTML") {
		t.Error("logs.js uses innerHTML; log text must be set as text")
	}
	appJS := read("app.js")
	for _, want := range []string{"import { mountLogsView } from '/logs.js'", "navLink('/logs', 'Logs')", "log_level: logLevelSel.value", "log_file_error"} {
		if !strings.Contains(appJS, want) {
			t.Errorf("app.js lacks %q", want)
		}
	}
}

func isJSMime(ct string) bool {
	return strings.HasPrefix(ct, "application/javascript") ||
		strings.HasPrefix(ct, "text/javascript")
````

- [ ] **Step 2: Run them and see them fail**

```bash
go test -count=1 ./internal/webui/
```

Expected: FAIL. First error lines (from the plan dry run):

```text
--- FAIL: TestWebUIEmbeddedAssetsAndRoutes (…s)
webui_test.go:62: GET /logs.js status = 404, want 200
--- FAIL: TestWebUILoggingAssets (…s)
webui_test.go:254: open static/logs.js: file does not exist
FAIL
FAIL	github.com/ckir/wardreel/internal/webui
```

- [ ] **Step 3: Implement**

Create `internal/webui/static/logs.js`:

````js
// Logs view: polls /api/v1/logs with a cursor and renders recent records.

const POLL_MS = 2000;
const MAX_ROWS = 2000;
const LEVELS = ['debug', 'info', 'warn', 'error'];
const COMPONENTS = ['main', 'manager', 'record', 'live', 'api', 'finalise', 'retention', 'recovery', 'framesource', 'logging'];

function levelClass(level) {
  switch (level) {
    case 'ERROR': return 'danger';
    case 'WARN': return 'warn';
    case 'DEBUG': return '';
    default: return 'ok';
  }
}

export async function mountLogsView(container, ctx) {
  const { el, clearEl, apiFetch } = ctx;
  let disposed = false;
  let paused = false;
  let after = 0;
  let timer = null;
  let pollSeq = 0;
  let rows = 0;

  const levelSel = el('select', {}, ...LEVELS.map((l) => el('option', { value: l, text: l })));
  levelSel.value = 'info';
  const cameraSel = el('select', {}, el('option', { value: '', text: 'All cameras' }));
  const componentSel = el('select', {},
    el('option', { value: '', text: 'All components' }),
    ...COMPONENTS.map((c) => el('option', { value: c, text: c })));
  const pauseBtn = el('button', { type: 'button', text: 'Pause' });
  const droppedBadge = el('span', { className: 'badge warn', style: 'display:none' });
  const fileLink = el('a', { href: '/api/v1/logs/file', download: 'wardreel.log', text: 'Download log file', style: 'display:none' });
  const errBox = el('div', { className: 'alert error', style: 'display:none' });
  const list = el('div', { className: 'log-list mono' });

  function resetList() {
    pollSeq++;
    after = 0;
    rows = 0;
    clearEl(list);
    poll();
  }

  function appendRow(node) {
    list.appendChild(node);
    rows++;
    while (rows > MAX_ROWS && list.firstChild) {
      list.removeChild(list.firstChild);
      rows--;
    }
  }

  function renderEntry(e) {
    const attrs = e.attrs ? Object.entries(e.attrs) : [];
    const detail = el('div', { className: 'log-attrs', style: 'display:none' },
      ...attrs.map(([k, v]) => el('div', {}, el('span', { className: 'muted', text: `${k}=` }), el('span', { text: v }))),
      e.request_id ? el('div', {}, el('span', { className: 'muted', text: 'request_id=' }), el('span', { text: e.request_id })) : null,
    );
    const row = el('div', {
      className: 'log-row',
      onclick: () => { detail.style.display = detail.style.display === 'none' ? '' : 'none'; },
    },
      el('span', { className: 'log-time muted', text: new Date(e.time).toLocaleTimeString() }),
      el('span', { className: `badge ${levelClass(e.level)}`, text: e.level }),
      el('span', { className: 'log-comp muted', text: e.component || '' }),
      el('span', { className: 'log-cam', text: e.camera || '' }),
      el('span', { className: 'log-msg', text: e.msg }),
    );
    const wrap = el('div', {}, row, attrs.length || e.request_id ? detail : null);
    appendRow(wrap);
  }

  async function poll() {
    clearTimeout(timer);
    if (disposed) return;
    const mySeq = pollSeq;
    if (!paused) {
      const params = new URLSearchParams({ after: String(after), level: levelSel.value, limit: '1000' });
      if (cameraSel.value) params.set('camera', cameraSel.value);
      if (componentSel.value) params.set('component', componentSel.value);
      try {
        const res = await apiFetch(`/api/v1/logs?${params}`);
        if (disposed || mySeq !== pollSeq) return;
        errBox.style.display = 'none';
        if (after > 0 && res.oldest_seq > after + 1) {
          appendRow(el('div', { className: 'log-gap muted', text: `… ${res.oldest_seq - after - 1} older lines no longer held …` }));
        }
        for (const e of res.entries) {
          renderEntry(e);
        }
        if (res.entries.length > 0) {
          after = res.entries[res.entries.length - 1].seq;
          list.scrollTop = list.scrollHeight;
        } else if (res.last_seq > after) {
          after = res.last_seq; // nothing matched; skip past it
        }
        const dropped = res.dropped.stderr + res.dropped.file;
        droppedBadge.style.display = dropped > 0 ? '' : 'none';
        droppedBadge.textContent = `${dropped} lines dropped`;
      } catch (err) {
        if (disposed || mySeq !== pollSeq) return;
        errBox.style.display = '';
        errBox.textContent = err.message;
      }
    }
    if (!disposed && mySeq === pollSeq) {
      timer = setTimeout(poll, POLL_MS);
    }
  }

  pauseBtn.addEventListener('click', () => {
    paused = !paused;
    pauseBtn.textContent = paused ? 'Resume' : 'Pause';
    if (!paused) poll();
  });
  for (const sel of [levelSel, cameraSel, componentSel]) {
    sel.addEventListener('change', resetList);
  }

  clearEl(container);
  container.appendChild(el('div', { className: 'page-header' },
    el('h1', { text: 'Logs' }),
    el('div', { className: 'action-row' }, droppedBadge, fileLink),
  ));
  container.appendChild(el('div', { className: 'card' },
    el('div', { className: 'form-row' },
      el('div', { className: 'field' }, el('label', { text: 'Minimum level' }), levelSel),
      el('div', { className: 'field' }, el('label', { text: 'Camera' }), cameraSel),
      el('div', { className: 'field' }, el('label', { text: 'Component' }), componentSel),
      el('div', { className: 'field' }, el('label', { text: ' ' }), pauseBtn),
    ),
    errBox,
    list,
  ));

  try {
    const [cams, sys] = await Promise.all([
      apiFetch('/api/v1/cameras?include_removed=true'),
      apiFetch('/api/v1/system'),
    ]);
    if (disposed) return () => {};
    for (const cam of cams) {
      cameraSel.appendChild(el('option', { value: cam.id, text: cam.name ? `${cam.name} (${cam.id})` : cam.id }));
    }
    fileLink.style.display = sys.log_file ? '' : 'none';
  } catch (err) {
    errBox.style.display = '';
    errBox.textContent = err.message;
  }

  poll();

  const cleanup = () => {
    disposed = true;
    clearTimeout(timer);
  };
  if (typeof ctx.onDispose === 'function') {
    ctx.onDispose(cleanup);
  }
  return cleanup;
}
````

In `internal/webui/static/app.js`, replace:

````js
import { mountLiveGrid } from '/live.js';
import { mountCameraView } from '/timeline.js';
import { mountZonesView } from '/zones.js';

const rootEl = document.getElementById('app');

````

with:

````js
import { mountLiveGrid } from '/live.js';
import { mountCameraView } from '/timeline.js';
import { mountZonesView } from '/zones.js';
import { mountLogsView } from '/logs.js';

const rootEl = document.getElementById('app');

````

In `internal/webui/static/app.js`, replace:

````js
    const isActive =
      (target === '/live' && (pathname === '/' || pathname === '/live')) ||
      (target === '/cameras' && (pathname === '/cameras' || pathname.startsWith('/cameras/') || pathname.startsWith('/zones/'))) ||
      (target === '/system' && pathname === '/system');
    a.classList.toggle('active', isActive);
  }
}
````

with:

````js
    const isActive =
      (target === '/live' && (pathname === '/' || pathname === '/live')) ||
      (target === '/cameras' && (pathname === '/cameras' || pathname.startsWith('/cameras/') || pathname.startsWith('/zones/'))) ||
      (target === '/system' && pathname === '/system') ||
      (target === '/logs' && pathname === '/logs');
    a.classList.toggle('active', isActive);
  }
}
````

In `internal/webui/static/app.js`, replace:

````js
    navLink('/live', 'Live'),
    navLink('/cameras', 'Cameras'),
    navLink('/system', 'System'),
  );

  sseBadgeEl = el('span', { className: 'badge', text: 'Events: Idle' });
````

with:

````js
    navLink('/live', 'Live'),
    navLink('/cameras', 'Cameras'),
    navLink('/system', 'System'),
    navLink('/logs', 'Logs'),
  );

  sseBadgeEl = el('span', { className: 'badge', text: 'Events: Idle' });
````

In `internal/webui/static/app.js`, replace:

````js
    cleanup = await mountZonesView(routeContainer, routeCtx, id);
  } else if (pathname === '/system') {
    cleanup = await mountSystemView(routeContainer, routeCtx);
  } else {
    cleanup = await mountLiveGrid(routeContainer, routeCtx);
  }
````

with:

````js
    cleanup = await mountZonesView(routeContainer, routeCtx, id);
  } else if (pathname === '/system') {
    cleanup = await mountSystemView(routeContainer, routeCtx);
  } else if (pathname === '/logs') {
    cleanup = await mountLogsView(routeContainer, routeCtx);
  } else {
    cleanup = await mountLiveGrid(routeContainer, routeCtx);
  }
````

In `internal/webui/static/app.js`, replace:

````js
    ffmpeg.ffmpegVerVal.textContent = (sysData.ffmpeg_info && sysData.ffmpeg_info.version) || 'n/a';
    ffmpeg.h264Val.textContent = dec.h264 ? 'Yes' : 'No';
    ffmpeg.h265Val.textContent = dec.h265 ? 'Yes' : 'No';
  }

  function populateSettingsForm() {
````

with:

````js
    ffmpeg.ffmpegVerVal.textContent = (sysData.ffmpeg_info && sysData.ffmpeg_info.version) || 'n/a';
    ffmpeg.h264Val.textContent = dec.h264 ? 'Yes' : 'No';
    ffmpeg.h265Val.textContent = dec.h265 ? 'Yes' : 'No';

    const { logging } = statusRefs;
    logging.levelSel.value = sysData.log_level || 'info';
    logging.levelSel.disabled = !sysData.log_level;
    logging.fileVal.textContent = sysData.log_file || '(disabled)';
    clearEl(logging.alertsBox);
    if (sysData.log_file_error) {
      logging.alertsBox.appendChild(el('div', { className: 'alert error', text: `Log file: ${sysData.log_file_error}` }));
    }
  }

  function populateSettingsForm() {
````

In `internal/webui/static/app.js`, replace:

````js
      ),
    );

    statusRefs = {
      storage: {
        badge: storageBadge,
        alertsBox: storageAlertsBox,
````

with:

````js
      ),
    );

    const logLevelSel = el('select', {},
      ...['debug', 'info', 'warn', 'error'].map((l) => el('option', { value: l, text: l })));
    logLevelSel.addEventListener('change', async () => {
      logLevelSel.disabled = true;
      try {
        sysData = await apiFetch('/api/v1/system/settings', {
          method: 'PUT',
          body: { log_level: logLevelSel.value },
        });
        showToast(`Log level set to ${sysData.log_level}.`, 'ok');
      } catch (err) {
        showToast(err.message, 'error');
      } finally {
        updateStatusCards();
      }
    });
    const logFileRow = kvRow('Log File');
    const loggingAlertsBox = el('div', {});
    const loggingCard = el('div', { className: 'card' },
      el('div', { className: 'page-header', style: 'margin-bottom:10px;' },
        el('h3', { style: 'margin:0', text: 'Logging' }),
        el('a', {
          href: '/logs',
          text: 'View logs',
          onclick: (e) => {
            e.preventDefault();
            appCtx.navigate('/logs');
          },
        }),
      ),
      loggingAlertsBox,
      el('div', { className: 'kv-list' },
        el('div', { className: 'kv-item' }, el('span', { className: 'muted', text: 'Log Level' }), logLevelSel),
        logFileRow.row,
      ),
    );

    statusRefs = {
      logging: {
        levelSel: logLevelSel,
        fileVal: logFileRow.valEl,
        alertsBox: loggingAlertsBox,
      },
      storage: {
        badge: storageBadge,
        alertsBox: storageAlertsBox,
````

In `internal/webui/static/app.js`, replace:

````js
      el('h1', { text: 'System' }),
      el('button', { type: 'button', text: 'Refresh', onclick: load }),
    ));
    container.appendChild(el('div', { className: 'sys-grid' }, storageCard, ffmpegCard));
    container.appendChild(el('div', { className: 'card' },
      el('h3', { style: 'margin-top:0', text: 'Storage & Segment Settings' }),
      settingsForm,
````

with:

````js
      el('h1', { text: 'System' }),
      el('button', { type: 'button', text: 'Refresh', onclick: load }),
    ));
    container.appendChild(el('div', { className: 'sys-grid' }, storageCard, ffmpegCard, loggingCard));
    container.appendChild(el('div', { className: 'card' },
      el('h3', { style: 'margin-top:0', text: 'Storage & Segment Settings' }),
      settingsForm,
````

In `internal/webui/static/styles.css`, replace:

````css
  border-bottom: 1px solid rgba(43, 52, 70, 0.5);
  padding-bottom: 4px;
}
````

with:

````css
  border-bottom: 1px solid rgba(43, 52, 70, 0.5);
  padding-bottom: 4px;
}

/* Logs view */
.log-list {
  max-height: 65vh;
  overflow-y: auto;
  font-size: 12px;
  border-top: 1px solid var(--border);
  margin-top: 10px;
}
.log-row {
  display: grid;
  grid-template-columns: 90px 64px 96px 110px 1fr;
  gap: 8px;
  align-items: baseline;
  padding: 3px 4px;
  border-bottom: 1px solid var(--border);
  cursor: pointer;
}
.log-row:hover {
  background: var(--surface-2);
}
.log-msg {
  word-break: break-word;
}
.log-attrs {
  padding: 4px 4px 6px 106px;
  background: var(--surface-2);
  word-break: break-all;
}
.log-gap {
  padding: 4px;
  text-align: center;
}
````

- [ ] **Step 4: Run the tests and see them pass**

```bash
go test -count=1 ./internal/webui/
```

Expected: PASS (`ok` for every package, exit code 0).

- [ ] **Step 5: Commit**

```bash
gofmt -l . && go vet ./...
git add internal/webui/webui_test.go internal/webui/static/logs.js internal/webui/static/app.js internal/webui/static/styles.css
git commit -m "Add web UI Logs view and System logging card"
```

`gofmt -l .` must print nothing.

---

### Task 11: README: logging options and the upgrade note

Documents the two flags, where logs go, and that upgrading from v0.1.0 migrates the database to schema 2 (v0.1.0 cannot open it afterwards).

**Files:**
- Modify: `README.md`

- [ ] **Step 1: Implement**

In `README.md`, replace:

````markdown
- `--data <folder>`: data folder for `wardreel.db` and the instance lock file (required)
- `--listen <addr>`: HTTP listen address (default `0.0.0.0:8710`)
- `--ffmpeg <path>`: path to the `ffmpeg` executable (optional; defaults to `ffmpeg` on `PATH`)

On first run, wardreel prints a one-time setup code to the console. Open the
web UI at the listen address and enter that setup code to create the
````

with:

````markdown
- `--data <folder>`: data folder for `wardreel.db` and the instance lock file (required)
- `--listen <addr>`: HTTP listen address (default `0.0.0.0:8710`)
- `--ffmpeg <path>`: path to the `ffmpeg` executable (optional; defaults to `ffmpeg` on `PATH`)
- `--log-format text|json`: console log format (default `text`)
- `--log-level debug|info|warn|error`: log level at startup; overrides the level saved from the web UI (default: the saved level, else `info`)

Logs go to the console and to `<data>/logs/wardreel.log` (JSON lines, rotated
at 10 MiB, five files kept). The web UI's Logs page shows recent lines, and
System > Logging changes the level without a restart.

Upgrading from v0.1.0 migrates the database to schema 2; v0.1.0 cannot open a
data folder after that.

On first run, wardreel prints a one-time setup code to the console. Open the
web UI at the listen address and enter that setup code to create the
````

- [ ] **Step 2: Commit**

```bash
gofmt -l . && go vet ./...
git add README.md
git commit -m "Document logging options and the schema 2 upgrade"
```

`gofmt -l .` must print nothing.

---

### Task 12: Widen one start-up wait in a load-sensitive framesource test (OWNER DECISION)

**Status: needs the owner's approval before it runs.** If the owner declines, skip this task and expect the race gate in Task 13 to fail intermittently on this test.

`TestFFmpegSourceBoundedQueueAndIsolation` waits 5 s for its first helper process to start and feed a keyframe. Measured on 2026-12-05 against UNMODIFIED `c3214e3`: passes alone in 1.7-2.8 s, but failed 1 time in 5 with `timed out after 5s waiting for: initial keyframe fed` while the new `internal/logging` and `internal/api` test binaries ran alongside, which is what `go test ./... -race` now does. The wait is a liveness bound (how long to wait before declaring the child dead), so widening it changes only how long a real failure takes to report, not what the test asserts. Only this one wait is widened; the other waits in the file were not seen to fail.

**Files:**
- Modify: `internal/framesource/ffmpeg_test.go`

- [ ] **Step 1: Widen the wait**

In `internal/framesource/ffmpeg_test.go`, replace:

````go
	waitForCondition(t, 5*time.Second, "initial keyframe fed", func() bool {
````

with:

````go
	// Liveness bound for the first helper process to start; generous because
	// the full -race suite runs packages in parallel (measured 2026-12-05:
	// 5 s failed 1 in 5 under that load, 1.7-2.8 s when idle).
	waitForCondition(t, 15*time.Second, "initial keyframe fed", func() bool {
````

- [ ] **Step 2: Run the test**

```bash
go test -race -count=3 -run 'TestFFmpegSourceBoundedQueueAndIsolation$' ./internal/framesource/
```

Expected: PASS.

- [ ] **Step 3: Commit**

```bash
gofmt -l . && go vet ./...
git add internal/framesource/ffmpeg_test.go
git commit -m "Widen the start-up wait in a load-sensitive framesource test"
```

---

### Task 13: Full gate and a manual check in the browser

The driver (not a subagent) runs this task. Timing figures are not claims here; only pass/fail is.

- [ ] **Step 1: Run the repository gate exactly as CI does**

```bash
test -z "$(gofmt -l .)" && echo FMT-OK
go vet ./...
go test ./... -count=1 -v 2>&1 | tee test.log | grep -E '^(ok|FAIL|---)' | grep -v '^ok' ; grep -cE '^[[:space:]]*--- SKIP' test.log
go test ./... -count=1 -race
rm test.log
```

Expected: `FMT-OK`; vet silent; no `FAIL` lines and a SKIP count of `0`; the race run ends with `ok` for every package.

- [ ] **Step 2: Run the server and check the feature by hand (Claude in Chrome)**

```bash
go run ./cmd/wardreel serve --data ./tmp-logcheck --listen 127.0.0.1:8710 --log-format json
```

1. The console shows JSON lines, the first being `"msg":"logging started"` with `"component":"main"` and `"level_source":"default"`; `./tmp-logcheck/logs/wardreel.log` exists and holds the same lines.
2. Complete setup in Chrome at `http://127.0.0.1:8710` with the printed code.
3. Open **Logs**: the `logging started` and `wardreel listening` lines are listed; filtering by component `main` keeps them, `api` hides them.
4. Open **System > Logging**, set the level to `debug`: a toast confirms, and within one poll (2 s) the Logs page shows `DEBUG` `http request` lines carrying a `request_id` when expanded.
5. Click **Download log file**: a `wardreel.log` of JSON lines downloads.
6. Stop the server (Ctrl+C), start it again with the same command but without `--log-format`: the first line now reads `log_level=debug level_source=settings`.
7. Stop it and delete `./tmp-logcheck`.

Record what was seen (one line per item) in the execution index before claiming completion.

- [ ] **Step 3: Push**

```bash
git push origin main
```

Then watch CI for the pushed commit (skill `watch-ci`).

---

## Self-review record

- Spec coverage: section 3.1-3.3 → Tasks 1, 3, 5; 3.4 → Task 4; 3.5 → Task 2; 4 → Tasks 7, 8; 5 → Tasks 6, 8, 9; 6-7 → Task 8; 8 → Task 10; 9 → Task 9; 10 → the tests in each task plus Task 13; 11 → Task 6.
- Deviations from the first spec draft found by the prototype, all folded into the spec before this plan: truncation by reopening (Windows), `SetLogLevel` as the only writer of `log_level` (stale write-back race), the startup level window, the `log_level` attribute name (duplicate JSON key), `Redact` instead of a registry in `logging.Config` (SQLite link-in), `Options.Logging` as a concrete type, `logging` in the component list.
- Not covered by automated tests (checked by hand in Task 13): the browser behaviour of the Logs view and the Logging card.
