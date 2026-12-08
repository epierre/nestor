package httpapi

import (
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/epierre/nestor/internal/identity"
	"github.com/epierre/nestor/internal/store"
)

type conversationDTO struct {
	ID            int64   `json:"id"`
	Channel       string  `json:"channel"`
	Title         string  `json:"title"`
	Preview       string  `json:"preview"`
	MessageCount  int     `json:"message_count"`
	StartedAt     string  `json:"started_at"`
	EndedAt       *string `json:"ended_at"`
	LastMessageAt *string `json:"last_message_at"`
}

type messageDTO struct {
	ID        int64  `json:"id"`
	Role      string `json:"role"`
	Kind      string `json:"kind"`
	Content   string `json:"content"`
	CreatedAt string `json:"created_at"`
}

func toConversationDTO(c store.ConversationSummary) conversationDTO {
	var endedAt, lastMsgAt *string
	if c.EndedAt != nil {
		s := c.EndedAt.UTC().Format(time.RFC3339Nano)
		endedAt = &s
	}
	if c.LastMessageAt != nil {
		s := c.LastMessageAt.UTC().Format(time.RFC3339Nano)
		lastMsgAt = &s
	}
	return conversationDTO{
		ID:            c.ID,
		Channel:       c.Channel,
		Title:         c.Title,
		Preview:       c.Preview,
		MessageCount:  c.MessageCount,
		StartedAt:     c.StartedAt.UTC().Format(time.RFC3339Nano),
		EndedAt:       endedAt,
		LastMessageAt: lastMsgAt,
	}
}

func encodeCursor(c *store.ConversationCursor) string {
	if c == nil {
		return ""
	}
	raw := fmt.Sprintf("%d:%d", c.ActivityAt.UTC().UnixNano(), c.ID)
	return base64.RawURLEncoding.EncodeToString([]byte(raw))
}

func decodeCursor(raw string) (*store.ConversationCursor, error) {
	b, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil {
		return nil, errors.New("invalid cursor encoding")
	}
	nanoText, idText, ok := strings.Cut(string(b), ":")
	if !ok {
		return nil, errors.New("invalid cursor format")
	}
	nanos, err := strconv.ParseInt(nanoText, 10, 64)
	if err != nil {
		return nil, errors.New("invalid cursor timestamp")
	}
	id, err := strconv.ParseInt(idText, 10, 64)
	if err != nil || id <= 0 {
		return nil, errors.New("invalid cursor id")
	}
	return &store.ConversationCursor{
		ActivityAt: time.Unix(0, nanos).UTC(),
		ID:         id,
	}, nil
}

func parsePositiveIntParam(raw string) (int, error) {
	v, err := strconv.Atoi(raw)
	if err != nil || v <= 0 {
		return 0, errors.New("must be a positive integer")
	}
	return v, nil
}

func parsePositiveInt64Param(raw string) (int64, error) {
	v, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || v <= 0 {
		return 0, errors.New("must be a positive integer")
	}
	return v, nil
}

func (s *Server) handleListConversations(w http.ResponseWriter, r *http.Request) {
	setRoute(r.Context(), r.Method+" /api/conversations")
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		writeMethodNotAllowed(w, "GET, HEAD")
		return
	}
	user, err := identity.UserFrom(r.Context())
	if err != nil {
		writeAPIError(w, http.StatusUnauthorized, "unauthorized", "authentication required")
		return
	}

	q := r.URL.Query()
	limit := store.DefaultConversationsLimit
	if rawLimit := strings.TrimSpace(q.Get("limit")); rawLimit != "" {
		v, err := parsePositiveIntParam(rawLimit)
		if err != nil {
			writeAPIError(w, http.StatusBadRequest, "bad_request", "limit must be a positive integer")
			return
		}
		limit = min(v, store.MaxConversationsLimit)
	}

	var cursor *store.ConversationCursor
	if rawCursor := strings.TrimSpace(q.Get("cursor")); rawCursor != "" {
		c, err := decodeCursor(rawCursor)
		if err != nil {
			writeAPIError(w, http.StatusBadRequest, "bad_request", "invalid cursor")
			return
		}
		cursor = c
	}

	page, err := s.store.ListConversations(r.Context(), user, store.ConversationListFilter{
		Limit:  limit,
		Cursor: cursor,
	})
	if err != nil {
		s.logger.ErrorContext(r.Context(), "list conversations failed", "error", err)
		writeAPIError(w, http.StatusInternalServerError, "internal_error", "internal server error")
		return
	}

	items := make([]conversationDTO, len(page.Conversations))
	for i, c := range page.Conversations {
		items[i] = toConversationDTO(c)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"conversations": items,
		"next_cursor":   encodeCursor(page.NextCursor),
	})
}

