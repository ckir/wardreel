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
