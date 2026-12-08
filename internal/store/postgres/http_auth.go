package postgres

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/epierre/nestor/internal/identity"
	"github.com/epierre/nestor/internal/store"
)

const lastSeenTouchInterval = 5 * time.Minute

// GetWebCredentialByLogin looks up a web credential by normalized login_name before authentication
// completes. It intentionally lives outside store.Store so store.Store remains strictly user-scoped.
func (s *Store) GetWebCredentialByLogin(ctx context.Context, loginName string) (store.WebCredentialRecord, error) {
	var rec store.WebCredentialRecord
	err := s.pool.QueryRow(ctx, `
		SELECT wc.user_id, u.display_name, wc.login_name, wc.password_hash,
		       (u.disabled_at IS NULL AND wc.disabled_at IS NULL AND EXISTS (
		           SELECT 1 FROM user_identities i WHERE i.user_id = u.id AND i.disabled_at IS NULL
		       )) AS active
		FROM web_credentials wc
		JOIN users u ON u.id = wc.user_id
		WHERE wc.login_name = $1`,
		loginName,
	).Scan(&rec.UserID, &rec.DisplayName, &rec.LoginName, &rec.PasswordHash, &rec.Active)
	if errors.Is(err, pgx.ErrNoRows) {
		return store.WebCredentialRecord{}, store.ErrWebCredentialNotFound
	}
	if err != nil {
		return store.WebCredentialRecord{}, fmt.Errorf("get web credential by login: %w", err)
	}
	return rec, nil
}

// CreateHTTPSession persists a SHA-256-hashed session token for userID.
func (s *Store) CreateHTTPSession(ctx context.Context, tokenHash []byte, userID identity.UserID, createdAt, expiresAt time.Time) error {
	_, err := s.pool.Exec(ctx, `
		INSERT INTO http_sessions (token_hash, user_id, created_at, expires_at, last_seen_at)
		VALUES ($1, $2, $3, $4, $3)`,
		tokenHash, userID, createdAt.UTC(), expiresAt.UTC(),
	)
	if err != nil {
		return fmt.Errorf("create http session: %w", err)
	}
	return nil
}

// ResolveHTTPSession verifies an unexpired session token hash whose user and web credential remain
// active, and throttles last_seen_at writes to at most once every 5 minutes.
func (s *Store) ResolveHTTPSession(ctx context.Context, tokenHash []byte, now time.Time) (store.HTTPSessionUser, error) {
	if len(tokenHash) != 32 {
		return store.HTTPSessionUser{}, store.ErrHTTPSessionNotFound
	}
	nowUTC := now.UTC()
	var (
		user     store.HTTPSessionUser
		lastSeen time.Time
	)
	err := s.pool.QueryRow(ctx, `
		SELECT s.user_id, u.display_name, wc.login_name, s.last_seen_at
		FROM http_sessions s
		JOIN users u ON u.id = s.user_id
		JOIN web_credentials wc ON wc.user_id = u.id
		WHERE s.token_hash = $1
		  AND s.expires_at > $2
		  AND u.disabled_at IS NULL
		  AND wc.disabled_at IS NULL
		  AND EXISTS (
		      SELECT 1 FROM user_identities i WHERE i.user_id = u.id AND i.disabled_at IS NULL
		  )`,
		tokenHash, nowUTC,
	).Scan(&user.UserID, &user.DisplayName, &user.LoginName, &lastSeen)
	if errors.Is(err, pgx.ErrNoRows) {
		return store.HTTPSessionUser{}, store.ErrHTTPSessionNotFound
	}
	if err != nil {
		return store.HTTPSessionUser{}, fmt.Errorf("resolve http session: %w", err)
	}
	if nowUTC.Sub(lastSeen) >= lastSeenTouchInterval {
		cutoff := nowUTC.Add(-lastSeenTouchInterval)
		if _, err := s.pool.Exec(ctx, `
			UPDATE http_sessions
			SET last_seen_at = $2
			WHERE token_hash = $1 AND last_seen_at <= $3`,
			tokenHash, nowUTC, cutoff,
		); err != nil {
			return store.HTTPSessionUser{}, fmt.Errorf("touch http session: %w", err)
		}
	}
	return user, nil
}

// DeleteHTTPSession deletes one session by its SHA-256 token hash.
func (s *Store) DeleteHTTPSession(ctx context.Context, tokenHash []byte) error {
	if len(tokenHash) != 32 {
		return nil
	}
	if _, err := s.pool.Exec(ctx, `DELETE FROM http_sessions WHERE token_hash = $1`, tokenHash); err != nil {
		return fmt.Errorf("delete http session: %w", err)
	}
	return nil
}

// DeleteUserHTTPSessions deletes all HTTP sessions for userID and returns the count removed.
func (s *Store) DeleteUserHTTPSessions(ctx context.Context, userID identity.UserID) (int64, error) {
	tag, err := s.pool.Exec(ctx, `DELETE FROM http_sessions WHERE user_id = $1`, userID)
	if err != nil {
		return 0, fmt.Errorf("delete user http sessions: %w", err)
	}
	return tag.RowsAffected(), nil
}

