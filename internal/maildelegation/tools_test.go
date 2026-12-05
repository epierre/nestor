package maildelegation

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/epierre/nestor/internal/approval"
	"github.com/epierre/nestor/internal/credentials"
	"github.com/epierre/nestor/internal/identity"
	"github.com/epierre/nestor/internal/mail"
	"github.com/epierre/nestor/internal/store"
	"github.com/epierre/nestor/internal/testutil"
	"github.com/epierre/nestor/internal/tools"
)

type fakeCalendar struct {
	busy    []BusyWindow
	listErr error
	created []CalendarEventInput
}

func (f *fakeCalendar) ListBusyWindows(context.Context, identity.UserID, time.Time, time.Time) ([]BusyWindow, error) {
	return f.busy, f.listErr
}

func (f *fakeCalendar) CreateEvent(_ context.Context, _ identity.UserID, ev CalendarEventInput) error {
	f.created = append(f.created, ev)
	return nil
}

func setupDelegationDeps(t *testing.T, cal CalendarAdapter) (*testutil.FakeStore, *testutil.FakeMailProvider, ReceptionistDeps, identity.UserID, store.TrustedEmailContact, store.MailAccount) {
	t.Helper()
	st := testutil.NewFakeStore()
	sealer, _ := credentials.NewSealer(bytes.Repeat([]byte{8}, credentials.KeySize))
	prov := &testutil.FakeMailProvider{}
	loc, _ := time.LoadLocation("Europe/Zurich")

	const user identity.UserID = 1
	ctx := identity.WithUser(context.Background(), user)
	acct, _ := st.UpsertMailAccount(ctx, user, store.MailAccount{
		Account: "nestor", Role: store.MailRoleAssistant, Address: "nestor@example.com", DisplayName: "Nestor",
		IMAPHost: "imap.example.com", IMAPPort: 993, IMAPUsername: "nestor@example.com",
		SMTPHost: "smtp.example.com", SMTPPort: 465, SMTPTLS: store.SMTPTLSImplicit, SMTPUsername: "nestor@example.com",
		MaxSendsPerHour: 20, MaxSendsPerDay: 50,
	})
	ct, nonce, _ := sealer.Seal(user, mail.SMTPCredentialKey("nestor"), []byte("smtp-pw"))
	_ = st.SetCredential(ctx, user, mail.SMTPCredentialKey("nestor"), ct, nonce)

	contact, _ := st.UpsertTrustedContact(ctx, user, store.TrustedEmailContact{
		Email:            "alice@trusted.example",
		DisplayName:      "Alice",
		Enabled:          true,
		Capabilities:     []string{store.CapabilityScheduleMeeting, store.CapabilityIntakeRequest},
		MaxRepliesPerDay: 6,
	})

	deps := ReceptionistDeps{
		Store: st, Sealer: sealer, Provider: prov, Calendar: cal, Loc: loc,
		Now: func() time.Time { return time.Date(2026, 12, 1, 9, 0, 0, 0, loc) },
	}
	return st, prov, deps, user, contact, acct
}

func TestCalendarFreeBusyStripsPrivateDetails(t *testing.T) {
	loc, _ := time.LoadLocation("Europe/Zurich")
	cal := &fakeCalendar{
		busy: []BusyWindow{
			{
				Start: time.Date(2026, 12, 2, 10, 0, 0, 0, loc),
				End:   time.Date(2026, 12, 2, 11, 30, 0, 0, loc),
			},
		},
	}
	_, _, deps, user, contact, acct := setupDelegationDeps(t, cal)
	reg := NewReceptionistRegistry(deps)

	ctx := WithReceptionistContext(identity.WithUser(context.Background(), user), ReceptionistContext{
		Contact: contact, AssistantAccount: acct, ThreadKey: "<t1@trusted.example>",
	})
	tl, err := reg.Lookup("calendar_free_busy")
	if err != nil {
		t.Fatalf("Lookup: %v", err)
	}
	res, err := tl.Execute(ctx, json.RawMessage(`{"start_date":"2026-12-02","end_date":"2026-12-02"}`))
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if !strings.Contains(res.Content, "Busy: 10:00-11:30") || !strings.Contains(res.Content, "Free: 08:00-10:00, 11:30-18:00") {
		t.Fatalf("unexpected free/busy output:\n%s", res.Content)
	}
}

