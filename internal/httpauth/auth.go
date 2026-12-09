// Package httpauth authenticates human users via salted Argon2id credentials and SHA-256 cookie sessions.
package httpauth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"golang.org/x/time/rate"

	"github.com/epierre/nestor/internal/identity"
	"github.com/epierre/nestor/internal/store"
)

const (
	defaultSessionTTL     = 168 * time.Hour
	sessionTokenBytes     = 32
	secureCookieName      = "__Host-nestor_session"
	insecureCookieName    = "nestor_session"
	defaultLoginRateEvery = 12 * time.Second
	defaultLoginBurst     = 5
)

var (
	// ErrInvalidCredentials is returned uniformly for unknown login names, disabled accounts, and bad passwords.
	ErrInvalidCredentials = errors.New("invalid credentials")
	// ErrRateLimited is returned when login rate limits or the KDF concurrency semaphore reject an attempt.
	ErrRateLimited = errors.New("too many login attempts")
	// ErrUnauthorized is returned when a request carries no active, unexpired session cookie.
	ErrUnauthorized = errors.New("unauthorized")
)

// Store is the narrow pre-authentication runtime store interface implemented by *postgres.Store.
type Store interface {
	GetWebCredentialByLogin(ctx context.Context, loginName string) (store.WebCredentialRecord, error)
	CreateHTTPSession(ctx context.Context, tokenHash []byte, userID identity.UserID, createdAt, expiresAt time.Time) error
	ResolveHTTPSession(ctx context.Context, tokenHash []byte, now time.Time) (store.HTTPSessionUser, error)
	DeleteHTTPSession(ctx context.Context, tokenHash []byte) error
	DeleteUserHTTPSessions(ctx context.Context, userID identity.UserID) (int64, error)
	DeleteExpiredHTTPSessions(ctx context.Context, now time.Time) (int64, error)
}

// AdminStore is the administrative CLI store interface implemented by *postgres.Store.
type AdminStore interface {
	ListAuthUsers(ctx context.Context, now time.Time) ([]store.AuthUserSummary, error)
	UpsertWebCredential(ctx context.Context, userID identity.UserID, loginName, passwordHash string) error
	DisableWebCredential(ctx context.Context, userID identity.UserID) (int64, error)
	DeleteUserHTTPSessions(ctx context.Context, userID identity.UserID) (int64, error)
}

// Options configures an Authenticator.
type Options struct {
	Store               Store
	SessionTTL          time.Duration
	InsecureCookie      bool
	TrustProxyHeaders   bool
	MaxConcurrentHashes int
	SemaphoreWait       time.Duration
	IPRateLimit         rate.Limit
	IPBurst             int
	LoginRateLimit      rate.Limit
	LoginBurst          int
	Now                 func() time.Time
	Logger              *slog.Logger
}

// Authenticator manages password login verification, bounded KDF work, cookie sessions, and auth middleware.
type Authenticator struct {
	store             Store
	sessionTTL        time.Duration
	insecureCookie    bool
	trustProxyHeaders bool
	now               func() time.Time
	logger            *slog.Logger
	kdfSem            *KDFSemaphore
	ipLimiter         *KeyedLimiter
	loginLimiter      *KeyedLimiter
	dummyHash         string
	kdfVerifyCalls    atomic.Int64
}

