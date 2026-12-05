package api

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"image/jpeg"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ckir/wardreel/internal/auth"
	"github.com/ckir/wardreel/internal/framesource"
	"github.com/ckir/wardreel/internal/live"
	"github.com/ckir/wardreel/internal/logging"
	"github.com/ckir/wardreel/internal/manager"
	"github.com/ckir/wardreel/internal/media"
	"github.com/ckir/wardreel/internal/rtsptest"
	"github.com/ckir/wardreel/internal/storage"
	"github.com/ckir/wardreel/internal/store"
	"github.com/ckir/wardreel/internal/testclip"
	"github.com/pion/webrtc/v4"
)

type safeBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *safeBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *safeBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

type testEnv struct {
	st         *store.Store
	authSvc    *auth.Service
	mgr        *manager.Manager
	liveSvc    *live.Service
	srv        *Server
	ts         *httptest.Server
	storageDir string
	logBuf     *safeBuffer
	logs       *logging.Logging
	nowMu      sync.Mutex
	now        time.Time
}

type envOpts struct {
	probeFFmpeg     func(ctx context.Context, explicitPath string) (framesource.FFmpegInfo, error)
	ui              http.Handler
	maxViewers      int
	sseHeartbeat    time.Duration
	sseWriteTimeout time.Duration
	freeSpace       func(dir string) (uint64, error)
	rtspTimeout     time.Duration
	startManager    bool
	storageMarker   bool
	// logDir, when set, routes every logger through logging.New with the
	// file sink in logDir and wires Options.Logging.
	logDir string
}

