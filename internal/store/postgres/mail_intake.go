package postgres

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/epierre/nestor/internal/identity"
	"github.com/epierre/nestor/internal/store"
)

// EmailThreadConversation implements store.Store. Concurrent calls for the same (user, threadKey)
// return the same conversation row.
func (s *Store) EmailThreadConversation(ctx context.Context, user identity.UserID, threadKey string) (store.Conversation, error) {
	if err := store.RequireUser(ctx, user); err != nil {
		return store.Conversation{}, err
	}
	key := strings.TrimSpace(threadKey)
	if key == "" {
		return store.Conversation{}, errors.New("email thread key must not be empty")
	}
	c, err := s.findEmailThreadConversation(ctx, user, key)
	if !errors.Is(err, pgx.ErrNoRows) {
		return c, err
	}
	_, err = s.pool.Exec(ctx, `
		INSERT INTO conversations (user_id, channel, thread_key)
		VALUES ($1, 'email', $2)
		ON CONFLICT (user_id, channel, thread_key) WHERE channel = 'email' DO NOTHING`,
		user, key,
	)
	if err != nil {
		return store.Conversation{}, fmt.Errorf("create email thread conversation: %w", err)
	}
	return s.findEmailThreadConversation(ctx, user, key)
}

func (s *Store) findEmailThreadConversation(ctx context.Context, user identity.UserID, threadKey string) (store.Conversation, error) {
	c := store.Conversation{UserID: user}
	var tk *string
	err := s.pool.QueryRow(ctx, `
		SELECT id, channel, thread_key, started_at, ended_at
		FROM conversations
		WHERE user_id = $1 AND channel = 'email' AND thread_key = $2`,
		user, threadKey,
	).Scan(&c.ID, &c.Channel, &tk, &c.StartedAt, &c.EndedAt)
	if err != nil {
		return store.Conversation{}, fmt.Errorf("find email thread conversation: %w", err)
	}
	if tk != nil {
		c.ThreadKey = *tk
	}
	return c, nil
}

// ClaimNextEmailInboxEvent implements store.Store.
func (s *Store) ClaimNextEmailInboxEvent(ctx context.Context, user identity.UserID, now, _ time.Time) (store.EmailInboxEvent, bool, error) {
	if err := store.RequireUser(ctx, user); err != nil {
		return store.EmailInboxEvent{}, false, err
	}
	var (
		ev    store.EmailInboxEvent
		found bool
	)
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		var uidvalidity, uid int64
		err := tx.QueryRow(ctx, `
			SELECT id, user_id, account, folder, uidvalidity, uid, rfc_message_id,
			       email_message_id, raw_message, raw_too_large, attempts,
			       next_retry_at, reply_sending_at, status, rejection_reason,
			       created_at, processed_at
			FROM email_inbox_events
			WHERE user_id = $1
			  AND processed_at IS NULL
			  AND (next_retry_at IS NULL OR next_retry_at <= $2)
			ORDER BY id ASC
			FOR UPDATE SKIP LOCKED
			LIMIT 1`,
			user, now,
		).Scan(
			&ev.ID, &ev.UserID, &ev.Account, &ev.Folder, &uidvalidity, &uid, &ev.RFCMessageID,
			&ev.EmailMessageID, &ev.RawMessage, &ev.RawTooLarge, &ev.Attempts,
			&ev.NextRetryAt, &ev.ReplySendingAt, &ev.Status, &ev.RejectionReason,
			&ev.CreatedAt, &ev.ProcessedAt,
		)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("claim email inbox event: %w", err)
		}
		ev.UIDValidity = uint32(uidvalidity)
		ev.UID = uint32(uid)
		found = true
		return nil
	})
	if err != nil {
		return store.EmailInboxEvent{}, false, err
	}
	return ev, found, nil
}

// MarkEmailInboxEventSending implements store.Store.
func (s *Store) MarkEmailInboxEventSending(ctx context.Context, user identity.UserID, eventID int64, at time.Time) error {
	if err := store.RequireUser(ctx, user); err != nil {
		return err
	}
	tag, err := s.pool.Exec(ctx, `
		UPDATE email_inbox_events
		SET reply_sending_at = $3
		WHERE id = $1 AND user_id = $2 AND processed_at IS NULL`,
		eventID, user, at,
	)
	if err != nil {
		return fmt.Errorf("mark email inbox event sending: %w", err)
	}
	if tag.RowsAffected() != 1 {
		return store.ErrEmailInboxEventNotFound
	}
	return nil
}

