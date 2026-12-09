package httpauth

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/time/rate"

	"github.com/epierre/nestor/internal/identity"
	"github.com/epierre/nestor/internal/obs"
)

func TestArgon2idRoundTripAndSemaphoreShedding(t *testing.T) {
	if _, err := ValidateLoginName("Bad Login!"); err == nil {
		t.Error("expected invalid login name to fail")
	}
	norm, err := ValidateLoginName("  Etienne.1_  ")
	if err != nil || norm != "etienne.1_" {
		t.Fatalf("ValidateLoginName = (%q, %v), want etienne.1_", norm, err)
	}
	for _, badPW := range []string{"short", "has\x00nulbyte12", "has\nnewline12", strings.Repeat("a", 129)} {
		if err := ValidatePassword(badPW); err == nil {
			t.Errorf("ValidatePassword(%q) succeeded, want error", badPW)
		}
	}

	const pw = "correct-horse-battery-123"
	hash, err := HashPassword(pw)
	if err != nil {
		t.Fatalf("HashPassword: %v", err)
	}
	if !strings.HasPrefix(hash, "$argon2id$v=19$m=32768,t=2,p=1$") {
		t.Fatalf("unexpected PHC hash prefix: %q", hash)
	}
	if strings.Contains(hash, pw) {
		t.Fatal("PHC hash contains plaintext password")
	}
	ok, err := VerifyPassword(pw, hash)
	if err != nil || !ok {
		t.Fatalf("VerifyPassword valid = (%v, %v), want (true, nil)", ok, err)
	}
	ok, err = VerifyPassword("wrong-password-1234", hash)
	if err != nil || ok {
		t.Fatalf("VerifyPassword wrong = (%v, %v), want (false, nil)", ok, err)
	}
	if ok, err := VerifyPassword(pw, "$argon2id$v=19$m=999999,t=2,p=1$c2FsdHNhbHRzYWx0$a2V5a2V5a2V5a2V5a2V5a2V5a2V5a2V5a2V5a2V5a2U"); err == nil || ok {
		t.Errorf("expected out-of-bounds memory parameter to be rejected, got (%v, %v)", ok, err)
	}

	// Semaphore shedding: fill 2 slots and verify 3rd acquirer times out with ErrTooBusy.
	sem := NewKDFSemaphore(2, 20*time.Millisecond)
	if err := sem.Acquire(context.Background()); err != nil {
		t.Fatalf("Acquire 1: %v", err)
	}
	if err := sem.Acquire(context.Background()); err != nil {
		t.Fatalf("Acquire 2: %v", err)
	}
	if err := sem.Acquire(context.Background()); !errors.Is(err, ErrTooBusy) {
		t.Fatalf("Acquire 3 = %v, want ErrTooBusy", err)
	}
	sem.Release()
	if err := sem.Acquire(context.Background()); err != nil {
		t.Fatalf("Acquire after Release: %v", err)
	}
	sem.Release()
	sem.Release()

	// End-to-end Login sheds excess waiters with ErrRateLimited when semaphore is saturated.
	fs := NewFakeStore()
	fs.UpsertUser(1, "Ana", true)
	_ = fs.UpsertWebCredential(context.Background(), 1, "ana", hash)
	auth, err := NewAuthenticator(Options{
		Store:               fs,
		MaxConcurrentHashes: 1,
		SemaphoreWait:       20 * time.Millisecond,
		IPRateLimit:         rate.Limit(100),
		IPBurst:             100,
		LoginRateLimit:      rate.Limit(100),
		LoginBurst:          100,
	})
	if err != nil {
		t.Fatalf("NewAuthenticator: %v", err)
	}
	// Hold the single semaphore slot while calling Login.
	if err := auth.kdfSem.Acquire(context.Background()); err != nil {
		t.Fatalf("hold slot: %v", err)
	}
	defer auth.kdfSem.Release()
	req := httptest.NewRequest(http.MethodPost, "/api/auth/login", nil)
	req.RemoteAddr = "127.0.0.1:12345"
	_, cookie, err := auth.Login(context.Background(), req, "ana", pw)
	if !errors.Is(err, ErrRateLimited) || cookie != nil {
		t.Fatalf("saturated Login = (%v, %v), want ErrRateLimited and nil cookie", err, cookie)
	}
}

