// Package httpapi serves Nestor's JSON REST API and embedded static browser UI.
package httpapi

import (
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"mime"
	"net/http"
	"path"
	"strconv"
	"strings"
	"time"

	"golang.org/x/time/rate"

	"github.com/epierre/nestor/internal/httpauth"
	"github.com/epierre/nestor/internal/identity"
	"github.com/epierre/nestor/internal/store"
)

const (
	defaultWriteRateLimit rate.Limit = 1
	defaultWriteBurst                = 10
	maxWriteLimiterUsers             = 4096
)

// ConversationService executes and tracks detached background turns for first-party 'app'
// conversations without coupling httpapi to agent or channel implementations.
type ConversationService interface {
	IsTurnActive(user identity.UserID, conversationID int64) bool
	RunNewConversation(ctx context.Context, user identity.UserID, originRequestID string, createFn func() (store.ConversationSummary, store.Message, bool, error), firstMessageForTitle string) (store.ConversationSummary, store.Message, bool, error)
	RunExistingConversationTurn(ctx context.Context, user identity.UserID, conversationID int64, originRequestID string, appendFn func() (store.ConversationSummary, store.Message, error)) (store.ConversationSummary, store.Message, error)
}

// ServerOptions configures the HTTP REST and static UI server.
type ServerOptions struct {
	Auth           *httpauth.Authenticator
	Store          store.Store
	StaticFS       fs.FS
	Conversations  ConversationService
	WriteRateLimit rate.Limit
	WriteBurst     int
	Logger         *slog.Logger
}

// Server serves /api/... JSON endpoints and static browser assets.
type Server struct {
	auth          *httpauth.Authenticator
	store         store.Store
	staticFS      fs.FS
	conversations ConversationService
	writeLimiter  *httpauth.KeyedLimiter
	logger        *slog.Logger
	handler       http.Handler
}

// NewServer builds an HTTP handler enforcing security headers, CSRF protection, authentication,
// user-scoped conversation endpoints, and static UI asset serving.
func NewServer(opts ServerOptions) (*Server, error) {
	if opts.Auth == nil {
		return nil, errors.New("httpapi: auth is required")
	}
	if opts.Store == nil {
		return nil, errors.New("httpapi: store is required")
	}
	if opts.StaticFS == nil {
		return nil, errors.New("httpapi: static filesystem is required")
	}
	logger := opts.Logger
	if logger == nil {
		logger = slog.Default()
	}
	writeLimit := opts.WriteRateLimit
	if writeLimit <= 0 {
		writeLimit = defaultWriteRateLimit
	}
	writeBurst := opts.WriteBurst
	if writeBurst <= 0 {
		writeBurst = defaultWriteBurst
	}

	s := &Server{
		auth:          opts.Auth,
		store:         opts.Store,
		staticFS:      opts.StaticFS,
		conversations: opts.Conversations,
		writeLimiter:  httpauth.NewKeyedLimiter(writeLimit, writeBurst, maxWriteLimiterUsers),
		logger:        logger,
	}

	requireUser := s.auth.Middleware(
		func(w http.ResponseWriter, _ *http.Request) {
			writeAPIError(w, http.StatusUnauthorized, "unauthorized", "authentication required")
		},
		func(w http.ResponseWriter, _ *http.Request) {
			writeAPIError(w, http.StatusInternalServerError, "internal_error", "internal server error")
		},
		func(r *http.Request, userID identity.UserID) {
			setAuthenticatedUser(r.Context(), userID)
		},
	)

	apiMux := http.NewServeMux()
	apiMux.HandleFunc("/api/auth/login", s.handleLogin)
	apiMux.HandleFunc("/api/auth/logout", s.handleLogout)
	apiMux.HandleFunc("/api/auth/me", s.handleMe)
	apiMux.Handle("/api/conversations", requireUser(http.HandlerFunc(s.handleConversations)))
	apiMux.Handle("/api/conversations/{id}", requireUser(http.HandlerFunc(s.handleConversationByID)))
	apiMux.Handle("/api/conversations/{id}/messages", requireUser(http.HandlerFunc(s.handleConversationMessages)))
	apiMux.HandleFunc("/api/", s.handleAPIUnknown)
	apiMux.HandleFunc("/api", s.handleAPIUnknown)

	cop := http.NewCrossOriginProtection()
	cop.SetDenyHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		setRoute(r.Context(), fallbackRouteLabel(r))
		writeAPIError(w, http.StatusForbidden, "csrf_rejected", "cross-origin request rejected")
	}))
	protectedAPI := cop.Handler(apiMux)

	rootMux := http.NewServeMux()
	rootMux.Handle("/api/", protectedAPI)
	rootMux.Handle("/api", protectedAPI)
	rootMux.HandleFunc("/", s.handleStatic)

	s.handler = s.withSecurityAndLogging(rootMux)
	return s, nil
}

// ServeHTTP implements http.Handler.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.handler.ServeHTTP(w, r)
}

func (s *Server) allowWrite(user identity.UserID) bool {
	if s.writeLimiter == nil {
		return true
	}
	return s.writeLimiter.Allow(strconv.FormatInt(int64(user), 10), time.Now())
}

func (s *Server) handleAPIUnknown(w http.ResponseWriter, r *http.Request) {
	setRoute(r.Context(), r.Method+" /api/*")
	writeAPIError(w, http.StatusNotFound, "not_found", "endpoint not found")
}

func (s *Server) handleStatic(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		setRoute(r.Context(), r.Method+" /static")
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	clean := path.Clean("/" + r.URL.Path)
	rel := strings.TrimPrefix(clean, "/")
	if rel == "" || rel == "index.html" {
		setRoute(r.Context(), r.Method+" /")
		s.serveStaticFile(w, r, "index.html")
		return
	}
	for _, seg := range strings.Split(rel, "/") {
		if seg == "" || strings.HasPrefix(seg, ".") {
			setRoute(r.Context(), r.Method+" /static")
			http.NotFound(w, r)
			return
		}
	}
	setRoute(r.Context(), r.Method+" /static")
	s.serveStaticFile(w, r, rel)
}

func (s *Server) serveStaticFile(w http.ResponseWriter, r *http.Request, rel string) {
	f, err := s.staticFS.Open(rel)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil || info.IsDir() {
		http.NotFound(w, r)
		return
	}

	if ct := staticContentType(rel); ct != "" {
		w.Header().Set("Content-Type", ct)
	}
	w.Header().Set("Cache-Control", "no-cache")

	if rs, ok := f.(io.ReadSeeker); ok {
		http.ServeContent(w, r, path.Base(rel), info.ModTime(), rs)
		return
	}
	data, err := io.ReadAll(f)
	if err != nil {
		http.Error(w, "internal server error", http.StatusInternalServerError)
		return
	}
	http.ServeContent(w, r, path.Base(rel), time.Time{}, bytes.NewReader(data))
}

func staticContentType(name string) string {
	switch path.Ext(name) {
	case ".html":
		return "text/html; charset=utf-8"
	case ".js", ".mjs":
		return "application/javascript; charset=utf-8"
	case ".css":
		return "text/css; charset=utf-8"
	case ".svg":
		return "image/svg+xml"
	case ".json":
		return "application/json; charset=utf-8"
	default:
		return mime.TypeByExtension(path.Ext(name))
	}
}
