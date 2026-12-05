// Package api implements the wardreel HTTP JSON API, access control
// middleware, and Server-Sent Events (SSE) status stream.
package api

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"path"
	"strings"
	"sync"
	"time"

	"github.com/ckir/wardreel/internal/auth"
	"github.com/ckir/wardreel/internal/live"
	"github.com/ckir/wardreel/internal/logging"
	"github.com/ckir/wardreel/internal/manager"
	"github.com/ckir/wardreel/internal/segment"
	"github.com/ckir/wardreel/internal/store"
)

const (
	defaultSSEHeartbeat    = 500 * time.Millisecond
	defaultSSEWriteTimeout = 5 * time.Second
	maxJSONBodyBytes       = 1 << 20 // 1 MiB
)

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
	SSEWriteTimeout time.Duration
}

// Server serves the /api/v1 HTTP JSON API, SSE status stream, and optional
// embedded web UI handler.
type Server struct {
	store           *store.Store
	auth            *auth.Service
	mgr             *manager.Manager
	live            *live.Service
	ui              http.Handler
	log             *slog.Logger
	logs            *logging.Logging
	slowTTFB        time.Duration
	version         string
	freeSpace       segment.FreeSpace
	sseHeartbeat    time.Duration
	sseWriteTimeout time.Duration
	mux             *http.ServeMux

	closeOnce sync.Once
	closedCh  chan struct{}
}

// NewServer constructs a configured HTTP API Server implementing http.Handler.
func NewServer(opts Options) (*Server, error) {
	if opts.Store == nil {
		return nil, errors.New("api: store is required")
	}
	if opts.Auth == nil {
		return nil, errors.New("api: auth service is required")
	}
	if opts.Manager == nil {
		return nil, errors.New("api: manager is required")
	}
	log := opts.Log
	if log == nil {
		log = slog.Default()
	}
	log = log.With(logging.KeyComponent, "api")
	freeSpace := opts.FreeSpace
	if freeSpace == nil {
		freeSpace = segment.DiskFree
	}
	sseHeartbeat := opts.SSEHeartbeat
	if sseHeartbeat <= 0 {
		sseHeartbeat = defaultSSEHeartbeat
	}
	sseWriteTimeout := opts.SSEWriteTimeout
	if sseWriteTimeout <= 0 {
		sseWriteTimeout = defaultSSEWriteTimeout
	}

	s := &Server{
		store:           opts.Store,
		auth:            opts.Auth,
		mgr:             opts.Manager,
		live:            opts.Live,
		ui:              opts.UI,
		log:             log,
		logs:            opts.Logging,
		slowTTFB:        defaultSlowTTFB,
		version:         opts.Version,
		freeSpace:       freeSpace,
		sseHeartbeat:    sseHeartbeat,
		sseWriteTimeout: sseWriteTimeout,
		mux:             http.NewServeMux(),
		closedCh:        make(chan struct{}),
	}
	s.registerRoutes()
	return s, nil
}

// Close signals active streaming endpoints (such as SSE) to exit promptly so
// HTTP server shutdown does not block on idle streams. Close is idempotent.
func (s *Server) Close() {
	s.closeOnce.Do(func() {
		close(s.closedCh)
	})
}

func (s *Server) registerRoutes() {
	s.mux.HandleFunc("GET /api/v1/auth/status", s.handleAuthStatus)
	s.mux.HandleFunc("POST /api/v1/auth/setup", s.handleAuthSetup)
	s.mux.HandleFunc("POST /api/v1/auth/login", s.handleAuthLogin)
	s.mux.HandleFunc("POST /api/v1/auth/logout", s.handleAuthLogout)

	s.mux.HandleFunc("GET /api/v1/system", s.handleGetSystem)
	s.mux.HandleFunc("PUT /api/v1/system/settings", s.handleUpdateSystemSettings)

	s.mux.HandleFunc("GET /api/v1/cameras", s.handleListCameras)
	s.mux.HandleFunc("POST /api/v1/cameras", s.handleCreateCamera)
	s.mux.HandleFunc("POST /api/v1/cameras/test", s.handleTestRTSP)
	s.mux.HandleFunc("GET /api/v1/cameras/{id}", s.handleGetCamera)
	s.mux.HandleFunc("PUT /api/v1/cameras/{id}", s.handleUpdateCamera)
	s.mux.HandleFunc("DELETE /api/v1/cameras/{id}", s.handleDeleteCamera)
	s.mux.HandleFunc("GET /api/v1/cameras/{id}/zones", s.handleGetZones)
	s.mux.HandleFunc("PUT /api/v1/cameras/{id}/zones", s.handlePutZones)
	s.mux.HandleFunc("GET /api/v1/cameras/{id}/snapshot", s.handleSnapshot)
	s.mux.HandleFunc("GET /api/v1/cameras/{id}/timeline", s.handleCameraTimeline)
	s.mux.HandleFunc("POST /api/v1/cameras/{id}/live/offer", s.handleLiveOffer)
	s.mux.HandleFunc("GET /api/v1/segments/{id}", s.handleGetSegment)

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
			writeError(w, http.StatusForbidden, "origin mismatch")
			return
		}
		if !isPublicAuthRoute(r.Method, r.URL.Path, cleanPath) {
			ok, err := s.auth.Authenticate(r)
			if err != nil {
				s.log.ErrorContext(r.Context(), "session authentication failed", "err", err)
				writeError(w, http.StatusInternalServerError, "authentication error")
				return
			}
			if !ok {
				writeError(w, http.StatusUnauthorized, "unauthorized")
				return
			}
		}
		s.mux.ServeHTTP(w, r)
		return
	}

	if s.ui != nil {
		s.ui.ServeHTTP(w, r)
		return
	}
	writeError(w, http.StatusNotFound, "not found")
}

func (s *Server) handleAPINotFound(w http.ResponseWriter, _ *http.Request) {
	writeError(w, http.StatusNotFound, "not found")
}

func isAPIPath(p string) bool {
	return p == "/api" || strings.HasPrefix(p, "/api/")
}

func isPublicAuthRoute(method, rawPath, cleanPath string) bool {
	if rawPath != cleanPath {
		return false
	}
	switch rawPath {
	case "/api/v1/auth/status":
		return method == http.MethodGet || method == http.MethodHead
	case "/api/v1/auth/setup", "/api/v1/auth/login":
		return method == http.MethodPost
	default:
		return false
	}
}

func decodeStrictJSON(w http.ResponseWriter, r *http.Request, dst any) bool {
	if r.Body == nil {
		writeError(w, http.StatusBadRequest, "request body is required")
		return false
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxJSONBodyBytes)

	dec := json.NewDecoder(r.Body)
	var raw json.RawMessage
	if err := dec.Decode(&raw); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeError(w, http.StatusRequestEntityTooLarge, "request body too large")
			return false
		}
		writeError(w, http.StatusBadRequest, "invalid JSON payload: "+err.Error())
		return false
	}
	if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		writeError(w, http.StatusBadRequest, "request body must not be null")
		return false
	}

	var extra any
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeError(w, http.StatusRequestEntityTooLarge, "request body too large")
			return false
		}
		writeError(w, http.StatusBadRequest, "unexpected trailing data in JSON payload")
		return false
	}

	inner := json.NewDecoder(bytes.NewReader(raw))
	inner.DisallowUnknownFields()
	if err := inner.Decode(dst); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON payload: "+err.Error())
		return false
	}
	return true
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

func formatTimeUTC(t time.Time) string {
	return t.UTC().Format(time.RFC3339Nano)
}
