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