func (s *Server) handleGetConversation(w http.ResponseWriter, r *http.Request) {
	setRoute(r.Context(), r.Method+" /api/conversations/{id}")
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		writeMethodNotAllowed(w, "GET, HEAD")
		return
	}
	user, err := identity.UserFrom(r.Context())
	if err != nil {
		writeAPIError(w, http.StatusUnauthorized, "unauthorized", "authentication required")
		return
	}
	convID, err := parsePositiveInt64Param(r.PathValue("id"))
	if err != nil {
		writeAPIError(w, http.StatusNotFound, "not_found", "conversation not found")
		return
	}

	summary, err := s.store.GetConversationSummary(r.Context(), user, convID)
	if err != nil {
		if errors.Is(err, store.ErrConversationNotFound) {
			writeAPIError(w, http.StatusNotFound, "not_found", "conversation not found")
			return
		}
		s.logger.ErrorContext(r.Context(), "get conversation summary failed", "error", err)
		writeAPIError(w, http.StatusInternalServerError, "internal_error", "internal server error")
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"conversation": toConversationDTO(summary),
	})
}

func (s *Server) handleListConversationMessages(w http.ResponseWriter, r *http.Request) {
	setRoute(r.Context(), r.Method+" /api/conversations/{id}/messages")
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		writeMethodNotAllowed(w, "GET, HEAD")
		return
	}
	user, err := identity.UserFrom(r.Context())
	if err != nil {
		writeAPIError(w, http.StatusUnauthorized, "unauthorized", "authentication required")
		return
	}
	convID, err := parsePositiveInt64Param(r.PathValue("id"))
	if err != nil {
		writeAPIError(w, http.StatusNotFound, "not_found", "conversation not found")
		return
	}

	q := r.URL.Query()
	limit := store.DefaultConversationMessagesLimit
	if rawLimit := strings.TrimSpace(q.Get("limit")); rawLimit != "" {
		v, err := parsePositiveIntParam(rawLimit)
		if err != nil {
			writeAPIError(w, http.StatusBadRequest, "bad_request", "limit must be a positive integer")
			return
		}
		limit = min(v, store.MaxConversationMessagesLimit)
	}

	var beforeID int64
	if rawBefore := strings.TrimSpace(q.Get("before_id")); rawBefore != "" {
		v, err := parsePositiveInt64Param(rawBefore)
		if err != nil {
			writeAPIError(w, http.StatusBadRequest, "bad_request", "before_id must be a positive integer")
			return
		}
		beforeID = v
	}

	page, err := s.store.ListConversationMessages(r.Context(), user, convID, beforeID, limit)
	if err != nil {
		if errors.Is(err, store.ErrConversationNotFound) {
			writeAPIError(w, http.StatusNotFound, "not_found", "conversation not found")
			return
		}
		s.logger.ErrorContext(r.Context(), "list conversation messages failed", "error", err)
		writeAPIError(w, http.StatusInternalServerError, "internal_error", "internal server error")
		return
	}

	msgs := make([]messageDTO, len(page.Messages))
	for i, m := range page.Messages {
		msgs[i] = messageDTO{
			ID:        m.ID,
			Role:      string(m.Role),
			Kind:      m.Kind,
			Content:   m.Content,
			CreatedAt: m.CreatedAt.UTC().Format(time.RFC3339Nano),
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"messages":       msgs,
		"has_more":       page.HasMore,
		"next_before_id": page.NextBeforeID,
	})
}
