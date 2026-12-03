package auth

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ckir/wardreel/internal/store"
)

func openAuthTestStore(t *testing.T) *store.Store {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "wardreel.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() {
		_ = st.Close()
	})
	return st
}

type testClock struct {
	mu  sync.Mutex
	now time.Time
}

func newTestClock(start time.Time) *testClock {
	return &testClock{now: start.UTC()}
}

func (c *testClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *testClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

func newTestRequest(method, remoteAddr string) *http.Request {
	req := httptest.NewRequest(method, "http://127.0.0.1:8710/api/v1/auth/login", nil)
	req.RemoteAddr = remoteAddr
	return req
}

func TestAuthSetupLifecycleAndConcurrency(t *testing.T) {
	clk := newTestClock(time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC))
	st1 := openAuthTestStore(t)
	svc1, err := NewService(st1, Options{Now: clk.Now})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	if !svc1.SetupRequired() {
		t.Fatal("SetupRequired = false on fresh store, want true")
	}
	code := svc1.SetupCode()
	rawCode, err := hex.DecodeString(code)
	if err != nil || len(rawCode) < 16 {
		t.Fatalf("SetupCode() = %q (err=%v, bytes=%d), want valid hex >= 16 bytes (128 bits)", code, err, len(rawCode))
	}

	// Independent store/service generates a distinct setup code.
	stOther := openAuthTestStore(t)
	svcOther, err := NewService(stOther, Options{Now: clk.Now})
	if err != nil {
		t.Fatalf("NewService(other): %v", err)
	}
	if svcOther.SetupCode() == code {
		t.Fatalf("two fresh services generated identical setup codes %q", code)
	}

	ctx := context.Background()
	req := newTestRequest(http.MethodPost, "192.168.1.20:41000")

	// Short password with valid code returns ErrPasswordTooShort without consuming setup code.
	if _, err := svc1.Setup(ctx, req, code, "short"); !errors.Is(err, ErrPasswordTooShort) {
		t.Fatalf("Setup short password err = %v, want ErrPasswordTooShort", err)
	}
	if !svc1.SetupRequired() || svc1.SetupCode() != code {
		t.Fatal("short password should not consume or clear setup code")
	}

	// Wrong setup code fails 5 times, then 6th attempt is rate-limited even with right code.
	for i := range 5 {
		if _, err := svc1.Setup(ctx, req, "00000000000000000000000000000000", "correct-horse-password"); !errors.Is(err, ErrInvalidSetupCode) {
			t.Fatalf("wrong setup attempt %d err = %v, want ErrInvalidSetupCode", i+1, err)
		}
	}
	if _, err := svc1.Setup(ctx, req, code, "correct-horse-password"); !errors.Is(err, ErrRateLimited) {
		t.Fatalf("6th setup attempt after 5 failures err = %v, want ErrRateLimited", err)
	}

	// After 1 minute lockout expires, valid setup completes and clears setup code.
	clk.Advance(time.Minute)
	token, err := svc1.Setup(ctx, req, " "+code+" ", "correct-horse-password")
	if err != nil {
		t.Fatalf("Setup after lockout: %v", err)
	}
	if token == "" {
		t.Fatal("Setup returned empty session token")
	}
	if svc1.SetupRequired() {
		t.Fatal("SetupRequired = true after setup, want false")
	}
	if got := svc1.SetupCode(); got != "" {
		t.Fatalf("SetupCode after setup = %q, want empty", got)
	}

	// Reusing setup code (even from a new IP) fails with ErrSetupDisabled.
	reqOtherIP := newTestRequest(http.MethodPost, "192.168.1.21:41000")
	if _, err := svc1.Setup(ctx, reqOtherIP, code, "another-password-123"); !errors.Is(err, ErrSetupDisabled) {
		t.Fatalf("reused Setup err = %v, want ErrSetupDisabled", err)
	}

	// Restarting NewService against the same store keeps setup disabled.
	svcRestarted, err := NewService(st1, Options{Now: clk.Now})
	if err != nil {
		t.Fatalf("NewService(restarted): %v", err)
	}
	if svcRestarted.SetupRequired() || svcRestarted.SetupCode() != "" {
		t.Fatal("restarted service with existing admin must have SetupRequired=false and empty SetupCode")
	}

	// Concurrent Setup calls on a fresh store: exactly one succeeds, all others get ErrSetupDisabled.
	stConcurrent := openAuthTestStore(t)
	svcConc, err := NewService(stConcurrent, Options{Now: clk.Now})
	if err != nil {
		t.Fatalf("NewService(concurrent): %v", err)
	}
	concCode := svcConc.SetupCode()

	const workers = 6
	startGate := make(chan struct{})
	var wg sync.WaitGroup
	tokens := make(chan string, workers)
	errs := make(chan error, workers)
	for i := range workers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-startGate
			r := newTestRequest(http.MethodPost, fmt.Sprintf("10.0.0.%d:5000", idx+10))
			tok, err := svcConc.Setup(ctx, r, concCode, "strong-admin-password")
			if err != nil {
				errs <- err
				return
			}
			tokens <- tok
		}(i)
	}
	close(startGate)
	wg.Wait()
	close(tokens)
	close(errs)

	var winnerToken string
	winCount := 0
	for tok := range tokens {
		winnerToken = tok
		winCount++
	}
	if winCount != 1 || winnerToken == "" {
		t.Fatalf("concurrent Setup winners = %d (tok=%q), want 1", winCount, winnerToken)
	}
	disabledCount := 0
	for err := range errs {
		if !errors.Is(err, ErrSetupDisabled) {
			t.Fatalf("concurrent Setup loser err = %v, want ErrSetupDisabled", err)
		}
		disabledCount++
	}
	if disabledCount != workers-1 {
		t.Fatalf("concurrent Setup ErrSetupDisabled count = %d, want %d", disabledCount, workers-1)
	}

	authReq := newTestRequest(http.MethodGet, "10.0.0.10:5000")
	authReq.AddCookie(&http.Cookie{Name: SessionCookieName, Value: winnerToken})
	ok, err := svcConc.Authenticate(authReq)
	if err != nil || !ok {
		t.Fatalf("Authenticate with concurrent setup winner token = (%v, %v), want (true, nil)", ok, err)
	}
}

