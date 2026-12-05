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
