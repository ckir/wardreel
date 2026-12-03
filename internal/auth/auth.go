package auth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/ckir/wardreel/internal/store"
)

const (
	// SessionCookieName is the HTTP cookie holding the session token.
	SessionCookieName = "wardreel_session"

	// SessionLifetime is the validity duration of an issued session cookie.
	SessionLifetime = 30 * 24 * time.Hour

	// MinPasswordLen is the minimum accepted administrator password length in bytes.
	MinPasswordLen = 8

	setupCodeBytes    = 16 // 128 bits of entropy
	sessionTokenBytes = 32 // 256 bits of entropy
)

var (
	// ErrRateLimited indicates setup or login was blocked by per-IP or global rate limits.
	ErrRateLimited = errors.New("auth: rate limit exceeded")

	// ErrInvalidCredentials indicates an incorrect administrator password or unconfigured admin.
	ErrInvalidCredentials = errors.New("auth: invalid credentials")

	// ErrInvalidSetupCode indicates the provided one-time setup code does not match.
	ErrInvalidSetupCode = errors.New("auth: invalid setup code")

	// ErrSetupDisabled indicates first-run setup is disabled because an administrator already exists.
	ErrSetupDisabled = errors.New("auth: setup is disabled")

	// ErrPasswordTooShort indicates the supplied password is shorter than MinPasswordLen.
	ErrPasswordTooShort = errors.New("auth: password is too short")
)

// Options configures a Service instance.
type Options struct {
	Now                 func() time.Time
	OnHash              func()
	RateLimitMaxEntries int
}

// Service manages first-run administrator setup, Argon2id password
// verification, SQLite-backed sessions, CSRF Origin validation, and rate limiting.
type Service struct {
	store   *store.Store
	hasher  *PasswordHasher
	limiter *RateLimiter
	now     func() time.Time

	setupMu   sync.Mutex
	mu        sync.Mutex
	setupCode string
}

// NewService constructs an auth Service backed by st. When no administrator
// exists yet, it generates a random >=128-bit one-time setup code in memory.
func NewService(st *store.Store, opts Options) (*Service, error) {
	if st == nil {
		return nil, errors.New("auth: store must not be nil")
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}

	hasAdmin, err := st.HasAdmin()
	if err != nil {
		return nil, err
	}

	var setupCode string
	if !hasAdmin {
		setupCode, err = randomHex(setupCodeBytes)
		if err != nil {
			return nil, fmt.Errorf("auth: generate setup code: %w", err)
		}
	}

	return &Service{
		store:     st,
		hasher:    NewPasswordHasher(opts.OnHash),
		limiter:   NewRateLimiter(opts.RateLimitMaxEntries, nowFn),
		now:       nowFn,
		setupCode: setupCode,
	}, nil
}

// SetupRequired reports whether first-run administrator setup is still pending.
func (s *Service) SetupRequired() bool {
	return s.SetupCode() != ""
}

// SetupCode returns the active one-time setup code, or "" once setup is complete
// or when an administrator already existed at startup.
func (s *Service) SetupCode() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.setupCode
}

func (s *Service) clearSetupCode() {
	s.mu.Lock()
	s.setupCode = ""
	s.mu.Unlock()
}

// Setup completes first-run administrator creation using the one-time setup
// code, stores the Argon2id password hash atomically, clears the setup code,
// and returns a fresh session token.
func (s *Service) Setup(ctx context.Context, r *http.Request, code, password string) (string, error) {
	s.setupMu.Lock()
	expectedCode := s.SetupCode()
	if expectedCode == "" {
		s.setupMu.Unlock()
		return "", ErrSetupDisabled
	}
	hasAdmin, err := s.store.HasAdmin()
	if err != nil {
		s.setupMu.Unlock()
		return "", err
	}
	if hasAdmin {
		s.clearSetupCode()
		s.setupMu.Unlock()
		return "", ErrSetupDisabled
	}

	key := ClientKey(remoteAddr(r))
	attempt, ok := s.limiter.BeginAttempt(key)
	if !ok {
		s.setupMu.Unlock()
		return "", ErrRateLimited
	}

	trimmed := strings.TrimSpace(code)
	if subtle.ConstantTimeCompare([]byte(trimmed), []byte(expectedCode)) != 1 {
		attempt.Finish(AttemptFailure)
		s.setupMu.Unlock()
		return "", ErrInvalidSetupCode
	}

	if len(password) < MinPasswordLen {
		attempt.Finish(AttemptCancel)
		s.setupMu.Unlock()
		return "", ErrPasswordTooShort
	}
	s.setupMu.Unlock()
	defer attempt.Finish(AttemptCancel)

	hash, err := s.hasher.Hash(ctx, password)
	if err != nil {
		return "", err
	}

	s.setupMu.Lock()
	if s.SetupCode() == "" {
		s.setupMu.Unlock()
		return "", ErrSetupDisabled
	}
	set, err := s.store.SetAdminHashIfEmpty(hash)
	if err != nil {
		s.setupMu.Unlock()
		return "", err
	}
	if !set {
		s.clearSetupCode()
		s.setupMu.Unlock()
		return "", ErrSetupDisabled
	}
	s.clearSetupCode()
	s.setupMu.Unlock()

	rawToken, err := s.createSession()
	if err != nil {
		return "", err
	}
	attempt.Finish(AttemptSuccess)
	return rawToken, nil
}

