package postgres

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/epierre/nestor/internal/identity"
	"github.com/epierre/nestor/internal/store"
)

// MailIndexStore is the least-privilege PostgreSQL store used by cmd/mail-indexer. It reads only
// the security-barrier indexer views and writes only email_sync_state, email_messages, and
// email_attachments, without running schema migrations.
type MailIndexStore struct {
	pool *pgxpool.Pool
}

// NewMailIndexStore wraps an existing connection pool.
func NewMailIndexStore(pool *pgxpool.Pool) *MailIndexStore {
	return &MailIndexStore{pool: pool}
}

// OpenMailIndexStore connects to Postgres without running migrations, suitable for the
// least-privilege mail_indexer role.
func OpenMailIndexStore(ctx context.Context, url string) (*MailIndexStore, error) {
	pool, err := pgxpool.New(ctx, url)
	if err != nil {
		return nil, fmt.Errorf("connect to database: %w", err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("connect to database: %w", err)
	}
	return NewMailIndexStore(pool), nil
}

// Close releases the underlying pool.
func (s *MailIndexStore) Close() {
	s.pool.Close()
}

// ListActiveUsers returns enabled user IDs from mail_indexer_active_users.
func (s *MailIndexStore) ListActiveUsers(ctx context.Context) ([]identity.UserID, error) {
	rows, err := s.pool.Query(ctx, `SELECT user_id FROM mail_indexer_active_users ORDER BY user_id ASC`)
	if err != nil {
		return nil, fmt.Errorf("list active indexer users: %w", err)
	}
	defer rows.Close()
	users, err := pgx.CollectRows(rows, pgx.RowTo[identity.UserID])
	if err != nil {
		return nil, fmt.Errorf("scan active indexer users: %w", err)
	}
	return users, nil
}

// ListIMAPAccountsForUser returns user's IMAP account metadata paired with its encrypted
// mail_imap_* credential from the security-barrier indexer views.
func (s *MailIndexStore) ListIMAPAccountsForUser(ctx context.Context, user identity.UserID) ([]store.IndexedMailAccount, error) {
	if err := store.RequireUser(ctx, user); err != nil {
		return nil, err
	}
	rows, err := s.pool.Query(ctx, `
		SELECT a.user_id, a.account, a.role, a.address, a.display_name, a.provider,
		       a.imap_host, a.imap_port, a.imap_username,
		       c.key, c.ciphertext, c.nonce
		FROM mail_indexer_accounts a
		JOIN mail_indexer_imap_credentials c
		  ON c.user_id = a.user_id AND c.key = 'mail_imap_' || a.account
		WHERE a.user_id = $1
		ORDER BY a.account ASC`,
		user,
	)
	if err != nil {
		return nil, fmt.Errorf("list indexer imap accounts: %w", err)
	}
	defer rows.Close()
	var out []store.IndexedMailAccount
	for rows.Next() {
		var item store.IndexedMailAccount
		if err := rows.Scan(
			&item.UserID, &item.Account, &item.Role, &item.Address, &item.DisplayName, &item.Provider,
			&item.IMAPHost, &item.IMAPPort, &item.IMAPUsername,
			&item.CredentialKey, &item.Ciphertext, &item.Nonce,
		); err != nil {
			return nil, fmt.Errorf("scan indexer imap account: %w", err)
		}
		out = append(out, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate indexer imap accounts: %w", err)
	}
	return out, nil
}

// GetSyncState returns the persisted sync cursor for (user, account, folder) or ErrSyncStateNotFound.
func (s *MailIndexStore) GetSyncState(ctx context.Context, user identity.UserID, account, folder string) (store.EmailSyncState, error) {
	if err := store.RequireUser(ctx, user); err != nil {
		return store.EmailSyncState{}, err
	}
	var st store.EmailSyncState
	var uidvalidity, lastUID, modseq int64
	err := s.pool.QueryRow(ctx, `
		SELECT user_id, account, folder, uidvalidity, last_uid, highest_modseq, last_synced_at
		FROM email_sync_state
		WHERE user_id = $1 AND account = $2 AND folder = $3`,
		user, account, folder,
	).Scan(&st.UserID, &st.Account, &st.Folder, &uidvalidity, &lastUID, &modseq, &st.LastSyncedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return store.EmailSyncState{}, store.ErrSyncStateNotFound
	}
	if err != nil {
		return store.EmailSyncState{}, fmt.Errorf("get email sync state: %w", err)
	}
	st.UIDValidity = uint32(uidvalidity)
	st.LastUID = uint32(lastUID)
	st.HighestModSeq = uint64(modseq)
	return st, nil
}

// ResetFolderIndex atomically deletes all indexed messages (and cascaded attachments) for
// (user, account, folder) and resets email_sync_state to newUIDValidity with last_uid = 0.
func (s *MailIndexStore) ResetFolderIndex(ctx context.Context, user identity.UserID, account, folder string, newUIDValidity uint32) error {
	if err := store.RequireUser(ctx, user); err != nil {
		return err
	}
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `
			DELETE FROM email_messages
			WHERE user_id = $1 AND account = $2 AND folder = $3`,
			user, account, folder,
		); err != nil {
			return fmt.Errorf("delete folder messages: %w", err)
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO email_sync_state (user_id, account, folder, uidvalidity, last_uid, highest_modseq, last_synced_at)
			VALUES ($1, $2, $3, $4, 0, 0, now())
			ON CONFLICT (user_id, account, folder) DO UPDATE SET
				uidvalidity    = EXCLUDED.uidvalidity,
				last_uid       = 0,
				highest_modseq = 0,
				last_synced_at = now()`,
			user, account, folder, int64(newUIDValidity),
		); err != nil {
			return fmt.Errorf("reset sync state: %w", err)
		}
		return nil
	})
}

func isProgramLimitError(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == sqlStateProgramLimit
}

func withSavepointRetry54000(ctx context.Context, tx pgx.Tx, text string, fn func(tsvText string) error) error {
	candidates := []string{text}
	if len(text) > 1024 {
		candidates = append(candidates, truncateUTF8Bytes(text, len(text)/2), "")
	} else if text != "" {
		candidates = append(candidates, "")
	}
	var lastErr error
	for _, candidate := range candidates {
		if _, err := tx.Exec(ctx, "SAVEPOINT sp_tsv"); err != nil {
			return err
		}
		err := fn(candidate)
		if err == nil {
			_, relErr := tx.Exec(ctx, "RELEASE SAVEPOINT sp_tsv")
			return relErr
		}
		_, _ = tx.Exec(ctx, "ROLLBACK TO SAVEPOINT sp_tsv")
		_, _ = tx.Exec(ctx, "RELEASE SAVEPOINT sp_tsv")
		if !isProgramLimitError(err) {
			return err
		}
		lastErr = err
	}
	return lastErr
}

// UpsertIndexedBatch stores a batch of messages and attachments and advances email_sync_state in
// a single user-scoped transaction. When any message carries InboxEvent, it also inserts an
// idempotent email_inbox_events row and emits pg_notify('email_inbox_events', user_id) in the same
// transaction.
func (s *MailIndexStore) UpsertIndexedBatch(ctx context.Context, user identity.UserID, state store.EmailSyncState, msgs []store.IndexedEmailInput) error {
	if err := store.RequireUser(ctx, user); err != nil {
		return err
	}
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		notify := false
		for _, msg := range msgs {
			msgID, err := upsertIndexedMessageTx(ctx, tx, user, msg)
			if err != nil {
				return err
			}
			for _, att := range msg.Attachments {
				if err := upsertIndexedAttachmentTx(ctx, tx, user, msgID, att); err != nil {
					return err
				}
			}
			if msg.InboxEvent != nil {
				inserted, err := insertInboxEventTx(ctx, tx, user, msg, msgID)
				if err != nil {
					return err
				}
				if inserted {
					notify = true
				}
			}
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO email_sync_state (user_id, account, folder, uidvalidity, last_uid, highest_modseq, last_synced_at)
			VALUES ($1, $2, $3, $4, $5, $6, now())
			ON CONFLICT (user_id, account, folder) DO UPDATE SET
				uidvalidity    = EXCLUDED.uidvalidity,
				last_uid       = GREATEST(email_sync_state.last_uid, EXCLUDED.last_uid),
				highest_modseq = GREATEST(email_sync_state.highest_modseq, EXCLUDED.highest_modseq),
				last_synced_at = now()`,
			user, state.Account, state.Folder, int64(state.UIDValidity), int64(state.LastUID), int64(state.HighestModSeq),
		); err != nil {
			return fmt.Errorf("upsert email sync state: %w", err)
		}
		if notify {
			if _, err := tx.Exec(ctx, `SELECT pg_notify('email_inbox_events', $1)`, strconv.FormatInt(int64(user), 10)); err != nil {
				return fmt.Errorf("notify email inbox events: %w", err)
			}
		}
		return nil
	})
}

