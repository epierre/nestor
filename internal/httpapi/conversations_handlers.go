package httpapi

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/epierre/nestor/internal/identity"
	"github.com/epierre/nestor/internal/model"
	"github.com/epierre/nestor/internal/store"
)

const (
	maxConversationMessageBodyBytes = 65536
	maxConversationPatchBodyBytes   = 4096
	maxAppMessageRunes              = 16384
)

type conversationDTO struct {
	ID            int64   `json:"id"`
	Channel       string  `json:"channel"`
	Title         string  `json:"title"`
	TitleSource   string  `json:"title_source"`
	Preview       string  `json:"preview"`
	MessageCount  int     `json:"message_count"`
	StartedAt     string  `json:"started_at"`
	EndedAt       *string `json:"ended_at"`
	LastMessageAt *string `json:"last_message_at"`
	ActiveTurn    bool    `json:"active_turn"`
	LastTurnError string  `json:"last_turn_error"`
}

type messageDTO struct {
	ID        int64  `json:"id"`
	Role      string `json:"role"`
	Kind      string `json:"kind"`
	Content   string `json:"content"`
	CreatedAt string `json:"created_at"`
}

func (s *Server) toConversationDTO(user identity.UserID, c store.ConversationSummary) conversationDTO {
	var endedAt, lastMsgAt *string
	if c.EndedAt != nil {
		str := c.EndedAt.UTC().Format(time.RFC3339Nano)
		endedAt = &str
	}
	if c.LastMessageAt != nil {
		str := c.LastMessageAt.UTC().Format(time.RFC3339Nano)
		lastMsgAt = &str
	}
	return conversationDTO{
		ID:            c.ID,
		Channel:       c.Channel,
		Title:         c.Title,
		TitleSource:   c.TitleSource,
		Preview:       c.Preview,
		MessageCount:  c.MessageCount,
		StartedAt:     c.StartedAt.UTC().Format(time.RFC3339Nano),
		EndedAt:       endedAt,
		LastMessageAt: lastMsgAt,
		ActiveTurn:    s.conversations != nil && s.conversations.IsTurnActive(user, c.ID),
		LastTurnError: c.LastTurnError,
	}
}

func toMessageDTO(m store.ConversationMessage) messageDTO {
	return messageDTO{
		ID:        m.ID,
		Role:      string(m.Role),
		Kind:      m.Kind,
		Content:   m.Content,
		CreatedAt: m.CreatedAt.UTC().Format(time.RFC3339Nano),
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

func validateAppMessage(raw string) (string, error) {
	if !utf8.ValidString(raw) || strings.ContainsRune(raw, '\x00') {
		return "", errors.New("message must be valid UTF-8 without NUL bytes")
	}
	trimmed := strings.TrimSpace(raw)
	n := utf8.RuneCountInString(trimmed)
	if n == 0 || n > maxAppMessageRunes {
		return "", errors.New("message must be between 1 and 16384 characters")
	}
	return trimmed, nil
}

func validateClientMessageID(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", nil
	}
	if !utf8.ValidString(trimmed) || utf8.RuneCountInString(trimmed) > store.MaxClientCreateKeyRunes {
		return "", errors.New("client_message_id must be valid UTF-8 up to 128 characters")
	}
	for _, r := range trimmed {
		if unicode.IsControl(r) {
			return "", errors.New("client_message_id cannot contain control characters")
		}
	}
	return trimmed, nil
}

func (s *Server) handleConversations(w http.ResponseWriter, r *http.Request) {
	setRoute(r.Context(), r.Method+" /api/conversations")
	switch r.Method {
	case http.MethodGet, http.MethodHead:
		s.handleListConversations(w, r)
	case http.MethodPost:
		s.handleCreateConversation(w, r)
	default:
		writeMethodNotAllowed(w, "GET, HEAD, POST")
	}
}

func (s *Server) handleConversationByID(w http.ResponseWriter, r *http.Request) {
	setRoute(r.Context(), r.Method+" /api/conversations/{id}")
	switch r.Method {
	case http.MethodGet, http.MethodHead:
		s.handleGetConversation(w, r)
	case http.MethodPatch:
		s.handleRenameConversation(w, r)
	default:
		writeMethodNotAllowed(w, "GET, HEAD, PATCH")
	}
}

func (s *Server) handleConversationMessages(w http.ResponseWriter, r *http.Request) {
	setRoute(r.Context(), r.Method+" /api/conversations/{id}/messages")
	switch r.Method {
	case http.MethodGet, http.MethodHead:
		s.handleListConversationMessages(w, r)
	case http.MethodPost:
		s.handlePostConversationMessage(w, r)
	default:
		writeMethodNotAllowed(w, "GET, HEAD, POST")
	}
}

func (s *Server) handleListConversations(w http.ResponseWriter, r *http.Request) {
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
		items[i] = s.toConversationDTO(user, c)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"conversations": items,
		"next_cursor":   encodeCursor(page.NextCursor),
	})
}

