//go:build integration

package postgres

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/epierre/nestor/internal/identity"
	"github.com/epierre/nestor/internal/store"
	"github.com/epierre/nestor/internal/testutil"
)

func TestBriefingStoreTwoUserIsolation(t *testing.T) {
	st, pool, a, b, ctxA, ctxB := twoScoped(t)
	now := time.Now().UTC().Truncate(time.Second)

	// Existing users start with zero schedules.
	if got, err := st.ListBriefingSchedules(ctxA, a); err != nil || len(got) != 0 {
		t.Fatalf("initial ListBriefingSchedules A = (%+v, %v), want empty", got, err)
	}

	// Upsert schedules for A and B.
	nextA := now.Add(time.Hour)
	schedA, err := st.UpsertBriefingSchedule(ctxA, a, store.BriefingSchedule{
		Kind:       store.BriefingKindMorning,
		Enabled:    true,
		DaysOfWeek: []int{5, 1, 3, 1},
		TimeOfDay:  "08:00",
		Timezone:   "Europe/Zurich",
		PauseUntil: "2026-12-10",
		NextRunAt:  &nextA,
	})
	if err != nil {
		t.Fatalf("UpsertBriefingSchedule A: %v", err)
	}
	if !slices.Equal(schedA.DaysOfWeek, []int{1, 3, 5}) {
		t.Errorf("DaysOfWeek = %v, want [1 3 5]", schedA.DaysOfWeek)
	}
	if schedA.PauseUntil != "2026-12-10" {
		t.Errorf("PauseUntil = %q, want 2026-12-10", schedA.PauseUntil)
	}

	nextB := now.Add(2 * time.Hour)
	if _, err := st.UpsertBriefingSchedule(ctxB, b, store.BriefingSchedule{
		Kind:       store.BriefingKindMorning,
		Enabled:    true,
		DaysOfWeek: []int{1, 2, 3, 4, 5},
		TimeOfDay:  "09:30",
		NextRunAt:  &nextB,
	}); err != nil {
		t.Fatalf("UpsertBriefingSchedule B: %v", err)
	}

	// Verify isolation on schedules.
	gotA, err := st.GetBriefingSchedule(ctxA, a, store.BriefingKindMorning)
	if err != nil || gotA.TimeOfDay != "08:00" {
		t.Fatalf("GetBriefingSchedule A = (%+v, %v)", gotA, err)
	}
	gotB, err := st.GetBriefingSchedule(ctxB, b, store.BriefingKindMorning)
	if err != nil || gotB.TimeOfDay != "09:30" {
		t.Fatalf("GetBriefingSchedule B = (%+v, %v)", gotB, err)
	}
	if _, err := st.GetBriefingSchedule(ctxA, a, store.BriefingKindAfternoon); !errors.Is(err, store.ErrBriefingScheduleNotFound) {
		t.Fatalf("GetBriefingSchedule A afternoon err = %v, want ErrBriefingScheduleNotFound", err)
	}

	// Scheduled run dedup on (user_id, kind, scheduled_local_date) + atomic next_run_at advance.
	slotAt := now
	nextAfter := now.Add(24 * time.Hour)
	runA, inserted, err := st.EnqueueScheduledBriefingRun(ctxA, a, &store.BriefingRun{
		Kind:               store.BriefingKindMorning,
		Trigger:            store.BriefingTriggerScheduled,
		ScheduledLocalDate: "2026-12-04",
		ScheduledAt:        &slotAt,
		AdvancesCursor:     false,
	}, store.BriefingKindMorning, &nextAfter)
	if err != nil || !inserted || runA.ID == 0 {
		t.Fatalf("EnqueueScheduledBriefingRun A #1 = (%+v, %v, %v)", runA, inserted, err)
	}
	// Duplicate same local date is silently ignored (DST fall-back protection).
	_, inserted2, err := st.EnqueueScheduledBriefingRun(ctxA, a, &store.BriefingRun{
		Kind:               store.BriefingKindMorning,
		Trigger:            store.BriefingTriggerCatchup,
		ScheduledLocalDate: "2026-12-04",
		ScheduledAt:        &slotAt,
	}, store.BriefingKindMorning, &nextAfter)
	if err != nil || inserted2 {
		t.Fatalf("EnqueueScheduledBriefingRun A duplicate = (inserted=%v, err=%v), want (false, nil)", inserted2, err)
	}
	// User B can still enqueue the exact same date.
	runB, insertedB, err := st.EnqueueScheduledBriefingRun(ctxB, b, &store.BriefingRun{
		Kind:               store.BriefingKindMorning,
		Trigger:            store.BriefingTriggerScheduled,
		ScheduledLocalDate: "2026-12-04",
		ScheduledAt:        &slotAt,
	}, store.BriefingKindMorning, &nextAfter)
	if err != nil || !insertedB {
		t.Fatalf("EnqueueScheduledBriefingRun B = (%+v, %v, %v)", runB, insertedB, err)
	}

	// Manual trigger dedup per (user, kind) while in flight.
	manA, err := st.EnqueueManualBriefingRun(ctxA, a, store.BriefingKindAfternoon)
	if err != nil || manA.AdvancesCursor {
		t.Fatalf("EnqueueManualBriefingRun A = (%+v, %v)", manA, err)
	}
	if _, err := st.EnqueueManualBriefingRun(ctxA, a, store.BriefingKindAfternoon); !errors.Is(err, store.ErrBriefingRunAlreadyActive) {
		t.Fatalf("duplicate manual run A err = %v, want ErrBriefingRunAlreadyActive", err)
	}
	// User B can enqueue their own manual afternoon run independently.
	if _, err := st.EnqueueManualBriefingRun(ctxB, b, store.BriefingKindAfternoon); err != nil {
		t.Fatalf("EnqueueManualBriefingRun B: %v", err)
	}

	// User B cannot mutate User A's run.
	if err := st.FailBriefingRun(ctxB, b, runA.ID, "model", "oops"); !errors.Is(err, store.ErrBriefingRunNotFound) {
		t.Fatalf("cross-user FailBriefingRun err = %v, want ErrBriefingRunNotFound", err)
	}

	// Claim, generate, deliver, and retry lifecycle for User A.
	claimed, ok, err := st.ClaimNextBriefingRun(ctxA, a, now, now.Add(-5*time.Minute))
	if err != nil || !ok || claimed.ID != runA.ID {
		t.Fatalf("ClaimNextBriefingRun A = (%+v, %v, %v), want id=%d", claimed, ok, err, runA.ID)
	}
	convA, err := st.ActiveConversation(ctxA, a)
	if err != nil {
		t.Fatalf("ActiveConversation A: %v", err)
	}
	if err := st.MarkBriefingRunGenerated(ctxA, a, claimed.ID, store.BriefingRun{
		RenderedText:   "Morning summary",
		ConversationID: &convA.ID,
		ItemsScanned:   5,
		ItemsIncluded:  3,
		Truncated:      true,
	}); err != nil {
		t.Fatalf("MarkBriefingRunGenerated: %v", err)
	}
	if err := st.MarkBriefingRunDelivered(ctxA, a, claimed.ID, &convA.ID, now); err != nil {
		t.Fatalf("MarkBriefingRunDelivered: %v", err)
	}
	latestA, err := st.LatestBriefingRun(ctxA, a, store.BriefingKindMorning)
	if err != nil || latestA.Status != store.BriefingStatusDelivered || latestA.RenderedText != "Morning summary" {
		t.Fatalf("LatestBriefingRun A = (%+v, %v)", latestA, err)
	}

	// Claim manual run A, fail it, verify unnotified failed list & latch.
	claimedMan, ok, err := st.ClaimNextBriefingRun(ctxA, a, now, now.Add(-5*time.Minute))
	if err != nil || !ok || claimedMan.ID != manA.ID {
		t.Fatalf("ClaimNextBriefingRun A manual = (%+v, %v, %v)", claimedMan, ok, err)
	}
	if err := st.FailBriefingRun(ctxA, a, claimedMan.ID, "imap", "auth_failed"); err != nil {
		t.Fatalf("FailBriefingRun: %v", err)
	}
	unnotifiedA, err := st.ListUnnotifiedFailedBriefingRuns(ctxA, a, now.Add(-time.Hour))
	if err != nil || len(unnotifiedA) != 1 || unnotifiedA[0].ID != claimedMan.ID {
		t.Fatalf("ListUnnotifiedFailedBriefingRuns A = (%+v, %v)", unnotifiedA, err)
	}
	unnotifiedB, err := st.ListUnnotifiedFailedBriefingRuns(ctxB, b, now.Add(-time.Hour))
	if err != nil || len(unnotifiedB) != 0 {
		t.Fatalf("ListUnnotifiedFailedBriefingRuns B = (%+v, %v), want empty", unnotifiedB, err)
	}
	if err := st.MarkBriefingFailureNoticed(ctxA, a, claimedMan.ID, now); err != nil {
		t.Fatalf("MarkBriefingFailureNoticed: %v", err)
	}
	if after, err := st.ListUnnotifiedFailedBriefingRuns(ctxA, a, now.Add(-time.Hour)); err != nil || len(after) != 0 {
		t.Fatalf("after notice A = (%+v, %v), want empty", after, err)
	}

	// Mail cursors: per-user isolation and ON DELETE CASCADE on mail_accounts.
	if _, err := st.UpsertMailAccount(ctxA, a, store.MailAccount{
		Account: "primary", Role: store.MailRolePersonal, Address: "a@example.com",
		IMAPHost: "imap.example.com", IMAPPort: 993, IMAPUsername: "a@example.com",
	}); err != nil {
		t.Fatalf("UpsertMailAccount A: %v", err)
	}
	if _, err := st.UpsertMailAccount(ctxB, b, store.MailAccount{
		Account: "primary", Role: store.MailRolePersonal, Address: "b@example.com",
		IMAPHost: "imap.example.com", IMAPPort: 993, IMAPUsername: "b@example.com",
	}); err != nil {
		t.Fatalf("UpsertMailAccount B: %v", err)
	}
	if _, err := st.UpsertBriefingMailCursor(ctxA, a, store.BriefingMailCursor{
		Account: "primary", UIDValidity: 100, LastUID: 42, LastScheduledAt: now,
	}); err != nil {
		t.Fatalf("UpsertBriefingMailCursor A: %v", err)
	}
	if _, err := st.UpsertBriefingMailCursor(ctxB, b, store.BriefingMailCursor{
		Account: "primary", UIDValidity: 200, LastUID: 99, LastScheduledAt: now,
	}); err != nil {
		t.Fatalf("UpsertBriefingMailCursor B: %v", err)
	}
	curA, err := st.GetBriefingMailCursor(ctxA, a, "primary")
	if err != nil || curA.LastUID != 42 || curA.UIDValidity != 100 {
		t.Fatalf("GetBriefingMailCursor A = (%+v, %v)", curA, err)
	}
	curB, err := st.GetBriefingMailCursor(ctxB, b, "primary")
	if err != nil || curB.LastUID != 99 || curB.UIDValidity != 200 {
		t.Fatalf("GetBriefingMailCursor B = (%+v, %v)", curB, err)
	}

	// Deleting User A's mail account cascades A's cursor without affecting B.
	if err := st.DeleteMailAccount(ctxA, a, "primary"); err != nil {
		t.Fatalf("DeleteMailAccount A: %v", err)
	}
	if _, err := st.GetBriefingMailCursor(ctxA, a, "primary"); !errors.Is(err, store.ErrBriefingCursorNotFound) {
		t.Fatalf("after cascade A err = %v, want ErrBriefingCursorNotFound", err)
	}
	if curBAfter, err := st.GetBriefingMailCursor(ctxB, b, "primary"); err != nil || curBAfter.LastUID != 99 {
		t.Fatalf("after A delete, B cursor = (%+v, %v)", curBAfter, err)
	}

	// Batch indexed email hydration by UIDs is user-scoped.
	idx := NewMailIndexStore(pool)
	if _, err := st.UpsertMailAccount(ctxA, a, store.MailAccount{
		Account: "primary", Role: store.MailRolePersonal, Address: "a@example.com",
		IMAPHost: "imap.example.com", IMAPPort: 993, IMAPUsername: "a@example.com",
	}); err != nil {
		t.Fatalf("re-create mail account A: %v", err)
	}
	if err := idx.UpsertIndexedBatch(ctxA, a, store.EmailSyncState{
		Account: "primary", Folder: "INBOX", UIDValidity: 500, LastUID: 10,
	}, []store.IndexedEmailInput{{
		Account: "primary", Folder: "INBOX", UIDValidity: 500, UID: 10,
		From: "sender@example.com", To: []string{"a@example.com"},
		Subject: "Hello A", SentAt: now, BodyText: "Body for A", DetectedLang: "english",
		Attachments: []store.IndexedAttachmentInput{{
			PartID: "1.2", Filename: "report.pdf", MIMEType: "application/pdf",
			SizeBytes: 1234, ExtractionStatus: store.AttachmentStatusOK, ExtractedText: "pdf text",
		}},
	}}); err != nil {
		t.Fatalf("UpsertIndexedBatch A: %v", err)
	}
	if err := idx.UpsertIndexedBatch(ctxB, b, store.EmailSyncState{
		Account: "primary", Folder: "INBOX", UIDValidity: 500, LastUID: 10,
	}, []store.IndexedEmailInput{{
		Account: "primary", Folder: "INBOX", UIDValidity: 500, UID: 10,
		From: "sender@example.com", To: []string{"b@example.com"},
		Subject: "Secret B", SentAt: now, BodyText: "Body for B", DetectedLang: "english",
	}}); err != nil {
		t.Fatalf("UpsertIndexedBatch B: %v", err)
	}
	hydratedA, err := st.GetIndexedEmailsByUIDs(ctxA, a, "primary", "INBOX", 500, []uint32{10, 11})
	if err != nil || len(hydratedA) != 1 || hydratedA[0].BodyText != "Body for A" || len(hydratedA[0].Attachments) != 1 || hydratedA[0].Attachments[0].Filename != "report.pdf" {
		t.Fatalf("GetIndexedEmailsByUIDs A = (%+v, %v)", hydratedA, err)
	}
}

