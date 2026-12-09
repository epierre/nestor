package httpapi

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"github.com/epierre/nestor/internal/httpauth"
	"github.com/epierre/nestor/internal/store"
)

const maxAuthBodyBytes = 4096

type userDTO struct {
	ID          int64  `json:"id"`
	DisplayName string `json:"display_name"`
	LoginName   string `json:"login_name"`
}

func toUserDTO(u store.HTTPSessionUser) userDTO {
	return userDTO{
		ID:          int64(u.UserID),
		DisplayName: u.DisplayName,
		LoginName:   u.LoginName,
	}
}

func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	setRoute(r.Context(), r.Method+" /api/auth/login")
	if r.Method != http.MethodPost {
		writeMethodNotAllowed(w, http.MethodPost)
		return
	}
	if !requireJSONContentType(w, r) {
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxAuthBodyBytes)
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeAPIError(w, http.StatusRequestEntityTooLarge, "request_too_large", "request body too large")
			return
		}
		writeAPIError(w, http.StatusBadRequest, "bad_request", "unable to read request body")
		return
	}

	var req struct {
		LoginName string `json:"login_name"`
		Password  string `json:"password"`
	}
	if err := decodeStrictJSON(raw, &req); err != nil {
		writeAPIError(w, http.StatusBadRequest, "bad_request", "invalid JSON request body")
		return
	}

	user, cookie, err := s.auth.Login(r.Context(), r, req.LoginName, req.Password)
	if err != nil {
		switch {
		case errors.Is(err, httpauth.ErrRateLimited):
			writeAPIError(w, http.StatusTooManyRequests, "rate_limited", "too many login attempts; please try again later")
		case errors.Is(err, httpauth.ErrInvalidCredentials):
			writeAPIError(w, http.StatusUnauthorized, "invalid_credentials", "invalid login name or password")
		default:
			s.logger.ErrorContext(r.Context(), "http auth login error", "error", err)
			writeAPIError(w, http.StatusInternalServerError, "internal_error", "internal server error")
		}
		return
	}

	setAuthenticatedUser(r.Context(), user.UserID)
	http.SetCookie(w, cookie)
	writeJSON(w, http.StatusOK, map[string]any{"user": toUserDTO(user)})
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	setRoute(r.Context(), r.Method+" /api/auth/logout")
	if r.Method != http.MethodPost {
		writeMethodNotAllowed(w, http.MethodPost)
		return
	}
	if !requireJSONContentType(w, r) {
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxAuthBodyBytes)
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeAPIError(w, http.StatusRequestEntityTooLarge, "request_too_large", "request body too large")
			return
		}
		writeAPIError(w, http.StatusBadRequest, "bad_request", "unable to read request body")
		return
	}
	if len(bytes.TrimSpace(raw)) > 0 {
		var obj map[string]any
		if err := decodeStrictJSON(raw, &obj); err != nil || obj == nil {
			writeAPIError(w, http.StatusBadRequest, "bad_request", "invalid JSON request body")
			return
		}
	}

	clearCookie, err := s.auth.Logout(r.Context(), r)
	if err != nil {
		s.logger.ErrorContext(r.Context(), "http auth logout error", "error", err)
		writeAPIError(w, http.StatusInternalServerError, "internal_error", "internal server error")
		return
	}
	http.SetCookie(w, clearCookie)
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) handleMe(w http.ResponseWriter, r *http.Request) {
	setRoute(r.Context(), r.Method+" /api/auth/me")
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		writeMethodNotAllowed(w, "GET, HEAD")
		return
	}
	user, err := s.auth.AuthenticateRequest(r)
	if err != nil {
		if errors.Is(err, httpauth.ErrUnauthorized) {
			writeAPIError(w, http.StatusUnauthorized, "unauthorized", "authentication required")
			return
		}
		s.logger.ErrorContext(r.Context(), "http auth me error", "error", err)
		writeAPIError(w, http.StatusInternalServerError, "internal_error", "internal server error")
		return
	}
	setAuthenticatedUser(r.Context(), user.UserID)
	writeJSON(w, http.StatusOK, map[string]any{"user": toUserDTO(user)})
}

func decodeStrictJSON(raw []byte, dst any) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	if err := dec.Decode(dst); err != nil {
		return err
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return errors.New("unexpected trailing JSON data")
	}
	return nil
}
