package postgres

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"github.com/epierre/nestor/internal/identity"
	"github.com/epierre/nestor/internal/model"
	"github.com/epierre/nestor/internal/store"
)

// CreateAppConversation implements store.Store.
func (s *Store) CreateAppConversation(ctx context.Context, user identity.UserID, firstMessage, fallbackTitle, clientCreateKey string) (store.ConversationSummary, store.Message, bool, error) {
	if err := store.RequireUser(ctx, user); err != nil {
		return store.ConversationSummary{}, store.Message{}, false, err
	}
	if !utf8.ValidString(firstMessage) || strings.ContainsRune(firstMessage, 0) || strings.TrimSpace(firstMessage) == "" {
		return store.ConversationSummary{}, store.Message{}, false, errors.New("message must be non-empty UTF-8")
	}
	if clientCreateKey != "" && (!utf8.ValidString(clientCreateKey) || strings.ContainsRune(clientCreateKey, 0) || utf8.RuneCountInString(clientCreateKey) > store.MaxClientCreateKeyRunes) {
		return store.ConversationSummary{}, store.Message{}, false, errors.New("invalid client_create_key")
	}
	title := store.FallbackConversationTitle(fallbackTitle)
	if title == "" {
		title = store.FallbackConversationTitle(firstMessage)
	}
	if title == "" {
		return store.ConversationSummary{}, store.Message{}, false, errors.New("message must be non-empty UTF-8")
	}

	var (
		summary store.ConversationSummary
		msg     store.Message
		created bool
	)
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		var (
			convID    int64
			insertErr error
		)
		if clientCreateKey != "" {
			insertErr = tx.QueryRow(ctx, `
				INSERT INTO conversations (user_id, channel, title, title_source, client_create_key)
				VALUES ($1, 'app', $2, 'fallback', $3)
				ON CONFLICT (user_id, client_create_key)
				WHERE channel = 'app' AND client_create_key IS NOT NULL
				DO NOTHING
				RETURNING id`,
				user, title, clientCreateKey,
			).Scan(&convID)
		} else {
			insertErr = tx.QueryRow(ctx, `
				INSERT INTO conversations (user_id, channel, title, title_source)
				VALUES ($1, 'app', $2, 'fallback')
				RETURNING id`,
				user, title,
			).Scan(&convID)
		}

		if errors.Is(insertErr, pgx.ErrNoRows) && clientCreateKey != "" {
			if err := tx.QueryRow(ctx, `
				SELECT id
				FROM conversations
				WHERE user_id = $1 AND channel = 'app' AND client_create_key = $2`,
				user, clientCreateKey,
			).Scan(&convID); err != nil {
				return fmt.Errorf("lookup idempotent app conversation: %w", err)
			}
			if err := tx.QueryRow(ctx, `
				SELECT id, user_id, conversation_id, role, content, created_at
				FROM messages
				WHERE user_id = $1 AND conversation_id = $2 AND role = 'user'
				ORDER BY id ASC
				LIMIT 1`,
				user, convID,
			).Scan(&msg.ID, &msg.UserID, &msg.ConversationID, &msg.Role, &msg.Content, &msg.CreatedAt); err != nil {
				return fmt.Errorf("load idempotent app conversation message: %w", err)
			}
			var sumErr error
			summary, sumErr = queryConversationSummary(ctx, tx, user, convID)
			if sumErr != nil {
				return fmt.Errorf("load idempotent app conversation summary: %w", sumErr)
			}
			created = false
			return nil
		}
		if insertErr != nil {
			return fmt.Errorf("insert app conversation: %w", insertErr)
		}

		if err := tx.QueryRow(ctx, `
			INSERT INTO messages (user_id, conversation_id, role, content)
			VALUES ($1, $2, $3, $4)
			RETURNING id, user_id, conversation_id, role, content, created_at`,
			user, convID, model.RoleUser, firstMessage,
		).Scan(&msg.ID, &msg.UserID, &msg.ConversationID, &msg.Role, &msg.Content, &msg.CreatedAt); err != nil {
			return fmt.Errorf("insert app first message: %w", err)
		}
		var sumErr error
		summary, sumErr = queryConversationSummary(ctx, tx, user, convID)
		if sumErr != nil {
			return fmt.Errorf("load app conversation summary: %w", sumErr)
		}
		created = true
		return nil
	})
	if err != nil {
		return store.ConversationSummary{}, store.Message{}, false, err
	}
	return summary, msg, created, nil
}