func newTestEnv(t *testing.T, opts envOpts) *testEnv {
	t.Helper()
	root := t.TempDir()
	storageDir := filepath.Join(root, "storage")
	if err := os.MkdirAll(storageDir, 0o755); err != nil {
		t.Fatalf("mkdir storage: %v", err)
	}
	marker := "0123456789abcdef0123456789abcdef"
	if opts.storageMarker {
		var err error
		marker, err = storage.InitMarker(storageDir)
		if err != nil {
			t.Fatalf("InitMarker: %v", err)
		}
	}

	st, err := store.Open(filepath.Join(root, "wardreel.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	cfg, err := st.GetSettings()
	if err != nil {
		t.Fatalf("GetSettings: %v", err)
	}
	cfg.StorageDir = storageDir
	cfg.StorageMarker = marker
	cfg.SegmentLenSec = 10
	if err := st.UpdateSettings(cfg); err != nil {
		t.Fatalf("UpdateSettings: %v", err)
	}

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

	authSvc, err := auth.NewService(st, auth.Options{
		Now: func() time.Time {
			env.nowMu.Lock()
			defer env.nowMu.Unlock()
			return env.now
		},
	})
	if err != nil {
		t.Fatalf("auth.NewService: %v", err)
	}
	env.authSvc = authSvc

	rtspTimeout := opts.rtspTimeout
	if rtspTimeout <= 0 {
		rtspTimeout = 5 * time.Second
	}
	mgr, err := manager.New(manager.Options{
		Store:               st,
		DataDir:             root,
		Log:                 logger,
		ProbeFFmpeg:         opts.probeFFmpeg,
		StoragePollInterval: 50 * time.Millisecond,
		RetryMin:            50 * time.Millisecond,
		RetryMax:            250 * time.Millisecond,
		RTSPTestTimeout:     rtspTimeout,
		ShutdownLimit:       2 * time.Second,
	})
	if err != nil {
		t.Fatalf("manager.New: %v", err)
	}
	env.mgr = mgr
	if opts.startManager {
		if err := mgr.Start(context.Background()); err != nil {
			t.Fatalf("mgr.Start: %v", err)
		}
		t.Cleanup(mgr.Stop)
	}

	liveSvc := live.NewService(live.Options{
		BufferLookup:        mgr.MainBuffer,
		MaxViewersPerCamera: opts.maxViewers,
		WaitParamsTimeout:   3 * time.Second,
		Log:                 logger,
	})
	mgr.SetOnCameraStopped(liveSvc.DisconnectCamera)
	env.liveSvc = liveSvc
	t.Cleanup(liveSvc.Close)

	hb := opts.sseHeartbeat
	if hb <= 0 {
		hb = 50 * time.Millisecond
	}
	srv, err := NewServer(Options{
		Store:           st,
		Auth:            authSvc,
		Manager:         mgr,
		Live:            liveSvc,
		UI:              opts.ui,
		Log:             logger,
		Logging:         logs,
		Version:         "0.1.0-test",
		FreeSpace:       opts.freeSpace,
		SSEHeartbeat:    hb,
		SSEWriteTimeout: opts.sseWriteTimeout,
	})
	if err != nil {
		t.Fatalf("api.NewServer: %v", err)
	}
	env.srv = srv

	ts := httptest.NewServer(srv)
	env.ts = ts
	t.Cleanup(ts.Close)
	t.Cleanup(srv.Close)

	return env
}

func newCookieClient(t *testing.T) *http.Client {
	t.Helper()
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatalf("cookiejar.New: %v", err)
	}
	return &http.Client{Jar: jar, Timeout: 10 * time.Second}
}

func doJSON(t *testing.T, client *http.Client, method, rawURL string, body any, headers map[string]string) (*http.Response, []byte) {
	t.Helper()
	var r io.Reader
	if body != nil {
		switch v := body.(type) {
		case string:
			r = strings.NewReader(v)
		case []byte:
			r = bytes.NewReader(v)
		default:
			b, err := json.Marshal(v)
			if err != nil {
				t.Fatalf("json.Marshal: %v", err)
			}
			r = bytes.NewReader(b)
		}
	}
	req, err := http.NewRequest(method, rawURL, r)
	if err != nil {
		t.Fatalf("NewRequest %s %s: %v", method, rawURL, err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("Do %s %s: %v", method, rawURL, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("ReadAll %s %s: %v", method, rawURL, err)
	}
	return resp, data
}

func setupAndLoginClient(t *testing.T, env *testEnv) *http.Client {
	t.Helper()
	client := newCookieClient(t)
	resp, body := doJSON(t, client, http.MethodPost, env.ts.URL+"/api/v1/auth/setup", map[string]string{
		"code":     env.authSvc.SetupCode(),
		"password": "correct-horse-battery",
	}, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("setup status = %d, want 200; body=%s", resp.StatusCode, body)
	}
	return client
}

func createOfferSDP(t *testing.T) (*webrtc.PeerConnection, string) {
	t.Helper()
	me := &webrtc.MediaEngine{}
	if err := me.RegisterDefaultCodecs(); err != nil {
		t.Fatalf("RegisterDefaultCodecs: %v", err)
	}
	api := webrtc.NewAPI(webrtc.WithMediaEngine(me))
	pc, err := api.NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		t.Fatalf("NewPeerConnection: %v", err)
	}
	if _, err := pc.AddTransceiverFromKind(webrtc.RTPCodecTypeVideo, webrtc.RTPTransceiverInit{
		Direction: webrtc.RTPTransceiverDirectionRecvonly,
	}); err != nil {
		_ = pc.Close()
		t.Fatalf("AddTransceiverFromKind(video): %v", err)
	}
	offer, err := pc.CreateOffer(nil)
	if err != nil {
		_ = pc.Close()
		t.Fatalf("CreateOffer: %v", err)
	}
	gather := webrtc.GatheringCompletePromise(pc)
	if err := pc.SetLocalDescription(offer); err != nil {
		_ = pc.Close()
		t.Fatalf("SetLocalDescription: %v", err)
	}
	<-gather
	return pc, pc.LocalDescription().SDP
}

func waitForCondition(t *testing.T, timeout time.Duration, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("timed out after %s waiting for %s", timeout, desc)
}

func assertUTCRFC3339(t *testing.T, ts string) {
	t.Helper()
	if !strings.HasSuffix(ts, "Z") {
		t.Fatalf("timestamp %q must end with Z (UTC RFC3339)", ts)
	}
	if _, err := time.Parse(time.RFC3339, ts); err != nil {
		t.Fatalf("timestamp %q is not valid RFC3339: %v", ts, err)
	}
}

func TestAPIRoutesAuthAndAccessControl(t *testing.T) {
	uiHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write([]byte("ui:" + r.URL.Path))
	})

	env := newTestEnv(t, envOpts{
		probeFFmpeg: func(_ context.Context, _ string) (framesource.FFmpegInfo, error) {
			return framesource.FFmpegInfo{}, errors.New("ffmpeg binary missing")
		},
		ui:            uiHandler,
		startManager:  true,
		storageMarker: true,
		freeSpace: func(string) (uint64, error) {
			return 123456789, nil
		},
	})

	anon := newCookieClient(t)

	// 1. UI routes work unauthenticated; unknown /api routes never fall through to UI.
	resp, body := doJSON(t, anon, http.MethodGet, env.ts.URL+"/index.html", nil, nil)
	if resp.StatusCode != http.StatusOK || string(body) != "ui:/index.html" {
		t.Fatalf("UI GET = (%d, %q), want (200, ui:/index.html)", resp.StatusCode, body)
	}

	// 2. GET /api/v1/auth/status works unauthenticated before setup.
	resp, body = doJSON(t, anon, http.MethodGet, env.ts.URL+"/api/v1/auth/status", nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("auth/status = %d, want 200; body=%s", resp.StatusCode, body)
	}
	var stResp struct {
		SetupRequired bool `json:"setup_required"`
		Authenticated bool `json:"authenticated"`
	}
	if err := json.Unmarshal(body, &stResp); err != nil {
		t.Fatalf("unmarshal auth/status: %v", err)
	}
	if !stResp.SetupRequired || stResp.Authenticated {
		t.Fatalf("auth/status = %+v, want setup_required=true authenticated=false", stResp)
	}

	// 3. Every protected /api/v1/* route rejects unauthenticated requests with 401.
	protectedRoutes := []struct {
		method string
		path   string
		body   any
	}{
		{http.MethodPost, "/api/v1/auth/logout", nil},
		{http.MethodGet, "/api/v1/system", nil},
		{http.MethodPut, "/api/v1/system/settings", map[string]any{"segment_len_sec": 60}},
		{http.MethodGet, "/api/v1/cameras", nil},
		{http.MethodPost, "/api/v1/cameras", map[string]any{"id": "c1"}},
		{http.MethodPost, "/api/v1/cameras/test", map[string]any{"rtsp_url": "rtsp://127.0.0.1/live"}},
		{http.MethodGet, "/api/v1/cameras/c1", nil},
		{http.MethodPut, "/api/v1/cameras/c1", map[string]any{"name": "c1"}},
		{http.MethodDelete, "/api/v1/cameras/c1", nil},
		{http.MethodGet, "/api/v1/cameras/c1/zones", nil},
		{http.MethodPut, "/api/v1/cameras/c1/zones", []any{}},
		{http.MethodGet, "/api/v1/cameras/c1/snapshot", nil},
		{http.MethodPost, "/api/v1/cameras/c1/live/offer", map[string]any{"sdp": "v=0"}},
		{http.MethodGet, "/api/v1/events/stream", nil},
		{http.MethodGet, "/api/v1/logs", nil},
		{http.MethodGet, "/api/v1/logs/file", nil},
		{http.MethodGet, "/api/v1/does-not-exist", nil},
	}
	for _, tc := range protectedRoutes {
		r, b := doJSON(t, anon, tc.method, env.ts.URL+tc.path, tc.body, nil)
		if r.StatusCode != http.StatusUnauthorized {
			t.Fatalf("%s %s unauthenticated = %d, want 401; body=%s", tc.method, tc.path, r.StatusCode, b)
		}
	}

	// Also verify //api/v1/cameras path normalization cannot bypass auth.
	rawReq, err := http.NewRequest(http.MethodGet, env.ts.URL+"//api/v1/cameras", nil)
	if err != nil {
		t.Fatalf("NewRequest //api: %v", err)
	}
	noRedirClient := &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	rawResp, err := noRedirClient.Do(rawReq)
	if err != nil {
		t.Fatalf("Do //api: %v", err)
	}
	_ = rawResp.Body.Close()
	if rawResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("GET //api/v1/cameras = %d, want 401", rawResp.StatusCode)
	}

	// 4. Origin CSRF enforcement runs BEFORE auth and rate limiting -> 403 Forbidden.
	for i := 0; i < 7; i++ {
		r, b := doJSON(t, anon, http.MethodPost, env.ts.URL+"/api/v1/auth/setup", map[string]string{
			"code":     "wrong-code",
			"password": "correct-horse-battery",
		}, map[string]string{"Origin": "http://evil.example"})
		if r.StatusCode != http.StatusForbidden {
			t.Fatalf("mismatched Origin on setup[%d] = %d, want 403; body=%s", i, r.StatusCode, b)
		}
	}
	// Verify rate limit was NOT tripped by the 7 Origin-rejected attempts.
	r, b := doJSON(t, anon, http.MethodPost, env.ts.URL+"/api/v1/auth/setup", map[string]string{
		"code":     "wrong-code",
		"password": "correct-horse-battery",
	}, nil)
	if r.StatusCode != http.StatusUnauthorized {
		t.Fatalf("first real wrong setup code = %d, want 401 (Origin must run before rate limit); body=%s", r.StatusCode, b)
	}

	// 5. Setup rate limiting (4 more wrong codes -> 5 total -> 6th returns 429 + Retry-After: 60).
	for i := 0; i < 4; i++ {
		r, _ = doJSON(t, anon, http.MethodPost, env.ts.URL+"/api/v1/auth/setup", map[string]string{
			"code":     "wrong-code",
			"password": "correct-horse-battery",
		}, nil)
		if r.StatusCode != http.StatusUnauthorized {
			t.Fatalf("wrong setup code #%d = %d, want 401", i+2, r.StatusCode)
		}
	}
	r, b = doJSON(t, anon, http.MethodPost, env.ts.URL+"/api/v1/auth/setup", map[string]string{
		"code":     env.authSvc.SetupCode(),
		"password": "correct-horse-battery",
	}, nil)
	if r.StatusCode != http.StatusTooManyRequests || r.Header.Get("Retry-After") != "60" {
		t.Fatalf("rate-limited setup = (%d, Retry-After=%q), want (429, 60); body=%s", r.StatusCode, r.Header.Get("Retry-After"), b)
	}

	// Advance clock past lockout window, verify short password -> 400, then valid setup -> 200 + cookie flags.
	env.nowMu.Lock()
	env.now = env.now.Add(65 * time.Second)
	env.nowMu.Unlock()

	r, _ = doJSON(t, anon, http.MethodPost, env.ts.URL+"/api/v1/auth/setup", map[string]string{
		"code":     env.authSvc.SetupCode(),
		"password": "short",
	}, nil)
	if r.StatusCode != http.StatusBadRequest {
		t.Fatalf("short password setup = %d, want 400", r.StatusCode)
	}

	validCode := env.authSvc.SetupCode()
	r, b = doJSON(t, anon, http.MethodPost, env.ts.URL+"/api/v1/auth/setup", map[string]string{
		"code":     validCode,
		"password": "correct-horse-battery",
	}, map[string]string{"Origin": env.ts.URL})
	if r.StatusCode != http.StatusOK {
		t.Fatalf("valid setup = %d, want 200; body=%s", r.StatusCode, b)
	}
	cookies := r.Cookies()
	if len(cookies) == 0 {
		t.Fatal("expected session cookie from setup")
	}
	var sessCookie *http.Cookie
	for _, c := range cookies {
		if c.Name == auth.SessionCookieName {
			sessCookie = c
		}
	}
	if sessCookie == nil || !sessCookie.HttpOnly || sessCookie.SameSite != http.SameSiteStrictMode {
		t.Fatalf("unexpected session cookie: %+v", sessCookie)
	}

	// Setup disabled once admin exists -> 403.
	r, _ = doJSON(t, anon, http.MethodPost, env.ts.URL+"/api/v1/auth/setup", map[string]string{
		"code":     validCode,
		"password": "correct-horse-battery",
	}, nil)
	if r.StatusCode != http.StatusForbidden {
		t.Fatalf("second setup = %d, want 403", r.StatusCode)
	}

	// Authenticated status check.
	r, b = doJSON(t, anon, http.MethodGet, env.ts.URL+"/api/v1/auth/status", nil, nil)
	if err := json.Unmarshal(b, &stResp); err != nil {
		t.Fatalf("unmarshal auth/status after setup: %v", err)
	}
	if stResp.SetupRequired || !stResp.Authenticated {
		t.Fatalf("auth/status after setup = %+v, want setup_required=false authenticated=true", stResp)
	}

	// Unknown API route while authenticated returns 404 JSON, never UI.
	r, b = doJSON(t, anon, http.MethodGet, env.ts.URL+"/api/v1/unknown-endpoint", nil, nil)
	if r.StatusCode != http.StatusNotFound || !strings.Contains(r.Header.Get("Content-Type"), "application/json") || strings.Contains(string(b), "ui:") {
		t.Fatalf("unknown /api route = (%d, %q, %q), want 404 JSON", r.StatusCode, r.Header.Get("Content-Type"), b)
	}

	// Logout invalidates session.
	r, _ = doJSON(t, anon, http.MethodPost, env.ts.URL+"/api/v1/auth/logout", nil, nil)
	if r.StatusCode != http.StatusOK {
		t.Fatalf("logout = %d, want 200", r.StatusCode)
	}
	r, _ = doJSON(t, anon, http.MethodGet, env.ts.URL+"/api/v1/system", nil, nil)
	if r.StatusCode != http.StatusUnauthorized {
		t.Fatalf("GET /api/v1/system after logout = %d, want 401", r.StatusCode)
	}

	// Login with wrong password -> 401, then valid password -> 200 with HttpOnly+SameSite=Strict cookie.
	r, _ = doJSON(t, anon, http.MethodPost, env.ts.URL+"/api/v1/auth/login", map[string]string{
		"password": "wrong-password",
	}, nil)
	if r.StatusCode != http.StatusUnauthorized {
		t.Fatalf("wrong login = %d, want 401", r.StatusCode)
	}
	r, b = doJSON(t, anon, http.MethodPost, env.ts.URL+"/api/v1/auth/login", map[string]string{
		"password": "correct-horse-battery",
	}, nil)
	if r.StatusCode != http.StatusOK {
		t.Fatalf("valid login = %d, want 200; body=%s", r.StatusCode, b)
	}
	var loginCookie *http.Cookie
	for _, c := range r.Cookies() {
		if c.Name == auth.SessionCookieName {
			loginCookie = c
		}
	}
	if loginCookie == nil || !loginCookie.HttpOnly || loginCookie.SameSite != http.SameSiteStrictMode {
		t.Fatalf("unexpected login cookie: %+v", loginCookie)
	}

	// State-changing CSRF check while authenticated across PUT/PATCH/DELETE.
	for _, method := range []string{http.MethodPut, http.MethodPatch, http.MethodDelete} {
		r, _ = doJSON(t, anon, method, env.ts.URL+"/api/v1/system/settings", `{}`, map[string]string{
			"Origin": "http://127.0.0.1:9999",
		})
		if r.StatusCode != http.StatusForbidden {
			t.Fatalf("%s with mismatched Origin = %d, want 403", method, r.StatusCode)
		}
	}

	// 6. Strict JSON: PUT /api/v1/system/settings must reject ffmpeg_path, null, trailing JSON (400) and >1 MiB bodies (413).
	r, b = doJSON(t, anon, http.MethodPut, env.ts.URL+"/api/v1/system/settings", map[string]any{
		"segment_len_sec": 60,
		"ffmpeg_path":     "/tmp/evil-ffmpeg",
	}, nil)
	if r.StatusCode != http.StatusBadRequest {
		t.Fatalf("PUT /system/settings with ffmpeg_path = %d, want 400; body=%s", r.StatusCode, b)
	}
	r, _ = doJSON(t, anon, http.MethodPut, env.ts.URL+"/api/v1/system/settings", `null`, nil)
	if r.StatusCode != http.StatusBadRequest {
		t.Fatalf("PUT /system/settings with null body = %d, want 400", r.StatusCode)
	}
	r, _ = doJSON(t, anon, http.MethodPut, env.ts.URL+"/api/v1/system/settings", `{"segment_len_sec": 60}{"segment_len_sec": 30}`, nil)
	if r.StatusCode != http.StatusBadRequest {
		t.Fatalf("PUT /system/settings with trailing JSON = %d, want 400", r.StatusCode)
	}
	oversized := `{"storage_dir":"` + strings.Repeat("a", maxJSONBodyBytes+1024) + `"}`
	r, _ = doJSON(t, anon, http.MethodPut, env.ts.URL+"/api/v1/system/settings", oversized, nil)
	if r.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("PUT /system/settings >1 MiB body = %d, want 413", r.StatusCode)
	}
	oversizedTrailing := `{"segment_len_sec":60} ` + strings.Repeat(" ", maxJSONBodyBytes+1024) + `{}`
	r, _ = doJSON(t, anon, http.MethodPut, env.ts.URL+"/api/v1/system/settings", oversizedTrailing, nil)
	if r.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("PUT /system/settings >1 MiB trailing body = %d, want 413", r.StatusCode)
	}

	// GET /api/v1/system returns expected fields including ffmpeg_install_hint when unavailable.
	r, b = doJSON(t, anon, http.MethodGet, env.ts.URL+"/api/v1/system", nil, nil)
	if r.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/v1/system = %d, want 200; body=%s", r.StatusCode, b)
	}
	var sysResp struct {
		StorageDir         string  `json:"storage_dir"`
		MinFreeBytes       int64   `json:"min_free_bytes"`
		SegmentLenSec      int     `json:"segment_len_sec"`
		SlotBytes          int64   `json:"slot_bytes"`
		StorageAvailable   bool    `json:"storage_available"`
		StorageError       string  `json:"storage_error"`
		TotalSegmentBytes  int64   `json:"total_segment_bytes"`
		FreeBytes          *uint64 `json:"free_bytes"`
		UnfinalisedCount   int     `json:"unfinalised_count"`
		DamagedCount       int     `json:"damaged_count"`
		KeyframeMismatches int64   `json:"keyframe_mismatches"`
		FloorPaused        bool    `json:"floor_paused"`
		FFmpegAvailable    bool    `json:"ffmpeg_available"`
		FFmpegError        string  `json:"ffmpeg_error"`
		FFmpegInstallHint  string  `json:"ffmpeg_install_hint"`
		Version            string  `json:"version"`
	}
	if err := json.Unmarshal(b, &sysResp); err != nil {
		t.Fatalf("unmarshal /system: %v", err)
	}
	if sysResp.StorageDir != env.storageDir || sysResp.MinFreeBytes != 0 || sysResp.SegmentLenSec != 10 || sysResp.SlotBytes != 0 {
		t.Fatalf("unexpected settings fields in /system: %+v", sysResp)
	}
	if !sysResp.StorageAvailable || sysResp.StorageError != "" || sysResp.TotalSegmentBytes != 0 {
		t.Fatalf("unexpected storage fields in /system: %+v", sysResp)
	}
	if sysResp.UnfinalisedCount != 0 || sysResp.DamagedCount != 0 || sysResp.KeyframeMismatches != 0 || sysResp.FloorPaused {
		t.Fatalf("unexpected health/floor fields in /system: %+v", sysResp)
	}
	if sysResp.FFmpegAvailable || sysResp.FFmpegInstallHint == "" || sysResp.FFmpegError == "" {
		t.Fatalf("unexpected FFmpeg fields in /system: %+v", sysResp)
	}
	if sysResp.FreeBytes == nil || *sysResp.FreeBytes != 123456789 || sysResp.Version != "0.1.0-test" {
		t.Fatalf("unexpected /system response: %+v", sysResp)
	}

	// 7. Credential hygiene: passwords never appear in camera JSON responses or logs.
	const secretPass = "TopSecretCamPass42!"
	r, b = doJSON(t, anon, http.MethodPost, env.ts.URL+"/api/v1/cameras", map[string]any{
		"id":          "cam-sec",
		"name":        "Security Cam",
		"enabled":     false,
		"record_mode": "continuous",
		"motion_mode": "disabled",
		"streams": []map[string]any{
			{
				"role":      "main",
				"rtsp_url":  "rtsp://camuser:" + secretPass + "@127.0.0.1:8554/live",
				"transport": "tcp",
			},
		},
	}, nil)
	if r.StatusCode != http.StatusCreated && r.StatusCode != http.StatusOK {
		t.Fatalf("POST /cameras = %d, want 201/200; body=%s", r.StatusCode, b)
	}
	if strings.Contains(string(b), secretPass) {
		t.Fatalf("POST /cameras response leaked password: %s", b)
	}
	r, b = doJSON(t, anon, http.MethodGet, env.ts.URL+"/api/v1/cameras", nil, nil)
	if r.StatusCode != http.StatusOK || strings.Contains(string(b), secretPass) {
		t.Fatalf("GET /cameras = %d leaked password or failed: %s", r.StatusCode, b)
	}
	r, b = doJSON(t, anon, http.MethodGet, env.ts.URL+"/api/v1/cameras/cam-sec", nil, nil)
	if r.StatusCode != http.StatusOK || strings.Contains(string(b), secretPass) {
		t.Fatalf("GET /cameras/cam-sec = %d leaked password or failed: %s", r.StatusCode, b)
	}
	if !strings.Contains(string(b), `"has_password":true`) || !strings.Contains(string(b), `"rtsp_url":"rtsp://127.0.0.1:8554/live"`) {
		t.Fatalf("GET /cameras/cam-sec missing expected stream metadata: %s", b)
	}
	// Disabled camera snapshot -> 404 (not running); unavailable FFmpeg on an existing camera -> 503.
	r, _ = doJSON(t, anon, http.MethodGet, env.ts.URL+"/api/v1/cameras/cam-sec/snapshot", nil, nil)
	if r.StatusCode != http.StatusServiceUnavailable && r.StatusCode != http.StatusNotFound {
		t.Fatalf("snapshot when FFmpeg unavailable = %d, want 503 or 404", r.StatusCode)
	}
	if r.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("snapshot when FFmpeg unavailable = %d, want 503 (Manager checks ffmpegAvail before runner lookup)", r.StatusCode)
	}
	if strings.Contains(env.logBuf.String(), secretPass) {
		t.Fatalf("logs leaked camera password: %s", env.logBuf.String())
	}

	// 8. TestRTSP scheme validation, credential redaction, and ErrTestBusy -> 429.
	const testSecret = "RtspTestSecret99!"
	r, b = doJSON(t, anon, http.MethodPost, env.ts.URL+"/api/v1/cameras/test", map[string]string{
		"rtsp_url":  "http://admin:" + testSecret + "@127.0.0.1:8080/live",
		"transport": "tcp",
	}, nil)
	if r.StatusCode != http.StatusBadRequest {
		t.Fatalf("TestRTSP http:// = %d, want 400; body=%s", r.StatusCode, b)
	}
	if strings.Contains(string(b), testSecret) {
		t.Fatalf("TestRTSP error leaked password: %s", b)
	}

	// Concurrent TestRTSP -> 429 ErrTestBusy.
	silentLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer silentLn.Close()
	accepted := make(chan net.Conn, 4)
	go func() {
		for {
			c, aerr := silentLn.Accept()
			if aerr != nil {
				return
			}
			select {
			case accepted <- c:
			default:
				_ = c.Close()
			}
		}
	}()

	type bgResult struct {
		status int
		body   []byte
		err    error
	}
	firstDone := make(chan bgResult, 1)
	go func() {
		c2 := &http.Client{Jar: anon.Jar, Timeout: 10 * time.Second}
		payload, merr := json.Marshal(map[string]string{
			"rtsp_url":  "rtsp://admin:" + testSecret + "@" + silentLn.Addr().String() + "/hung",
			"transport": "tcp",
		})
		if merr != nil {
			firstDone <- bgResult{err: merr}
			return
		}
		req, rerr := http.NewRequest(http.MethodPost, env.ts.URL+"/api/v1/cameras/test", bytes.NewReader(payload))
		if rerr != nil {
			firstDone <- bgResult{err: rerr}
			return
		}
		req.Header.Set("Content-Type", "application/json")
		rr, derr := c2.Do(req)
		if derr != nil {
			firstDone <- bgResult{err: derr}
			return
		}
		defer rr.Body.Close()
		bb, _ := io.ReadAll(rr.Body)
		firstDone <- bgResult{status: rr.StatusCode, body: bb}
	}()
	conn := <-accepted
	defer conn.Close()

	r, b = doJSON(t, anon, http.MethodPost, env.ts.URL+"/api/v1/cameras/test", map[string]string{
		"rtsp_url":  "rtsp://127.0.0.1:8554/live",
		"transport": "tcp",
	}, nil)
	if r.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("concurrent TestRTSP = %d, want 429; body=%s", r.StatusCode, b)
	}
	_ = conn.Close()
	_ = silentLn.Close()
	bgRes := <-firstDone
	if bgRes.err != nil {
		t.Fatalf("background TestRTSP request error: %v", bgRes.err)
	}
	if bgRes.status != http.StatusBadGateway && bgRes.status != http.StatusGatewayTimeout {
		t.Fatalf("background TestRTSP status = %d, want 502/504; body=%s", bgRes.status, bgRes.body)
	}
	if strings.Contains(string(bgRes.body), testSecret) {
		t.Fatalf("background TestRTSP error leaked password: %s", bgRes.body)
	}
}

