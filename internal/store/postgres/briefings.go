package postgres

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/epierre/nestor/internal/identity"
	"github.com/epierre/nestor/internal/store"
)

const briefingScheduleColumns = `user_id, kind, enabled, days_of_week, time_of_day, timezone, COALESCE(to_char(pause_until, 'YYYY-MM-DD'), ''), calendar_ids, next_run_at, created_at, updated_at`

const briefingRunColumns = `id, user_id, kind, trigger, COALESCE(to_char(scheduled_local_date, 'YYYY-MM-DD'), ''), scheduled_at, advances_cursor, status, attempts, next_retry_at, started_at, window_start, window_end, rendered_text, conversation_id, items_scanned, items_included, truncated, failure_stage, error_code, created_at, delivered_at, failure_notice_sent_at`

const briefingCursorColumns = `user_id, account, uidvalidity, last_uid, last_scheduled_at, updated_at`

func normalizeDaysOfWeek(days []int) []int16 {
	if len(days) == 0 {
		return []int16{1, 2, 3, 4, 5}
	}
	cp := slices.Clone(days)
	slices.Sort(cp)
	cp = slices.Compact(cp)
	out := make([]int16, len(cp))
	for i, d := range cp {
		out[i] = int16(d)
	}
	return out
}

func scanBriefingSchedule(row pgx.Row) (store.BriefingSchedule, error) {
	var (
		s    store.BriefingSchedule
		days []int16
	)
	err := row.Scan(
		&s.UserID, &s.Kind, &s.Enabled, &days, &s.TimeOfDay, &s.Timezone,
		&s.PauseUntil, &s.CalendarIDs, &s.NextRunAt, &s.CreatedAt, &s.UpdatedAt,
	)
	if err != nil {
		return store.BriefingSchedule{}, err
	}
	if s.CalendarIDs == nil {
		s.CalendarIDs = []string{}
	}
	s.DaysOfWeek = make([]int, len(days))
	for i, d := range days {
		s.DaysOfWeek[i] = int(d)
	}
	return s, nil
}

func scanBriefingRun(row pgx.Row) (store.BriefingRun, error) {
	var r store.BriefingRun
	err := row.Scan(
		&r.ID, &r.UserID, &r.Kind, &r.Trigger, &r.ScheduledLocalDate, &r.ScheduledAt,
		&r.AdvancesCursor, &r.Status, &r.Attempts, &r.NextRetryAt, &r.StartedAt,
		&r.WindowStart, &r.WindowEnd, &r.RenderedText, &r.ConversationID,
		&r.ItemsScanned, &r.ItemsIncluded, &r.Truncated, &r.FailureStage, &r.ErrorCode,
		&r.CreatedAt, &r.DeliveredAt, &r.FailureNoticeSentAt,
	)
	return r, err
}

func scanBriefingCursor(row pgx.Row) (store.BriefingMailCursor, error) {
	var (
		c           store.BriefingMailCursor
		uidvalidity int64
		lastUID     int64
	)
	err := row.Scan(&c.UserID, &c.Account, &uidvalidity, &lastUID, &c.LastScheduledAt, &c.UpdatedAt)
	if err != nil {
		return store.BriefingMailCursor{}, err
	}
	c.UIDValidity = uint32(uidvalidity)
	c.LastUID = uint32(lastUID)
	return c, nil
}

