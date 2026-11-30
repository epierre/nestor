package postgres

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/epierre/nestor/internal/identity"
	"github.com/epierre/nestor/internal/store"
)

const trustedContactColumns = `id, user_id, email, display_name, enabled, capabilities, max_replies_per_day, created_at, updated_at`

func scanTrustedContact(row pgx.Row) (store.TrustedEmailContact, error) {
	var c store.TrustedEmailContact
	err := row.Scan(
		&c.ID, &c.UserID, &c.Email, &c.DisplayName, &c.Enabled,
		&c.Capabilities, &c.MaxRepliesPerDay, &c.CreatedAt, &c.UpdatedAt,
	)
	return c, err
}

func normalizeTrustedEmail(email string) string {
	return strings.ToLower(strings.TrimSpace(email))
}

func normalizeTrustedThreadKey(contactEmail, threadKey string) string {
	full := "trusted:" + normalizeTrustedEmail(contactEmail) + ":" + strings.TrimSpace(threadKey)
	if len(full) <= 512 {
		return full
	}
	sum := sha256.Sum256([]byte(full))
	return "trusted:sha256:" + hex.EncodeToString(sum[:])
}

// UpsertTrustedContact implements store.Store.
func (s *Store) UpsertTrustedContact(ctx context.Context, user identity.UserID, contact store.TrustedEmailContact) (store.TrustedEmailContact, error) {
	if err := store.RequireUser(ctx, user); err != nil {
		return store.TrustedEmailContact{}, err
	}
	email := normalizeTrustedEmail(contact.Email)
	if email == "" || !strings.Contains(email, "@") {
		return store.TrustedEmailContact{}, errors.New("trusted contact email must be valid")
	}
	caps := contact.Capabilities
	if len(caps) == 0 {
		caps = []string{store.CapabilityScheduleMeeting, store.CapabilityIntakeRequest}
	}
	maxReplies := contact.MaxRepliesPerDay
	if maxReplies <= 0 {
		maxReplies = 10
	}
	got, err := scanTrustedContact(s.pool.QueryRow(ctx, `
		INSERT INTO trusted_email_contacts (user_id, email, display_name, enabled, capabilities, max_replies_per_day)
		VALUES ($1, $2, $3, $4, $5, $6)
		ON CONFLICT (user_id, email) DO UPDATE SET
			display_name        = EXCLUDED.display_name,
			enabled             = EXCLUDED.enabled,
			capabilities        = EXCLUDED.capabilities,
			max_replies_per_day = EXCLUDED.max_replies_per_day,
			updated_at          = now()
		RETURNING `+trustedContactColumns,
		user, email, strings.TrimSpace(contact.DisplayName), contact.Enabled, slices.Clone(caps), maxReplies,
	))
	if err != nil {
		return store.TrustedEmailContact{}, fmt.Errorf("upsert trusted contact: %w", err)
	}
	return got, nil
}

// GetTrustedContact implements store.Store.
func (s *Store) GetTrustedContact(ctx context.Context, user identity.UserID, email string) (store.TrustedEmailContact, error) {
	if err := store.RequireUser(ctx, user); err != nil {
		return store.TrustedEmailContact{}, err
	}
	got, err := scanTrustedContact(s.pool.QueryRow(ctx, `
		SELECT `+trustedContactColumns+`
		FROM trusted_email_contacts
		WHERE user_id = $1 AND email = $2`,
		user, normalizeTrustedEmail(email),
	))
	if errors.Is(err, pgx.ErrNoRows) {
		return store.TrustedEmailContact{}, store.ErrTrustedContactNotFound
	}
	if err != nil {
		return store.TrustedEmailContact{}, fmt.Errorf("get trusted contact: %w", err)
	}
	return got, nil
}

// ListTrustedContacts implements store.Store.
func (s *Store) ListTrustedContacts(ctx context.Context, user identity.UserID) ([]store.TrustedEmailContact, error) {
	if err := store.RequireUser(ctx, user); err != nil {
		return nil, err
	}
	rows, err := s.pool.Query(ctx, `
		SELECT `+trustedContactColumns+`
		FROM trusted_email_contacts
		WHERE user_id = $1
		ORDER BY email ASC`,
		user,
	)
	if err != nil {
		return nil, fmt.Errorf("list trusted contacts: %w", err)
	}
	contacts, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (store.TrustedEmailContact, error) {
		return scanTrustedContact(row)
	})
	if err != nil {
		return nil, fmt.Errorf("scan trusted contacts: %w", err)
	}
	return contacts, nil
}

