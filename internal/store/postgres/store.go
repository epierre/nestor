package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/epierre/nestor/internal/identity"
	"github.com/epierre/nestor/internal/model"
	"github.com/epierre/nestor/internal/store"
)

const foreignKeyViolation = "23503"

var _ store.Store = (*Store)(nil)

// Store is the PostgreSQL store.
type Store struct {
	pool *pgxpool.Pool
}

// New returns a Store using pool.
func New(pool *pgxpool.Pool) *Store {
	return &Store{pool: pool}
}

// Open connects to the database at url and applies pending migrations. The caller closes the
// returned Store.
func Open(ctx context.Context, url string) (*Store, error) {
	cfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		return nil, fmt.Errorf("connect to database: %w", err)
	}
	if !strings.Contains(strings.ToLower(url), "pool_max_conns=") {
		cfg.MaxConns = 16
	}
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("connect to database: %w", err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("connect to database: %w", err)
	}
	if err := Migrate(ctx, pool); err != nil {
		pool.Close()
		return nil, fmt.Errorf("migrate database: %w", err)
	}
	return New(pool), nil
}

// Close releases the database connections.
func (s *Store) Close() {
	s.pool.Close()
}

// AllowedIdentity is one allowlist entry of a platform.
type AllowedIdentity struct {
	ExternalID  string
	DisplayName string
}

// SyncAllowlist makes the platform's identities match allowed: new entries get a user, existing
// ones are enabled and renamed, and identities not listed are disabled with their data kept. It
// runs at startup on behalf of no user, so it takes no user ID.
func (s *Store) SyncAllowlist(ctx context.Context, platform string, allowed []AllowedIdentity) error {
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		externalIDs := make([]string, 0, len(allowed))
		for _, identity := range allowed {
			if err := upsertIdentity(ctx, tx, platform, identity); err != nil {
				return err
			}
			externalIDs = append(externalIDs, identity.ExternalID)
		}
		_, err := tx.Exec(ctx, `
			UPDATE user_identities SET disabled_at = now()
			WHERE platform = $1 AND disabled_at IS NULL AND NOT external_id = ANY($2)`,
			platform, externalIDs)
		if err != nil {
			return fmt.Errorf("disable removed identities: %w", err)
		}
		if _, err := tx.Exec(ctx, `
			UPDATE users u SET disabled_at = now()
			WHERE u.disabled_at IS NULL
				AND NOT EXISTS (
					SELECT 1 FROM user_identities i
					WHERE i.user_id = u.id AND i.disabled_at IS NULL
				)`); err != nil {
			return fmt.Errorf("disable users without active identities: %w", err)
		}
		if _, err := tx.Exec(ctx, `
			DELETE FROM http_sessions
			WHERE user_id IN (SELECT id FROM users WHERE disabled_at IS NOT NULL)`); err != nil {
			return fmt.Errorf("revoke sessions for disabled users: %w", err)
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("sync allowlist: %w", err)
	}
	return nil
}

func upsertIdentity(ctx context.Context, tx pgx.Tx, platform string, identity AllowedIdentity) error {
	var userID int64
	err := tx.QueryRow(ctx, `
		UPDATE user_identities SET disabled_at = NULL
		WHERE platform = $1 AND external_id = $2
		RETURNING user_id`,
		platform, identity.ExternalID).Scan(&userID)
	if errors.Is(err, pgx.ErrNoRows) {
		return insertIdentity(ctx, tx, platform, identity)
	}
	if err != nil {
		return fmt.Errorf("enable identity: %w", err)
	}
	if _, err := tx.Exec(ctx, `UPDATE users SET display_name = $1, disabled_at = NULL WHERE id = $2`, identity.DisplayName, userID); err != nil {
		return fmt.Errorf("rename user: %w", err)
	}
	return nil
}

func insertIdentity(ctx context.Context, tx pgx.Tx, platform string, identity AllowedIdentity) error {
	var userID int64
	err := tx.QueryRow(ctx, `INSERT INTO users (display_name) VALUES ($1) RETURNING id`,
		identity.DisplayName).Scan(&userID)
	if err != nil {
		return fmt.Errorf("insert user: %w", err)
	}
	_, err = tx.Exec(ctx, `INSERT INTO user_identities (platform, external_id, user_id) VALUES ($1, $2, $3)`,
		platform, identity.ExternalID, userID)
	if err != nil {
		return fmt.Errorf("insert identity: %w", err)
	}
	return nil
}