// UpsertBriefingSchedule implements store.Store.
func (s *Store) UpsertBriefingSchedule(ctx context.Context, user identity.UserID, sched store.BriefingSchedule) (store.BriefingSchedule, error) {
	if err := store.RequireUser(ctx, user); err != nil {
		return store.BriefingSchedule{}, err
	}
	calIDs, err := store.NormalizeBriefingCalendarIDs(sched.Kind, sched.CalendarIDs)
	if err != nil {
		return store.BriefingSchedule{}, fmt.Errorf("upsert briefing schedule: %w", err)
	}
	days := normalizeDaysOfWeek(sched.DaysOfWeek)
	got, err := scanBriefingSchedule(s.pool.QueryRow(ctx, `
		INSERT INTO briefing_schedules (user_id, kind, enabled, days_of_week, time_of_day, timezone, pause_until, next_run_at, calendar_ids)
		VALUES ($1, $2, $3, $4, $5, $6, NULLIF($7, '')::date, $8, $9)
		ON CONFLICT (user_id, kind) DO UPDATE SET
			enabled = EXCLUDED.enabled,
			days_of_week = EXCLUDED.days_of_week,
			time_of_day = EXCLUDED.time_of_day,
			timezone = EXCLUDED.timezone,
			pause_until = EXCLUDED.pause_until,
			next_run_at = EXCLUDED.next_run_at,
			calendar_ids = EXCLUDED.calendar_ids,
			updated_at = now()
		RETURNING `+briefingScheduleColumns,
		user, sched.Kind, sched.Enabled, days, sched.TimeOfDay, sched.Timezone, sched.PauseUntil, sched.NextRunAt, calIDs,
	))
	if err != nil {
		return store.BriefingSchedule{}, fmt.Errorf("upsert briefing schedule: %w", err)
	}
	return got, nil
}

// GetBriefingSchedule implements store.Store.
func (s *Store) GetBriefingSchedule(ctx context.Context, user identity.UserID, kind string) (store.BriefingSchedule, error) {
	if err := store.RequireUser(ctx, user); err != nil {
		return store.BriefingSchedule{}, err
	}
	got, err := scanBriefingSchedule(s.pool.QueryRow(ctx, `
		SELECT `+briefingScheduleColumns+`
		FROM briefing_schedules
		WHERE user_id = $1 AND kind = $2`,
		user, kind,
	))
	if errors.Is(err, pgx.ErrNoRows) {
		return store.BriefingSchedule{}, store.ErrBriefingScheduleNotFound
	}
	if err != nil {
		return store.BriefingSchedule{}, fmt.Errorf("get briefing schedule: %w", err)
	}
	return got, nil
}

// ListBriefingSchedules implements store.Store.
func (s *Store) ListBriefingSchedules(ctx context.Context, user identity.UserID) ([]store.BriefingSchedule, error) {
	if err := store.RequireUser(ctx, user); err != nil {
		return nil, err
	}
	rows, err := s.pool.Query(ctx, `
		SELECT `+briefingScheduleColumns+`
		FROM briefing_schedules
		WHERE user_id = $1
		ORDER BY kind ASC`,
		user,
	)
	if err != nil {
		return nil, fmt.Errorf("list briefing schedules: %w", err)
	}
	defer rows.Close()
	var out []store.BriefingSchedule
	for rows.Next() {
		sc, err := scanBriefingSchedule(rows)
		if err != nil {
			return nil, fmt.Errorf("scan briefing schedule: %w", err)
		}
		out = append(out, sc)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate briefing schedules: %w", err)
	}
	return out, nil
}

// EnqueueScheduledBriefingRun implements store.Store.
func (s *Store) EnqueueScheduledBriefingRun(ctx context.Context, user identity.UserID, run *store.BriefingRun, kind string, nextRunAt *time.Time) (store.BriefingRun, bool, error) {
	if err := store.RequireUser(ctx, user); err != nil {
		return store.BriefingRun{}, false, err
	}
	var (
		created  store.BriefingRun
		inserted bool
	)
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if run != nil {
			status := run.Status
			if status == "" {
				status = store.BriefingStatusPending
			}
			got, err := scanBriefingRun(tx.QueryRow(ctx, `
				INSERT INTO briefing_runs (
					user_id, kind, trigger, scheduled_local_date, scheduled_at,
					advances_cursor, status
				)
				VALUES ($1, $2, $3, NULLIF($4, '')::date, $5, $6, $7)
				ON CONFLICT (user_id, kind, scheduled_local_date)
					WHERE trigger IN ('scheduled', 'catchup') AND scheduled_local_date IS NOT NULL
				DO NOTHING
				RETURNING `+briefingRunColumns,
				user, run.Kind, run.Trigger, run.ScheduledLocalDate, run.ScheduledAt,
				run.AdvancesCursor, status,
			))
			if err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return fmt.Errorf("insert scheduled briefing run: %w", err)
			}
			if err == nil {
				created = got
				inserted = true
			}
		}
		tag, err := tx.Exec(ctx, `
			UPDATE briefing_schedules
			SET next_run_at = $3, updated_at = now()
			WHERE user_id = $1 AND kind = $2`,
			user, kind, nextRunAt,
		)
		if err != nil {
			return fmt.Errorf("advance briefing schedule next_run_at: %w", err)
		}
		if tag.RowsAffected() != 1 {
			return store.ErrBriefingScheduleNotFound
		}
		return nil
	})
	if err != nil {
		return store.BriefingRun{}, false, err
	}
	return created, inserted, nil
}