func insertInboxEventTx(ctx context.Context, tx pgx.Tx, user identity.UserID, msg store.IndexedEmailInput, msgID int64) (bool, error) {
	ev := msg.InboxEvent
	rfcID := strings.TrimSpace(ev.RFCMessageID)
	if rfcID == "" {
		rfcID = strings.TrimSpace(msg.MessageID)
	}
	var raw []byte
	if !ev.RawTooLarge && len(ev.RawMessage) > 0 {
		raw = ev.RawMessage
	}
	tag, err := tx.Exec(ctx, `
		INSERT INTO email_inbox_events (
			user_id, account, folder, uidvalidity, uid, rfc_message_id,
			email_message_id, raw_message, raw_too_large
		)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
		ON CONFLICT DO NOTHING`,
		user, msg.Account, msg.Folder, int64(msg.UIDValidity), int64(msg.UID),
		rfcID, msgID, raw, ev.RawTooLarge,
	)
	if err != nil {
		return false, fmt.Errorf("insert email inbox event uid %d: %w", msg.UID, err)
	}
	return tag.RowsAffected() > 0, nil
}

func upsertIndexedMessageTx(ctx context.Context, tx pgx.Tx, user identity.UserID, msg store.IndexedEmailInput) (int64, error) {
	lang := normalizeSearchLang(msg.DetectedLang)
	storedBody := truncateUTF8Bytes(msg.BodyText, maxIndexedTextBytes)
	toAddrs := nonNilSlice(msg.To)
	ccAddrs := nonNilSlice(msg.Cc)
	refs := nonNilSlice(msg.ReferencesIDs)
	flags := nonNilSlice(msg.Flags)
	toText := strings.Join(toAddrs, " ")
	addrsForTSV := strings.TrimSpace(strings.Join([]string{msg.From, toText, strings.Join(ccAddrs, " ")}, " "))

	var msgID int64
	err := withSavepointRetry54000(ctx, tx, storedBody, func(tsvBody string) error {
		return tx.QueryRow(ctx, `
			INSERT INTO email_messages (
				user_id, account, folder, uidvalidity, uid,
				message_id, in_reply_to, references_ids,
				from_addr, to_addrs, to_addrs_text, cc_addrs,
				subject, sent_at, flags, body_text, detected_lang, search_tsv, indexed_at
			)
			VALUES (
				$1, $2, $3, $4, $5,
				$6, $7, $8,
				$9, $10, $11, $12,
				$13, $14, $15, $16, $17,
				setweight(to_tsvector($17::text::regconfig, unaccent($13)), 'A')
				|| setweight(to_tsvector('simple'::regconfig, unaccent($13)), 'A')
				|| setweight(to_tsvector('simple'::regconfig, unaccent($18)), 'B')
				|| setweight(to_tsvector($17::text::regconfig, unaccent($19)), 'C')
				|| setweight(to_tsvector('simple'::regconfig, unaccent($19)), 'C'),
				now()
			)
			ON CONFLICT (user_id, account, folder, uidvalidity, uid) DO UPDATE SET
				message_id     = EXCLUDED.message_id,
				in_reply_to    = EXCLUDED.in_reply_to,
				references_ids = EXCLUDED.references_ids,
				from_addr      = EXCLUDED.from_addr,
				to_addrs       = EXCLUDED.to_addrs,
				to_addrs_text  = EXCLUDED.to_addrs_text,
				cc_addrs       = EXCLUDED.cc_addrs,
				subject        = EXCLUDED.subject,
				sent_at        = EXCLUDED.sent_at,
				flags          = EXCLUDED.flags,
				body_text      = EXCLUDED.body_text,
				detected_lang  = EXCLUDED.detected_lang,
				search_tsv     = EXCLUDED.search_tsv,
				indexed_at     = now()
			RETURNING id`,
			user, msg.Account, msg.Folder, int64(msg.UIDValidity), int64(msg.UID),
			msg.MessageID, msg.InReplyTo, refs,
			msg.From, toAddrs, toText, ccAddrs,
			msg.Subject, msg.SentAt, flags, storedBody, lang, addrsForTSV, tsvBody,
		).Scan(&msgID)
	})
	if err != nil {
		return 0, fmt.Errorf("upsert email message uid %d: %w", msg.UID, err)
	}
	return msgID, nil
}