func TestLoginAntiEnumerationAndRateLimit(t *testing.T) {
	fs := NewFakeStore()
	fs.UpsertUser(1, "Ana", true)
	fs.UpsertUser(2, "Disabled User", false)
	fs.UpsertUser(3, "Disabled Cred", true)

	const pw = "valid-passphrase-123"
	hash, err := HashPassword(pw)
	if err != nil {
		t.Fatalf("HashPassword: %v", err)
	}
	_ = fs.UpsertWebCredential(context.Background(), 1, "ana", hash)
	_ = fs.UpsertWebCredential(context.Background(), 2, "disuser", hash)
	_ = fs.UpsertWebCredential(context.Background(), 3, "discred", hash)
	_, _ = fs.DisableWebCredential(context.Background(), 3)

	var logBuf bytes.Buffer
	logger := slog.New(obs.NewHandler(slog.NewJSONHandler(&logBuf, nil)))
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)

	auth, err := NewAuthenticator(Options{
		Store:             fs,
		SessionTTL:        time.Hour,
		TrustProxyHeaders: true,
		IPRateLimit:       rate.Every(12 * time.Second),
		IPBurst:           4,
		LoginRateLimit:    rate.Every(12 * time.Second),
		LoginBurst:        2,
		Now:               func() time.Time { return now },
		Logger:            logger,
	})
	if err != nil {
		t.Fatalf("NewAuthenticator: %v", err)
	}

	makeReq := func(remote, xff string) *http.Request {
		r := httptest.NewRequest(http.MethodPost, "/api/auth/login", nil)
		r.RemoteAddr = remote
		if xff != "" {
			r.Header.Set("X-Forwarded-For", xff)
		}
		return r
	}

	// (a) unknown login, (b) bad password, (c) disabled user, (d) disabled cred all run Argon2id
	// inside the semaphore and return identical ErrInvalidCredentials with zero sessions.
	cases := []struct {
		name  string
		login string
		pw    string
		ip    string
	}{
		{"unknown", "unknown", pw, "10.0.0.1"},
		{"bad password", "ana", "wrong-passphrase-999", "10.0.0.2"},
		{"disabled user", "disuser", pw, "10.0.0.3"},
		{"disabled cred", "discred", pw, "10.0.0.4"},
	}
	for _, tc := range cases {
		beforeCalls := auth.kdfVerifyCalls.Load()
		_, cookie, err := auth.Login(context.Background(), makeReq("172.18.0.5:4321", tc.ip), tc.login, tc.pw)
		if !errors.Is(err, ErrInvalidCredentials) || cookie != nil {
			t.Fatalf("%s: Login = (%v, %v), want ErrInvalidCredentials", tc.name, err, cookie)
		}
		if got := auth.kdfVerifyCalls.Load(); got != beforeCalls+1 {
			t.Errorf("%s: kdfVerifyCalls = %d, want %d (constant-work verification)", tc.name, got, beforeCalls+1)
		}
	}
	if fs.TotalSessionCount() != 0 {
		t.Errorf("TotalSessionCount = %d, want 0", fs.TotalSessionCount())
	}

	// Per-login limiter (burst 2): 1st & 2nd for "victim" hit KDF, 3rd from new IP is rate-limited before KDF.
	for i := range 2 {
		_, _, err := auth.Login(context.Background(), makeReq("172.18.0.5:1", "10.1.0."+string(rune('1'+i))), "victim", "wrong-passphrase-999")
		if !errors.Is(err, ErrInvalidCredentials) {
			t.Fatalf("victim attempt %d = %v, want ErrInvalidCredentials", i+1, err)
		}
	}
	beforeLimited := auth.kdfVerifyCalls.Load()
	_, _, err = auth.Login(context.Background(), makeReq("172.18.0.5:1", "10.1.0.9"), "victim", "wrong-passphrase-999")
	if !errors.Is(err, ErrRateLimited) {
		t.Fatalf("victim 3rd attempt = %v, want ErrRateLimited", err)
	}
	if auth.kdfVerifyCalls.Load() != beforeLimited {
		t.Error("rate-limited request should not invoke Argon2id verification")
	}

	// Per-IP limiter (burst 4): spoofed leftmost XFF header cannot bypass rightmost proxy IP.
	for i := range 4 {
		_, _, err := auth.Login(context.Background(), makeReq("172.18.0.5:1", "198.51.100.1, 203.0.113.50"), "otheruser"+string(rune('a'+i)), "wrong-passphrase-999")
		if !errors.Is(err, ErrInvalidCredentials) {
			t.Fatalf("ip attempt %d = %v, want ErrInvalidCredentials", i+1, err)
		}
	}
	_, _, err = auth.Login(context.Background(), makeReq("172.18.0.5:1", "198.51.100.99, 203.0.113.50"), "otheruserz", "wrong-passphrase-999")
	if !errors.Is(err, ErrRateLimited) {
		t.Fatalf("5th attempt from same rightmost XFF IP = %v, want ErrRateLimited", err)
	}

	// Logs must never leak passwords.
	logs := logBuf.String()
	for _, secret := range []string{pw, "wrong-passphrase-999"} {
		if strings.Contains(logs, secret) {
			t.Errorf("logs leaked password %q: %s", secret, logs)
		}
	}
}