// EnqueueManualBriefingRun implements store.Store.
func (s *Store) EnqueueManualBriefingRun(ctx context.Context, user identity.UserID, kind string) (store.BriefingRun, error) {
	if err := store.RequireUser(ctx, user); err != nil {
		return store.BriefingRun{}, err
	}
	got, err := scanBriefingRun(s.pool.QueryRow(ctx, `
		INSERT INTO briefing_runs (user_id, kind, trigger, advances_cursor, status)
		VALUES ($1, $2, 'manual', false, 'pending')
		RETURNING `+briefingRunColumns,
		user, kind,
	))
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" {
			return store.BriefingRun{}, store.ErrBriefingRunAlreadyActive
		}
		return store.BriefingRun{}, fmt.Errorf("enqueue manual briefing run: %w", err)
	}
	return got, nil
}

// ClaimNextBriefingRun implements store.Store.
func (s *Store) ClaimNextBriefingRun(ctx context.Context, user identity.UserID, now, staleRunningBefore time.Time) (store.BriefingRun, bool, error) {
	if err := store.RequireUser(ctx, user); err != nil {
		return store.BriefingRun{}, false, err
	}
	var (
		claimed store.BriefingRun
		found   bool
	)
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		var runID int64
		err := tx.QueryRow(ctx, `
			SELECT id
			FROM briefing_runs
			WHERE user_id = $1
			  AND (
			      status = 'pending'
			      OR (status IN ('retrying', 'generated') AND (next_retry_at IS NULL OR next_retry_at <= $2))
			      OR (status = 'running' AND (started_at IS NULL OR started_at <= $3))
			  )
			ORDER BY id ASC
			FOR UPDATE SKIP LOCKED
			LIMIT 1`,
			user, now, staleRunningBefore,
		).Scan(&runID)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("select next briefing run: %w", err)
		}
		got, err := scanBriefingRun(tx.QueryRow(ctx, `
			UPDATE briefing_runs
			SET status = 'running', started_at = $3
			WHERE id = $1 AND user_id = $2
			RETURNING `+briefingRunColumns,
			runID, user, now,
		))
		if err != nil {
			return fmt.Errorf("claim briefing run: %w", err)
		}
		claimed = got
		found = true
		return nil
	})
	if err != nil {
		return store.BriefingRun{}, false, err
	}
	return claimed, found, nil
}

// MarkBriefingRunGenerated implements store.Store.
func (s *Store) MarkBriefingRunGenerated(ctx context.Context, user identity.UserID, runID int64, update store.BriefingRun) error {
	if err := store.RequireUser(ctx, user); err != nil {
		return err
	}
	tag, err := s.pool.Exec(ctx, `
		UPDATE briefing_runs
		SET status = 'generated',
		    rendered_text = $3,
		    window_start = $4,
		    window_end = $5,
		    items_scanned = $6,
		    items_included = $7,
		    truncated = $8,
		    conversation_id = COALESCE($9, conversation_id),
		    next_retry_at = NULL,
		    failure_stage = '',
		    error_code = ''
		WHERE id = $1 AND user_id = $2`,
		runID, user, update.RenderedText, update.WindowStart, update.WindowEnd,
		update.ItemsScanned, update.ItemsIncluded, update.Truncated, update.ConversationID,
	)
	if err != nil {
		return fmt.Errorf("mark briefing run generated: %w", err)
	}
	if tag.RowsAffected() != 1 {
		return store.ErrBriefingRunNotFound
	}
	return nil
}