func (s *Server) handleCreateConversation(w http.ResponseWriter, r *http.Request) {
	user, err := identity.UserFrom(r.Context())
	if err != nil {
		writeAPIError(w, http.StatusUnauthorized, "unauthorized", "authentication required")
		return
	}

	var req struct {
		Message         string `json:"message"`
		ClientMessageID string `json:"client_message_id"`
	}
	if !readJSONBody(w, r, maxConversationMessageBodyBytes, &req) {
		return
	}
	msgText, err := validateAppMessage(req.Message)
	if err != nil {
		writeAPIError(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	clientKey, err := validateClientMessageID(req.ClientMessageID)
	if err != nil {
		writeAPIError(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	if !s.allowWrite(user) {
		writeAPIError(w, http.StatusTooManyRequests, "rate_limited", "too many conversation requests; please try again shortly")
		return
	}

	fallbackTitle := store.FallbackConversationTitle(msgText)
	writeCtx := context.WithoutCancel(r.Context())
	createFn := func() (store.ConversationSummary, store.Message, bool, error) {
		return s.store.CreateAppConversation(writeCtx, user, msgText, fallbackTitle, clientKey)
	}

	var (
		summary store.ConversationSummary
		msg     store.Message
		created bool
	)
	if s.conversations != nil {
		summary, msg, created, err = s.conversations.RunNewConversation(r.Context(), user, requestIDFrom(r.Context()), createFn, msgText)
	} else {
		summary, msg, created, err = createFn()
	}
	if err != nil {
		if errors.Is(err, store.ErrTurnCapacityExceeded) {
			writeAPIError(w, http.StatusTooManyRequests, "rate_limited", "assistant turn capacity is currently full; please retry shortly")
			return
		}
		s.logger.ErrorContext(r.Context(), "create app conversation failed", "error", err)
		writeAPIError(w, http.StatusInternalServerError, "internal_error", "internal server error")
		return
	}

	dto := s.toConversationDTO(user, summary)
	status := http.StatusOK
	if created {
		status = http.StatusAccepted
		if s.conversations != nil {
			dto.ActiveTurn = true
		}
	}
	writeJSON(w, status, map[string]any{
		"conversation": dto,
		"user_message": toMessageDTO(store.ClassifyConversationMessage(msg)),
	})
}

func (s *Server) handleGetConversation(w http.ResponseWriter, r *http.Request) {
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
		"conversation": s.toConversationDTO(user, summary),
	})
}

func (s *Server) handleRenameConversation(w http.ResponseWriter, r *http.Request) {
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

	var req struct {
		Title string `json:"title"`
	}
	if !readJSONBody(w, r, maxConversationPatchBodyBytes, &req) {
		return
	}

	if _, err := s.store.GetConversationSummary(r.Context(), user, convID); err != nil {
		if errors.Is(err, store.ErrConversationNotFound) {
			writeAPIError(w, http.StatusNotFound, "not_found", "conversation not found")
			return
		}
		s.logger.ErrorContext(r.Context(), "load conversation before rename failed", "error", err)
		writeAPIError(w, http.StatusInternalServerError, "internal_error", "internal server error")
		return
	}
	if !s.allowWrite(user) {
		writeAPIError(w, http.StatusTooManyRequests, "rate_limited", "too many conversation requests; please try again shortly")
		return
	}

	cleanTitle, err := store.ValidateManualTitle(req.Title)
	if err != nil {
		writeAPIError(w, http.StatusBadRequest, "bad_request", "title must be non-empty plain text up to 120 characters")
		return
	}

	updated, err := s.store.RenameConversation(r.Context(), user, convID, cleanTitle)
	if err != nil {
		switch {
		case errors.Is(err, store.ErrConversationNotFound):
			writeAPIError(w, http.StatusNotFound, "not_found", "conversation not found")
		case errors.Is(err, store.ErrInvalidConversationTitle):
			writeAPIError(w, http.StatusBadRequest, "bad_request", "title must be non-empty plain text up to 120 characters")
		default:
			s.logger.ErrorContext(r.Context(), "rename conversation failed", "error", err)
			writeAPIError(w, http.StatusInternalServerError, "internal_error", "internal server error")
		}
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"conversation": s.toConversationDTO(user, updated),
	})
}

func (s *Server) handleListConversationMessages(w http.ResponseWriter, r *http.Request) {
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

	rawBefore := strings.TrimSpace(q.Get("before_id"))
	rawAfter := strings.TrimSpace(q.Get("after_id"))
	if rawBefore != "" && rawAfter != "" {
		writeAPIError(w, http.StatusBadRequest, "bad_request", "before_id and after_id cannot be combined")
		return
	}

	var beforeID int64
	if rawBefore != "" {
		v, err := parsePositiveInt64Param(rawBefore)
		if err != nil {
			writeAPIError(w, http.StatusBadRequest, "bad_request", "before_id must be a positive integer")
			return
		}
		beforeID = v
	}

	var afterID int64
	if rawAfter != "" {
		v, err := parsePositiveInt64Param(rawAfter)
		if err != nil {
			writeAPIError(w, http.StatusBadRequest, "bad_request", "after_id must be a positive integer")
			return
		}
		afterID = v
	}

	summary, err := s.store.GetConversationSummary(r.Context(), user, convID)
	if err != nil {
		if errors.Is(err, store.ErrConversationNotFound) {
			writeAPIError(w, http.StatusNotFound, "not_found", "conversation not found")
			return
		}
		s.logger.ErrorContext(r.Context(), "load conversation summary failed", "error", err)
		writeAPIError(w, http.StatusInternalServerError, "internal_error", "internal server error")
		return
	}

	var page store.ConversationMessagePage
	if afterID > 0 {
		page, err = s.store.ListConversationMessagesAfter(r.Context(), user, convID, afterID, limit)
	} else {
		page, err = s.store.ListConversationMessages(r.Context(), user, convID, beforeID, limit)
	}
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
		msgs[i] = toMessageDTO(m)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"conversation":   s.toConversationDTO(user, summary),
		"messages":       msgs,
		"has_more":       page.HasMore,
		"next_before_id": page.NextBeforeID,
	})
}