// ResolveIdentity returns the user behind an enabled platform identity, or
// store.ErrIdentityNotFound. Like SyncAllowlist it runs before any user is known: this lookup is
// what establishes the user for a request.
func (s *Store) ResolveIdentity(ctx context.Context, platform, externalID string) (identity.UserID, error) {
	var user identity.UserID
	err := s.pool.QueryRow(ctx, `
		SELECT i.user_id FROM user_identities i JOIN users u ON u.id = i.user_id
		WHERE i.platform = $1 AND i.external_id = $2
			AND i.disabled_at IS NULL AND u.disabled_at IS NULL`,
		platform, externalID).Scan(&user)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, store.ErrIdentityNotFound
	}
	if err != nil {
		return 0, fmt.Errorf("resolve identity: %w", err)
	}
	return user, nil
}

// ExternalIdentity implements store.Store.
func (s *Store) ExternalIdentity(ctx context.Context, user identity.UserID, platform string) (string, error) {
	if err := store.RequireUser(ctx, user); err != nil {
		return "", err
	}
	var external string
	err := s.pool.QueryRow(ctx, `
		SELECT i.external_id FROM user_identities i JOIN users u ON u.id = i.user_id
		WHERE i.user_id = $1 AND i.platform = $2
			AND i.disabled_at IS NULL AND u.disabled_at IS NULL
		ORDER BY i.external_id LIMIT 1`,
		user, platform).Scan(&external)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", store.ErrIdentityNotFound
	}
	if err != nil {
		return "", fmt.Errorf("external identity: %w", err)
	}
	return external, nil
}

