//go:build integration

package postgres

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/epierre/nestor/internal/store"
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