// RequeueEmailInboxEvent implements store.Store.
func (s *Store) RequeueEmailInboxEvent(ctx context.Context, user identity.UserID, eventID int64, nextRetryAt time.Time, reason string) error {
	if err := store.RequireUser(ctx, user); err != nil {
		return err
	}
	tag, err := s.pool.Exec(ctx, `
		UPDATE email_inbox_events
		SET attempts = attempts + 1,
		    next_retry_at = $3,
		    reply_sending_at = NULL,
		    rejection_reason = $4
		WHERE id = $1 AND user_id = $2 AND processed_at IS NULL`,
		eventID, user, nextRetryAt, reason,
	)
	if err != nil {
		return fmt.Errorf("requeue email inbox event: %w", err)
	}
	if tag.RowsAffected() != 1 {
		return store.ErrEmailInboxEventNotFound
	}
	return nil
}

// CompleteEmailInboxEvent implements store.Store.
func (s *Store) CompleteEmailInboxEvent(ctx context.Context, user identity.UserID, eventID int64, status, reason string, at time.Time) error {
	if err := store.RequireUser(ctx, user); err != nil {
		return err
	}
	tag, err := s.pool.Exec(ctx, `
		UPDATE email_inbox_events
		SET status = $3,
		    rejection_reason = $4,
		    processed_at = $5,
		    reply_sending_at = NULL,
		    raw_message = NULL
		WHERE id = $1 AND user_id = $2`,
		eventID, user, status, reason, at,
	)
	if err != nil {
		return fmt.Errorf("complete email inbox event: %w", err)
	}
	if tag.RowsAffected() != 1 {
		return store.ErrEmailInboxEventNotFound
	}
	return nil
}

// GetIndexedEmailWithAttachments implements store.Store.
func (s *Store) GetIndexedEmailWithAttachments(ctx context.Context, user identity.UserID, emailMessageID int64) (store.IndexedEmailDetail, error) {
	if err := store.RequireUser(ctx, user); err != nil {
		return store.IndexedEmailDetail{}, err
	}
	var (
		out         store.IndexedEmailDetail
		uidvalidity int64
		uid         int64
	)
	err := s.pool.QueryRow(ctx, `
		SELECT id, account, folder, uidvalidity, uid, message_id, in_reply_to,
		       references_ids, from_addr, to_addrs, cc_addrs, subject, sent_at, body_text
		FROM email_messages
		WHERE id = $1 AND user_id = $2`,
		emailMessageID, user,
	).Scan(
		&out.ID, &out.Account, &out.Folder, &uidvalidity, &uid, &out.MessageID, &out.InReplyTo,
		&out.ReferencesIDs, &out.From, &out.To, &out.Cc, &out.Subject, &out.SentAt, &out.BodyText,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return store.IndexedEmailDetail{}, store.ErrIndexedEmailNotFound
	}
	if err != nil {
		return store.IndexedEmailDetail{}, fmt.Errorf("get indexed email: %w", err)
	}
	out.UIDValidity = uint32(uidvalidity)
	out.UID = uint32(uid)

	rows, err := s.pool.Query(ctx, `
		SELECT part_id, filename, mime_type, size_bytes, content_sha256, extraction_status, extracted_text, text_truncated
		FROM email_attachments
		WHERE user_id = $1 AND message_id = $2
		ORDER BY id ASC`,
		user, emailMessageID,
	)
	if err != nil {
		return store.IndexedEmailDetail{}, fmt.Errorf("list indexed email attachments: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var a store.MailAttachmentDetail
		if err := rows.Scan(&a.PartID, &a.Filename, &a.MIMEType, &a.SizeBytes, &a.ContentSHA256, &a.ExtractionStatus, &a.ExtractedText, &a.TextTruncated); err != nil {
			return store.IndexedEmailDetail{}, fmt.Errorf("scan indexed email attachment: %w", err)
		}
		out.Attachments = append(out.Attachments, a)
	}
	if err := rows.Err(); err != nil {
		return store.IndexedEmailDetail{}, fmt.Errorf("iterate indexed email attachments: %w", err)
	}
	return out, nil
}
