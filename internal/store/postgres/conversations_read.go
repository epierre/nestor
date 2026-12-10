package postgres

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/epierre/nestor/internal/identity"
	"github.com/epierre/nestor/internal/model"
	"github.com/epierre/nestor/internal/store"
)

type rowQuerier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

func normalizeConversationsLimit(limit int) int {
	if limit <= 0 {
		return store.DefaultConversationsLimit
	}
	if limit > store.MaxConversationsLimit {
		return store.MaxConversationsLimit
	}
	return limit
}

func normalizeMessagesLimit(limit int) int {
	if limit <= 0 {
		return store.DefaultConversationMessagesLimit
	}
	if limit > store.MaxConversationMessagesLimit {
		return store.MaxConversationMessagesLimit
	}
	return limit
}

// ListConversations implements store.Store.
func (s *Store) ListConversations(ctx context.Context, user identity.UserID, filter store.ConversationListFilter) (store.ConversationListPage, error) {
	if err := store.RequireUser(ctx, user); err != nil {
		return store.ConversationListPage{}, err
	}
	limit := normalizeConversationsLimit(filter.Limit)
	var (
		hasCursor  bool
		cursorTime time.Time
		cursorID   int64
	)
	if filter.Cursor != nil {
		hasCursor = true
		cursorTime = filter.Cursor.ActivityAt.UTC()
		cursorID = filter.Cursor.ID
	}

	rows, err := s.pool.Query(ctx, `
		WITH paged AS (
			SELECT c.id, c.user_id, c.channel, c.thread_key, c.title, c.title_source,
			       c.message_count, c.started_at, c.ended_at, c.last_message_at,
			       c.activity_at, c.last_turn_error
			FROM conversations c
			WHERE c.user_id = $1
			  AND c.channel IN ('telegram', 'email', 'app')
			  AND ($2::boolean = false OR (c.activity_at, c.id) < ($3::timestamptz, $4::bigint))
			ORDER BY c.activity_at DESC, c.id DESC
			LIMIT $5
		)
		SELECT p.id,
		       p.user_id,
		       p.channel,
		       COALESCE(NULLIF(p.title, ''), subj.subject, '') AS title,
		       p.title_source,
		       COALESCE(prev_ua.role, prev_any.role, '') AS preview_role,
		       COALESCE(prev_ua.raw_preview, prev_any.raw_preview, '') AS preview_raw,
		       p.message_count,
		       p.started_at,
		       p.ended_at,
		       p.last_message_at,
		       p.activity_at,
		       p.last_turn_error
		FROM paged p
		LEFT JOIN LATERAL (
			SELECT em.subject
			FROM (
				SELECT e.subject, e.sent_at, e.id
				FROM email_messages e
				WHERE p.channel = 'email'
				  AND e.user_id = p.user_id
				  AND e.message_id <> ''
				  AND e.message_id = p.thread_key
				UNION ALL
				SELECT e.subject, e.sent_at, e.id
				FROM email_messages e
				WHERE p.channel = 'email'
				  AND e.user_id = p.user_id
				  AND e.in_reply_to <> ''
				  AND e.in_reply_to = p.thread_key
			) em
			ORDER BY em.sent_at ASC, em.id ASC
			LIMIT 1
		) subj ON true
		LEFT JOIN LATERAL (
			SELECT m.role, LEFT(m.content, 640) AS raw_preview
			FROM messages m
			WHERE m.user_id = p.user_id
			  AND m.conversation_id = p.id
			  AND m.role IN ('user', 'assistant')
			ORDER BY m.id DESC
			LIMIT 1
		) prev_ua ON true
		LEFT JOIN LATERAL (
			SELECT m.role, LEFT(m.content, 640) AS raw_preview
			FROM messages m
			WHERE prev_ua.role IS NULL
			  AND m.user_id = p.user_id
			  AND m.conversation_id = p.id
			  AND m.role IN ('tool', 'system')
			ORDER BY m.id DESC
			LIMIT 1
		) prev_any ON true
		ORDER BY p.activity_at DESC, p.id DESC`,
		user, hasCursor, cursorTime, cursorID, limit+1,
	)
	if err != nil {
		return store.ConversationListPage{}, fmt.Errorf("list conversations: %w", err)
	}
	defer rows.Close()

	convs := make([]store.ConversationSummary, 0, limit)
	for rows.Next() {
		item, err := scanConversationSummary(rows)
		if err != nil {
			return store.ConversationListPage{}, fmt.Errorf("scan conversation summary: %w", err)
		}
		convs = append(convs, item)
	}
	if err := rows.Err(); err != nil {
		return store.ConversationListPage{}, fmt.Errorf("list conversations: %w", err)
	}

	var nextCursor *store.ConversationCursor
	if len(convs) > limit {
		convs = convs[:limit]
		last := convs[len(convs)-1]
		nextCursor = &store.ConversationCursor{
			ActivityAt: last.ActivityAt.UTC(),
			ID:         last.ID,
		}
	}
	return store.ConversationListPage{
		Conversations: convs,
		NextCursor:    nextCursor,
	}, nil
}