func TestProposeTrustedMeetingB1ApprovalFlow(t *testing.T) {
	cal := &fakeCalendar{}
	st, prov, deps, user, contact, acct := setupDelegationDeps(t, cal)
	reg := NewReceptionistRegistry(deps)
	gate := approval.New(st, reg, time.Hour)

	ctx := WithReceptionistContext(identity.WithUser(context.Background(), user), ReceptionistContext{
		Contact: contact, AssistantAccount: acct, ThreadKey: "<t1@trusted.example>",
	})
	tl, _ := reg.Lookup("propose_trusted_meeting")
	args := json.RawMessage(`{
		"start":"2026-12-02T14:00:00+01:00",
		"end":"2026-12-02T15:00:00+01:00",
		"title":"Project Sync",
		"confirmation_note":"Confirmed for Dec 2 at 14:00.",
		"contact_email":"alice@trusted.example",
		"account":"nestor",
		"thread_key":"<t1@trusted.example>"
	}`)

	// Spoofed contact_email is rejected by PreviewFor.
	badArgs := json.RawMessage(`{
		"start":"2026-12-02T14:00:00+01:00",
		"end":"2026-12-02T15:00:00+01:00",
		"title":"Project Sync",
		"confirmation_note":"Hi",
		"contact_email":"attacker@evil.example",
		"account":"nestor",
		"thread_key":"<t1@trusted.example>"
	}`)
	if _, err := gate.Propose(ctx, user, tl, badArgs); !errors.Is(err, tools.ErrValidation) {
		t.Fatalf("spoofed contact_email err = %v, want ErrValidation", err)
	}

	action, err := gate.Propose(ctx, user, tl, args)
	if err != nil {
		t.Fatalf("Propose: %v", err)
	}
	if len(cal.created) != 0 || len(prov.SendCalls()) != 0 {
		t.Fatal("nothing should execute before Telegram approval")
	}

	// Owner approves in Telegram (no ReceptionistContext in Decide ctx).
	tgCtx := identity.WithUser(context.Background(), user)
	if _, err := gate.Decide(tgCtx, user, action.ID, approval.Approve); err != nil {
		t.Fatalf("Decide Approve: %v", err)
	}
	if len(cal.created) != 1 || cal.created[0].Title != "Project Sync" {
		t.Fatalf("expected 1 created event, got %+v", cal.created)
	}
	sends := prov.SendCalls()
	if len(sends) != 1 || sends[0].Req.Recipients[0] != "alice@trusted.example" {
		t.Fatalf("expected confirmation email to alice@trusted.example, got %+v", sends)
	}
}

func TestNestorReplyThreadRecipientLockedAndRateLimited(t *testing.T) {
	st, prov, deps, user, contact, acct := setupDelegationDeps(t, nil)
	reg := NewReceptionistRegistry(deps)
	tl, _ := reg.Lookup("nestor_reply_thread")

	// Schema must not expose any "to" parameter.
	if strings.Contains(string(tl.Schema()), `"to"`) {
		t.Fatal("nestor_reply_thread schema must not expose a 'to' field")
	}

	replySent := false
	ctx := WithReceptionistContext(identity.WithUser(context.Background(), user), ReceptionistContext{
		Contact: contact, AssistantAccount: acct, ThreadKey: "<t1@trusted.example>",
		MessageID: "<m1@trusted.example>", Subject: "Question", ReplySent: &replySent,
	})

	for i := range maxThreadReplies {
		if _, err := tl.Execute(ctx, json.RawMessage(`{"body":"Reply"}`)); err != nil {
			t.Fatalf("reply %d failed: %v", i, err)
		}
	}
	if !replySent {
		t.Error("expected ReplySent to be true")
	}
	if _, err := tl.Execute(ctx, json.RawMessage(`{"body":"Over cap"}`)); err == nil {
		t.Fatal("expected 6th reply in same thread to be blocked")
	}
	if len(prov.SendCalls()) != maxThreadReplies {
		t.Fatalf("sent = %d, want %d", len(prov.SendCalls()), maxThreadReplies)
	}
	_ = st
}

func TestIntakeAddRequestCreatesOwnerTask(t *testing.T) {
	st, _, deps, user, contact, acct := setupDelegationDeps(t, nil)
	reg := NewReceptionistRegistry(deps)
	tl, _ := reg.Lookup("intake_add_request")

	ctx := WithReceptionistContext(identity.WithUser(context.Background(), user), ReceptionistContext{
		Contact: contact, AssistantAccount: acct, ThreadKey: "<t9@trusted.example>", MessageID: "<m9@trusted.example>",
	})
	if _, err := tl.Execute(ctx, json.RawMessage(`{"summary":"Review contract draft"}`)); err != nil {
		t.Fatalf("Execute: %v", err)
	}
	tasks, err := st.ListOpenTrustedIntakeTasks(ctx, user, 5)
	if err != nil || len(tasks) != 1 || !strings.HasPrefix(tasks[0].Title, "[From Alice] Review contract draft") {
		t.Fatalf("tasks = %+v (%v)", tasks, err)
	}
}