func (s *Server) handlePostConversationMessage(w http.ResponseWriter, r *http.Request) {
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

	var req struct {
		Message         string `json:"message"`
		ClientMessageID string `json:"client_message_id"`
	}
	if !readJSONBody(w, r, maxConversationMessageBodyBytes, &req) {
		return
	}
	msgText, err := validateAppMessage(req.Message)
	if err != nil {
		writeAPIError(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	if _, err := validateClientMessageID(req.ClientMessageID); err != nil {
		writeAPIError(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}

	summary, err := s.store.GetConversationSummary(r.Context(), user, convID)
	if err != nil {
		if errors.Is(err, store.ErrConversationNotFound) {
			writeAPIError(w, http.StatusNotFound, "not_found", "conversation not found")
			return
		}
		s.logger.ErrorContext(r.Context(), "load conversation before message post failed", "error", err)
		writeAPIError(w, http.StatusInternalServerError, "internal_error", "internal server error")
		return
	}
	if summary.Channel != store.ChannelApp {
		writeAPIError(w, http.StatusConflict, "read_only_conversation", "messages cannot be sent to this conversation channel")
		return
	}
	if s.conversations != nil && s.conversations.IsTurnActive(user, convID) {
		writeAPIError(w, http.StatusConflict, "turn_in_progress", "a response is already in progress for this conversation")
		return
	}
	if !s.allowWrite(user) {
		writeAPIError(w, http.StatusTooManyRequests, "rate_limited", "too many conversation requests; please try again shortly")
		return
	}

	writeCtx := context.WithoutCancel(r.Context())
	appendFn := func() (store.ConversationSummary, store.Message, error) {
		msg, err := s.store.AppendMessage(writeCtx, user, convID, model.RoleUser, msgText)
		if err != nil {
			return store.ConversationSummary{}, store.Message{}, err
		}
		if err := s.store.SetConversationTurnError(writeCtx, user, convID, ""); err != nil {
			return store.ConversationSummary{}, store.Message{}, err
		}
		updated, err := s.store.GetConversationSummary(writeCtx, user, convID)
		if err != nil {
			return store.ConversationSummary{}, store.Message{}, err
		}
		return updated, msg, nil
	}

	var (
		updated store.ConversationSummary
		msg     store.Message
	)
	if s.conversations != nil {
		updated, msg, err = s.conversations.RunExistingConversationTurn(r.Context(), user, convID, requestIDFrom(r.Context()), appendFn)
	} else {
		updated, msg, err = appendFn()
	}
	if err != nil {
		switch {
		case errors.Is(err, store.ErrTurnInProgress):
			writeAPIError(w, http.StatusConflict, "turn_in_progress", "a response is already in progress for this conversation")
		case errors.Is(err, store.ErrTurnCapacityExceeded):
			writeAPIError(w, http.StatusTooManyRequests, "rate_limited", "assistant turn capacity is currently full; please retry shortly")
		case errors.Is(err, store.ErrConversationNotFound):
			writeAPIError(w, http.StatusNotFound, "not_found", "conversation not found")
		default:
			s.logger.ErrorContext(r.Context(), "post conversation message failed", "error", err)
			writeAPIError(w, http.StatusInternalServerError, "internal_error", "internal server error")
		}
		return
	}

	dto := s.toConversationDTO(user, updated)
	if s.conversations != nil {
		dto.ActiveTurn = true
	}
	writeJSON(w, http.StatusAccepted, map[string]any{
		"conversation": dto,
		"user_message": toMessageDTO(store.ClassifyConversationMessage(msg)),
	})
}