func TestSessionMiddlewareResolvesUserIDAndRejectsExpiredOrDisabled(t *testing.T) {
	fs := NewFakeStore()
	fs.UpsertUser(42, "Ana", true)
	const pw = "secure-session-pass-123"
	hash, err := HashPassword(pw)
	if err != nil {
		t.Fatalf("HashPassword: %v", err)
	}
	_ = fs.UpsertWebCredential(context.Background(), 42, "ana", hash)

	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	var mu sync.Mutex
	curNow := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		mu.Lock()
		defer mu.Unlock()
		now = now.Add(d)
	}

	auth, err := NewAuthenticator(Options{
		Store:          fs,
		SessionTTL:     2 * time.Hour,
		InsecureCookie: false,
		Now:            curNow,
	})
	if err != nil {
		t.Fatalf("NewAuthenticator: %v", err)
	}
	if auth.CookieName() != "__Host-nestor_session" {
		t.Fatalf("CookieName = %q, want __Host-nestor_session", auth.CookieName())
	}

	loginReq := httptest.NewRequest(http.MethodPost, "/api/auth/login", nil)
	loginReq.RemoteAddr = "127.0.0.1:9000"
	user, cookie, err := auth.Login(context.Background(), loginReq, "ana", pw)
	if err != nil {
		t.Fatalf("Login: %v", err)
	}
	if user.UserID != 42 || cookie.Name != "__Host-nestor_session" || !cookie.HttpOnly || !cookie.Secure || cookie.SameSite != http.SameSiteLaxMode || cookie.Path != "/" || cookie.Domain != "" {
		t.Fatalf("unexpected login result user=%+v cookie=%+v", user, cookie)
	}
	rawToken, err := base64.RawURLEncoding.DecodeString(cookie.Value)
	if err != nil || len(rawToken) != 32 {
		t.Fatalf("cookie token decode len=%d err=%v, want 32 bytes", len(rawToken), err)
	}
	sum := sha256.Sum256(rawToken)
	if !fs.HasSessionHash(sum[:]) || fs.HasRawToken(cookie.Value) {
		t.Fatal("FakeStore must store SHA-256 digest only, not raw token")
	}

	var downstreamCalled bool
	var gotUser identity.UserID
	handler := auth.Middleware(
		func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusUnauthorized)
		},
		func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
		},
		nil,
	)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		downstreamCalled = true
		id, err := identity.UserFrom(r.Context())
		if err != nil {
			t.Fatalf("UserFrom: %v", err)
		}
		gotUser = id
		w.WriteHeader(http.StatusOK)
	}))

	// 1. Valid cookie resolves to identity.UserID(42).
	req := httptest.NewRequest(http.MethodGet, "/api/conversations", nil)
	req.AddCookie(cookie)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !downstreamCalled || gotUser != 42 {
		t.Fatalf("valid request = code:%d called:%v user:%d", rec.Code, downstreamCalled, gotUser)
	}

	// 2. Missing or malformed cookie rejected with 401 without calling downstream.
	downstreamCalled = false
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/conversations", nil))
	if rec.Code != http.StatusUnauthorized || downstreamCalled {
		t.Fatalf("missing cookie = code:%d called:%v", rec.Code, downstreamCalled)
	}

	// 3. Advancing past TTL expires session (while row still exists) and cuts off next request.
	advance(3 * time.Hour)
	downstreamCalled = false
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized || downstreamCalled {
		t.Fatalf("expired session = code:%d called:%v", rec.Code, downstreamCalled)
	}

	// 4. Fresh login, then disabling user mid-session cuts off next request immediately.
	_, freshCookie, err := auth.Login(context.Background(), loginReq, "ana", pw)
	if err != nil {
		t.Fatalf("fresh Login: %v", err)
	}
	reqFresh := httptest.NewRequest(http.MethodGet, "/api/conversations", nil)
	reqFresh.AddCookie(freshCookie)
	fs.SetUserDisabled(42, true)
	downstreamCalled = false
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, reqFresh)
	if rec.Code != http.StatusUnauthorized || downstreamCalled {
		t.Fatalf("disabled user = code:%d called:%v", rec.Code, downstreamCalled)
	}
	fs.SetUserDisabled(42, false)

	// 5. Loopback insecure cookie mode uses nestor_session without Secure flag, and Logout deletes it.
	devAuth, err := NewAuthenticator(Options{Store: fs, InsecureCookie: true, Now: curNow})
	if err != nil {
		t.Fatalf("NewAuthenticator dev: %v", err)
	}
	_, devCookie, err := devAuth.Login(context.Background(), loginReq, "ana", pw)
	if err != nil {
		t.Fatalf("dev Login: %v", err)
	}
	if devCookie.Name != "nestor_session" || devCookie.Secure || !devCookie.HttpOnly {
		t.Fatalf("dev cookie = %+v", devCookie)
	}
	devReq := httptest.NewRequest(http.MethodPost, "/api/auth/logout", nil)
	devReq.AddCookie(devCookie)
	clearCookie, err := devAuth.Logout(context.Background(), devReq)
	if err != nil {
		t.Fatalf("Logout: %v", err)
	}
	devRaw, _ := base64.RawURLEncoding.DecodeString(devCookie.Value)
	devSum := sha256.Sum256(devRaw)
	if clearCookie.Name != "nestor_session" || clearCookie.MaxAge != -1 || fs.HasSessionHash(devSum[:]) {
		t.Fatalf("clearCookie=%+v stillPresent=%v", clearCookie, fs.HasSessionHash(devSum[:]))
	}
	if _, err := devAuth.AuthenticateRequest(devReq); !errors.Is(err, ErrUnauthorized) {
		t.Errorf("AuthenticateRequest after logout = %v, want ErrUnauthorized", err)
	}
}