func upsertIndexedAttachmentTx(ctx context.Context, tx pgx.Tx, user identity.UserID, msgID int64, att store.IndexedAttachmentInput) error {
	lang := normalizeSearchLang(att.DetectedLang)
	storedText := truncateUTF8Bytes(att.ExtractedText, maxIndexedTextBytes)
	textTruncated := att.TextTruncated || len(att.ExtractedText) > maxIndexedTextBytes
	err := withSavepointRetry54000(ctx, tx, storedText, func(tsvText string) error {
		_, err := tx.Exec(ctx, `
			INSERT INTO email_attachments (
				user_id, message_id, part_id, filename, mime_type, size_bytes,
				content_sha256, extraction_status, extracted_text, text_truncated,
				detected_lang, search_tsv, updated_at
			)
			VALUES (
				$1, $2, $3, $4, $5, $6,
				$7, $8, $9, $10,
				$11,
				setweight(to_tsvector($11::text::regconfig, unaccent($4)), 'B')
				|| setweight(to_tsvector('simple'::regconfig, unaccent($4)), 'B')
				|| setweight(to_tsvector($11::text::regconfig, unaccent($12)), 'D')
				|| setweight(to_tsvector('simple'::regconfig, unaccent($12)), 'D'),
				now()
			)
			ON CONFLICT (user_id, message_id, part_id) DO UPDATE SET
				filename          = EXCLUDED.filename,
				mime_type         = EXCLUDED.mime_type,
				size_bytes        = EXCLUDED.size_bytes,
				content_sha256    = CASE WHEN EXCLUDED.content_sha256 = '' THEN email_attachments.content_sha256 ELSE EXCLUDED.content_sha256 END,
				extraction_status = EXCLUDED.extraction_status,
				extracted_text    = EXCLUDED.extracted_text,
				text_truncated    = EXCLUDED.text_truncated,
				detected_lang     = EXCLUDED.detected_lang,
				search_tsv        = EXCLUDED.search_tsv,
				updated_at        = now()`,
			user, msgID, att.PartID, att.Filename, att.MIMEType, att.SizeBytes,
			att.ContentSHA256, att.ExtractionStatus, storedText, textTruncated, lang, tsvText,
		)
		return err
	})
	if err != nil {
		return fmt.Errorf("upsert email attachment %q: %w", att.PartID, err)
	}
	return nil
}

