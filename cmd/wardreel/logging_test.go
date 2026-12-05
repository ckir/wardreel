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