func TestMigration0016UpDown(t *testing.T) {
	ctx := context.Background()
	pool := newDatabase(t)

	if err := Migrate(ctx, pool); err != nil {
		t.Fatalf("initial Migrate: %v", err)
	}
	// Migrate down completely and back up to verify 0016 up/down round-trip cleanly.
	if err := MigrateDown(ctx, pool); err != nil {
		t.Fatalf("MigrateDown: %v", err)
	}
	for _, tbl := range []string{"briefing_schedules", "briefing_runs", "briefing_mail_cursors"} {
		var exists bool
		if err := pool.QueryRow(ctx, `SELECT to_regclass($1) IS NOT NULL`, tbl).Scan(&exists); err != nil {
			t.Fatalf("check %s after down: %v", tbl, err)
		}
		if exists {
			t.Errorf("table %s still exists after MigrateDown", tbl)
		}
	}
	if err := Migrate(ctx, pool); err != nil {
		t.Fatalf("Migrate up again: %v", err)
	}
	for _, tbl := range []string{"briefing_schedules", "briefing_runs", "briefing_mail_cursors"} {
		var exists bool
		if err := pool.QueryRow(ctx, `SELECT to_regclass($1) IS NOT NULL`, tbl).Scan(&exists); err != nil {
			t.Fatalf("check %s after up: %v", tbl, err)
		}
		if !exists {
			t.Errorf("table %s missing after Migrate up", tbl)
		}
	}
}