// MarkBriefingRunDelivered implements store.Store.
func (s *Store) MarkBriefingRunDelivered(ctx context.Context, user identity.UserID, runID int64, conversationID *int64, deliveredAt time.Time) error {
	if err := store.RequireUser(ctx, user); err != nil {
		return err
	}
	tag, err := s.pool.Exec(ctx, `
		UPDATE briefing_runs
		SET status = 'delivered',
		    conversation_id = COALESCE($3, conversation_id),
		    delivered_at = $4,
		    next_retry_at = NULL,
		    failure_stage = '',
		    error_code = ''
		WHERE id = $1 AND user_id = $2`,
		runID, user, conversationID, deliveredAt,
	)
	if err != nil {
		return fmt.Errorf("mark briefing run delivered: %w", err)
	}
	if tag.RowsAffected() != 1 {
		return store.ErrBriefingRunNotFound
	}
	return nil
}

// RequeueBriefingRun implements store.Store.
func (s *Store) RequeueBriefingRun(ctx context.Context, user identity.UserID, runID int64, status string, nextRetryAt time.Time, failureStage, errorCode string) error {
	if err := store.RequireUser(ctx, user); err != nil {
		return err
	}
	tag, err := s.pool.Exec(ctx, `
		UPDATE briefing_runs
		SET attempts = attempts + 1,
		    status = $3,
		    next_retry_at = $4,
		    failure_stage = $5,
		    error_code = $6
		WHERE id = $1 AND user_id = $2`,
		runID, user, status, nextRetryAt, failureStage, errorCode,
	)
	if err != nil {
		return fmt.Errorf("requeue briefing run: %w", err)
	}
	if tag.RowsAffected() != 1 {
		return store.ErrBriefingRunNotFound
	}
	return nil
}

// FailBriefingRun implements store.Store.
func (s *Store) FailBriefingRun(ctx context.Context, user identity.UserID, runID int64, failureStage, errorCode string) error {
	if err := store.RequireUser(ctx, user); err != nil {
		return err
	}
	tag, err := s.pool.Exec(ctx, `
		UPDATE briefing_runs
		SET status = 'failed',
		    next_retry_at = NULL,
		    failure_stage = $3,
		    error_code = $4
		WHERE id = $1 AND user_id = $2`,
		runID, user, failureStage, errorCode,
	)
	if err != nil {
		return fmt.Errorf("fail briefing run: %w", err)
	}
	if tag.RowsAffected() != 1 {
		return store.ErrBriefingRunNotFound
	}
	return nil
}

// CancelPendingBriefingRetries implements store.Store.
func (s *Store) CancelPendingBriefingRetries(ctx context.Context, user identity.UserID, kind string) (int64, error) {
	if err := store.RequireUser(ctx, user); err != nil {
		return 0, err
	}
	tag, err := s.pool.Exec(ctx, `
		UPDATE briefing_runs
		SET status = 'skipped_stale',
		    next_retry_at = NULL
		WHERE user_id = $1
		  AND kind = $2
		  AND trigger IN ('scheduled', 'catchup')
		  AND status IN ('pending', 'retrying')`,
		user, kind,
	)
	if err != nil {
		return 0, fmt.Errorf("cancel pending briefing retries: %w", err)
	}
	return tag.RowsAffected(), nil
}