// DeleteTrustedContact implements store.Store.
func (s *Store) DeleteTrustedContact(ctx context.Context, user identity.UserID, email string) error {
	if err := store.RequireUser(ctx, user); err != nil {
		return err
	}
	tag, err := s.pool.Exec(ctx, `
		DELETE FROM trusted_email_contacts
		WHERE user_id = $1 AND email = $2`,
		user, normalizeTrustedEmail(email),
	)
	if err != nil {
		return fmt.Errorf("delete trusted contact: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return store.ErrTrustedContactNotFound
	}
	return nil
}

// TrustedEmailThreadConversation implements store.Store.
func (s *Store) TrustedEmailThreadConversation(ctx context.Context, user identity.UserID, contactEmail, threadKey string) (store.Conversation, error) {
	if err := store.RequireUser(ctx, user); err != nil {
		return store.Conversation{}, err
	}
	if normalizeTrustedEmail(contactEmail) == "" || strings.TrimSpace(threadKey) == "" {
		return store.Conversation{}, errors.New("trusted contact email and thread key must not be empty")
	}
	scopedKey := normalizeTrustedThreadKey(contactEmail, threadKey)
	c, err := s.findTrustedThreadConversation(ctx, user, scopedKey)
	if !errors.Is(err, pgx.ErrNoRows) {
		return c, err
	}
	_, err = s.pool.Exec(ctx, `
		INSERT INTO conversations (user_id, channel, thread_key)
		VALUES ($1, 'trusted_email', $2)
		ON CONFLICT (user_id, channel, thread_key) WHERE channel = 'trusted_email' DO NOTHING`,
		user, scopedKey,
	)
	if err != nil {
		return store.Conversation{}, fmt.Errorf("create trusted email thread conversation: %w", err)
	}
	return s.findTrustedThreadConversation(ctx, user, scopedKey)
}

func (s *Store) findTrustedThreadConversation(ctx context.Context, user identity.UserID, scopedKey string) (store.Conversation, error) {
	c := store.Conversation{UserID: user}
	var tk *string
	err := s.pool.QueryRow(ctx, `
		SELECT id, channel, thread_key, started_at, ended_at
		FROM conversations
		WHERE user_id = $1 AND channel = 'trusted_email' AND thread_key = $2`,
		user, scopedKey,
	).Scan(&c.ID, &c.Channel, &tk, &c.StartedAt, &c.EndedAt)
	if err != nil {
		return store.Conversation{}, fmt.Errorf("find trusted email thread conversation: %w", err)
	}
	if tk != nil {
		c.ThreadKey = *tk
	}
	return c, nil
}

// CountTrustedContactSendsSince implements store.Store.
func (s *Store) CountTrustedContactSendsSince(ctx context.Context, user identity.UserID, contactEmail string, since time.Time) (int, error) {
	if err := store.RequireUser(ctx, user); err != nil {
		return 0, err
	}
	var n int
	err := s.pool.QueryRow(ctx, `
		SELECT count(*)
		FROM trusted_contact_send_log
		WHERE user_id = $1 AND contact_email = $2 AND sent_at >= $3`,
		user, normalizeTrustedEmail(contactEmail), since,
	).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("count trusted contact sends: %w", err)
	}
	return n, nil
}

// CountTrustedThreadReplies implements store.Store.
func (s *Store) CountTrustedThreadReplies(ctx context.Context, user identity.UserID, contactEmail, threadKey string) (int, error) {
	if err := store.RequireUser(ctx, user); err != nil {
		return 0, err
	}
	var n int
	err := s.pool.QueryRow(ctx, `
		SELECT count(*)
		FROM trusted_contact_send_log
		WHERE user_id = $1 AND contact_email = $2 AND thread_key = $3`,
		user, normalizeTrustedEmail(contactEmail), strings.TrimSpace(threadKey),
	).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("count trusted thread replies: %w", err)
	}
	return n, nil
}

// RecordTrustedContactSend implements store.Store.
func (s *Store) RecordTrustedContactSend(ctx context.Context, user identity.UserID, contactEmail, threadKey string, sentAt time.Time) error {
	if err := store.RequireUser(ctx, user); err != nil {
		return err
	}
	_, err := s.pool.Exec(ctx, `
		INSERT INTO trusted_contact_send_log (user_id, contact_email, thread_key, sent_at)
		VALUES ($1, $2, $3, $4)`,
		user, normalizeTrustedEmail(contactEmail), strings.TrimSpace(threadKey), sentAt,
	)
	if err != nil {
		return fmt.Errorf("record trusted contact send: %w", err)
	}
	return nil
}

// ListOpenTrustedIntakeTasks implements store.Store.
func (s *Store) ListOpenTrustedIntakeTasks(ctx context.Context, user identity.UserID, limit int) ([]store.Task, error) {
	if err := store.RequireUser(ctx, user); err != nil {
		return nil, err
	}
	if limit <= 0 {
		limit = 5
	}
	rows, err := s.pool.Query(ctx, `
		SELECT id, user_id, title, due_day, created_at, done_at
		FROM tasks
		WHERE user_id = $1 AND done_at IS NULL AND title LIKE $2
		ORDER BY id DESC
		LIMIT $3`,
		user, store.TrustedIntakeTaskPrefix+"%", limit,
	)
	if err != nil {
		return nil, fmt.Errorf("list open trusted intake tasks: %w", err)
	}
	defer rows.Close()
	var out []store.Task
	for rows.Next() {
		var t store.Task
		var dueDay *string
		if err := rows.Scan(&t.ID, &t.UserID, &t.Title, &dueDay, &t.CreatedAt, &t.DoneAt); err != nil {
			return nil, fmt.Errorf("scan trusted intake task: %w", err)
		}
		if dueDay != nil {
			t.DueDate = *dueDay
		}
		out = append(out, t)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate trusted intake tasks: %w", err)
	}
	return out, nil
}