// GetConversationSummary implements store.Store.
func (s *Store) GetConversationSummary(ctx context.Context, user identity.UserID, id int64) (store.ConversationSummary, error) {
	if err := store.RequireUser(ctx, user); err != nil {
		return store.ConversationSummary{}, err
	}
	return queryConversationSummary(ctx, s.pool, user, id)
}

func queryConversationSummary(ctx context.Context, q rowQuerier, user identity.UserID, id int64) (store.ConversationSummary, error) {
	item, err := scanConversationSummary(q.QueryRow(ctx, `
		SELECT c.id,
		       c.user_id,
		       c.channel,
		       COALESCE(NULLIF(c.title, ''), subj.subject, '') AS title,
		       c.title_source,
		       COALESCE(prev_ua.role, prev_any.role, '') AS preview_role,
		       COALESCE(prev_ua.raw_preview, prev_any.raw_preview, '') AS preview_raw,
		       c.message_count,
		       c.started_at,
		       c.ended_at,
		       c.last_message_at,
		       c.activity_at,
		       c.last_turn_error
		FROM conversations c
		LEFT JOIN LATERAL (
			SELECT em.subject
			FROM (
				SELECT e.subject, e.sent_at, e.id
				FROM email_messages e
				WHERE c.channel = 'email'
				  AND e.user_id = c.user_id
				  AND e.message_id <> ''
				  AND e.message_id = c.thread_key
				UNION ALL
				SELECT e.subject, e.sent_at, e.id
				FROM email_messages e
				WHERE c.channel = 'email'
				  AND e.user_id = c.user_id
				  AND e.in_reply_to <> ''
				  AND e.in_reply_to = c.thread_key
			) em
			ORDER BY em.sent_at ASC, em.id ASC
			LIMIT 1
		) subj ON true
		LEFT JOIN LATERAL (
			SELECT m.role, LEFT(m.content, 640) AS raw_preview
			FROM messages m
			WHERE m.user_id = c.user_id
			  AND m.conversation_id = c.id
			  AND m.role IN ('user', 'assistant')
			ORDER BY m.id DESC
			LIMIT 1
		) prev_ua ON true
		LEFT JOIN LATERAL (
			SELECT m.role, LEFT(m.content, 640) AS raw_preview
			FROM messages m
			WHERE prev_ua.role IS NULL
			  AND m.user_id = c.user_id
			  AND m.conversation_id = c.id
			  AND m.role IN ('tool', 'system')
			ORDER BY m.id DESC
			LIMIT 1
		) prev_any ON true
		WHERE c.id = $2
		  AND c.user_id = $1
		  AND c.channel IN ('telegram', 'email', 'app')`,
		user, id,
	))
	if errors.Is(err, pgx.ErrNoRows) {
		return store.ConversationSummary{}, store.ErrConversationNotFound
	}
	if err != nil {
		return store.ConversationSummary{}, fmt.Errorf("get conversation summary: %w", err)
	}
	return item, nil
}

// ListConversationMessages implements store.Store.
func (s *Store) ListConversationMessages(ctx context.Context, user identity.UserID, conversationID int64, beforeID int64, limit int) (store.ConversationMessagePage, error) {
	if err := store.RequireUser(ctx, user); err != nil {
		return store.ConversationMessagePage{}, err
	}
	return s.listConversationMessages(ctx, user, conversationID, beforeID, limit, false)
}