// Login authenticates the administrator password against the stored Argon2id
// hash, enforces per-IP and global rate limits, and returns a new session token.
func (s *Service) Login(ctx context.Context, r *http.Request, password string) (string, error) {
	key := ClientKey(remoteAddr(r))
	attempt, ok := s.limiter.BeginAttempt(key)
	if !ok {
		return "", ErrRateLimited
	}
	defer attempt.Finish(AttemptCancel)

	adminHash, err := s.store.GetAdminHash()
	if err != nil {
		return "", err
	}
	if adminHash == "" {
		attempt.Finish(AttemptFailure)
		return "", ErrInvalidCredentials
	}

	ok, err = s.hasher.Verify(ctx, password, adminHash)
	if err != nil {
		return "", err
	}
	if !ok {
		attempt.Finish(AttemptFailure)
		return "", ErrInvalidCredentials
	}

	rawToken, err := s.createSession()
	if err != nil {
		return "", err
	}
	attempt.Finish(AttemptSuccess)
	return rawToken, nil
}

// Authenticate reports whether r carries a valid, unexpired session cookie.
func (s *Service) Authenticate(r *http.Request) (bool, error) {
	if r == nil {
		return false, nil
	}
	cookie, err := r.Cookie(SessionCookieName)
	if err != nil || cookie.Value == "" {
		return false, nil
	}

	_, err = s.store.GetSession(hashToken(cookie.Value), s.now().UTC())
	if errors.Is(err, store.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

// Logout revokes the session carried in r, if present.
func (s *Service) Logout(r *http.Request) error {
	if r == nil {
		return nil
	}
	cookie, err := r.Cookie(SessionCookieName)
	if err != nil || cookie.Value == "" {
		return nil
	}
	return s.store.DeleteSession(hashToken(cookie.Value))
}

// SetSessionCookie writes the HttpOnly, SameSite=Strict, 30-day session cookie.
func (s *Service) SetSessionCookie(w http.ResponseWriter, rawToken string) {
	http.SetCookie(w, &http.Cookie{
		Name:     SessionCookieName,
		Value:    rawToken,
		Path:     "/",
		MaxAge:   int(SessionLifetime.Seconds()),
		HttpOnly: true,
		Secure:   false,
		SameSite: http.SameSiteStrictMode,
	})
}

// ClearSessionCookie expires the session cookie on the client.
func (s *Service) ClearSessionCookie(w http.ResponseWriter) {
	http.SetCookie(w, &http.Cookie{
		Name:     SessionCookieName,
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		Expires:  time.Unix(0, 0).UTC(),
		HttpOnly: true,
		Secure:   false,
		SameSite: http.SameSiteStrictMode,
	})
}

// CheckOrigin enforces wardreel's CSRF Origin rule: safe methods (GET, HEAD,
// OPTIONS) always pass; state-changing requests without an Origin header pass
// (non-browser clients); state-changing requests with an Origin header must
// carry a single valid HTTP(S) Origin whose host and port match r.Host.
func CheckOrigin(r *http.Request) bool {
	if r == nil {
		return false
	}
	switch r.Method {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		return true
	}

	origins := r.Header.Values("Origin")
	if len(origins) == 0 {
		return true
	}
	if len(origins) != 1 {
		return false
	}
	origin := origins[0]
	if origin == "" || strings.EqualFold(origin, "null") {
		return false
	}

	u, err := url.Parse(origin)
	if err != nil || u.Host == "" || r.Host == "" || u.User != nil {
		return false
	}
	if u.Path != "" || u.RawQuery != "" || u.Fragment != "" || u.ForceQuery {
		return false
	}
	if !strings.EqualFold(u.Scheme, "http") && !strings.EqualFold(u.Scheme, "https") {
		return false
	}

	oHost, oPort, ok := parseHostPort(u.Host)
	if !ok {
		return false
	}
	rHost, rPort, ok := parseHostPort(r.Host)
	if !ok {
		return false
	}
	return strings.EqualFold(oHost, rHost) && oPort == rPort
}

func parseHostPort(raw string) (host, port string, ok bool) {
	if raw == "" {
		return "", "", false
	}
	if strings.HasPrefix(raw, "[") {
		end := strings.IndexByte(raw, ']')
		if end < 0 {
			return "", "", false
		}
		if end == len(raw)-1 {
			addr := raw[1:end]
			if addr == "" {
				return "", "", false
			}
			return addr, "", true
		}
		if raw[end+1] != ':' {
			return "", "", false
		}
		h, p, err := net.SplitHostPort(raw)
		if err != nil || h == "" || p == "" {
			return "", "", false
		}
		return h, p, true
	}
	if strings.ContainsRune(raw, ':') {
		h, p, err := net.SplitHostPort(raw)
		if err != nil || h == "" || p == "" {
			return "", "", false
		}
		return h, p, true
	}
	return raw, "", true
}

func (s *Service) createSession() (string, error) {
	rawToken, err := randomHex(sessionTokenBytes)
	if err != nil {
		return "", fmt.Errorf("auth: generate session token: %w", err)
	}
	now := s.now().UTC()
	_, _ = s.store.DeleteExpiredSessions(now)
	if err := s.store.CreateSession(hashToken(rawToken), now, now.Add(SessionLifetime)); err != nil {
		return "", err
	}
	return rawToken, nil
}

func randomHex(nBytes int) (string, error) {
	buf := make([]byte, nBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}

func hashToken(rawToken string) string {
	sum := sha256.Sum256([]byte(rawToken))
	return hex.EncodeToString(sum[:])
}

func remoteAddr(r *http.Request) string {
	if r == nil {
		return ""
	}
	return r.RemoteAddr
}