// UpdateMessageFlags updates flags for one indexed message UID.
func (s *MailIndexStore) UpdateMessageFlags(ctx context.Context, user identity.UserID, account, folder string, uidvalidity, uid uint32, flags []string) error {
	if err := store.RequireUser(ctx, user); err != nil {
		return err
	}
	_, err := s.pool.Exec(ctx, `
		UPDATE email_messages
		SET flags = $6, indexed_at = now()
		WHERE user_id = $1 AND account = $2 AND folder = $3 AND uidvalidity = $4 AND uid = $5`,
		user, account, folder, int64(uidvalidity), int64(uid), nonNilSlice(flags),
	)
	if err != nil {
		return fmt.Errorf("update message flags: %w", err)
	}
	return nil
}

// UpdateFolderModSeq updates highest_modseq on email_sync_state for (user, account, folder).
func (s *MailIndexStore) UpdateFolderModSeq(ctx context.Context, user identity.UserID, account, folder string, uidvalidity uint32, highestModSeq uint64) error {
	if err := store.RequireUser(ctx, user); err != nil {
		return err
	}
	_, err := s.pool.Exec(ctx, `
		UPDATE email_sync_state
		SET highest_modseq = GREATEST(highest_modseq, $5), last_synced_at = now()
		WHERE user_id = $1 AND account = $2 AND folder = $3 AND uidvalidity = $4`,
		user, account, folder, int64(uidvalidity), int64(highestModSeq),
	)
	if err != nil {
		return fmt.Errorf("update folder modseq: %w", err)
	}
	return nil
}