func TestAPICamerasZonesSettingsAndSSE(t *testing.T) {
	clip := testclip.MakeCoded(t, media.H264, testclip.CodedOptions{Seconds: 3, FPS: 10})
	rtspSrv, err := rtsptest.StartWith(rtsptest.Options{
		Addr:  "127.0.0.1:0",
		Path:  clip.Path,
		Codec: media.H264,
		FPS:   10,
	})
	if err != nil {
		t.Fatalf("rtsptest.StartWith: %v", err)
	}
	defer rtspSrv.Close()

	env := newTestEnv(t, envOpts{
		startManager:  true,
		storageMarker: true,
		maxViewers:    1,
		sseHeartbeat:  50 * time.Millisecond,
	})
	client := setupAndLoginClient(t, env)

	// 1. TestRTSP succeeds on real test server.
	r, b := doJSON(t, client, http.MethodPost, env.ts.URL+"/api/v1/cameras/test", map[string]string{
		"rtsp_url":  rtspSrv.URL(),
		"transport": "tcp",
	}, nil)
	if r.StatusCode != http.StatusOK {
		t.Fatalf("POST /cameras/test = %d, want 200; body=%s", r.StatusCode, b)
	}
	var testRes struct {
		Codec  string `json:"codec"`
		Width  int    `json:"width"`
		Height int    `json:"height"`
	}
	if err := json.Unmarshal(b, &testRes); err != nil {
		t.Fatalf("unmarshal /cameras/test: %v", err)
	}
	if testRes.Codec != "h264" || testRes.Width == 0 || testRes.Height == 0 {
		t.Fatalf("unexpected /cameras/test result: %+v", testRes)
	}

	// 2. AddCamera rejects invalid BufferSpan (400), creates valid camera, rejects duplicate (409).
	r, _ = doJSON(t, client, http.MethodPost, env.ts.URL+"/api/v1/cameras", map[string]any{
		"id":              "bad-span",
		"buffer_span_sec": 2,
		"pre_trigger_sec": 10,
		"streams": []map[string]any{
			{"role": "main", "rtsp_url": rtspSrv.URL(), "transport": "tcp"},
		},
	}, nil)
	if r.StatusCode != http.StatusBadRequest {
		t.Fatalf("POST /cameras invalid buffer span = %d, want 400", r.StatusCode)
	}

	const camPass = "CameraSecret77!"
	r, b = doJSON(t, client, http.MethodPost, env.ts.URL+"/api/v1/cameras", map[string]any{
		"id":          "cam-front",
		"name":        "Front Door",
		"enabled":     true,
		"record_mode": "continuous",
		"motion_mode": "full",
		"streams": []map[string]any{
			{
				"role":      "main",
				"rtsp_url":  rtspSrv.URL(),
				"username":  "camadmin",
				"password":  camPass,
				"transport": "tcp",
			},
		},
	}, nil)
	if r.StatusCode != http.StatusCreated && r.StatusCode != http.StatusOK {
		t.Fatalf("POST /cameras = %d, want 201/200; body=%s", r.StatusCode, b)
	}

	// Duplicate ID -> 409 Conflict.
	r, _ = doJSON(t, client, http.MethodPost, env.ts.URL+"/api/v1/cameras", map[string]any{
		"id":   "cam-front",
		"name": "Duplicate",
		"streams": []map[string]any{
			{"role": "main", "rtsp_url": rtspSrv.URL(), "transport": "tcp"},
		},
	}, nil)
	if r.StatusCode != http.StatusConflict {
		t.Fatalf("duplicate POST /cameras = %d, want 409", r.StatusCode)
	}

	// Wait for cam-front to connect and buffer a keyframe.
	waitForCondition(t, 10*time.Second, "cam-front connected with codec", func() bool {
		st, err := env.mgr.Status()
		if err != nil {
			return false
		}
		cs, ok := st.Cameras["cam-front"]
		return ok && cs.Connected && cs.Codec == "h264"
	})

	// 3. GET /api/v1/cameras and GET /api/v1/cameras/{id} merge status and format UTC RFC3339 timestamps.
	r, b = doJSON(t, client, http.MethodGet, env.ts.URL+"/api/v1/cameras", nil, nil)
	if r.StatusCode != http.StatusOK {
		t.Fatalf("GET /cameras = %d; body=%s", r.StatusCode, b)
	}
	var camList []struct {
		ID        string `json:"id"`
		CreatedAt string `json:"created_at"`
		UpdatedAt string `json:"updated_at"`
		Status    *struct {
			Connected bool `json:"connected"`
		} `json:"status"`
	}
	if err := json.Unmarshal(b, &camList); err != nil {
		t.Fatalf("unmarshal GET /cameras: %v", err)
	}
	if len(camList) != 1 || camList[0].ID != "cam-front" || camList[0].Status == nil || !camList[0].Status.Connected {
		t.Fatalf("unexpected GET /cameras response: %s", b)
	}
	assertUTCRFC3339(t, camList[0].CreatedAt)
	assertUTCRFC3339(t, camList[0].UpdatedAt)

	// 4. Zones: PUT unknown field -> 400; null coordinate -> 400; PUT invalid polygon -> 400; PUT valid zones -> 200; GET returns zones.
	r, _ = doJSON(t, client, http.MethodPut, env.ts.URL+"/api/v1/cameras/cam-front/zones", `[{"name":"bad","mode":"include","points":[[0,0],[1,0],[1,1]],"extra":1}]`, nil)
	if r.StatusCode != http.StatusBadRequest {
		t.Fatalf("PUT zone with unknown field = %d, want 400", r.StatusCode)
	}
	r, _ = doJSON(t, client, http.MethodPut, env.ts.URL+"/api/v1/cameras/cam-front/zones", `[{"name":"bad","mode":"include","points":[[0.1,null],[0.9,0.1],[0.9,0.9]]}]`, nil)
	if r.StatusCode != http.StatusBadRequest {
		t.Fatalf("PUT zone with null coordinate = %d, want 400", r.StatusCode)
	}
	r, _ = doJSON(t, client, http.MethodPut, env.ts.URL+"/api/v1/cameras/cam-front/zones", []map[string]any{
		{
			"name":   "bad",
			"mode":   "include",
			"points": [][]float64{{0.1, 0.1}, {0.9, 0.9}}, // only 2 vertices
		},
	}, nil)
	if r.StatusCode != http.StatusBadRequest {
		t.Fatalf("PUT invalid polygon = %d, want 400", r.StatusCode)
	}

	r, _ = doJSON(t, client, http.MethodPut, env.ts.URL+"/api/v1/cameras/cam-front/zones", []map[string]any{
		{
			"name":   "yard",
			"mode":   "include",
			"points": [][]float64{{0.1, 0.1}, {0.9, 0.1}, {0.9, 0.9}, {0.1, 0.9}},
		},
	}, nil)
	if r.StatusCode != http.StatusOK {
		t.Fatalf("PUT valid zones = %d, want 200", r.StatusCode)
	}
	r, b = doJSON(t, client, http.MethodGet, env.ts.URL+"/api/v1/cameras/cam-front/zones", nil, nil)
	if r.StatusCode != http.StatusOK || !strings.Contains(string(b), `"yard"`) {
		t.Fatalf("GET zones = (%d, %s), want 200 with yard", r.StatusCode, b)
	}

	// 5. Snapshot endpoint: valid JPEG with Cache-Control: no-store, 404 for unknown or disabled camera when FFmpeg is available.
	waitForCondition(t, 10*time.Second, "snapshot succeeds", func() bool {
		rr, bb := doJSON(t, client, http.MethodGet, env.ts.URL+"/api/v1/cameras/cam-front/snapshot", nil, nil)
		if rr.StatusCode != http.StatusOK {
			return false
		}
		if rr.Header.Get("Content-Type") != "image/jpeg" || rr.Header.Get("Cache-Control") != "no-store" {
			t.Fatalf("snapshot headers = (%q, %q)", rr.Header.Get("Content-Type"), rr.Header.Get("Cache-Control"))
		}
		if _, derr := jpeg.Decode(bytes.NewReader(bb)); derr != nil {
			t.Fatalf("snapshot invalid JPEG: %v", derr)
		}
		return true
	})
	r, _ = doJSON(t, client, http.MethodGet, env.ts.URL+"/api/v1/cameras/unknown-cam/snapshot", nil, nil)
	if r.StatusCode != http.StatusNotFound {
		t.Fatalf("snapshot unknown camera = %d, want 404", r.StatusCode)
	}
	r, _ = doJSON(t, client, http.MethodPost, env.ts.URL+"/api/v1/cameras", map[string]any{
		"id":      "cam-disabled",
		"enabled": false,
		"streams": []map[string]any{
			{"role": "main", "rtsp_url": rtspSrv.URL(), "transport": "tcp"},
		},
	}, nil)
	if r.StatusCode != http.StatusCreated {
		t.Fatalf("POST disabled cam = %d, want 201", r.StatusCode)
	}
	r, _ = doJSON(t, client, http.MethodGet, env.ts.URL+"/api/v1/cameras/cam-disabled/snapshot", nil, nil)
	if r.StatusCode != http.StatusNotFound {
		t.Fatalf("snapshot disabled camera with FFmpeg available = %d, want 404", r.StatusCode)
	}
	r, _ = doJSON(t, client, http.MethodDelete, env.ts.URL+"/api/v1/cameras/cam-disabled", nil, nil)
	if r.StatusCode != http.StatusOK {
		t.Fatalf("cleanup disabled cam = %d, want 200", r.StatusCode)
	}

	// 6. Live offer: invalid SDP -> 400, valid SDP -> 200, second viewer -> 429, EditCamera disconnects viewer.
	r, _ = doJSON(t, client, http.MethodPost, env.ts.URL+"/api/v1/cameras/cam-front/live/offer", map[string]string{
		"sdp": "not-an-sdp",
	}, nil)
	if r.StatusCode != http.StatusBadRequest {
		t.Fatalf("invalid live offer = %d, want 400", r.StatusCode)
	}

	pc1, sdp1 := createOfferSDP(t)
	defer pc1.Close()
	r, b = doJSON(t, client, http.MethodPost, env.ts.URL+"/api/v1/cameras/cam-front/live/offer", map[string]string{
		"sdp": sdp1,
	}, nil)
	if r.StatusCode != http.StatusOK {
		t.Fatalf("valid live offer = %d, want 200; body=%s", r.StatusCode, b)
	}
	var offerResp struct {
		SDP string `json:"sdp"`
	}
	if err := json.Unmarshal(b, &offerResp); err != nil || !strings.Contains(offerResp.SDP, "v=0") {
		t.Fatalf("unexpected live offer response: %s", b)
	}

	// Live offer for unknown camera -> 404.
	r, _ = doJSON(t, client, http.MethodPost, env.ts.URL+"/api/v1/cameras/unknown-cam/live/offer", map[string]string{
		"sdp": sdp1,
	}, nil)
	if r.StatusCode != http.StatusNotFound {
		t.Fatalf("live offer unknown camera = %d, want 404", r.StatusCode)
	}

	pc2, sdp2 := createOfferSDP(t)
	defer pc2.Close()
	r, _ = doJSON(t, client, http.MethodPost, env.ts.URL+"/api/v1/cameras/cam-front/live/offer", map[string]string{
		"sdp": sdp2,
	}, nil)
	if r.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("viewer limit live offer = %d, want 429", r.StatusCode)
	}

	// 7. PUT /api/v1/cameras/{id}:
	//    - rejects mismatched body id (400) and explicit empty streams (400)
	//    - preserves omitted password and streams, replaces password, clears password with "", and disconnects viewers.
	r, _ = doJSON(t, client, http.MethodPut, env.ts.URL+"/api/v1/cameras/cam-front", map[string]any{
		"id":   "other-id",
		"name": "Mismatch",
	}, nil)
	if r.StatusCode != http.StatusBadRequest {
		t.Fatalf("PUT mismatched body id = %d, want 400", r.StatusCode)
	}
	r, _ = doJSON(t, client, http.MethodPut, env.ts.URL+"/api/v1/cameras/cam-front", map[string]any{
		"name":    "Empty Streams",
		"streams": []any{},
	}, nil)
	if r.StatusCode != http.StatusBadRequest {
		t.Fatalf("PUT explicit empty streams = %d, want 400", r.StatusCode)
	}

	// Partial PUT omitting streams preserves existing streams and password, and disconnects viewers.
	r, b = doJSON(t, client, http.MethodPut, env.ts.URL+"/api/v1/cameras/cam-front", map[string]any{
		"name": "Front Door Partial",
	}, nil)
	if r.StatusCode != http.StatusOK {
		t.Fatalf("partial PUT /cameras/cam-front = %d, want 200; body=%s", r.StatusCode, b)
	}
	if got := env.liveSvc.ActiveViewers("cam-front"); got != 0 {
		t.Fatalf("ActiveViewers after EditCamera = %d, want 0", got)
	}
	_, storedStreams, err := env.st.GetCamera("cam-front")
	if err != nil || len(storedStreams) != 1 || storedStreams[0].Password != camPass {
		t.Fatalf("stored stream password after partial PUT = %+v, err=%v", storedStreams, err)
	}

	// Full PUT omitting password preserves password.
	r, b = doJSON(t, client, http.MethodPut, env.ts.URL+"/api/v1/cameras/cam-front", map[string]any{
		"name":        "Front Door Renamed",
		"enabled":     true,
		"record_mode": "continuous",
		"motion_mode": "full",
		"streams": []map[string]any{
			{
				"role":      "main",
				"rtsp_url":  rtspSrv.URL(),
				"username":  "camadmin",
				"transport": "tcp",
			},
		},
	}, nil)
	if r.StatusCode != http.StatusOK {
		t.Fatalf("PUT /cameras/cam-front = %d, want 200; body=%s", r.StatusCode, b)
	}
	if strings.Contains(string(b), camPass) {
		t.Fatalf("PUT /cameras response leaked password: %s", b)
	}
	_, storedStreams, err = env.st.GetCamera("cam-front")
	if err != nil || len(storedStreams) != 1 || storedStreams[0].Password != camPass {
		t.Fatalf("stored stream password after PUT without password = %+v, err=%v", storedStreams, err)
	}

	// PUT replacing password, then PUT clearing password with "".
	const replacedPass = "ReplacedSecret88!"
	r, b = doJSON(t, client, http.MethodPut, env.ts.URL+"/api/v1/cameras/cam-front", map[string]any{
		"streams": []map[string]any{
			{
				"role":      "main",
				"rtsp_url":  rtspSrv.URL(),
				"username":  "camadmin",
				"password":  replacedPass,
				"transport": "tcp",
			},
		},
	}, nil)
	if r.StatusCode != http.StatusOK || strings.Contains(string(b), replacedPass) {
		t.Fatalf("PUT replace password = %d, body=%s", r.StatusCode, b)
	}
	_, storedStreams, err = env.st.GetCamera("cam-front")
	if err != nil || len(storedStreams) != 1 || storedStreams[0].Password != replacedPass {
		t.Fatalf("stored stream password after replace = %+v, err=%v", storedStreams, err)
	}
	r, b = doJSON(t, client, http.MethodPut, env.ts.URL+"/api/v1/cameras/cam-front", map[string]any{
		"streams": []map[string]any{
			{
				"role":      "main",
				"rtsp_url":  rtspSrv.URL(),
				"username":  "camadmin",
				"password":  "",
				"transport": "tcp",
			},
		},
	}, nil)
	if r.StatusCode != http.StatusOK || !strings.Contains(string(b), `"has_password":false`) {
		t.Fatalf("PUT clear password = (%d, %s), want 200 with has_password:false", r.StatusCode, b)
	}
	_, storedStreams, err = env.st.GetCamera("cam-front")
	if err != nil || len(storedStreams) != 1 || storedStreams[0].Password != "" {
		t.Fatalf("stored stream password after clear = %+v, err=%v", storedStreams, err)
	}

	// Wait for cam-front to reconnect after EditCamera so the SSE snapshot and motion detector are active.
	waitForCondition(t, 10*time.Second, "cam-front reconnected after edit", func() bool {
		st, err := env.mgr.Status()
		if err != nil {
			return false
		}
		cs, ok := st.Cameras["cam-front"]
		return ok && cs.Connected && cs.Codec == "h264"
	})

	// 8. SSE /api/v1/events/stream delivers initial status, live events, and heartbeat motion_scores, and exits on disconnect.
	sseCtx, sseCancel := context.WithCancel(context.Background())
	defer sseCancel()
	sseReq, err := http.NewRequestWithContext(sseCtx, http.MethodGet, env.ts.URL+"/api/v1/events/stream", nil)
	if err != nil {
		t.Fatalf("NewRequest SSE: %v", err)
	}
	sseResp, err := client.Do(sseReq)
	if err != nil {
		t.Fatalf("Do SSE: %v", err)
	}
	if sseResp.StatusCode != http.StatusOK || !strings.HasPrefix(sseResp.Header.Get("Content-Type"), "text/event-stream") {
		_ = sseResp.Body.Close()
		t.Fatalf("SSE response = (%d, %q), want (200, text/event-stream)", sseResp.StatusCode, sseResp.Header.Get("Content-Type"))
	}

	type sseMsg struct {
		event string
		data  string
	}
	msgCh := make(chan sseMsg, 32)
	sseDone := make(chan struct{})
	go func() {
		defer close(sseDone)
		defer sseResp.Body.Close()
		scanner := bufio.NewScanner(sseResp.Body)
		var evName string
		var dataLines []string
		for scanner.Scan() {
			line := scanner.Text()
			if line == "" {
				if len(dataLines) > 0 {
					select {
					case msgCh <- sseMsg{event: evName, data: strings.Join(dataLines, "\n")}:
					case <-sseCtx.Done():
						return
					}
				}
				evName = ""
				dataLines = nil
				continue
			}
			if strings.HasPrefix(line, "event:") {
				evName = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
			} else if strings.HasPrefix(line, "data:") {
				dataLines = append(dataLines, strings.TrimSpace(strings.TrimPrefix(line, "data:")))
			}
		}
	}()

	// Initial status event must arrive immediately with system and cameras payload.
	select {
	case msg := <-msgCh:
		if msg.event != "status" {
			t.Fatalf("first SSE event = %q, want status", msg.event)
		}
		var payload sseSnapshotPayload
		if err := json.Unmarshal([]byte(msg.data), &payload); err != nil {
			t.Fatalf("unmarshal initial SSE status: %v", err)
		}
		if payload.Type != "status" || !payload.System.StorageAvailable || !payload.System.FFmpegAvailable {
			t.Fatalf("unexpected initial SSE system payload: %+v", payload)
		}
		if camSt, ok := payload.Cameras["cam-front"]; !ok || !camSt.Connected || camSt.Codec != "h264" {
			t.Fatalf("unexpected initial SSE camera snapshot: %+v", payload.Cameras)
		}
		assertUTCRFC3339(t, payload.Timestamp)
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for initial SSE status event")
	}

	// Wait for a periodic heartbeat "status" event (before any settings change) that carries live motion_scores for "yard".
	sawHeartbeatMotionScores := false
	hbDeadline := time.After(5 * time.Second)
	for !sawHeartbeatMotionScores {
		select {
		case msg := <-msgCh:
			if msg.event != "status" {
				continue
			}
			var hb sseSnapshotPayload
			if err := json.Unmarshal([]byte(msg.data), &hb); err != nil {
				t.Fatalf("unmarshal heartbeat SSE status: %v", err)
			}
			assertUTCRFC3339(t, hb.Timestamp)
			if camSt, ok := hb.Cameras["cam-front"]; ok && camSt.MotionScores != nil {
				if _, hasYard := camSt.MotionScores["yard"]; hasYard {
					sawHeartbeatMotionScores = true
				}
			}
		case <-hbDeadline:
			t.Fatal("timed out waiting for periodic SSE heartbeat status with motion_scores[yard]")
		}
	}

	// Trigger a settings update and verify a dedicated "system_status" event arrives.
	newStorage := filepath.Join(t.TempDir(), "new-storage")
	r, b = doJSON(t, client, http.MethodPut, env.ts.URL+"/api/v1/system/settings", map[string]any{
		"storage_dir":     newStorage,
		"min_free_bytes":  4096,
		"segment_len_sec": 15,
		"slot_bytes":      0,
	}, nil)
	if r.StatusCode != http.StatusOK {
		t.Fatalf("PUT /system/settings = %d, want 200; body=%s", r.StatusCode, b)
	}
	if !strings.Contains(string(b), `"segment_len_sec":15`) {
		t.Fatalf("PUT /system/settings did not return updated settings: %s", b)
	}

	sawSystemStatus := false
	sysDeadline := time.After(3 * time.Second)
	for !sawSystemStatus {
		select {
		case msg := <-msgCh:
			if msg.event != "system_status" {
				continue
			}
			var sysEv sseSnapshotPayload
			if err := json.Unmarshal([]byte(msg.data), &sysEv); err != nil {
				t.Fatalf("unmarshal SSE system_status: %v", err)
			}
			if sysEv.Type != "system_status" {
				t.Fatalf("unexpected SSE system_status type: %+v", sysEv)
			}
			assertUTCRFC3339(t, sysEv.Timestamp)
			if sysEv.System.StorageAvailable {
				sawSystemStatus = true
			}
		case <-sysDeadline:
			t.Fatal("timed out waiting for SSE system_status event with StorageAvailable=true")
		}
	}

	// Trigger a camera update and verify a dedicated "camera_status" event arrives.
	r, _ = doJSON(t, client, http.MethodPut, env.ts.URL+"/api/v1/cameras/cam-front", map[string]any{
		"name":        "Front Door SSE",
		"enabled":     true,
		"record_mode": "continuous",
		"motion_mode": "full",
		"streams": []map[string]any{
			{
				"role":      "main",
				"rtsp_url":  rtspSrv.URL(),
				"username":  "camadmin",
				"transport": "tcp",
			},
		},
	}, nil)
	if r.StatusCode != http.StatusOK {
		t.Fatalf("PUT /cameras/cam-front for SSE = %d, want 200", r.StatusCode)
	}

	sawCameraStatus := false
	camDeadline := time.After(5 * time.Second)
	for !sawCameraStatus {
		select {
		case msg := <-msgCh:
			if msg.event != "camera_status" {
				continue
			}
			var camEv sseCameraStatusPayload
			if err := json.Unmarshal([]byte(msg.data), &camEv); err != nil {
				t.Fatalf("unmarshal SSE camera_status: %v", err)
			}
			if camEv.Type != "camera_status" || camEv.CameraID != "cam-front" || camEv.Status == nil || camEv.Status.CameraID != "cam-front" {
				t.Fatalf("unexpected SSE camera_status payload: %+v", camEv)
			}
			assertUTCRFC3339(t, camEv.Timestamp)
			sawCameraStatus = true
		case <-camDeadline:
			t.Fatal("timed out waiting for SSE camera_status event")
		}
	}

	// Cancel SSE client and ensure stream shuts down cleanly.
	sseCancel()
	select {
	case <-sseDone:
	case <-time.After(2 * time.Second):
		t.Fatal("SSE reader did not exit promptly on client disconnect")
	}

	// 9. Soft-remove (DELETE without delete_recordings=true and explicit ?delete_recordings=false) keeps recordings intact,
	//    invalid/duplicate query params return 400, missing/already-removed cameras return 404,
	//    and hard-remove (?delete_recordings=true) deletes recordings and disconnects viewers only on success.
	r, _ = doJSON(t, client, http.MethodDelete, env.ts.URL+"/api/v1/cameras/does-not-exist", nil, nil)
	if r.StatusCode != http.StatusNotFound {
		t.Fatalf("DELETE non-existent camera = %d, want 404", r.StatusCode)
	}
	r, _ = doJSON(t, client, http.MethodDelete, env.ts.URL+"/api/v1/cameras/cam-front?delete_recordings=bogus", nil, nil)
	if r.StatusCode != http.StatusBadRequest {
		t.Fatalf("DELETE bogus delete_recordings = %d, want 400", r.StatusCode)
	}
	r, _ = doJSON(t, client, http.MethodDelete, env.ts.URL+"/api/v1/cameras/cam-front?delete_recordings=true&delete_recordings=false", nil, nil)
	if r.StatusCode != http.StatusBadRequest {
		t.Fatalf("DELETE duplicate delete_recordings = %d, want 400", r.StatusCode)
	}

	for _, suffix := range []string{"", "?delete_recordings=false"} {
		camID := "cam-soft"
		if suffix != "" {
			camID = "cam-soft-false"
		}
		r, b = doJSON(t, client, http.MethodPost, env.ts.URL+"/api/v1/cameras", map[string]any{
			"id":          camID,
			"name":        "Soft Remove Cam",
			"enabled":     true,
			"record_mode": "continuous",
			"motion_mode": "disabled",
			"streams": []map[string]any{
				{"role": "main", "rtsp_url": rtspSrv.URL(), "transport": "tcp"},
			},
		}, nil)
		if r.StatusCode != http.StatusCreated && r.StatusCode != http.StatusOK {
			t.Fatalf("POST /cameras %s = %d, want 201/200; body=%s", camID, r.StatusCode, b)
		}
		var softSegs []store.Segment
		waitForCondition(t, 10*time.Second, camID+" records a segment", func() bool {
			segs, serr := env.st.ListSegmentsByCamera(camID)
			if serr != nil || len(segs) == 0 {
				return false
			}
			softSegs = segs
			return true
		})

		r, _ = doJSON(t, client, http.MethodDelete, env.ts.URL+"/api/v1/cameras/"+camID+suffix, nil, nil)
		if r.StatusCode != http.StatusOK {
			t.Fatalf("soft DELETE /cameras/%s%s = %d, want 200", camID, suffix, r.StatusCode)
		}
		r, _ = doJSON(t, client, http.MethodDelete, env.ts.URL+"/api/v1/cameras/"+camID, nil, nil)
		if r.StatusCode != http.StatusNotFound {
			t.Fatalf("repeat DELETE soft-removed %s = %d, want 404", camID, r.StatusCode)
		}
		r, b = doJSON(t, client, http.MethodGet, env.ts.URL+"/api/v1/cameras", nil, nil)
		if r.StatusCode != http.StatusOK || strings.Contains(string(b), `"`+camID+`"`) {
			t.Fatalf("soft-removed %s still listed in GET /cameras: (%d, %s)", camID, r.StatusCode, b)
		}
		r, _ = doJSON(t, client, http.MethodGet, env.ts.URL+"/api/v1/cameras/"+camID, nil, nil)
		if r.StatusCode != http.StatusNotFound {
			t.Fatalf("GET soft-removed %s = %d, want 404", camID, r.StatusCode)
		}
		softCamRow, _, err := env.st.GetCamera(camID)
		if err != nil || !softCamRow.Removed || softCamRow.Enabled {
			t.Fatalf("stored %s after soft delete = (%+v, %v), want Removed=true Enabled=false", camID, softCamRow, err)
		}
		keptSegs, err := env.st.ListSegmentsByCamera(camID)
		if err != nil || len(keptSegs) == 0 {
			t.Fatalf("expected %s segments preserved after soft delete, got %d (err=%v)", camID, len(keptSegs), err)
		}
		if _, err := os.Stat(softSegs[0].Path); err != nil {
			t.Fatalf("expected soft-removed segment file %q to remain on disk: %v", softSegs[0].Path, err)
		}
	}

	// Reconnect a live viewer on cam-front and verify:
	// - storage.ErrMissing on hard delete returns 503 WITHOUT disconnecting active viewers
	// - successful DELETE?delete_recordings=true disconnects viewers and deletes recordings.
	waitForCondition(t, 10*time.Second, "cam-front reconnected after edit", func() bool {
		st, err := env.mgr.Status()
		if err != nil {
			return false
		}
		cs, ok := st.Cameras["cam-front"]
		return ok && cs.Connected && cs.Codec == "h264"
	})
	var frontSegs []store.Segment
	waitForCondition(t, 10*time.Second, "cam-front has recorded segment", func() bool {
		segs, serr := env.st.ListSegmentsByCamera("cam-front")
		if serr != nil || len(segs) == 0 {
			return false
		}
		frontSegs = segs
		return true
	})
	pc3, sdp3 := createOfferSDP(t)
	defer pc3.Close()
	r, _ = doJSON(t, client, http.MethodPost, env.ts.URL+"/api/v1/cameras/cam-front/live/offer", map[string]string{"sdp": sdp3}, nil)
	if r.StatusCode != http.StatusOK {
		t.Fatalf("re-offer after edit = %d, want 200", r.StatusCode)
	}

	markerPath := filepath.Join(newStorage, storage.MarkerFile)
	origMarker, err := os.ReadFile(markerPath)
	if err != nil {
		t.Fatalf("read storage marker: %v", err)
	}
	writeMarker := func(data []byte) {
		t.Helper()
		var werr error
		for i := 0; i < 20; i++ {
			werr = os.WriteFile(markerPath, data, 0o644)
			if werr == nil {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatalf("write storage marker: %v", werr)
	}
	writeMarker([]byte("00000000000000000000000000000000\n"))
	r, _ = doJSON(t, client, http.MethodDelete, env.ts.URL+"/api/v1/cameras/cam-front?delete_recordings=true", nil, nil)
	if r.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("DELETE with missing/mismatched storage = %d, want 503", r.StatusCode)
	}
	if got := env.liveSvc.ActiveViewers("cam-front"); got != 1 {
		t.Fatalf("ActiveViewers after failed DELETE = %d, want 1 (must not disconnect on error)", got)
	}
	writeMarker(origMarker)

	r, _ = doJSON(t, client, http.MethodDelete, env.ts.URL+"/api/v1/cameras/cam-front?delete_recordings=true", nil, nil)
	if r.StatusCode != http.StatusOK {
		t.Fatalf("DELETE /cameras/cam-front = %d, want 200", r.StatusCode)
	}
	if got := env.liveSvc.ActiveViewers("cam-front"); got != 0 {
		t.Fatalf("ActiveViewers after DELETE = %d, want 0", got)
	}
	r, _ = doJSON(t, client, http.MethodGet, env.ts.URL+"/api/v1/cameras/cam-front", nil, nil)
	if r.StatusCode != http.StatusNotFound {
		t.Fatalf("GET deleted camera = %d, want 404", r.StatusCode)
	}
	if _, _, err := env.st.GetCamera("cam-front"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("GetCamera after hard delete = %v, want store.ErrNotFound", err)
	}
	remFrontSegs, err := env.st.ListSegmentsByCamera("cam-front")
	if err != nil || len(remFrontSegs) != 0 {
		t.Fatalf("expected 0 segments after hard delete, got %d (err=%v)", len(remFrontSegs), err)
	}
	for _, seg := range frontSegs {
		if _, err := os.Stat(seg.Path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected hard-deleted segment file %q removed, stat err = %v", seg.Path, err)
		}
	}
}

