package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"strings"
	"time"

	"github.com/epierre/nestor/internal/identity"
	"github.com/epierre/nestor/internal/obs"
)

const contentSecurityPolicy = "default-src 'none'; script-src 'self'; style-src 'self'; img-src 'self'; connect-src 'self'; font-src 'self'; base-uri 'none'; form-action 'self'; frame-ancestors 'none'"

type metaContextKey struct{}

type requestMeta struct {
	userID    identity.UserID
	route     string
	requestID string
}

func withRequestMeta(ctx context.Context, meta *requestMeta) context.Context {
	return context.WithValue(ctx, metaContextKey{}, meta)
}

func requestIDFrom(ctx context.Context) string {
	if meta, ok := ctx.Value(metaContextKey{}).(*requestMeta); ok && meta != nil {
		return meta.requestID
	}
	return ""
}

func setRoute(ctx context.Context, route string) {
	if meta, ok := ctx.Value(metaContextKey{}).(*requestMeta); ok && meta != nil {
		meta.route = route
	}
}

func setAuthenticatedUser(ctx context.Context, userID identity.UserID) {
	if meta, ok := ctx.Value(metaContextKey{}).(*requestMeta); ok && meta != nil {
		meta.userID = userID
	}
}

type statusResponseWriter struct {
	http.ResponseWriter
	status      int
	wroteHeader bool
}

func (w *statusResponseWriter) WriteHeader(code int) {
	if !w.wroteHeader {
		w.status = code
		w.wroteHeader = true
		w.ResponseWriter.WriteHeader(code)
	}
}

func (w *statusResponseWriter) Write(b []byte) (int, error) {
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	return w.ResponseWriter.Write(b)
}

func (w *statusResponseWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

func (s *Server) withSecurityAndLogging(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		reqID := obs.NewRequestID()
		meta := &requestMeta{requestID: reqID}

		h := w.Header()
		h.Set("X-Request-Id", reqID)
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Content-Security-Policy", contentSecurityPolicy)

		ctx := obs.WithRequestID(withRequestMeta(r.Context(), meta), reqID)
		sw := &statusResponseWriter{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(sw, r.WithContext(ctx))

		logCtx := ctx
		if meta.userID != 0 {
			logCtx = identity.WithUser(logCtx, meta.userID)
		}
		route := meta.route
		if route == "" {
			route = fallbackRouteLabel(r)
		}
		latencyMS := time.Since(start).Milliseconds()
		if latencyMS == 0 {
			latencyMS = 1
		}
		s.logger.InfoContext(logCtx, "http request",
			"method", r.Method,
			"route", route,
			"status", sw.status,
			"latency_ms", latencyMS,
		)
	})
}

func fallbackRouteLabel(r *http.Request) string {
	if r.URL.Path == "/api" || strings.HasPrefix(r.URL.Path, "/api/") {
		return r.Method + " /api/*"
	}
	return r.Method + " /static"
}

func requireJSONContentType(w http.ResponseWriter, r *http.Request) bool {
	ct := strings.TrimSpace(r.Header.Get("Content-Type"))
	if ct == "" {
		writeAPIError(w, http.StatusUnsupportedMediaType, "unsupported_media_type", "Content-Type must be application/json")
		return false
	}
	mediaType, _, err := mime.ParseMediaType(ct)
	if err != nil || mediaType != "application/json" {
		writeAPIError(w, http.StatusUnsupportedMediaType, "unsupported_media_type", "Content-Type must be application/json")
		return false
	}
	return true
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	h := w.Header()
	h.Set("Content-Type", "application/json; charset=utf-8")
	h.Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func writeAPIError(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, map[string]any{
		"error": map[string]string{
			"code":    code,
			"message": message,
		},
	})
}

func writeMethodNotAllowed(w http.ResponseWriter, allow string) {
	w.Header().Set("Allow", allow)
	writeAPIError(w, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed")
}

func readJSONBody(w http.ResponseWriter, r *http.Request, maxBytes int64, dst any) bool {
	if !requireJSONContentType(w, r) {
		return false
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxBytes)
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeAPIError(w, http.StatusRequestEntityTooLarge, "request_too_large", "request body too large")
			return false
		}
		writeAPIError(w, http.StatusBadRequest, "bad_request", "unable to read request body")
		return false
	}
	if err := decodeStrictJSON(raw, dst); err != nil {
		writeAPIError(w, http.StatusBadRequest, "bad_request", "invalid JSON request body")
		return false
	}
	return true
}