// PruneDeletedUIDs removes indexed messages in (user, account, folder, uidvalidity) whose UIDs are
// no longer present in liveUIDs.
func (s *MailIndexStore) PruneDeletedUIDs(ctx context.Context, user identity.UserID, account, folder string, uidvalidity uint32, liveUIDs []uint32) error {
	if err := store.RequireUser(ctx, user); err != nil {
		return err
	}
	if len(liveUIDs) == 0 {
		_, err := s.pool.Exec(ctx, `
			DELETE FROM email_messages
			WHERE user_id = $1 AND account = $2 AND folder = $3 AND uidvalidity = $4`,
			user, account, folder, int64(uidvalidity),
		)
		if err != nil {
			return fmt.Errorf("prune all folder uids: %w", err)
		}
		return nil
	}
	keep := make([]int64, len(liveUIDs))
	for i, u := range liveUIDs {
		keep[i] = int64(u)
	}
	_, err := s.pool.Exec(ctx, `
		DELETE FROM email_messages
		WHERE user_id = $1 AND account = $2 AND folder = $3 AND uidvalidity = $4
		  AND NOT (uid = ANY($5::bigint[]))`,
		user, account, folder, int64(uidvalidity), keep,
	)
	if err != nil {
		return fmt.Errorf("prune deleted uids: %w", err)
	}
	return nil
}

// ListPendingAttachments returns up to limit attachments awaiting deferred extraction for user.
func (s *MailIndexStore) ListPendingAttachments(ctx context.Context, user identity.UserID, limit int) ([]store.PendingAttachment, error) {
	if err := store.RequireUser(ctx, user); err != nil {
		return nil, err
	}
	if limit <= 0 {
		limit = 20
	}
	rows, err := s.pool.Query(ctx, `
		SELECT a.id, a.user_id, m.account, m.folder, m.uidvalidity, m.uid,
		       a.part_id, a.filename, a.mime_type, a.size_bytes
		FROM email_attachments a
		JOIN email_messages m ON m.id = a.message_id AND m.user_id = a.user_id
		WHERE a.user_id = $1 AND a.extraction_status = 'pending'
		ORDER BY a.id ASC
		LIMIT $2`,
		user, limit,
	)
	if err != nil {
		return nil, fmt.Errorf("list pending attachments: %w", err)
	}
	defer rows.Close()
	var out []store.PendingAttachment
	for rows.Next() {
		var p store.PendingAttachment
		var uidval, uid int64
		if err := rows.Scan(
			&p.ID, &p.UserID, &p.Account, &p.Folder, &uidval, &uid,
			&p.PartID, &p.Filename, &p.MIMEType, &p.SizeBytes,
		); err != nil {
			return nil, fmt.Errorf("scan pending attachment: %w", err)
		}
		p.UIDValidity = uint32(uidval)
		p.UID = uint32(uid)
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate pending attachments: %w", err)
	}
	return out, nil
}