func TestAuthHashConcurrencyLimitAndSessionCookies(t *testing.T) {
	var (
		active      atomic.Int32
		maxObserved atomic.Int32
	)
	entered := make(chan struct{}, 4)
	release := make(chan struct{})

	hasher := NewPasswordHasher(func() {
		cur := active.Add(1)
		for {
			prev := maxObserved.Load()
			if cur <= prev || maxObserved.CompareAndSwap(prev, cur) {
				break
			}
		}
		entered <- struct{}{}
		<-release
		active.Add(-1)
	})
	if hasher.MaxConcurrent() != 2 {
		t.Fatalf("MaxConcurrent() = %d, want 2", hasher.MaxConcurrent())
	}

	// Start 2 Hash calls that occupy both slots.
	type hashResult struct {
		idx  int
		hash string
		err  error
	}
	results := make(chan hashResult, 3)
	for i := range 2 {
		go func(idx int) {
			h, err := hasher.Hash(context.Background(), fmt.Sprintf("password-%d", idx))
			results <- hashResult{idx: idx, hash: h, err: err}
		}(i)
	}
	for range 2 {
		<-entered
	}

	// 3rd call must wait until a slot frees; canceled context must return promptly without entering hook.
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancelErrCh := make(chan error, 1)
	go func() {
		_, err := hasher.Hash(canceledCtx, "waiting-canceled")
		cancelErrCh <- err
	}()
	time.Sleep(25 * time.Millisecond)
	cancel()
	select {
	case err := <-cancelErrCh:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled Hash err = %v, want context.Canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("canceled Hash did not return promptly while semaphore full")
	}

	// A 3rd non-canceled Hash waits for a slot, never breaching concurrency 2.
	go func() {
		h, err := hasher.Hash(context.Background(), "password-2")
		results <- hashResult{idx: 2, hash: h, err: err}
	}()
	select {
	case <-entered:
		t.Fatal("3rd Hash entered hook while 2 slots were occupied")
	case <-time.After(30 * time.Millisecond):
	}

	// Verify shares the same semaphore and honors ctx cancellation while full.
	verifyCtx, verifyCancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer verifyCancel()
	if ok, err := hasher.Verify(verifyCtx, "password-0", "$argon2id$v=19$m=65536,t=1,p=4$AAAAAAAAAAAAAAAAAAAAAA$AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"); !errors.Is(err, context.DeadlineExceeded) || ok {
		t.Fatalf("Verify while semaphore full = (%v, %v), want (false, context.DeadlineExceeded)", ok, err)
	}

	// Release all slots and collect all 3 hashes.
	close(release)
	hashes := make([]string, 3)
	for range 3 {
		res := <-results
		if res.err != nil {
			t.Fatalf("Hash failed: %v", res.err)
		}
		if !strings.HasPrefix(res.hash, "$argon2id$v=19$m=65536,t=1,p=4$") {
			t.Fatalf("unexpected encoded hash format: %q", res.hash)
		}
		hashes[res.idx] = res.hash
	}
	if maxObserved.Load() != 2 {
		t.Fatalf("max concurrent hashes = %d, want 2", maxObserved.Load())
	}

	// Verify encoding/comparison with a clean hasher (no blocking hook).
	cleanHasher := NewPasswordHasher(nil)
	ok, err := cleanHasher.Verify(context.Background(), "password-0", hashes[0])
	if err != nil || !ok {
		t.Fatalf("Verify matching password = (%v, %v), want (true, nil)", ok, err)
	}
	ok, err = cleanHasher.Verify(context.Background(), "wrong-password", hashes[0])
	if err != nil || ok {
		t.Fatalf("Verify wrong password = (%v, %v), want (false, nil)", ok, err)
	}
	if ok, err := cleanHasher.Verify(context.Background(), "password-0", "not-argon2id"); err == nil || ok {
		t.Fatalf("Verify malformed hash = (%v, %v), want (false, error)", ok, err)
	}

	// Full Service session cookie lifecycle.
	clk := newTestClock(time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC))
	st := openAuthTestStore(t)
	svc, err := NewService(st, Options{Now: clk.Now})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	setupReq := newTestRequest(http.MethodPost, "192.168.10.5:40000")
	if _, err := svc.Setup(context.Background(), setupReq, svc.SetupCode(), "admin-pass-123"); err != nil {
		t.Fatalf("Setup: %v", err)
	}

	// Wrong password rejected.
	if _, err := svc.Login(context.Background(), setupReq, "wrong-pass"); !errors.Is(err, ErrInvalidCredentials) {
		t.Fatalf("Login wrong pass err = %v, want ErrInvalidCredentials", err)
	}

	// Valid login issues session token and cookie attributes match Spec 8.2.
	token, err := svc.Login(context.Background(), setupReq, "admin-pass-123")
	if err != nil {
		t.Fatalf("Login valid: %v", err)
	}
	rec := httptest.NewRecorder()
	svc.SetSessionCookie(rec, token)
	cookies := rec.Result().Cookies()
	if len(cookies) != 1 {
		t.Fatalf("SetSessionCookie emitted %d cookies, want 1", len(cookies))
	}
	c := cookies[0]
	if c.Name != SessionCookieName {
		t.Fatalf("cookie Name = %q, want %q", c.Name, SessionCookieName)
	}
	if c.Value != token {
		t.Fatalf("cookie Value = %q, want %q", c.Value, token)
	}
	if !c.HttpOnly {
		t.Fatal("cookie HttpOnly = false, want true")
	}
	if c.SameSite != http.SameSiteStrictMode {
		t.Fatalf("cookie SameSite = %v, want SameSiteStrictMode", c.SameSite)
	}
	if c.Path != "/" {
		t.Fatalf("cookie Path = %q, want /", c.Path)
	}
	if c.Secure {
		t.Fatal("cookie Secure = true, want false (plain HTTP)")
	}
	if c.MaxAge != int((30 * 24 * time.Hour).Seconds()) {
		t.Fatalf("cookie MaxAge = %d, want %d", c.MaxAge, int((30 * 24 * time.Hour).Seconds()))
	}

	// Session authenticates when present and within 30-day lifetime.
	authedReq := newTestRequest(http.MethodGet, "192.168.10.5:40001")
	authedReq.AddCookie(&http.Cookie{Name: SessionCookieName, Value: token})
	if ok, err := svc.Authenticate(authedReq); err != nil || !ok {
		t.Fatalf("Authenticate valid session = (%v, %v), want (true, nil)", ok, err)
	}

	// Unauthenticated request returns false, nil.
	if ok, err := svc.Authenticate(newTestRequest(http.MethodGet, "192.168.10.5:40001")); err != nil || ok {
		t.Fatalf("Authenticate without cookie = (%v, %v), want (false, nil)", ok, err)
	}

	// Logout revokes session and ClearSessionCookie clears it.
	if err := svc.Logout(authedReq); err != nil {
		t.Fatalf("Logout: %v", err)
	}
	if ok, err := svc.Authenticate(authedReq); err != nil || ok {
		t.Fatalf("Authenticate after Logout = (%v, %v), want (false, nil)", ok, err)
	}
	// Logout without cookie is a no-op.
	if err := svc.Logout(newTestRequest(http.MethodPost, "192.168.10.5:40001")); err != nil {
		t.Fatalf("Logout without cookie: %v", err)
	}
	clearRec := httptest.NewRecorder()
	svc.ClearSessionCookie(clearRec)
	cleared := clearRec.Result().Cookies()
	if len(cleared) != 1 || cleared[0].MaxAge >= 0 || !cleared[0].HttpOnly || cleared[0].SameSite != http.SameSiteStrictMode {
		t.Fatalf("ClearSessionCookie emitted unexpected cookies: %+v", cleared)
	}

	// Expired session is rejected after 30 days.
	token2, err := svc.Login(context.Background(), setupReq, "admin-pass-123")
	if err != nil {
		t.Fatalf("Login 2: %v", err)
	}
	expReq := newTestRequest(http.MethodGet, "192.168.10.5:40002")
	expReq.AddCookie(&http.Cookie{Name: SessionCookieName, Value: token2})
	clk.Advance(SessionLifetime + time.Second)
	if ok, err := svc.Authenticate(expReq); err != nil || ok {
		t.Fatalf("Authenticate expired session = (%v, %v), want (false, nil)", ok, err)
	}
}