// ListConversationMessagesAfter implements store.Store.
func (s *Store) ListConversationMessagesAfter(ctx context.Context, user identity.UserID, conversationID int64, afterID int64, limit int) (store.ConversationMessagePage, error) {
	if err := store.RequireUser(ctx, user); err != nil {
		return store.ConversationMessagePage{}, err
	}
	return s.listConversationMessages(ctx, user, conversationID, afterID, limit, true)
}

func (s *Store) listConversationMessages(ctx context.Context, user identity.UserID, conversationID int64, anchorID int64, limit int, forward bool) (store.ConversationMessagePage, error) {
	var exists int
	if err := s.pool.QueryRow(ctx, `
		SELECT 1
		FROM conversations
		WHERE id = $1
		  AND user_id = $2
		  AND channel IN ('telegram', 'email', 'app')`,
		conversationID, user,
	).Scan(&exists); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return store.ConversationMessagePage{}, store.ErrConversationNotFound
		}
		return store.ConversationMessagePage{}, fmt.Errorf("verify conversation ownership: %w", err)
	}

	if anchorID < 0 {
		anchorID = 0
	}
	lim := normalizeMessagesLimit(limit)

	query := `
		SELECT id, user_id, conversation_id, role, content, created_at
		FROM messages
		WHERE user_id = $1
		  AND conversation_id = $2
		  AND role IN ('user', 'assistant', 'system', 'tool')
		  AND ($3::bigint = 0 OR id < $3)
		ORDER BY id DESC
		LIMIT $4`
	if forward {
		query = `
		SELECT id, user_id, conversation_id, role, content, created_at
		FROM messages
		WHERE user_id = $1
		  AND conversation_id = $2
		  AND role IN ('user', 'assistant', 'system', 'tool')
		  AND id > $3
		ORDER BY id ASC
		LIMIT $4`
	}

	rows, err := s.pool.Query(ctx, query, user, conversationID, anchorID, lim+1)
	if err != nil {
		return store.ConversationMessagePage{}, fmt.Errorf("list conversation messages: %w", err)
	}
	rawMsgs, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (store.Message, error) {
		var m store.Message
		scanErr := row.Scan(&m.ID, &m.UserID, &m.ConversationID, &m.Role, &m.Content, &m.CreatedAt)
		return m, scanErr
	})
	if err != nil {
		return store.ConversationMessagePage{}, fmt.Errorf("scan conversation messages: %w", err)
	}

	hasMore := false
	if len(rawMsgs) > lim {
		hasMore = true
		rawMsgs = rawMsgs[:lim]
	}
	if !forward {
		slices.Reverse(rawMsgs)
	}

	out := make([]store.ConversationMessage, len(rawMsgs))
	for i, m := range rawMsgs {
		out[i] = store.ClassifyConversationMessage(m)
	}
	var nextBeforeID int64
	if !forward && hasMore && len(out) > 0 {
		nextBeforeID = out[0].ID
	}
	return store.ConversationMessagePage{
		Messages:     out,
		HasMore:      hasMore,
		NextBeforeID: nextBeforeID,
	}, nil
}

func scanConversationSummary(row pgx.Row) (store.ConversationSummary, error) {
	var (
		c           store.ConversationSummary
		rawTitle    string
		previewRole string
		previewRaw  string
	)
	if err := row.Scan(
		&c.ID,
		&c.UserID,
		&c.Channel,
		&rawTitle,
		&c.TitleSource,
		&previewRole,
		&previewRaw,
		&c.MessageCount,
		&c.StartedAt,
		&c.EndedAt,
		&c.LastMessageAt,
		&c.ActivityAt,
		&c.LastTurnError,
	); err != nil {
		return store.ConversationSummary{}, err
	}
	c.Title = store.SanitizeConversationTitle(rawTitle)
	if previewRole != "" {
		c.Preview = store.FormatConversationPreview(model.Role(previewRole), previewRaw)
	}
	return c, nil
}