// UpdateAttachmentExtraction updates an attachment's extraction status, text, digest, truncation flag, language, and search_tsv.
func (s *MailIndexStore) UpdateAttachmentExtraction(ctx context.Context, user identity.UserID, attachmentID int64, upd store.AttachmentExtractionUpdate) error {
	if err := store.RequireUser(ctx, user); err != nil {
		return err
	}
	normLang := normalizeSearchLang(upd.DetectedLang)
	storedText := truncateUTF8Bytes(upd.Text, maxIndexedTextBytes)
	textTruncated := upd.TextTruncated || len(upd.Text) > maxIndexedTextBytes
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		return withSavepointRetry54000(ctx, tx, storedText, func(tsvText string) error {
			_, err := tx.Exec(ctx, `
				UPDATE email_attachments
				SET extraction_status = $3,
				    extracted_text    = $4,
				    detected_lang     = $5,
				    content_sha256    = CASE WHEN $7 = '' THEN content_sha256 ELSE $7 END,
				    text_truncated    = $8,
				    search_tsv        = setweight(to_tsvector($5::text::regconfig, unaccent(filename)), 'B')
				                      || setweight(to_tsvector('simple'::regconfig, unaccent(filename)), 'B')
				                      || setweight(to_tsvector($5::text::regconfig, unaccent($6)), 'D')
				                      || setweight(to_tsvector('simple'::regconfig, unaccent($6)), 'D'),
				    updated_at        = now()
				WHERE user_id = $1 AND id = $2`,
				user, attachmentID, upd.Status, storedText, normLang, tsvText, upd.ContentSHA256, textTruncated,
			)
			return err
		})
	})
}

func nonNilSlice(in []string) []string {
	if in == nil {
		return []string{}
	}
	return in
}

// ProvisionMailIndexerRole creates or updates the login role `mail_indexer` with password and
// grants it CONNECT, schema USAGE, and membership in `mail_indexer_role`.
func ProvisionMailIndexerRole(ctx context.Context, pool *pgxpool.Pool, password string) error {
	if strings.TrimSpace(password) == "" {
		return errors.New("mail_indexer password must not be empty")
	}
	if strings.ContainsRune(password, '\x00') {
		return errors.New("mail_indexer password must not contain NUL bytes")
	}
	return pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT set_config('nestor.role_password', $1, true)`, password); err != nil {
			return fmt.Errorf("stage role password: %w", err)
		}
		_, err := tx.Exec(ctx, `
			DO $$
			DECLARE
				pw text := current_setting('nestor.role_password');
				db text := current_database();
			BEGIN
				IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'mail_indexer') THEN
					EXECUTE format('CREATE ROLE mail_indexer LOGIN INHERIT NOSUPERUSER NOCREATEDB NOCREATEROLE PASSWORD %L', pw);
				ELSE
					EXECUTE format('ALTER ROLE mail_indexer WITH LOGIN INHERIT NOSUPERUSER NOCREATEDB NOCREATEROLE PASSWORD %L', pw);
				END IF;
				EXECUTE format('GRANT CONNECT ON DATABASE %I TO mail_indexer', db);
				GRANT USAGE ON SCHEMA public TO mail_indexer;
				GRANT mail_indexer_role TO mail_indexer;
			END
			$$`)
		if err != nil {
			return fmt.Errorf("provision mail_indexer role: %w", err)
		}
		return nil
	})
}