// ListActiveUsers implements store.Store. Like ResolveIdentity, it reads only the identity
// directory so background loops can visit active allowlisted users one by one.
func (s *Store) ListActiveUsers(ctx context.Context) ([]identity.UserID, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT u.id
		FROM users u
		WHERE u.disabled_at IS NULL
			AND EXISTS (
				SELECT 1 FROM user_identities i
				WHERE i.user_id = u.id AND i.disabled_at IS NULL
			)
		ORDER BY u.id`)
	if err != nil {
		return nil, fmt.Errorf("list active users: %w", err)
	}
	defer rows.Close()
	var users []identity.UserID
	for rows.Next() {
		var id identity.UserID
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("scan active user: %w", err)
		}
		users = append(users, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list active users: %w", err)
	}
	return users, nil
}

// ActiveConversation implements store.Store. Concurrent calls for one user get the same
// conversation: the insert yields to the unique index on open Telegram conversations.
func (s *Store) ActiveConversation(ctx context.Context, user identity.UserID) (store.Conversation, error) {
	if err := store.RequireUser(ctx, user); err != nil {
		return store.Conversation{}, err
	}
	c, err := s.openConversation(ctx, user)
	if !errors.Is(err, pgx.ErrNoRows) {
		return c, err
	}
	_, err = s.pool.Exec(ctx, `
		INSERT INTO conversations (user_id, channel) VALUES ($1, 'telegram')
		ON CONFLICT (user_id) WHERE channel = 'telegram' AND ended_at IS NULL DO NOTHING`, user)
	if err != nil {
		return store.Conversation{}, fmt.Errorf("create conversation: %w", err)
	}
	return s.openConversation(ctx, user)
}

func (s *Store) openConversation(ctx context.Context, user identity.UserID) (store.Conversation, error) {
	c := store.Conversation{UserID: user}
	var threadKey *string
	err := s.pool.QueryRow(ctx, `
		SELECT id, channel, thread_key, started_at, ended_at FROM conversations
		WHERE user_id = $1 AND channel = 'telegram' AND ended_at IS NULL`, user).
		Scan(&c.ID, &c.Channel, &threadKey, &c.StartedAt, &c.EndedAt)
	if err != nil {
		return store.Conversation{}, fmt.Errorf("find open conversation: %w", err)
	}
	if threadKey != nil {
		c.ThreadKey = *threadKey
	}
	return c, nil
}

// CloseConversation implements store.Store.
func (s *Store) CloseConversation(ctx context.Context, user identity.UserID) error {
	if err := store.RequireUser(ctx, user); err != nil {
		return err
	}
	_, err := s.pool.Exec(ctx, `
		UPDATE conversations SET ended_at = now()
		WHERE user_id = $1 AND channel = 'telegram' AND ended_at IS NULL`, user)
	if err != nil {
		return fmt.Errorf("close conversation: %w", err)
	}
	return nil
}

// AppendMessage implements store.Store.
func (s *Store) AppendMessage(ctx context.Context, user identity.UserID, conversationID int64, role model.Role, content string) (store.Message, error) {
	if err := store.RequireUser(ctx, user); err != nil {
		return store.Message{}, err
	}
	m := store.Message{UserID: user, ConversationID: conversationID, Role: role, Content: content}
	err := s.pool.QueryRow(ctx, `
		INSERT INTO messages (user_id, conversation_id, role, content)
		VALUES ($1, $2, $3, $4)
		RETURNING id, created_at`,
		user, conversationID, role, content).Scan(&m.ID, &m.CreatedAt)
	if err != nil {
		return store.Message{}, fmt.Errorf("append message: %w", conversationError(err))
	}
	return m, nil
}

// RecentMessages implements store.Store.
func (s *Store) RecentMessages(ctx context.Context, user identity.UserID, conversationID int64, limit int) ([]store.Message, error) {
	if err := store.RequireUser(ctx, user); err != nil {
		return nil, err
	}
	rows, err := s.pool.Query(ctx, `
		SELECT id, user_id, conversation_id, role, content, created_at FROM (
			SELECT * FROM messages
			WHERE user_id = $1 AND conversation_id = $2
			ORDER BY id DESC LIMIT $3
		) AS recent ORDER BY id`,
		user, conversationID, limit)
	if err != nil {
		return nil, fmt.Errorf("query messages: %w", err)
	}
	messages, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (store.Message, error) {
		var m store.Message
		err := row.Scan(&m.ID, &m.UserID, &m.ConversationID, &m.Role, &m.Content, &m.CreatedAt)
		return m, err
	})
	if err != nil {
		return nil, fmt.Errorf("read messages: %w", err)
	}
	return messages, nil
}

// RecordModelCall implements store.Store. Latency is stored in milliseconds, rounded up from
// below one so that a call that took time never reads as zero.
func (s *Store) RecordModelCall(ctx context.Context, user identity.UserID, call store.ModelCall) (int64, error) {
	if err := store.RequireUser(ctx, user); err != nil {
		return 0, err
	}
	purpose := call.Purpose
	if purpose == "" {
		purpose = store.ModelPurposeChat
	}
	var id int64
	err := s.pool.QueryRow(ctx, `
		INSERT INTO model_calls (user_id, conversation_id, model, purpose, started_at, latency_ms,
			prompt_tokens, completion_tokens, cost_usd, status, error, request_json, response_json)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13)
		RETURNING id`,
		user, call.ConversationID, call.Model, purpose, call.StartedAt, roundLatencyMS(call.Latency),
		call.PromptTokens, call.CompletionTokens, call.CostUSD, call.Status, call.Error,
		call.RequestJSON, call.ResponseJSON).Scan(&id)
	if err != nil {
		return 0, fmt.Errorf("record model call: %w", conversationError(err))
	}
	return id, nil
}

// RecordToolCall implements store.Store. Latency is stored in milliseconds, rounded up from
// below one so that a call that took time never reads as zero.
func (s *Store) RecordToolCall(ctx context.Context, user identity.UserID, call store.ToolCall) (int64, error) {
	if err := store.RequireUser(ctx, user); err != nil {
		return 0, err
	}
	var id int64
	err := s.pool.QueryRow(ctx, `
		INSERT INTO tool_calls (user_id, conversation_id, model_call_id, tool_name, args_json,
			risk, status, result_json, error, started_at, latency_ms)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)
		RETURNING id`,
		user, call.ConversationID, call.ModelCallID, call.ToolName, call.ArgsJSON,
		call.Risk, call.Status, call.ResultJSON, call.Error, call.StartedAt, roundLatencyMS(call.Latency)).Scan(&id)
	if err != nil {
		return 0, fmt.Errorf("record tool call: %w", toolCallError(err))
	}
	return id, nil
}

// CompleteToolCall implements store.Store. Latency is stored in milliseconds, rounded up from
// below one so that a call that took time never reads as zero.
func (s *Store) CompleteToolCall(ctx context.Context, user identity.UserID, id int64, status string, resultJSON json.RawMessage, errText string, latency time.Duration) error {
	if err := store.RequireUser(ctx, user); err != nil {
		return err
	}
	tag, err := s.pool.Exec(ctx, `
		UPDATE tool_calls
		SET status = $3, result_json = $4, error = $5, latency_ms = $6
		WHERE id = $1 AND user_id = $2`,
		id, user, status, resultJSON, errText, roundLatencyMS(latency))
	if err != nil {
		return fmt.Errorf("complete tool call: %w", err)
	}
	if tag.RowsAffected() != 1 {
		return store.ErrToolCallNotFound
	}
	return nil
}

// ProposeAction implements store.Store.
func (s *Store) ProposeAction(ctx context.Context, user identity.UserID, action store.PendingAction) error {
	if err := store.RequireUser(ctx, user); err != nil {
		return err
	}
	var boundArg any
	if len(action.BoundJSON) > 0 {
		boundArg = string(action.BoundJSON)
	}
	_, err := s.pool.Exec(ctx, `
		INSERT INTO pending_actions (id, user_id, conversation_id, tool_call_id, tool_name, args_json, bound_json, args_hash,
			preview, state, created_at, expires_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)`,
		action.ID, user, action.ConversationID, action.ToolCallID, action.ToolName, action.ArgsJSON, boundArg, action.ArgsHash,
		action.Preview, action.State, action.CreatedAt, action.ExpiresAt)
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == foreignKeyViolation {
			if pgErr.ConstraintName == "pending_actions_conversation_user_fk" {
				return fmt.Errorf("propose action: %w", store.ErrConversationNotFound)
			}
			return fmt.Errorf("propose action: %w", store.ErrToolCallNotFound)
		}
		return fmt.Errorf("propose action: %w", err)
	}
	return nil
}

// LinkActionToolCall implements store.Store.
func (s *Store) LinkActionToolCall(ctx context.Context, user identity.UserID, actionID string, toolCallID int64) error {
	if err := store.RequireUser(ctx, user); err != nil {
		return err
	}
	tag, err := s.pool.Exec(ctx, `
		UPDATE pending_actions SET tool_call_id = $3
		WHERE id = $1 AND user_id = $2`, actionID, user, toolCallID)
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == foreignKeyViolation {
			return fmt.Errorf("link action tool call: %w", store.ErrToolCallNotFound)
		}
		return fmt.Errorf("link action tool call: %w", err)
	}
	if tag.RowsAffected() != 1 {
		return store.ErrActionNotFound
	}
	return nil
}

// pendingColumns lists the columns that scanPending reads, in its order.
const pendingColumns = `id, user_id, conversation_id, tool_call_id, tool_name, args_json::text, bound_json::text, args_hash, preview,
	state, created_at, expires_at, decided_at, executed_at, result_json::text, error, superseded_by,
	card_sent_at, notify_chat_id, outcome_notice_sent_at`

// scanPending reads one row of pendingColumns.
func scanPending(row pgx.Row) (store.PendingAction, error) {
	var (
		action     store.PendingAction
		argsJSON   string
		boundJSON  *string
		resultJSON *string
		supersede  *string
		chatID     *int64
	)
	err := row.Scan(&action.ID, &action.UserID, &action.ConversationID, &action.ToolCallID, &action.ToolName, &argsJSON,
		&boundJSON, &action.ArgsHash, &action.Preview, &action.State, &action.CreatedAt, &action.ExpiresAt,
		&action.DecidedAt, &action.ExecutedAt, &resultJSON, &action.Error, &supersede,
		&action.CardSentAt, &chatID, &action.OutcomeNoticeSentAt)
	if err != nil {
		return store.PendingAction{}, err
	}
	action.ArgsJSON = json.RawMessage(argsJSON)
	if boundJSON != nil {
		action.BoundJSON = json.RawMessage(*boundJSON)
	}
	if resultJSON != nil {
		action.ResultJSON = json.RawMessage(*resultJSON)
	}
	if supersede != nil {
		action.SupersededBy = *supersede
	}
	if chatID != nil {
		action.NotifyChatID = *chatID
	}
	return action, nil
}

// GetPendingAction implements store.Store.
func (s *Store) GetPendingAction(ctx context.Context, user identity.UserID, id string) (store.PendingAction, error) {
	if err := store.RequireUser(ctx, user); err != nil {
		return store.PendingAction{}, err
	}
	action, err := scanPending(s.pool.QueryRow(ctx, `
		SELECT `+pendingColumns+`
		FROM pending_actions
		WHERE id = $1 AND user_id = $2`, id, user))
	if errors.Is(err, pgx.ErrNoRows) {
		return store.PendingAction{}, store.ErrActionNotFound
	}
	if err != nil {
		return store.PendingAction{}, fmt.Errorf("get pending action: %w", err)
	}
	return action, nil
}

// SupersedePending implements store.Store.
func (s *Store) SupersedePending(ctx context.Context, user identity.UserID, tool, byID string, keepIDs ...string) (int64, error) {
	if err := store.RequireUser(ctx, user); err != nil {
		return 0, err
	}
	exclude := make([]string, 0, 1+len(keepIDs))
	exclude = append(exclude, byID)
	exclude = append(exclude, keepIDs...)
	var (
		tag pgconn.CommandTag
		err error
	)
	if convID, convErr := store.ConversationFrom(ctx); convErr == nil {
		tag, err = s.pool.Exec(ctx, `
			UPDATE pending_actions
			SET state = 'superseded', superseded_by = $3
			WHERE user_id = $1 AND tool_name = $2 AND state = 'proposed'
			  AND (conversation_id = $5 OR conversation_id IS NULL) AND NOT (id = ANY($4))`,
			user, tool, byID, exclude, convID)
	} else {
		tag, err = s.pool.Exec(ctx, `
			UPDATE pending_actions
			SET state = 'superseded', superseded_by = $3
			WHERE user_id = $1 AND tool_name = $2 AND state = 'proposed' AND NOT (id = ANY($4))`,
			user, tool, byID, exclude)
	}
	if err != nil {
		return 0, fmt.Errorf("supersede pending actions: %w", err)
	}
	return tag.RowsAffected(), nil
}

// ProposedActions implements store.Store.
func (s *Store) ProposedActions(ctx context.Context, user identity.UserID, now time.Time) ([]store.PendingAction, error) {
	if err := store.RequireUser(ctx, user); err != nil {
		return nil, err
	}
	rows, err := s.pool.Query(ctx, `
		SELECT `+pendingColumns+`
		FROM pending_actions
		WHERE user_id = $1 AND state = 'proposed' AND expires_at > $2
		ORDER BY created_at, id`, user, now)
	if err != nil {
		return nil, fmt.Errorf("list proposed actions: %w", err)
	}
	defer rows.Close()
	var found []store.PendingAction
	for rows.Next() {
		action, err := scanPending(rows)
		if err != nil {
			return nil, fmt.Errorf("scan proposed action: %w", err)
		}
		found = append(found, action)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list proposed actions: %w", err)
	}
	return found, nil
}

// MarkCardSent implements store.Store. A chatID of 0 records no chat.
func (s *Store) MarkCardSent(ctx context.Context, user identity.UserID, id string, chatID int64, at time.Time) error {
	if err := store.RequireUser(ctx, user); err != nil {
		return err
	}
	tag, err := s.pool.Exec(ctx, `
		UPDATE pending_actions
		SET card_sent_at = $3, notify_chat_id = NULLIF($4::bigint, 0)
		WHERE id = $1 AND user_id = $2`, id, user, at, chatID)
	if err != nil {
		return fmt.Errorf("mark card sent: %w", err)
	}
	if tag.RowsAffected() != 1 {
		return store.ErrActionNotFound
	}
	return nil
}

// UnsentCards implements store.Store.
func (s *Store) UnsentCards(ctx context.Context, user identity.UserID, now time.Time) ([]store.PendingAction, error) {
	if err := store.RequireUser(ctx, user); err != nil {
		return nil, err
	}
	rows, err := s.pool.Query(ctx, `
		SELECT `+pendingColumns+`
		FROM pending_actions
		WHERE user_id = $1 AND state = 'proposed' AND card_sent_at IS NULL AND expires_at > $2
		ORDER BY created_at`, user, now)
	if err != nil {
		return nil, fmt.Errorf("list unsent cards: %w", err)
	}
	defer rows.Close()
	var found []store.PendingAction
	for rows.Next() {
		action, err := scanPending(rows)
		if err != nil {
			return nil, fmt.Errorf("scan unsent card: %w", err)
		}
		found = append(found, action)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list unsent cards: %w", err)
	}
	return found, nil
}

// UpdatePendingAction implements store.Store. The state check and the change are one statement,
// so two decisions cannot both move the same action.
func (s *Store) UpdatePendingAction(ctx context.Context, user identity.UserID, id, from string, update store.PendingUpdate) (bool, error) {
	if err := store.RequireUser(ctx, user); err != nil {
		return false, err
	}
	tag, err := s.pool.Exec(ctx, `
		UPDATE pending_actions
		SET state = $4,
			decided_at = COALESCE($5::timestamptz, decided_at),
			executed_at = COALESCE($6::timestamptz, executed_at),
			result_json = COALESCE($7::json, result_json),
			error = CASE WHEN $8::text = '' THEN error ELSE $8::text END
		WHERE id = $1 AND user_id = $2 AND state = $3`,
		id, user, from, update.State, update.DecidedAt, update.ExecutedAt, update.ResultJSON, update.Error)
	if err != nil {
		return false, fmt.Errorf("update pending action: %w", err)
	}
	return tag.RowsAffected() == 1, nil
}

// FailStaleApprovals implements store.Store.
func (s *Store) FailStaleApprovals(ctx context.Context, user identity.UserID, cutoff time.Time) ([]store.FailedApproval, error) {
	if err := store.RequireUser(ctx, user); err != nil {
		return nil, err
	}
	rows, err := s.pool.Query(ctx, `
		UPDATE pending_actions
		SET state = 'failed', error = $3
		WHERE user_id = $1 AND state = 'approved' AND decided_at < $2
		RETURNING id, user_id, conversation_id, preview, COALESCE(notify_chat_id, 0)`,
		user, cutoff, store.OutcomeUnknownError)
	if err != nil {
		return nil, fmt.Errorf("fail stale approvals: %w", err)
	}
	defer rows.Close()
	var failed []store.FailedApproval
	for rows.Next() {
		var f store.FailedApproval
		if err := rows.Scan(&f.ID, &f.UserID, &f.ConversationID, &f.Preview, &f.ChatID); err != nil {
			return nil, fmt.Errorf("scan failed approval: %w", err)
		}
		failed = append(failed, f)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("fail stale approvals: %w", err)
	}
	return failed, nil
}

// UnnotifiedOutcomes implements store.Store.
func (s *Store) UnnotifiedOutcomes(ctx context.Context, user identity.UserID) ([]store.PendingAction, error) {
	if err := store.RequireUser(ctx, user); err != nil {
		return nil, err
	}
	rows, err := s.pool.Query(ctx, `
		SELECT `+pendingColumns+`
		FROM pending_actions
		WHERE user_id = $1 AND state = 'failed' AND error = $2 AND outcome_notice_sent_at IS NULL
		ORDER BY decided_at`, user, store.OutcomeUnknownError)
	if err != nil {
		return nil, fmt.Errorf("list unnotified outcomes: %w", err)
	}
	defer rows.Close()
	var found []store.PendingAction
	for rows.Next() {
		action, err := scanPending(rows)
		if err != nil {
			return nil, fmt.Errorf("scan unnotified outcome: %w", err)
		}
		found = append(found, action)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list unnotified outcomes: %w", err)
	}
	return found, nil
}

// MarkOutcomeNoticed implements store.Store.
func (s *Store) MarkOutcomeNoticed(ctx context.Context, user identity.UserID, id string, at time.Time) error {
	if err := store.RequireUser(ctx, user); err != nil {
		return err
	}
	tag, err := s.pool.Exec(ctx, `
		UPDATE pending_actions SET outcome_notice_sent_at = $3
		WHERE id = $1 AND user_id = $2`, id, user, at)
	if err != nil {
		return fmt.Errorf("mark outcome noticed: %w", err)
	}
	if tag.RowsAffected() != 1 {
		return store.ErrActionNotFound
	}
	return nil
}

func roundLatencyMS(d time.Duration) int64 {
	ms := d.Milliseconds()
	if ms == 0 && d > 0 {
		return 1
	}
	return ms
}

// conversationError turns the composite foreign key's refusal into ErrConversationNotFound.
func conversationError(err error) error {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == foreignKeyViolation {
		return store.ErrConversationNotFound
	}
	return err
}

func toolCallError(err error) error {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == foreignKeyViolation {
		if pgErr.ConstraintName == "tool_calls_model_call_user_fk" {
			return store.ErrModelCallNotFound
		}
		return store.ErrConversationNotFound
	}
	return err
}
