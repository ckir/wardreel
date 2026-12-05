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
