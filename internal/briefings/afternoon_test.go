package briefings

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/epierre/nestor/internal/credentials"
	"github.com/epierre/nestor/internal/identity"
	"github.com/epierre/nestor/internal/mail"
	"github.com/epierre/nestor/internal/model"
	"github.com/epierre/nestor/internal/store"
	"github.com/epierre/nestor/internal/testutil"
)

func testSealer(t *testing.T) *credentials.Sealer {
	t.Helper()
	key := make([]byte, 32)
	for i := range key {
		key[i] = byte(i + 1)
	}
	s, err := credentials.NewSealer(key)
	if err != nil {
		t.Fatalf("NewSealer: %v", err)
	}
	return s
}

func seedPersonalAccount(t *testing.T, ctx context.Context, st *testutil.FakeStore, sealer *credentials.Sealer, user identity.UserID, acct, addr string, ownerAddrs []string) {
	t.Helper()
	if _, err := st.UpsertMailAccount(ctx, user, store.MailAccount{
		Account:        acct,
		Role:           store.MailRolePersonal,
		Address:        addr,
		IMAPHost:       "imap.migadu.com",
		IMAPPort:       993,
		IMAPUsername:   addr,
		OwnerAddresses: ownerAddrs,
	}); err != nil {
		t.Fatalf("UpsertMailAccount: %v", err)
	}
	ct, nonce, err := sealer.Seal(user, mail.IMAPCredentialKey(acct), []byte("test-imap-secret"))
	if err != nil {
		t.Fatalf("Seal: %v", err)
	}
	if err := st.SetCredential(ctx, user, mail.IMAPCredentialKey(acct), ct, nonce); err != nil {
		t.Fatalf("SetCredential: %v", err)
	}
}

func TestAfternoonCollectorLiveIMAPAndPostgresHydration(t *testing.T) {
	st := testutil.NewFakeStore()
	idx := testutil.NewFakeMailIndexStore(st)
	sealer := testSealer(t)
	const user identity.UserID = 1
	ctx := identity.WithUser(context.Background(), user)
	zurich := mustLoc(t, "Europe/Zurich")
	now := time.Date(2026, 12, 7, 17, 0, 0, 0, zurich)
	conv, _ := st.ActiveConversation(ctx, user)

	seedPersonalAccount(t, ctx, st, sealer, user, "primary", "owner@example.com", nil)

	// Index UID 10 (still in INBOX) AND UID 5 (archived out of INBOX, still in Postgres!).
	if err := idx.UpsertIndexedBatch(ctx, user, store.EmailSyncState{
		Account: "primary", Folder: "INBOX", UIDValidity: 100, LastUID: 10,
	}, []store.IndexedEmailInput{
		{
			Account: "primary", Folder: "INBOX", UIDValidity: 100, UID: 5,
			From: "old@example.com", To: []string{"owner@example.com"},
			Subject: "Archived email", SentAt: now.Add(-2 * time.Hour), BodyText: "Should be excluded because archived",
		},
		{
			Account: "primary", Folder: "INBOX", UIDValidity: 100, UID: 10,
			From: "alice@example.com", To: []string{"owner@example.com"},
			Subject: "Indexed email", SentAt: now.Add(-time.Hour), BodyText: "Hydrated from Postgres!",
			Attachments: []store.IndexedAttachmentInput{{PartID: "1.2", Filename: "doc.pdf", MIMEType: "application/pdf"}},
		},
	}); err != nil {
		t.Fatalf("UpsertIndexedBatch: %v", err)
	}

	var peekedUIDs []uint32
	prov := &testutil.FakeMailProvider{
		OnScan: func(_ context.Context, _ mail.IMAPConfig, req mail.InboxScanRequest) (mail.InboxScanResult, error) {
			// Live INBOX has UID 10 (indexed) and UID 11 (fresh, not yet in Postgres). UID 5 was archived!
			headers := []mail.InboxMessageHeader{
				{
					UID: 10, InternalDate: now.Add(-time.Hour), Date: now.Add(-time.Hour),
					From: "alice@example.com", To: []string{"owner@example.com"}, Subject: "Indexed email", Unread: false,
				},
				{
					UID: 11, InternalDate: now.Add(-10 * time.Minute), Date: now.Add(-10 * time.Minute),
					From: "bob@example.com", To: []string{"owner@example.com"}, Subject: "Fresh unindexed email", Unread: true,
				},
			}
			if req.SelectBodiesFor != nil {
				peekedUIDs = req.SelectBodiesFor(100, headers)
				for _, u := range peekedUIDs {
					for i := range headers {
						if headers[i].UID == u {
							headers[i].Body = "Fetched via BODY.PEEK!"
						}
					}
				}
			}
			return mail.InboxScanResult{UIDValidity: 100, MaxUID: 11, Messages: headers}, nil
		},
	}

	got, err := CollectAfternoon(ctx, st, sealer, prov, user, conv.ID, store.BriefingRun{Trigger: store.BriefingTriggerScheduled, AdvancesCursor: true}, now, zurich)
	if err != nil {
		t.Fatalf("CollectAfternoon: %v", err)
	}
	if got.Empty {
		t.Fatal("expected non-empty afternoon digest")
	}
	// Only UID 11 needed BODY.PEEK; UID 10 was hydrated from Postgres!
	if len(peekedUIDs) != 1 || peekedUIDs[0] != 11 {
		t.Errorf("BODY.PEEK requested UIDs = %v, want [11]", peekedUIDs)
	}

	var snap AfternoonSnapshot
	if err := json.Unmarshal([]byte(got.SnapshotJSON), &snap); err != nil {
		t.Fatalf("unmarshal snapshot: %v", err)
	}
	if len(snap.Emails) != 2 {
		t.Fatalf("emails count = %d, want 2 (archived UID 5 excluded): %+v", len(snap.Emails), snap.Emails)
	}
	// Sorted newest first: UID 11 then UID 10.
	if snap.Emails[0].UID != 11 || snap.Emails[0].BodyExcerpt != "Fetched via BODY.PEEK!" {
		t.Errorf("emails[0] = %+v", snap.Emails[0])
	}
	if snap.Emails[1].UID != 10 || snap.Emails[1].BodyExcerpt != "Hydrated from Postgres!" || len(snap.Emails[1].Attachments) != 1 {
		t.Errorf("emails[1] = %+v", snap.Emails[1])
	}
}