// DeleteExpiredHTTPSessions deletes sessions expired at or before now.
func (s *Store) DeleteExpiredHTTPSessions(ctx context.Context, now time.Time) (int64, error) {
	tag, err := s.pool.Exec(ctx, `DELETE FROM http_sessions WHERE expires_at <= $1`, now.UTC())
	if err != nil {
		return 0, fmt.Errorf("delete expired http sessions: %w", err)
	}
	return tag.RowsAffected(), nil
}

// ListAuthUsers returns all users with their web credential and active session counts for the
// administrative CLI.
func (s *Store) ListAuthUsers(ctx context.Context, now time.Time) ([]store.AuthUserSummary, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT u.id,
		       u.display_name,
		       (u.disabled_at IS NOT NULL OR NOT EXISTS (
		           SELECT 1 FROM user_identities i WHERE i.user_id = u.id AND i.disabled_at IS NULL
		       )) AS user_disabled,
		       COALESCE(wc.login_name, '') AS login_name,
		       (wc.user_id IS NOT NULL) AS has_credential,
		       (wc.disabled_at IS NOT NULL) AS web_disabled,
		       COALESCE(sess.active_sessions, 0) AS active_sessions
		FROM users u
		LEFT JOIN web_credentials wc ON wc.user_id = u.id
		LEFT JOIN LATERAL (
		    SELECT count(*)::integer AS active_sessions
		    FROM http_sessions s
		    WHERE s.user_id = u.id AND s.expires_at > $1
		) sess ON true
		ORDER BY u.id ASC`,
		now.UTC(),
	)
	if err != nil {
		return nil, fmt.Errorf("list auth users: %w", err)
	}
	defer rows.Close()

	var users []store.AuthUserSummary
	for rows.Next() {
		var u store.AuthUserSummary
		if err := rows.Scan(
			&u.UserID,
			&u.DisplayName,
			&u.UserDisabled,
			&u.LoginName,
			&u.HasCredential,
			&u.WebDisabled,
			&u.ActiveSessions,
		); err != nil {
			return nil, fmt.Errorf("scan auth user: %w", err)
		}
		users = append(users, u)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list auth users: %w", err)
	}
	return users, nil
}

// UpsertWebCredential sets or rotates login_name and passwordHash for userID, clears
// web_credentials.disabled_at, and deletes all active HTTP sessions for that user atomically.
func (s *Store) UpsertWebCredential(ctx context.Context, userID identity.UserID, loginName, passwordHash string) error {
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		var exists int
		if err := tx.QueryRow(ctx, `SELECT 1 FROM users WHERE id = $1`, userID).Scan(&exists); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return store.ErrUserNotFound
			}
			return fmt.Errorf("lookup user: %w", err)
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO web_credentials (user_id, login_name, password_hash, disabled_at)
			VALUES ($1, $2, $3, NULL)
			ON CONFLICT (user_id) DO UPDATE
			SET login_name = EXCLUDED.login_name,
			    password_hash = EXCLUDED.password_hash,
			    disabled_at = NULL,
			    updated_at = now()`,
			userID, loginName, passwordHash,
		); err != nil {
			var pgErr *pgconn.PgError
			if errors.As(err, &pgErr) && pgErr.Code == "23505" {
				return store.ErrLoginNameTaken
			}
			return fmt.Errorf("upsert web credential: %w", err)
		}
		if _, err := tx.Exec(ctx, `DELETE FROM http_sessions WHERE user_id = $1`, userID); err != nil {
			return fmt.Errorf("revoke sessions on password update: %w", err)
		}
		return nil
	})
	if err != nil {
		return err
	}
	return nil
}

// DisableWebCredential disables web login for userID and deletes all active HTTP sessions for that
// user atomically, returning the number of revoked sessions.
func (s *Store) DisableWebCredential(ctx context.Context, userID identity.UserID) (int64, error) {
	var revoked int64
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		var exists int
		if err := tx.QueryRow(ctx, `SELECT 1 FROM users WHERE id = $1`, userID).Scan(&exists); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return store.ErrUserNotFound
			}
			return fmt.Errorf("lookup user: %w", err)
		}
		tag, err := tx.Exec(ctx, `
			UPDATE web_credentials
			SET disabled_at = COALESCE(disabled_at, now()), updated_at = now()
			WHERE user_id = $1`,
			userID,
		)
		if err != nil {
			return fmt.Errorf("disable web credential: %w", err)
		}
		if tag.RowsAffected() == 0 {
			return store.ErrWebCredentialNotFound
		}
		delTag, err := tx.Exec(ctx, `DELETE FROM http_sessions WHERE user_id = $1`, userID)
		if err != nil {
			return fmt.Errorf("revoke sessions on disable: %w", err)
		}
		revoked = delTag.RowsAffected()
		return nil
	})
	if err != nil {
		return 0, err
	}
	return revoked, nil
}