// ListUnnotifiedFailedBriefingRuns implements store.Store.
func (s *Store) ListUnnotifiedFailedBriefingRuns(ctx context.Context, user identity.UserID, since time.Time) ([]store.BriefingRun, error) {
	if err := store.RequireUser(ctx, user); err != nil {
		return nil, err
	}
	rows, err := s.pool.Query(ctx, `
		SELECT `+briefingRunColumns+`
		FROM briefing_runs
		WHERE user_id = $1
		  AND status = 'failed'
		  AND failure_notice_sent_at IS NULL
		  AND created_at >= $2
		ORDER BY id ASC`,
		user, since,
	)
	if err != nil {
		return nil, fmt.Errorf("list unnotified failed briefing runs: %w", err)
	}
	defer rows.Close()
	var out []store.BriefingRun
	for rows.Next() {
		r, err := scanBriefingRun(rows)
		if err != nil {
			return nil, fmt.Errorf("scan failed briefing run: %w", err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate failed briefing runs: %w", err)
	}
	return out, nil
}

// MarkBriefingFailureNoticed implements store.Store.
func (s *Store) MarkBriefingFailureNoticed(ctx context.Context, user identity.UserID, runID int64, at time.Time) error {
	if err := store.RequireUser(ctx, user); err != nil {
		return err
	}
	tag, err := s.pool.Exec(ctx, `
		UPDATE briefing_runs
		SET failure_notice_sent_at = COALESCE(failure_notice_sent_at, $3)
		WHERE id = $1 AND user_id = $2`,
		runID, user, at,
	)
	if err != nil {
		return fmt.Errorf("mark briefing failure noticed: %w", err)
	}
	if tag.RowsAffected() != 1 {
		return store.ErrBriefingRunNotFound
	}
	return nil
}

// LatestBriefingRun implements store.Store.
func (s *Store) LatestBriefingRun(ctx context.Context, user identity.UserID, kind string) (store.BriefingRun, error) {
	if err := store.RequireUser(ctx, user); err != nil {
		return store.BriefingRun{}, err
	}
	got, err := scanBriefingRun(s.pool.QueryRow(ctx, `
		SELECT `+briefingRunColumns+`
		FROM briefing_runs
		WHERE user_id = $1 AND kind = $2
		ORDER BY id DESC
		LIMIT 1`,
		user, kind,
	))
	if errors.Is(err, pgx.ErrNoRows) {
		return store.BriefingRun{}, store.ErrBriefingRunNotFound
	}
	if err != nil {
		return store.BriefingRun{}, fmt.Errorf("latest briefing run: %w", err)
	}
	return got, nil
}

// GetBriefingMailCursor implements store.Store.
func (s *Store) GetBriefingMailCursor(ctx context.Context, user identity.UserID, account string) (store.BriefingMailCursor, error) {
	if err := store.RequireUser(ctx, user); err != nil {
		return store.BriefingMailCursor{}, err
	}
	got, err := scanBriefingCursor(s.pool.QueryRow(ctx, `
		SELECT `+briefingCursorColumns+`
		FROM briefing_mail_cursors
		WHERE user_id = $1 AND account = $2`,
		user, account,
	))
	if errors.Is(err, pgx.ErrNoRows) {
		return store.BriefingMailCursor{}, store.ErrBriefingCursorNotFound
	}
	if err != nil {
		return store.BriefingMailCursor{}, fmt.Errorf("get briefing mail cursor: %w", err)
	}
	return got, nil
}

// ListBriefingMailCursors implements store.Store.
func (s *Store) ListBriefingMailCursors(ctx context.Context, user identity.UserID) ([]store.BriefingMailCursor, error) {
	if err := store.RequireUser(ctx, user); err != nil {
		return nil, err
	}
	rows, err := s.pool.Query(ctx, `
		SELECT `+briefingCursorColumns+`
		FROM briefing_mail_cursors
		WHERE user_id = $1
		ORDER BY account ASC`,
		user,
	)
	if err != nil {
		return nil, fmt.Errorf("list briefing mail cursors: %w", err)
	}
	defer rows.Close()
	var out []store.BriefingMailCursor
	for rows.Next() {
		c, err := scanBriefingCursor(rows)
		if err != nil {
			return nil, fmt.Errorf("scan briefing mail cursor: %w", err)
		}
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate briefing mail cursors: %w", err)
	}
	return out, nil
}

// UpsertBriefingMailCursor implements store.Store.
func (s *Store) UpsertBriefingMailCursor(ctx context.Context, user identity.UserID, cursor store.BriefingMailCursor) (store.BriefingMailCursor, error) {
	if err := store.RequireUser(ctx, user); err != nil {
		return store.BriefingMailCursor{}, err
	}
	got, err := scanBriefingCursor(s.pool.QueryRow(ctx, `
		INSERT INTO briefing_mail_cursors (user_id, account, uidvalidity, last_uid, last_scheduled_at)
		VALUES ($1, $2, $3, $4, $5)
		ON CONFLICT (user_id, account) DO UPDATE SET
			uidvalidity = EXCLUDED.uidvalidity,
			last_uid = EXCLUDED.last_uid,
			last_scheduled_at = EXCLUDED.last_scheduled_at,
			updated_at = now()
		RETURNING `+briefingCursorColumns,
		user, cursor.Account, int64(cursor.UIDValidity), int64(cursor.LastUID), cursor.LastScheduledAt,
	))
	if err != nil {
		return store.BriefingMailCursor{}, fmt.Errorf("upsert briefing mail cursor: %w", err)
	}
	return got, nil
}

// GetIndexedEmailsByUIDs implements store.Store.
func (s *Store) GetIndexedEmailsByUIDs(ctx context.Context, user identity.UserID, account, folder string, uidvalidity uint32, uids []uint32) ([]store.IndexedEmailDetail, error) {
	if err := store.RequireUser(ctx, user); err != nil {
		return nil, err
	}
	if len(uids) == 0 {
		return nil, nil
	}
	uidInt64 := make([]int64, len(uids))
	for i, u := range uids {
		uidInt64[i] = int64(u)
	}
	rows, err := s.pool.Query(ctx, `
		SELECT id, account, folder, uidvalidity, uid, message_id, in_reply_to,
		       references_ids, from_addr, to_addrs, cc_addrs, subject, sent_at, body_text
		FROM email_messages
		WHERE user_id = $1
		  AND account = $2
		  AND folder = $3
		  AND uidvalidity = $4
		  AND uid = ANY($5::bigint[])
		ORDER BY uid DESC`,
		user, account, folder, int64(uidvalidity), uidInt64,
	)
	if err != nil {
		return nil, fmt.Errorf("get indexed emails by uids: %w", err)
	}
	defer rows.Close()

	var (
		out   []store.IndexedEmailDetail
		byID  = make(map[int64]int)
		msgID []int64
	)
	for rows.Next() {
		var (
			d     store.IndexedEmailDetail
			uv, u int64
		)
		if err := rows.Scan(
			&d.ID, &d.Account, &d.Folder, &uv, &u, &d.MessageID, &d.InReplyTo,
			&d.ReferencesIDs, &d.From, &d.To, &d.Cc, &d.Subject, &d.SentAt, &d.BodyText,
		); err != nil {
			return nil, fmt.Errorf("scan indexed email: %w", err)
		}
		d.UIDValidity = uint32(uv)
		d.UID = uint32(u)
		byID[d.ID] = len(out)
		msgID = append(msgID, d.ID)
		out = append(out, d)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate indexed emails: %w", err)
	}
	if len(msgID) == 0 {
		return out, nil
	}

	attRows, err := s.pool.Query(ctx, `
		SELECT message_id, part_id, filename, mime_type, size_bytes, content_sha256, extraction_status, extracted_text, text_truncated
		FROM email_attachments
		WHERE user_id = $1 AND message_id = ANY($2::bigint[])
		ORDER BY message_id, id ASC`,
		user, msgID,
	)
	if err != nil {
		return nil, fmt.Errorf("get indexed email attachments by uids: %w", err)
	}
	defer attRows.Close()
	for attRows.Next() {
		var (
			emID int64
			att  store.MailAttachmentDetail
		)
		if err := attRows.Scan(&emID, &att.PartID, &att.Filename, &att.MIMEType, &att.SizeBytes, &att.ContentSHA256, &att.ExtractionStatus, &att.ExtractedText, &att.TextTruncated); err != nil {
			return nil, fmt.Errorf("scan indexed email attachment: %w", err)
		}
		if idx, ok := byID[emID]; ok {
			out[idx].Attachments = append(out[idx].Attachments, att)
		}
	}
	if err := attRows.Err(); err != nil {
		return nil, fmt.Errorf("iterate indexed email attachments: %w", err)
	}
	return out, nil
}