func TestAfternoonCollectorStrictToCcAndOwnerAddressesNoPlus(t *testing.T) {
	st := testutil.NewFakeStore()
	sealer := testSealer(t)
	const user identity.UserID = 1
	ctx := identity.WithUser(context.Background(), user)
	zurich := mustLoc(t, "Europe/Zurich")
	now := time.Date(2026, 12, 7, 17, 0, 0, 0, zurich)
	conv, _ := st.ActiveConversation(ctx, user)

	seedPersonalAccount(t, ctx, st, sealer, user, "primary", "Owner@Example.com", []string{"Alias@Example.com"})
	// Assistant account address must be excluded.
	_, _ = st.UpsertMailAccount(ctx, user, store.MailAccount{
		Account: "assistant", Role: store.MailRoleAssistant, Address: "nestor@example.com",
		IMAPHost: "imap.migadu.com", IMAPPort: 993, IMAPUsername: "nestor@example.com",
	})

	prov := &testutil.FakeMailProvider{
		OnScan: func(_ context.Context, _ mail.IMAPConfig, req mail.InboxScanRequest) (mail.InboxScanResult, error) {
			headers := []mail.InboxMessageHeader{
				{UID: 1, InternalDate: now.Add(-time.Hour), From: "a@x.com", To: []string{"Owner Display <OWNER@example.com>"}, Subject: "Direct To match"},
				{UID: 2, InternalDate: now.Add(-time.Hour), From: "b@x.com", To: []string{"someone@x.com"}, Cc: []string{"alias@example.com"}, Subject: "Cc owner_addresses match"},
				{UID: 3, InternalDate: now.Add(-time.Hour), From: "c@x.com", To: []string{"owner+news@example.com"}, Subject: "Plus address rejected"},
				{UID: 4, InternalDate: now.Add(-time.Hour), From: "d@x.com", To: []string{"list@lists.example.com"}, Subject: "Mailing list rejected"},
				{UID: 5, InternalDate: now.Add(-time.Hour), From: "e@x.com", To: []string{"nestor@example.com"}, Subject: "Assistant address rejected"},
			}
			if req.SelectBodiesFor != nil {
				_ = req.SelectBodiesFor(100, headers)
			}
			return mail.InboxScanResult{UIDValidity: 100, MaxUID: 5, Messages: headers}, nil
		},
	}

	got, err := CollectAfternoon(ctx, st, sealer, prov, user, conv.ID, store.BriefingRun{Trigger: store.BriefingTriggerScheduled}, now, zurich)
	if err != nil {
		t.Fatalf("CollectAfternoon: %v", err)
	}
	var snap AfternoonSnapshot
	_ = json.Unmarshal([]byte(got.SnapshotJSON), &snap)
	if len(snap.Emails) != 2 {
		t.Fatalf("matched %d emails, want 2: %+v", len(snap.Emails), snap.Emails)
	}
	gotUIDs := map[uint32]bool{snap.Emails[0].UID: true, snap.Emails[1].UID: true}
	if !gotUIDs[1] || !gotUIDs[2] {
		t.Errorf("matched UIDs = %v, want {1, 2}", gotUIDs)
	}
}