// RenameConversation implements store.Store.
func (s *Store) RenameConversation(ctx context.Context, user identity.UserID, conversationID int64, title string) (store.ConversationSummary, error) {
	if err := store.RequireUser(ctx, user); err != nil {
		return store.ConversationSummary{}, err
	}
	var exists int
	if err := s.pool.QueryRow(ctx, `
		SELECT 1
		FROM conversations
		WHERE id = $1 AND user_id = $2 AND channel IN ('telegram', 'email', 'app')`,
		conversationID, user,
	).Scan(&exists); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return store.ConversationSummary{}, store.ErrConversationNotFound
		}
		return store.ConversationSummary{}, fmt.Errorf("verify conversation ownership: %w", err)
	}

	clean, err := store.ValidateManualTitle(title)
	if err != nil {
		return store.ConversationSummary{}, err
	}

	tag, err := s.pool.Exec(ctx, `
		UPDATE conversations
		SET title = $3, title_source = 'manual'
		WHERE id = $1 AND user_id = $2 AND channel IN ('telegram', 'email', 'app')`,
		conversationID, user, clean,
	)
	if err != nil {
		return store.ConversationSummary{}, fmt.Errorf("rename conversation: %w", err)
	}
	if tag.RowsAffected() != 1 {
		return store.ConversationSummary{}, store.ErrConversationNotFound
	}
	return queryConversationSummary(ctx, s.pool, user, conversationID)
}

// ConditionalAutoTitle implements store.Store.
func (s *Store) ConditionalAutoTitle(ctx context.Context, user identity.UserID, conversationID int64, title string) (bool, error) {
	if err := store.RequireUser(ctx, user); err != nil {
		return false, err
	}
	var source string
	if err := s.pool.QueryRow(ctx, `
		SELECT title_source
		FROM conversations
		WHERE id = $1 AND user_id = $2 AND channel = 'app'`,
		conversationID, user,
	).Scan(&source); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return false, store.ErrConversationNotFound
		}
		return false, fmt.Errorf("lookup conversation title source: %w", err)
	}

	clean := store.FormatAutoTitle(title)
	if clean == "" {
		return false, nil
	}
	tag, err := s.pool.Exec(ctx, `
		UPDATE conversations
		SET title = $3, title_source = 'auto'
		WHERE id = $1 AND user_id = $2 AND channel = 'app' AND title_source = 'fallback'`,
		conversationID, user, clean,
	)
	if err != nil {
		return false, fmt.Errorf("conditional auto title: %w", err)
	}
	return tag.RowsAffected() == 1, nil
}

// SetConversationTurnError implements store.Store.
func (s *Store) SetConversationTurnError(ctx context.Context, user identity.UserID, conversationID int64, errText string) error {
	if err := store.RequireUser(ctx, user); err != nil {
		return err
	}
	clean := store.SanitizeConversationTitle(errText)
	tag, err := s.pool.Exec(ctx, `
		UPDATE conversations
		SET last_turn_error = $3
		WHERE id = $1 AND user_id = $2 AND channel = 'app'`,
		conversationID, user, clean,
	)
	if err != nil {
		return fmt.Errorf("set conversation turn error: %w", err)
	}
	if tag.RowsAffected() != 1 {
		return store.ErrConversationNotFound
	}
	return nil
}