func TestBriefingScheduleCalendarIDsIsolationAndConstraints(t *testing.T) {
	st, pool, a, b, ctxA, ctxB := twoScoped(t)
	now := time.Now().UTC().Truncate(time.Second)
	nextA := now.Add(time.Hour)
	nextB := now.Add(2 * time.Hour)

	// 1. Two-user isolation + whitespace trimming + deduplication preserving order.
	schedA, err := st.UpsertBriefingSchedule(ctxA, a, store.BriefingSchedule{
		Kind:        store.BriefingKindMorning,
		Enabled:     true,
		DaysOfWeek:  []int{1, 3, 5},
		TimeOfDay:   "08:00",
		Timezone:    "Europe/Zurich",
		NextRunAt:   &nextA,
		CalendarIDs: []string{" primary ", "family@group.calendar.google.com", "primary"},
	})
	if err != nil {
		t.Fatalf("UpsertBriefingSchedule A: %v", err)
	}
	wantA := []string{"primary", "family@group.calendar.google.com"}
	if !slices.Equal(schedA.CalendarIDs, wantA) {
		t.Fatalf("returned A CalendarIDs = %v, want %v", schedA.CalendarIDs, wantA)
	}

	gotA, err := st.GetBriefingSchedule(ctxA, a, store.BriefingKindMorning)
	if err != nil || !slices.Equal(gotA.CalendarIDs, wantA) {
		t.Fatalf("GetBriefingSchedule A = (%+v, %v), want CalendarIDs %v", gotA, err, wantA)
	}
	listA, err := st.ListBriefingSchedules(ctxA, a)
	if err != nil || len(listA) != 1 || !slices.Equal(listA[0].CalendarIDs, wantA) {
		t.Fatalf("ListBriefingSchedules A = (%+v, %v), want CalendarIDs %v", listA, err, wantA)
	}

	schedB, err := st.UpsertBriefingSchedule(ctxB, b, store.BriefingSchedule{
		Kind:        store.BriefingKindMorning,
		Enabled:     true,
		DaysOfWeek:  []int{1, 2, 3, 4, 5},
		TimeOfDay:   "09:00",
		NextRunAt:   &nextB,
		CalendarIDs: nil,
	})
	if err != nil {
		t.Fatalf("UpsertBriefingSchedule B nil CalendarIDs: %v", err)
	}
	if len(schedB.CalendarIDs) != 0 {
		t.Fatalf("B CalendarIDs = %v, want empty", schedB.CalendarIDs)
	}
	gotB, err := st.GetBriefingSchedule(ctxB, b, store.BriefingKindMorning)
	if err != nil || len(gotB.CalendarIDs) != 0 {
		t.Fatalf("GetBriefingSchedule B = (%+v, %v), want empty CalendarIDs", gotB, err)
	}

	// Empty CalendarIDs (nil and []string{}) on afternoon succeeds.
	if _, err := st.UpsertBriefingSchedule(ctxA, a, store.BriefingSchedule{
		Kind:        store.BriefingKindAfternoon,
		Enabled:     true,
		DaysOfWeek:  []int{1, 2, 3, 4, 5},
		TimeOfDay:   "17:00",
		NextRunAt:   &nextA,
		CalendarIDs: []string{},
	}); err != nil {
		t.Fatalf("UpsertBriefingSchedule A afternoon empty: %v", err)
	}

	// 25 unique entries succeed; 26 entries (if >25 unique) fail below.
	max25 := make([]string, 25)
	for i := range max25 {
		max25[i] = fmt.Sprintf("cal-%02d@group.calendar.google.com", i)
	}
	got25, err := st.UpsertBriefingSchedule(ctxB, b, store.BriefingSchedule{
		Kind:        store.BriefingKindMorning,
		Enabled:     true,
		DaysOfWeek:  []int{1, 2, 3, 4, 5},
		TimeOfDay:   "09:00",
		NextRunAt:   &nextB,
		CalendarIDs: max25,
	})
	if err != nil || !slices.Equal(got25.CalendarIDs, max25) {
		t.Fatalf("UpsertBriefingSchedule B 25 IDs = (%+v, %v)", got25, err)
	}

	// 2. Store-level validation rejects invalid CalendarIDs without mutating existing schedule.
	tooMany := make([]string, 26)
	for i := range tooMany {
		tooMany[i] = fmt.Sprintf("cal-%02d@example.com", i)
	}
	invalidCases := []struct {
		name string
		kind string
		ids  []string
	}{
		{"blank whitespace entry", store.BriefingKindMorning, []string{"primary", "   "}},
		{"empty string entry", store.BriefingKindMorning, []string{""}},
		{"newline control char", store.BriefingKindMorning, []string{"primary\n"}},
		{"nul control char", store.BriefingKindMorning, []string{"bad\x00id"}},
		{"unit separator control char", store.BriefingKindMorning, []string{"bad\x1fid"}},
		{"unicode NEL control char", store.BriefingKindMorning, []string{"bad\u0085id"}},
		{"more than 25 unique entries", store.BriefingKindMorning, tooMany},
		{"non-empty on afternoon", store.BriefingKindAfternoon, []string{"primary"}},
	}
	for _, tc := range invalidCases {
		t.Run("store_validation/"+tc.name, func(t *testing.T) {
			_, err := st.UpsertBriefingSchedule(ctxA, a, store.BriefingSchedule{
				Kind:        tc.kind,
				Enabled:     true,
				DaysOfWeek:  []int{1, 3, 5},
				TimeOfDay:   "08:00",
				Timezone:    "Europe/Zurich",
				NextRunAt:   &nextA,
				CalendarIDs: tc.ids,
			})
			if err == nil {
				t.Fatalf("UpsertBriefingSchedule(%s, %q) succeeded, want validation error", tc.kind, tc.ids)
			}
			// Existing schedule must remain untouched.
			afterA, getErr := st.GetBriefingSchedule(ctxA, a, store.BriefingKindMorning)
			if getErr != nil || !slices.Equal(afterA.CalendarIDs, wantA) {
				t.Fatalf("schedule A mutated after invalid update: (%+v, %v), want %v", afterA, getErr, wantA)
			}
			afterAf, getAfErr := st.GetBriefingSchedule(ctxA, a, store.BriefingKindAfternoon)
			if getAfErr != nil || len(afterAf.CalendarIDs) != 0 {
				t.Fatalf("afternoon schedule A mutated after invalid update: (%+v, %v)", afterAf, getAfErr)
			}
		})
	}

	// Clearing User A's morning calendar_ids back to empty works.
	clearedA, err := st.UpsertBriefingSchedule(ctxA, a, store.BriefingSchedule{
		Kind:        store.BriefingKindMorning,
		Enabled:     true,
		DaysOfWeek:  []int{1, 3, 5},
		TimeOfDay:   "08:00",
		Timezone:    "Europe/Zurich",
		NextRunAt:   &nextA,
		CalendarIDs: []string{},
	})
	if err != nil || len(clearedA.CalendarIDs) != 0 {
		t.Fatalf("clear A CalendarIDs = (%+v, %v), want empty", clearedA, err)
	}
	reloadedA, err := st.GetBriefingSchedule(ctxA, a, store.BriefingKindMorning)
	if err != nil || len(reloadedA.CalendarIDs) != 0 {
		t.Fatalf("GetBriefingSchedule A after clear = (%+v, %v), want empty", reloadedA, err)
	}

	// 3. Direct SQL CHECK constraint verification (bypassing Go store validation).
	ctx := context.Background()
	sqlCheckCases := []struct {
		name string
		sql  string
		args []any
	}{
		{
			name: "cardinality > 25",
			sql:  `UPDATE briefing_schedules SET calendar_ids = $2 WHERE user_id = $1 AND kind = 'morning'`,
			args: []any{a, tooMany},
		},
		{
			name: "contains NULL element",
			sql:  `UPDATE briefing_schedules SET calendar_ids = ARRAY['primary', NULL]::text[] WHERE user_id = $1 AND kind = 'morning'`,
			args: []any{a},
		},
		{
			name: "contains empty element",
			sql:  `UPDATE briefing_schedules SET calendar_ids = ARRAY['primary', '']::text[] WHERE user_id = $1 AND kind = 'morning'`,
			args: []any{a},
		},
		{
			name: "non-empty for afternoon",
			sql:  `UPDATE briefing_schedules SET calendar_ids = ARRAY['primary']::text[] WHERE user_id = $1 AND kind = 'afternoon'`,
			args: []any{a},
		},
	}
	for _, tc := range sqlCheckCases {
		t.Run("sql_check/"+tc.name, func(t *testing.T) {
			if _, err := pool.Exec(ctx, tc.sql, tc.args...); err == nil {
				t.Fatalf("SQL %s succeeded, want CHECK constraint violation", tc.name)
			} else if !strings.Contains(err.Error(), "briefing_schedules_calendar_ids_check") {
				t.Fatalf("SQL %s err = %v, want briefing_schedules_calendar_ids_check", tc.name, err)
			}
		})
	}

	// 4. FakeStore parity: two-user isolation, trim/dedup/order, slice clone safety, clear, and validation.
	t.Run("fakestore_parity", func(t *testing.T) {
		fs := testutil.NewFakeStore()
		const fA identity.UserID = 1
		const fB identity.UserID = 2
		fCtxA := identity.WithUser(context.Background(), fA)
		fCtxB := identity.WithUser(context.Background(), fB)

		gotFA, err := fs.UpsertBriefingSchedule(fCtxA, fA, store.BriefingSchedule{
			Kind:        store.BriefingKindMorning,
			Enabled:     true,
			DaysOfWeek:  []int{1, 3, 5},
			TimeOfDay:   "08:00",
			NextRunAt:   &nextA,
			CalendarIDs: []string{" primary ", "family@group.calendar.google.com", "primary"},
		})
		if err != nil || !slices.Equal(gotFA.CalendarIDs, wantA) {
			t.Fatalf("FakeStore Upsert A = (%+v, %v), want %v", gotFA, err, wantA)
		}
		// Slice clone safety on returned value.
		gotFA.CalendarIDs[0] = "mutated"
		reloadedFA, err := fs.GetBriefingSchedule(fCtxA, fA, store.BriefingKindMorning)
		if err != nil || !slices.Equal(reloadedFA.CalendarIDs, wantA) {
			t.Fatalf("FakeStore Get A corrupted after slice mutation: (%+v, %v)", reloadedFA, err)
		}

		// User B isolation.
		if _, err := fs.UpsertBriefingSchedule(fCtxB, fB, store.BriefingSchedule{
			Kind:       store.BriefingKindMorning,
			Enabled:    true,
			DaysOfWeek: []int{1, 2, 3, 4, 5},
			TimeOfDay:  "09:00",
			NextRunAt:  &nextB,
		}); err != nil {
			t.Fatalf("FakeStore Upsert B: %v", err)
		}
		gotFB, err := fs.GetBriefingSchedule(fCtxB, fB, store.BriefingKindMorning)
		if err != nil || len(gotFB.CalendarIDs) != 0 {
			t.Fatalf("FakeStore Get B = (%+v, %v), want empty CalendarIDs", gotFB, err)
		}

		// Invalid cases rejected without mutating stored schedule.
		for _, tc := range invalidCases {
			if _, err := fs.UpsertBriefingSchedule(fCtxA, fA, store.BriefingSchedule{
				Kind:        tc.kind,
				Enabled:     true,
				DaysOfWeek:  []int{1, 3, 5},
				TimeOfDay:   "08:00",
				NextRunAt:   &nextA,
				CalendarIDs: tc.ids,
			}); err == nil {
				t.Errorf("FakeStore Upsert(%s) succeeded, want error", tc.name)
			}
		}
		afterInvalid, _ := fs.GetBriefingSchedule(fCtxA, fA, store.BriefingKindMorning)
		if !slices.Equal(afterInvalid.CalendarIDs, wantA) {
			t.Fatalf("FakeStore schedule mutated after invalid upserts: %v", afterInvalid.CalendarIDs)
		}

		// Clearing back to empty works.
		clearedFA, err := fs.UpsertBriefingSchedule(fCtxA, fA, store.BriefingSchedule{
			Kind:        store.BriefingKindMorning,
			Enabled:     true,
			DaysOfWeek:  []int{1, 3, 5},
			TimeOfDay:   "08:00",
			NextRunAt:   &nextA,
			CalendarIDs: []string{},
		})
		if err != nil || len(clearedFA.CalendarIDs) != 0 {
			t.Fatalf("FakeStore clear A = (%+v, %v), want empty", clearedFA, err)
		}
	})

	// 5. Migration 0017 up/down verification on pre-existing row.
	t.Run("migration_0017_up_down", func(t *testing.T) {
		mPool := newDatabase(t)
		migs, err := loadMigrations(migrationFiles)
		if err != nil {
			t.Fatalf("loadMigrations: %v", err)
		}
		var pre0017 []migration
		var only0017 []migration
		for _, m := range migs {
			if m.version < 17 {
				pre0017 = append(pre0017, m)
			} else if m.version == 17 {
				only0017 = append(only0017, m)
			}
		}
		if len(only0017) != 1 {
			t.Fatalf("expected migration 0017 to exist, got %+v", only0017)
		}
		if err := migrateUp(ctx, mPool, pre0017); err != nil {
			t.Fatalf("migrateUp pre0017: %v", err)
		}
		var uid int64
		if err := mPool.QueryRow(ctx, `INSERT INTO users (display_name) VALUES ('Pre0017') RETURNING id`).Scan(&uid); err != nil {
			t.Fatalf("insert user: %v", err)
		}
		if _, err := mPool.Exec(ctx, `INSERT INTO briefing_schedules (user_id, kind, enabled, time_of_day) VALUES ($1, 'morning', true, '08:00')`, uid); err != nil {
			t.Fatalf("insert pre0017 schedule: %v", err)
		}
		// Applying full Migrate adds 0017 and backfills calendar_ids = '{}'.
		if err := Migrate(ctx, mPool); err != nil {
			t.Fatalf("Migrate up 0017: %v", err)
		}
		var calIDs []string
		if err := mPool.QueryRow(ctx, `SELECT calendar_ids FROM briefing_schedules WHERE user_id = $1 AND kind = 'morning'`, uid).Scan(&calIDs); err != nil {
			t.Fatalf("select calendar_ids after 0017: %v", err)
		}
		if len(calIDs) != 0 {
			t.Errorf("existing row calendar_ids = %v, want empty", calIDs)
		}
		// Reverting 0017 drops constraint and column cleanly.
		if err := migrateDown(ctx, mPool, only0017); err != nil {
			t.Fatalf("migrateDown 0017: %v", err)
		}
		var colExists bool
		if err := mPool.QueryRow(ctx, `
			SELECT EXISTS (
				SELECT 1 FROM information_schema.columns
				WHERE table_name = 'briefing_schedules' AND column_name = 'calendar_ids'
			)`).Scan(&colExists); err != nil {
			t.Fatalf("check column after down: %v", err)
		}
		if colExists {
			t.Error("calendar_ids column still exists after 0017 down")
		}
		var conExists bool
		if err := mPool.QueryRow(ctx, `
			SELECT EXISTS (
				SELECT 1 FROM pg_constraint
				WHERE conname = 'briefing_schedules_calendar_ids_check'
			)`).Scan(&conExists); err != nil {
			t.Fatalf("check constraint after down: %v", err)
		}
		if conExists {
			t.Error("briefing_schedules_calendar_ids_check still exists after 0017 down")
		}
		// Re-applying Migrate restores 0017 cleanly.
		if err := Migrate(ctx, mPool); err != nil {
			t.Fatalf("re-apply Migrate 0017: %v", err)
		}
	})
}