type stalledSSEWriter struct {
	http.ResponseWriter
	rc             *http.ResponseController
	mu             sync.Mutex
	flushCount     int
	armedDeadlines []time.Time
	lastDeadline   time.Time
}

func (w *stalledSSEWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

func (w *stalledSSEWriter) SetWriteDeadline(deadline time.Time) error {
	w.mu.Lock()
	w.lastDeadline = deadline
	if !deadline.IsZero() {
		w.armedDeadlines = append(w.armedDeadlines, deadline)
	}
	w.mu.Unlock()
	return w.rc.SetWriteDeadline(deadline)
}

func (w *stalledSSEWriter) FlushError() error {
	w.mu.Lock()
	w.flushCount++
	count := w.flushCount
	deadline := w.lastDeadline
	w.mu.Unlock()

	if count == 1 {
		return w.rc.Flush()
	}
	if !deadline.IsZero() {
		if wait := time.Until(deadline); wait > 0 {
			time.Sleep(wait)
		}
		return os.ErrDeadlineExceeded
	}
	return errors.New("stalled flush without write deadline")
}

func TestAPISSEWriteTimeoutAndServerClose(t *testing.T) {
	t.Run("stalled_sse_client_times_out_and_exits", func(t *testing.T) {
		env := newTestEnv(t, envOpts{
			probeFFmpeg: func(_ context.Context, _ string) (framesource.FFmpegInfo, error) {
				return framesource.FFmpegInfo{}, errors.New("not needed")
			},
			startManager:    true,
			storageMarker:   true,
			sseHeartbeat:    20 * time.Millisecond,
			sseWriteTimeout: 80 * time.Millisecond,
		})

		handlerDone := make(chan struct{})
		var (
			swMu sync.Mutex
			sw   *stalledSSEWriter
		)
		stallTS := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/api/v1/events/stream" {
				wrapped := &stalledSSEWriter{
					ResponseWriter: w,
					rc:             http.NewResponseController(w),
				}
				swMu.Lock()
				sw = wrapped
				swMu.Unlock()
				defer close(handlerDone)
				env.srv.ServeHTTP(wrapped, r)
				return
			}
			env.srv.ServeHTTP(w, r)
		}))
		defer stallTS.Close()

		client := newCookieClient(t)
		r, b := doJSON(t, client, http.MethodPost, stallTS.URL+"/api/v1/auth/setup", map[string]string{
			"code":     env.authSvc.SetupCode(),
			"password": "correct-horse-battery",
		}, nil)
		if r.StatusCode != http.StatusOK {
			t.Fatalf("setup = %d, want 200; body=%s", r.StatusCode, b)
		}

		req, err := http.NewRequest(http.MethodGet, stallTS.URL+"/api/v1/events/stream", nil)
		if err != nil {
			t.Fatalf("NewRequest SSE: %v", err)
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("Do SSE: %v", err)
		}
		defer resp.Body.Close()

		select {
		case <-handlerDone:
		case <-time.After(3 * time.Second):
			t.Fatal("stalled SSE handler did not exit on SSEWriteTimeout")
		}

		swMu.Lock()
		armed := len(sw.armedDeadlines)
		last := sw.lastDeadline
		swMu.Unlock()
		if armed < 2 {
			t.Fatalf("expected >=2 write deadlines armed, got %d", armed)
		}
		if last.IsZero() {
			t.Fatal("expected stalled write to fail while non-zero write deadline was armed")
		}
	})

	t.Run("server_close_terminates_idle_sse_stream", func(t *testing.T) {
		env := newTestEnv(t, envOpts{
			probeFFmpeg: func(_ context.Context, _ string) (framesource.FFmpegInfo, error) {
				return framesource.FFmpegInfo{}, errors.New("not needed")
			},
			startManager:  true,
			storageMarker: true,
			sseHeartbeat:  10 * time.Second,
		})
		client := setupAndLoginClient(t, env)

		resp, err := client.Get(env.ts.URL + "/api/v1/events/stream")
		if err != nil {
			t.Fatalf("GET SSE: %v", err)
		}
		defer resp.Body.Close()

		scanner := bufio.NewScanner(resp.Body)
		gotInitial := false
		for scanner.Scan() {
			if scanner.Text() == "" {
				gotInitial = true
				break
			}
		}
		if !gotInitial {
			t.Fatalf("did not receive initial SSE event (err=%v)", scanner.Err())
		}

		eofCh := make(chan error, 1)
		go func() {
			for scanner.Scan() {
			}
			eofCh <- scanner.Err()
		}()

		env.srv.Close()
		env.srv.Close() // idempotent

		select {
		case err := <-eofCh:
			if err != nil {
				t.Fatalf("SSE reader error after Server.Close: %v", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("idle SSE stream did not exit promptly after Server.Close")
		}
	})
}

func TestAPISystemSettingsRestartDisconnectsLiveViewers(t *testing.T) {
	clip := testclip.MakeCoded(t, media.H264, testclip.CodedOptions{Seconds: 3, FPS: 10})
	rtspSrv, err := rtsptest.StartWith(rtsptest.Options{
		Addr:  "127.0.0.1:0",
		Path:  clip.Path,
		Codec: media.H264,
		FPS:   10,
	})
	if err != nil {
		t.Fatalf("rtsptest.StartWith: %v", err)
	}
	defer rtspSrv.Close()

	env := newTestEnv(t, envOpts{
		startManager:  true,
		storageMarker: true,
		maxViewers:    1,
	})
	client := setupAndLoginClient(t, env)

	r, b := doJSON(t, client, http.MethodPost, env.ts.URL+"/api/v1/cameras", map[string]any{
		"id":          "cam-live",
		"name":        "Live Cam",
		"enabled":     true,
		"record_mode": "continuous",
		"motion_mode": "disabled",
		"streams": []map[string]any{
			{"role": "main", "rtsp_url": rtspSrv.URL(), "transport": "tcp"},
		},
	}, nil)
	if r.StatusCode != http.StatusCreated && r.StatusCode != http.StatusOK {
		t.Fatalf("POST /cameras = %d, want 201/200; body=%s", r.StatusCode, b)
	}

	waitForCondition(t, 10*time.Second, "cam-live connected with h264", func() bool {
		st, err := env.mgr.Status()
		if err != nil {
			return false
		}
		cs, ok := st.Cameras["cam-live"]
		return ok && cs.Connected && cs.Codec == "h264"
	})

	connectViewer := func(t *testing.T) (*webrtc.PeerConnection, <-chan struct{}) {
		t.Helper()
		pc, offerSDP := createOfferSDP(t)
		connectedCh := make(chan struct{})
		disconnectedCh := make(chan struct{})
		var connOnce, discOnce sync.Once
		pc.OnConnectionStateChange(func(state webrtc.PeerConnectionState) {
			switch state {
			case webrtc.PeerConnectionStateConnected:
				connOnce.Do(func() { close(connectedCh) })
			case webrtc.PeerConnectionStateDisconnected,
				webrtc.PeerConnectionStateFailed,
				webrtc.PeerConnectionStateClosed:
				discOnce.Do(func() { close(disconnectedCh) })
			}
		})

		rr, bb := doJSON(t, client, http.MethodPost, env.ts.URL+"/api/v1/cameras/cam-live/live/offer", map[string]string{
			"sdp": offerSDP,
		}, nil)
		if rr.StatusCode != http.StatusOK {
			_ = pc.Close()
			t.Fatalf("POST /live/offer = %d, want 200; body=%s", rr.StatusCode, bb)
		}
		var offerResp struct {
			SDP string `json:"sdp"`
		}
		if err := json.Unmarshal(bb, &offerResp); err != nil {
			_ = pc.Close()
			t.Fatalf("unmarshal live offer: %v", err)
		}
		if err := pc.SetRemoteDescription(webrtc.SessionDescription{
			Type: webrtc.SDPTypeAnswer,
			SDP:  offerResp.SDP,
		}); err != nil {
			_ = pc.Close()
			t.Fatalf("SetRemoteDescription: %v", err)
		}
		select {
		case <-connectedCh:
		case <-time.After(5 * time.Second):
			_ = pc.Close()
			t.Fatal("timed out waiting for WebRTC PeerConnection connected state")
		}
		return pc, disconnectedCh
	}

	pc1, disc1 := connectViewer(t)
	defer pc1.Close()

	if got := env.liveSvc.ActiveViewers("cam-live"); got != 1 {
		t.Fatalf("ActiveViewers(cam-live) = %d, want 1", got)
	}

	// Changing only min_free_bytes must NOT disconnect active viewers.
	r, b = doJSON(t, client, http.MethodPut, env.ts.URL+"/api/v1/system/settings", map[string]any{
		"min_free_bytes": 4096,
	}, nil)
	if r.StatusCode != http.StatusOK {
		t.Fatalf("PUT /system/settings (min_free_bytes only) = %d, want 200; body=%s", r.StatusCode, b)
	}
	if got := env.liveSvc.ActiveViewers("cam-live"); got != 1 {
		t.Fatalf("ActiveViewers(cam-live) after min_free_bytes update = %d, want 1", got)
	}
	select {
	case <-disc1:
		t.Fatal("viewer unexpectedly disconnected on min_free_bytes-only update")
	default:
	}

	// Changing segment_len_sec restarts camera runners and must disconnect active viewers.
	r, b = doJSON(t, client, http.MethodPut, env.ts.URL+"/api/v1/system/settings", map[string]any{
		"segment_len_sec": 20,
	}, nil)
	if r.StatusCode != http.StatusOK {
		t.Fatalf("PUT /system/settings (segment_len_sec) = %d, want 200; body=%s", r.StatusCode, b)
	}
	if got := env.liveSvc.ActiveViewers("cam-live"); got != 0 {
		t.Fatalf("ActiveViewers(cam-live) after segment_len_sec update = %d, want 0", got)
	}
	select {
	case <-disc1:
	case <-time.After(5 * time.Second):
		t.Fatal("client PeerConnection did not disconnect/close after segment_len_sec update")
	}

	waitForCondition(t, 10*time.Second, "cam-live reconnected after segment_len_sec update", func() bool {
		st, err := env.mgr.Status()
		if err != nil {
			return false
		}
		cs, ok := st.Cameras["cam-live"]
		return ok && cs.Connected && cs.Codec == "h264"
	})

	// Subsequent offer must succeed cleanly without hitting viewer cap.
	pc2, _ := connectViewer(t)
	defer pc2.Close()
	if got := env.liveSvc.ActiveViewers("cam-live"); got != 1 {
		t.Fatalf("ActiveViewers(cam-live) after re-offer = %d, want 1", got)
	}
}