func TestAuthOriginRule(t *testing.T) {
	cases := []struct {
		name   string
		method string
		host   string
		origin []string
		want   bool
	}{
		{name: "GET without origin", method: http.MethodGet, host: "192.168.1.10:8710", want: true},
		{name: "GET with mismatched origin", method: http.MethodGet, host: "192.168.1.10:8710", origin: []string{"http://evil.example"}, want: true},
		{name: "HEAD with null origin", method: http.MethodHead, host: "192.168.1.10:8710", origin: []string{"null"}, want: true},
		{name: "OPTIONS with mismatched origin", method: http.MethodOptions, host: "192.168.1.10:8710", origin: []string{"http://evil.example"}, want: true},
		{name: "POST without origin allowed", method: http.MethodPost, host: "192.168.1.10:8710", want: true},
		{name: "PUT without origin allowed", method: http.MethodPut, host: "192.168.1.10:8710", want: true},
		{name: "DELETE without origin allowed", method: http.MethodDelete, host: "192.168.1.10:8710", want: true},
		{name: "POST matching host and port", method: http.MethodPost, host: "192.168.1.10:8710", origin: []string{"http://192.168.1.10:8710"}, want: true},
		{name: "PUT case-insensitive host match", method: http.MethodPut, host: "WardReel.local:8710", origin: []string{"http://wardreel.local:8710"}, want: true},
		{name: "DELETE matching IPv6 host and port", method: http.MethodDelete, host: "[::1]:8710", origin: []string{"http://[::1]:8710"}, want: true},
		{name: "POST mismatched port", method: http.MethodPost, host: "192.168.1.10:8710", origin: []string{"http://192.168.1.10:9000"}, want: false},
		{name: "POST missing port in origin", method: http.MethodPost, host: "192.168.1.10:8710", origin: []string{"http://192.168.1.10"}, want: false},
		{name: "PUT mismatched host", method: http.MethodPut, host: "192.168.1.10:8710", origin: []string{"http://evil.example:8710"}, want: false},
		{name: "DELETE Origin null", method: http.MethodDelete, host: "192.168.1.10:8710", origin: []string{"null"}, want: false},
		{name: "POST empty Origin header", method: http.MethodPost, host: "192.168.1.10:8710", origin: []string{""}, want: false},
		{name: "POST multiple Origin headers", method: http.MethodPost, host: "192.168.1.10:8710", origin: []string{"http://192.168.1.10:8710", "http://evil.example"}, want: false},
		{name: "POST non-http scheme", method: http.MethodPost, host: "192.168.1.10:8710", origin: []string{"ftp://192.168.1.10:8710"}, want: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(tc.method, "http://"+tc.host+"/api/v1/cameras", nil)
			req.Host = tc.host
			for _, o := range tc.origin {
				req.Header.Add("Origin", o)
			}
			if got := CheckOrigin(req); got != tc.want {
				t.Fatalf("CheckOrigin() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestAuthRateLimitPerIPv6GlobalAndHeaders(t *testing.T) {
	clk := newTestClock(time.Date(2026, 12, 3, 14, 0, 0, 0, time.UTC))
	st := openAuthTestStore(t)
	svc, err := NewService(st, Options{Now: clk.Now, RateLimitMaxEntries: 4})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	if _, err := svc.Setup(context.Background(), newTestRequest(http.MethodPost, "127.0.0.1:1000"), svc.SetupCode(), "super-secret-pass"); err != nil {
		t.Fatalf("Setup: %v", err)
	}

	ctx := context.Background()

	// 1. Per-IPv4: 5 failures -> 1m lockout, independent IP unaffected, recovery after 1m.
	for i := range 5 {
		r := newTestRequest(http.MethodPost, "10.0.0.1:12345")
		if _, err := svc.Login(ctx, r, "bad"); !errors.Is(err, ErrInvalidCredentials) {
			t.Fatalf("IPv4 failure %d err = %v, want ErrInvalidCredentials", i+1, err)
		}
	}
	if _, err := svc.Login(ctx, newTestRequest(http.MethodPost, "10.0.0.1:54321"), "super-secret-pass"); !errors.Is(err, ErrRateLimited) {
		t.Fatalf("locked IPv4 even with valid password err = %v, want ErrRateLimited", err)
	}
	// IPv4-mapped IPv6 address maps to the same IPv4 key and is also locked out.
	if _, err := svc.Login(ctx, newTestRequest(http.MethodPost, "[::ffff:10.0.0.1]:9999"), "super-secret-pass"); !errors.Is(err, ErrRateLimited) {
		t.Fatalf("IPv4-mapped IPv6 err = %v, want ErrRateLimited", err)
	}
	// Different IPv4 still succeeds.
	if _, err := svc.Login(ctx, newTestRequest(http.MethodPost, "10.0.0.2:12345"), "super-secret-pass"); err != nil {
		t.Fatalf("independent IPv4 login err = %v, want nil", err)
	}
	// Advance 1 minute -> 10.0.0.1 recovers.
	clk.Advance(time.Minute)
	if _, err := svc.Login(ctx, newTestRequest(http.MethodPost, "10.0.0.1:12345"), "super-secret-pass"); err != nil {
		t.Fatalf("IPv4 login after 1m recovery err = %v, want nil", err)
	}

	// 2. IPv6 /64 grouping: two addresses in same /64 share failure count; another /64 is independent.
	for i := range 3 {
		r := newTestRequest(http.MethodPost, "[2001:db8:abcd:1234::1]:1111")
		if _, err := svc.Login(ctx, r, "bad"); !errors.Is(err, ErrInvalidCredentials) {
			t.Fatalf("IPv6 A failure %d err = %v, want ErrInvalidCredentials", i+1, err)
		}
	}
	for i := range 2 {
		r := newTestRequest(http.MethodPost, "[2001:db8:abcd:1234:ffff:eeee:dddd:2]:2222")
		if _, err := svc.Login(ctx, r, "bad"); !errors.Is(err, ErrInvalidCredentials) {
			t.Fatalf("IPv6 B failure %d err = %v, want ErrInvalidCredentials", i+1, err)
		}
	}
	// Third address in same /64 is now locked out.
	if _, err := svc.Login(ctx, newTestRequest(http.MethodPost, "[2001:db8:abcd:1234::99]:3333"), "super-secret-pass"); !errors.Is(err, ErrRateLimited) {
		t.Fatalf("same /64 IPv6 err = %v, want ErrRateLimited", err)
	}
	// Different /64 is not locked out.
	if _, err := svc.Login(ctx, newTestRequest(http.MethodPost, "[2001:db8:abcd:1235::1]:4444"), "super-secret-pass"); err != nil {
		t.Fatalf("different /64 IPv6 err = %v, want nil", err)
	}

	// Advance window cleanly before next sub-case.
	clk.Advance(2 * time.Minute)

	// 3. X-Forwarded-For and Forwarded headers are completely ignored.
	for i := range 5 {
		r := newTestRequest(http.MethodPost, "10.1.0.50:30000")
		r.Header.Set("X-Forwarded-For", fmt.Sprintf("203.0.113.%d", i+1))
		r.Header.Set("Forwarded", fmt.Sprintf("for=203.0.113.%d", i+1))
		if _, err := svc.Login(ctx, r, "bad"); !errors.Is(err, ErrInvalidCredentials) {
			t.Fatalf("forwarded-header failure %d err = %v, want ErrInvalidCredentials", i+1, err)
		}
	}
	// Same RemoteAddr with new X-Forwarded-For is still blocked.
	rBlocked := newTestRequest(http.MethodPost, "10.1.0.50:30001")
	rBlocked.Header.Set("X-Forwarded-For", "198.51.100.99")
	rBlocked.Header.Set("Forwarded", "for=198.51.100.99")
	if _, err := svc.Login(ctx, rBlocked, "super-secret-pass"); !errors.Is(err, ErrRateLimited) {
		t.Fatalf("same RemoteAddr with different XFF err = %v, want ErrRateLimited", err)
	}
	// Different RemoteAddr spoofing X-Forwarded-For of blocked IP is allowed.
	rSpoof := newTestRequest(http.MethodPost, "10.1.0.51:30001")
	rSpoof.Header.Set("X-Forwarded-For", "10.1.0.50")
	if _, err := svc.Login(ctx, rSpoof, "super-secret-pass"); err != nil {
		t.Fatalf("different RemoteAddr spoofing blocked XFF err = %v, want nil", err)
	}

	clk.Advance(2 * time.Minute)

	// 4. Bounded map evicts oldest entry when full (RateLimitMaxEntries = 4; 5+1+1+1+1 = 9 < 10 global limit).
	for range 5 {
		if _, err := svc.Login(ctx, newTestRequest(http.MethodPost, "10.2.0.1:1000"), "bad"); !errors.Is(err, ErrInvalidCredentials) {
			t.Fatalf("eviction setup 10.2.0.1 err = %v", err)
		}
	}
	// Confirm 10.2.0.1 is currently locked out.
	if _, err := svc.Login(ctx, newTestRequest(http.MethodPost, "10.2.0.1:1000"), "super-secret-pass"); !errors.Is(err, ErrRateLimited) {
		t.Fatalf("expected 10.2.0.1 locked before eviction, got %v", err)
	}
	// Add 4 newer distinct keys (capacity=4), evicting 10.2.0.1 (total global failures = 5+4 = 9 < 10).
	for i := 2; i <= 5; i++ {
		r := newTestRequest(http.MethodPost, fmt.Sprintf("10.2.0.%d:1000", i))
		if _, err := svc.Login(ctx, r, "bad"); !errors.Is(err, ErrInvalidCredentials) {
			t.Fatalf("eviction filler 10.2.0.%d err = %v", i, err)
		}
	}
	// Oldest entry (10.2.0.1) was evicted, so it can now log in (global backstop is 9 < 10).
	if _, err := svc.Login(ctx, newTestRequest(http.MethodPost, "10.2.0.1:1000"), "super-secret-pass"); err != nil {
		t.Fatalf("10.2.0.1 after eviction err = %v, want nil", err)
	}

	clk.Advance(2 * time.Minute)

	// 5. Global backstop of 10 failed attempts per minute across distinct IPs blocks fresh IPs until window elapses.
	for i := range 10 {
		r := newTestRequest(http.MethodPost, fmt.Sprintf("172.16.0.%d:4000", i+1))
		if _, err := svc.Login(ctx, r, "bad"); !errors.Is(err, ErrInvalidCredentials) {
			t.Fatalf("global failure %d err = %v, want ErrInvalidCredentials", i+1, err)
		}
	}
	// 11th fresh IP is blocked by global backstop even with valid password.
	if _, err := svc.Login(ctx, newTestRequest(http.MethodPost, "172.16.0.99:4000"), "super-secret-pass"); !errors.Is(err, ErrRateLimited) {
		t.Fatalf("fresh IP under global backstop err = %v, want ErrRateLimited", err)
	}
	// After 1 minute window elapses, fresh IP succeeds.
	clk.Advance(time.Minute)
	if _, err := svc.Login(ctx, newTestRequest(http.MethodPost, "172.16.0.99:4000"), "super-secret-pass"); err != nil {
		t.Fatalf("fresh IP after global backstop window err = %v, want nil", err)
	}
}