// NewAuthenticator creates an Authenticator and generates a startup dummy Argon2id hash for constant-work rejection.
func NewAuthenticator(opts Options) (*Authenticator, error) {
	if opts.Store == nil {
		return nil, errors.New("httpauth: store is required")
	}
	ttl := opts.SessionTTL
	if ttl <= 0 {
		ttl = defaultSessionTTL
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	logger := opts.Logger
	if logger == nil {
		logger = slog.Default()
	}
	ipRate := opts.IPRateLimit
	if ipRate <= 0 {
		ipRate = rate.Every(defaultLoginRateEvery)
	}
	ipBurst := opts.IPBurst
	if ipBurst <= 0 {
		ipBurst = defaultLoginBurst
	}
	loginRate := opts.LoginRateLimit
	if loginRate <= 0 {
		loginRate = rate.Every(defaultLoginRateEvery)
	}
	loginBurst := opts.LoginBurst
	if loginBurst <= 0 {
		loginBurst = defaultLoginBurst
	}

	var dummySecret [32]byte
	if _, err := rand.Read(dummySecret[:]); err != nil {
		return nil, fmt.Errorf("generate dummy secret: %w", err)
	}
	dummyHash, err := HashPassword(base64.RawURLEncoding.EncodeToString(dummySecret[:]))
	if err != nil {
		return nil, fmt.Errorf("hash dummy secret: %w", err)
	}

	return &Authenticator{
		store:             opts.Store,
		sessionTTL:        ttl,
		insecureCookie:    opts.InsecureCookie,
		trustProxyHeaders: opts.TrustProxyHeaders,
		now:               nowFn,
		logger:            logger,
		kdfSem:            NewKDFSemaphore(opts.MaxConcurrentHashes, opts.SemaphoreWait),
		ipLimiter:         NewKeyedLimiter(ipRate, ipBurst, defaultMaxLimiterEntries),
		loginLimiter:      NewKeyedLimiter(loginRate, loginBurst, defaultMaxLimiterEntries),
		dummyHash:         dummyHash,
	}, nil
}

// CookieName returns the configured session cookie name (__Host-nestor_session or loopback nestor_session).
func (a *Authenticator) CookieName() string {
	if a.insecureCookie {
		return insecureCookieName
	}
	return secureCookieName
}

// Login authenticates loginName and password, issuing a new SHA-256-hashed session cookie on success.
func (a *Authenticator) Login(ctx context.Context, r *http.Request, loginName, password string) (store.HTTPSessionUser, *http.Cookie, error) {
	now := a.now().UTC()
	ip := ClientIP(r, a.trustProxyHeaders)
	if !a.ipLimiter.Allow(ip, now) {
		a.logger.WarnContext(ctx, "http auth", "event", "login_rate_limited", "scope", "ip")
		return store.HTTPSessionUser{}, nil, ErrRateLimited
	}
	normLogin, validFormat := ValidateLoginName(loginName)
	loginKey := normLogin
	if validFormat != nil {
		loginKey = strings.ToLower(strings.TrimSpace(loginName))
	}
	if loginKey != "" && !a.loginLimiter.Allow(loginKey, now) {
		a.logger.WarnContext(ctx, "http auth", "event", "login_rate_limited", "scope", "login")
		return store.HTTPSessionUser{}, nil, ErrRateLimited
	}

	var (
		rec   store.WebCredentialRecord
		found bool
	)
	if validFormat == nil {
		var err error
		rec, err = a.store.GetWebCredentialByLogin(ctx, normLogin)
		switch {
		case err == nil:
			found = true
		case errors.Is(err, store.ErrWebCredentialNotFound):
			found = false
		default:
			return store.HTTPSessionUser{}, nil, fmt.Errorf("lookup web credential: %w", err)
		}
	}

	if err := a.kdfSem.Acquire(ctx); err != nil {
		if errors.Is(err, ErrTooBusy) {
			a.logger.WarnContext(ctx, "http auth", "event", "login_shed")
			return store.HTTPSessionUser{}, nil, ErrRateLimited
		}
		return store.HTTPSessionUser{}, nil, err
	}
	targetHash := a.dummyHash
	if found && rec.Active {
		targetHash = rec.PasswordHash
	}
	kdfPassword := password
	if len(kdfPassword) > maxPasswordBytes {
		// Bound KDF input size while still burning a constant Argon2id slot on oversized submissions.
		kdfPassword = "oversized-password-placeholder"
	}
	a.kdfVerifyCalls.Add(1)
	ok, verifyErr := VerifyPassword(kdfPassword, targetHash)
	a.kdfSem.Release()

	if verifyErr != nil {
		return store.HTTPSessionUser{}, nil, fmt.Errorf("verify password: %w", verifyErr)
	}
	if !found || !rec.Active || !ok || len(password) > maxPasswordBytes {
		reason := "bad_password"
		if !found {
			reason = "unknown_user"
		} else if !rec.Active {
			reason = "disabled"
		}
		a.logger.WarnContext(ctx, "http auth", "event", "login_failed", "reason", reason)
		return store.HTTPSessionUser{}, nil, ErrInvalidCredentials
	}

	var rawToken [sessionTokenBytes]byte
	if _, err := rand.Read(rawToken[:]); err != nil {
		return store.HTTPSessionUser{}, nil, fmt.Errorf("generate session token: %w", err)
	}
	sum := sha256.Sum256(rawToken[:])
	expiresAt := now.Add(a.sessionTTL)
	if err := a.store.CreateHTTPSession(ctx, sum[:], rec.UserID, now, expiresAt); err != nil {
		return store.HTTPSessionUser{}, nil, fmt.Errorf("persist session: %w", err)
	}

	cookie := &http.Cookie{
		Name:     a.CookieName(),
		Value:    base64.RawURLEncoding.EncodeToString(rawToken[:]),
		Path:     "/",
		MaxAge:   int(a.sessionTTL.Seconds()),
		HttpOnly: true,
		Secure:   !a.insecureCookie,
		SameSite: http.SameSiteLaxMode,
	}
	a.logger.InfoContext(identity.WithUser(ctx, rec.UserID), "http auth", "event", "login_ok")
	return store.HTTPSessionUser{
		UserID:      rec.UserID,
		DisplayName: rec.DisplayName,
		LoginName:   rec.LoginName,
	}, cookie, nil
}

// AuthenticateRequest validates the caller's session cookie and returns the active user.
func (a *Authenticator) AuthenticateRequest(r *http.Request) (store.HTTPSessionUser, error) {
	ctx := r.Context()
	c, err := r.Cookie(a.CookieName())
	if err != nil || c.Value == "" {
		a.logger.InfoContext(ctx, "http auth", "event", "session_rejected", "reason", "missing_cookie")
		return store.HTTPSessionUser{}, ErrUnauthorized
	}
	raw, err := base64.RawURLEncoding.DecodeString(c.Value)
	if err != nil || len(raw) != sessionTokenBytes {
		a.logger.InfoContext(ctx, "http auth", "event", "session_rejected", "reason", "malformed_cookie")
		return store.HTTPSessionUser{}, ErrUnauthorized
	}
	sum := sha256.Sum256(raw)
	user, err := a.store.ResolveHTTPSession(ctx, sum[:], a.now().UTC())
	if err != nil {
		if errors.Is(err, store.ErrHTTPSessionNotFound) {
			a.logger.InfoContext(ctx, "http auth", "event", "session_rejected", "reason", "invalid_or_expired")
			return store.HTTPSessionUser{}, ErrUnauthorized
		}
		return store.HTTPSessionUser{}, fmt.Errorf("resolve session: %w", err)
	}
	return user, nil
}

// Logout deletes any valid session referenced by r's cookie and returns a clearing Set-Cookie.
func (a *Authenticator) Logout(ctx context.Context, r *http.Request) (*http.Cookie, error) {
	if c, err := r.Cookie(a.CookieName()); err == nil && c.Value != "" {
		if raw, decErr := base64.RawURLEncoding.DecodeString(c.Value); decErr == nil && len(raw) == sessionTokenBytes {
			sum := sha256.Sum256(raw)
			if err := a.store.DeleteHTTPSession(ctx, sum[:]); err != nil {
				return nil, fmt.Errorf("delete session: %w", err)
			}
		}
	}
	a.logger.InfoContext(ctx, "http auth", "event", "logout")
	return &http.Cookie{
		Name:     a.CookieName(),
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		Expires:  time.Unix(0, 0).UTC(),
		HttpOnly: true,
		Secure:   !a.insecureCookie,
		SameSite: http.SameSiteLaxMode,
	}, nil
}

// Middleware resolves the session cookie once at the HTTP boundary into identity.UserID on ctx,
// passing no login names or tokens to downstream handlers.
func (a *Authenticator) Middleware(
	onUnauthorized, onInternalError http.HandlerFunc,
	onAuthenticated func(*http.Request, identity.UserID),
) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			user, err := a.AuthenticateRequest(r)
			if err != nil {
				if errors.Is(err, ErrUnauthorized) {
					onUnauthorized(w, r)
					return
				}
				onInternalError(w, r)
				return
			}
			if onAuthenticated != nil {
				onAuthenticated(r, user.UserID)
			}
			next.ServeHTTP(w, r.WithContext(identity.WithUser(r.Context(), user.UserID)))
		})
	}
}