func TestAfternoonCollectorColdStart7dCap30dAndManualCursorImmutable(t *testing.T) {
	st := testutil.NewFakeStore()
	sealer := testSealer(t)
	const user identity.UserID = 1
	st.AddIdentity("telegram", "1001", user)
	ctx := identity.WithUser(context.Background(), user)
	zurich := mustLoc(t, "Europe/Zurich")
	now := time.Date(2026, 12, 7, 17, 0, 0, 0, zurich)
	conv, _ := st.ActiveConversation(ctx, user)

	seedPersonalAccount(t, ctx, st, sealer, user, "primary", "owner@example.com", nil)

	// 1. Cold start (no prior cursor): scans 7 days back, excluding an 8-day-old email.
	prov := &testutil.FakeMailProvider{
		OnScan: func(_ context.Context, _ mail.IMAPConfig, req mail.InboxScanRequest) (mail.InboxScanResult, error) {
			headers := []mail.InboxMessageHeader{
				{UID: 1, InternalDate: now.Add(-8 * 24 * time.Hour), From: "old@x.com", To: []string{"owner@example.com"}, Subject: "8d old"},
				{UID: 2, InternalDate: now.Add(-6 * 24 * time.Hour), From: "ok@x.com", To: []string{"owner@example.com"}, Subject: "6d old"},
			}
			if req.SelectBodiesFor != nil {
				_ = req.SelectBodiesFor(100, headers)
			}
			return mail.InboxScanResult{UIDValidity: 100, MaxUID: 2, Messages: headers}, nil
		},
	}
	got1, err := CollectAfternoon(ctx, st, sealer, prov, user, conv.ID, store.BriefingRun{Trigger: store.BriefingTriggerScheduled, AdvancesCursor: true}, now, zurich)
	if err != nil {
		t.Fatalf("cold start: %v", err)
	}
	var snap1 AfternoonSnapshot
	_ = json.Unmarshal([]byte(got1.SnapshotJSON), &snap1)
	if len(snap1.Emails) != 1 || snap1.Emails[0].UID != 2 {
		t.Fatalf("cold start emails = %+v, want only UID 2 (within 7d)", snap1.Emails)
	}

	// 2. Manual trigger via Runner must NOT advance briefing_mail_cursors.
	notifier := &fakeUserNotifier{}
	fm := &testutil.FakeModel{
		Reply: func(model.CompletionRequest) (model.CompletionResponse, error) {
			return model.CompletionResponse{Content: "Manual digest."}, nil
		},
	}
	runner := NewRunner(RunnerOptions{
		Store:            st,
		Model:            fm,
		ModelAlias:       "cheap",
		BaseSystemPrompt: "You are Nestor.",
		BriefingPrompts:  testBriefingPrompts(),
		Notifier:         notifier,
		DefaultLocation:  zurich,
		Now:              func() time.Time { return now },
		AfternoonCollector: func(ctx context.Context, user identity.UserID, convID int64, run store.BriefingRun, now time.Time, loc *time.Location) (CollectedBriefing, error) {
			return CollectAfternoon(ctx, st, sealer, prov, user, convID, run, now, loc)
		},
	})
	manRun, _ := st.EnqueueManualBriefingRun(ctx, user, store.BriefingKindAfternoon)
	claimed, _, _ := st.ClaimNextBriefingRun(ctx, user, now, now.Add(-time.Minute))
	runner.ExecuteRun(ctx, user, claimed)
	if manRun.AdvancesCursor {
		t.Fatal("manual run must have AdvancesCursor=false")
	}
	if _, err := st.GetBriefingMailCursor(ctx, user, "primary"); !errors.Is(err, store.ErrBriefingCursorNotFound) {
		t.Fatalf("manual run advanced cursor! err = %v", err)
	}

	// 3. After 45 days of downtime, existing cursor caps catch-up lookback at 30 days.
	_, _ = st.UpsertBriefingMailCursor(ctx, user, store.BriefingMailCursor{
		Account: "primary", UIDValidity: 100, LastUID: 2, LastScheduledAt: now.Add(-45 * 24 * time.Hour),
	})
	prov45 := &testutil.FakeMailProvider{
		OnScan: func(_ context.Context, _ mail.IMAPConfig, req mail.InboxScanRequest) (mail.InboxScanResult, error) {
			headers := []mail.InboxMessageHeader{
				{UID: 3, InternalDate: now.Add(-35 * 24 * time.Hour), From: "too-old@x.com", To: []string{"owner@example.com"}, Subject: "35d old"},
				{UID: 4, InternalDate: now.Add(-20 * 24 * time.Hour), From: "in-cap@x.com", To: []string{"owner@example.com"}, Subject: "20d old"},
			}
			if req.SelectBodiesFor != nil {
				_ = req.SelectBodiesFor(100, headers)
			}
			return mail.InboxScanResult{UIDValidity: 100, MaxUID: 4, Messages: headers}, nil
		},
	}
	got3, err := CollectAfternoon(ctx, st, sealer, prov45, user, conv.ID, store.BriefingRun{Trigger: store.BriefingTriggerCatchup, AdvancesCursor: true}, now, zurich)
	if err != nil {
		t.Fatalf("45d catchup: %v", err)
	}
	var snap3 AfternoonSnapshot
	_ = json.Unmarshal([]byte(got3.SnapshotJSON), &snap3)
	if len(snap3.Emails) != 1 || snap3.Emails[0].UID != 4 {
		t.Fatalf("45d catchup emails = %+v, want only UID 4 (capped at 30d)", snap3.Emails)
	}
}
