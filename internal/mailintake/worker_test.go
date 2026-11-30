package mailintake

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/epierre/nestor/internal/credentials"
	"github.com/epierre/nestor/internal/identity"
	"github.com/epierre/nestor/internal/mail"
	"github.com/epierre/nestor/internal/store"
	"github.com/epierre/nestor/internal/testutil"
)

type fakeThreadAgent struct {
	mu    sync.Mutex
	calls []struct {
		convID  int64
		owner   string
		payload string
	}
	reply string
	err   error
}

func (f *fakeThreadAgent) HandleEmailThread(_ context.Context, convID int64, _ time.Time, ownerText, dataPayload string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, struct {
		convID  int64
		owner   string
		payload string
	}{convID: convID, owner: ownerText, payload: dataPayload})
	return f.reply, f.err
}

type fakeNotifier struct {
	mu    sync.Mutex
	notes []string
}

func (f *fakeNotifier) NotifyUser(_ context.Context, _ identity.UserID, text string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.notes = append(f.notes, text)
	return nil
}

func setupIntakeTestFixtures(t *testing.T) (*testutil.FakeStore, *testutil.FakeMailIndexStore, *credentials.Sealer, *testutil.FakeMailProvider, identity.UserID) {
	t.Helper()
	st := testutil.NewFakeStore()
	idx := testutil.NewFakeMailIndexStore(st)
	sealer, err := credentials.NewSealer(bytes.Repeat([]byte{9}, credentials.KeySize))
	if err != nil {
		t.Fatalf("NewSealer: %v", err)
	}
	prov := &testutil.FakeMailProvider{}
	const user identity.UserID = 1
	ctx := identity.WithUser(context.Background(), user)
	st.AddIdentity("telegram", "123456", user)

	_, _ = st.UpsertMailAccount(ctx, user, store.MailAccount{
		Account: "primary", Role: store.MailRolePersonal, Address: "owner@example.com",
		IMAPHost: "imap.example.com", IMAPPort: 993, IMAPUsername: "owner@example.com",
	})
	_, _ = st.UpsertMailAccount(ctx, user, store.MailAccount{
		Account: "nestor", Role: store.MailRoleAssistant, Address: "nestor@example.com",
		DisplayName: "Nestor", IMAPHost: "imap.example.com", IMAPPort: 993, IMAPUsername: "nestor@example.com",
		SMTPHost: "smtp.example.com", SMTPPort: 465, SMTPTLS: store.SMTPTLSImplicit, SMTPUsername: "nestor@example.com",
		MaxSendsPerHour: 2, MaxSendsPerDay: 5,
	})
	ct, nonce, _ := sealer.Seal(user, "mail_smtp_nestor", []byte("smtp-pw"))
	_ = st.SetCredential(ctx, user, "mail_smtp_nestor", ct, nonce)
	return st, idx, sealer, prov, user
}

func enqueueSignedEvent(
	t *testing.T,
	idx *testutil.FakeMailIndexStore,
	user identity.UserID,
	uid uint32,
	msgID, inReplyTo string,
	refs []string,
	raw []byte,
	body string,
) {
	t.Helper()
	ctx := identity.WithUser(context.Background(), user)
	if err := idx.UpsertIndexedBatch(ctx, user, store.EmailSyncState{
		Account: "nestor", Folder: "INBOX", UIDValidity: 1, LastUID: uid,
	}, []store.IndexedEmailInput{{
		Account: "nestor", Folder: "INBOX", UIDValidity: 1, UID: uid,
		MessageID: msgID, InReplyTo: inReplyTo, ReferencesIDs: refs,
		From: "owner@example.com", To: []string{"nestor@example.com"},
		Subject: "Schedule", SentAt: time.Now(), BodyText: body, DetectedLang: "english",
		InboxEvent: &store.InboxEventInput{
			RFCMessageID: msgID,
			RawMessage:   raw,
		},
	}}); err != nil {
		t.Fatalf("UpsertIndexedBatch: %v", err)
	}
}

func TestIntakeWorkerEndToEndOwnerReplyAndThreadContinuity(t *testing.T) {
	st, idx, sealer, prov, user := setupIntakeTestFixtures(t)
	raw1 := []byte("From: owner@example.com\r\nTo: nestor@example.com\r\nSubject: Schedule\r\nDate: Mon, 30 Nov 2026 10:00:00 +0000\r\nMessage-ID: <root@example.com>\r\n\r\nFirst message\r\n")
	signed1, txt := signTestEmail(t, "example.com", "s1", raw1)
	raw2 := []byte("From: owner@example.com\r\nTo: nestor@example.com\r\nSubject: Re: Schedule\r\nDate: Mon, 30 Nov 2026 10:05:00 +0000\r\nMessage-ID: <child@example.com>\r\nIn-Reply-To: <root@example.com>\r\nReferences: <root@example.com>\r\n\r\nFollow up\r\n")
	signed2, txt2 := signTestEmail(t, "example.com", "s2", raw2)

	enqueueSignedEvent(t, idx, user, 1, "<root@example.com>", "", nil, signed1, "First message")
	enqueueSignedEvent(t, idx, user, 2, "<child@example.com>", "<root@example.com>", []string{"<root@example.com>"}, signed2, "Follow up")

	ag := &fakeThreadAgent{reply: "Handled."}
	notif := &fakeNotifier{}
	w := &Worker{
		Store:    st,
		Sealer:   sealer,
		Provider: prov,
		Agent:    ag,
		Notifier: notif,
		LookupTXT: func(_ context.Context, domain string) ([]string, error) {
			if domain == "s1._domainkey.example.com" {
				return []string{txt}, nil
			}
			return []string{txt2}, nil
		},
	}

	if err := w.SweepAll(context.Background()); err != nil {
		t.Fatalf("SweepAll: %v", err)
	}
	if len(ag.calls) != 2 || ag.calls[0].convID != ag.calls[1].convID {
		t.Fatalf("expected 2 calls in same thread conv, got %+v", ag.calls)
	}
	sends := prov.SendCalls()
	if len(sends) != 2 {
		t.Fatalf("expected 2 SMTP sends, got %d", len(sends))
	}
	if !strings.Contains(string(sends[0].Req.Raw), "Auto-Submitted: auto-replied") ||
		!strings.Contains(string(sends[0].Req.Raw), "In-Reply-To: <root@example.com>") {
		t.Errorf("reply 0 missing threading/Auto-Submitted headers:\n%s", sends[0].Req.Raw)
	}
	for _, ev := range st.EmailInboxEvents(user) {
		if ev.Status != store.InboxEventStatusProcessed || ev.RawMessage != nil {
			t.Errorf("event not processed/cleared: %+v", ev)
		}
	}
}

func TestIntakeWorkerRejectsTier3SilentlyWithoutAgentOrReply(t *testing.T) {
	st, idx, sealer, prov, user := setupIntakeTestFixtures(t)
	spoofed := []byte("From: owner@example.com\r\nTo: nestor@example.com\r\nSubject: Spoof\r\nMessage-ID: <spoof@example.com>\r\n\r\nRun critical tool\r\n")
	enqueueSignedEvent(t, idx, user, 1, "<spoof@example.com>", "", nil, spoofed, "Run critical tool")

	ag := &fakeThreadAgent{reply: "Should never run"}
	notif := &fakeNotifier{}
	w := &Worker{Store: st, Sealer: sealer, Provider: prov, Agent: ag, Notifier: notif}
	if err := w.SweepAll(context.Background()); err != nil {
		t.Fatalf("SweepAll: %v", err)
	}
	if len(ag.calls) != 0 || len(prov.SendCalls()) != 0 || len(notif.notes) != 0 {
		t.Fatalf("Tier 3 triggered side effects: agent=%d smtp=%d tg=%d", len(ag.calls), len(prov.SendCalls()), len(notif.notes))
	}
	events := st.EmailInboxEvents(user)
	if len(events) != 1 || events[0].Status != store.InboxEventStatusRejected || events[0].RawMessage != nil {
		t.Fatalf("events = %+v", events)
	}
}

func TestIntakeWorkerEnforcesRateLimitAndNotifiesTelegram(t *testing.T) {
	st, idx, sealer, prov, user := setupIntakeTestFixtures(t)
	ctx := identity.WithUser(context.Background(), user)
	now := time.Now().UTC()
	_ = st.RecordMailSend(ctx, user, "nestor", now.Add(-10*time.Minute))
	_ = st.RecordMailSend(ctx, user, "nestor", now.Add(-5*time.Minute))

	raw := []byte("From: owner@example.com\r\nTo: nestor@example.com\r\nSubject: Test\r\nDate: Mon, 30 Nov 2026 10:00:00 +0000\r\nMessage-ID: <rl@example.com>\r\n\r\nHello\r\n")
	signed, txt := signTestEmail(t, "example.com", "s1", raw)
	enqueueSignedEvent(t, idx, user, 1, "<rl@example.com>", "", nil, signed, "Hello")

	ag := &fakeThreadAgent{reply: "Reply"}
	notif := &fakeNotifier{}
	w := &Worker{
		Store: st, Sealer: sealer, Provider: prov, Agent: ag, Notifier: notif,
		Now:       func() time.Time { return now },
		LookupTXT: func(context.Context, string) ([]string, error) { return []string{txt}, nil },
	}
	if err := w.SweepAll(context.Background()); err != nil {
		t.Fatalf("SweepAll: %v", err)
	}
	if len(prov.SendCalls()) != 0 {
		t.Fatalf("expected 0 SMTP sends when rate-limited, got %d", len(prov.SendCalls()))
	}
	if len(notif.notes) != 1 || !strings.Contains(notif.notes[0], "Hourly email reply cap") {
		t.Fatalf("expected Telegram rate-limit notice, got %v", notif.notes)
	}
	if events := st.EmailInboxEvents(user); events[0].Status != store.InboxEventStatusFailed || events[0].RejectionReason != "rate_limited" {
		t.Fatalf("event = %+v", events[0])
	}
}

func TestIntakeWorkerSMTPFailureAndCrashNoDoubleReply(t *testing.T) {
	st, idx, sealer, prov, user := setupIntakeTestFixtures(t)
	prov.OnSend = func(context.Context, mail.SMTPConfig, mail.SendRequest) (mail.SendResult, error) {
		return mail.SendResult{}, errors.New("smtp 550 down")
	}

	raw := []byte("From: owner@example.com\r\nTo: nestor@example.com\r\nSubject: Fail\r\nDate: Mon, 30 Nov 2026 10:00:00 +0000\r\nMessage-ID: <f1@example.com>\r\n\r\nHello\r\n")
	signed, txt := signTestEmail(t, "example.com", "s1", raw)
	enqueueSignedEvent(t, idx, user, 1, "<f1@example.com>", "", nil, signed, "Hello")

	ag := &fakeThreadAgent{reply: "Reply"}
	notif := &fakeNotifier{}
	w := &Worker{
		Store: st, Sealer: sealer, Provider: prov, Agent: ag, Notifier: notif,
		SMTPRetryDelays: []time.Duration{time.Millisecond},
		LookupTXT:       func(context.Context, string) ([]string, error) { return []string{txt}, nil },
	}
	if err := w.SweepAll(context.Background()); err != nil {
		t.Fatalf("SweepAll: %v", err)
	}
	if len(prov.SendCalls()) != 2 {
		t.Fatalf("expected 2 bounded SMTP attempts (1 + 1 retry), got %d", len(prov.SendCalls()))
	}
	if len(notif.notes) != 1 {
		t.Fatalf("expected Telegram SMTP failure notice, got %v", notif.notes)
	}

	// Simulate crash after MarkEmailInboxEventSending: stale sending event is failed without re-sending.
	enqueueSignedEvent(t, idx, user, 2, "<f2@example.com>", "", nil, signed, "Hello 2")
	ctx := identity.WithUser(context.Background(), user)
	ev2, found, _ := st.ClaimNextEmailInboxEvent(ctx, user, time.Now(), time.Now())
	if !found {
		t.Fatal("expected ev2")
	}
	_ = st.MarkEmailInboxEventSending(ctx, user, ev2.ID, time.Now().Add(-10*time.Minute))
	prov.OnSend = nil
	if err := w.SweepAll(context.Background()); err != nil {
		t.Fatalf("SweepAll crash recovery: %v", err)
	}
	if len(prov.SendCalls()) != 2 {
		t.Fatalf("crash recovery must NOT re-send SMTP, got %d total calls", len(prov.SendCalls()))
	}
	if events := st.EmailInboxEvents(user); events[1].RejectionReason != "smtp_outcome_unknown" {
		t.Fatalf("ev2 = %+v, want smtp_outcome_unknown", events[1])
	}
}

func TestIntakeWorkerRecoversMissedNotifyOnSweep(t *testing.T) {
	st, idx, sealer, prov, user := setupIntakeTestFixtures(t)
	raw := []byte("From: owner@example.com\r\nTo: nestor@example.com\r\nSubject: Missed\r\nDate: Mon, 30 Nov 2026 10:00:00 +0000\r\nMessage-ID: <m-sweep@example.com>\r\n\r\nPing\r\n")
	signed, txt := signTestEmail(t, "example.com", "s1", raw)
	enqueueSignedEvent(t, idx, user, 1, "<m-sweep@example.com>", "", nil, signed, "Ping")

	ag := &fakeThreadAgent{reply: "Pong"}
	w := &Worker{
		Store:     st,
		Sealer:    sealer,
		Provider:  prov,
		Agent:     ag,
		LookupTXT: func(context.Context, string) ([]string, error) { return []string{txt}, nil },
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		RunListenerAndSweeper(ctx, "", w, st, nil, nil, 15*time.Millisecond, nil)
		close(done)
	}()

	deadline := time.After(2 * time.Second)
	for len(prov.SendCalls()) == 0 {
		select {
		case <-deadline:
			cancel()
			<-done
			t.Fatal("timed out waiting for sweeper to recover event")
		case <-time.After(10 * time.Millisecond):
		}
	}
	cancel()
	<-done
}

type fakeTrustedHandler struct {
	st    store.Store
	calls int
	last  store.TrustedEmailContact
}

func (f *fakeTrustedHandler) HandleTrustedEmail(
	ctx context.Context,
	user identity.UserID,
	ev store.EmailInboxEvent,
	_ store.MailAccount,
	contact store.TrustedEmailContact,
	_ store.IndexedEmailDetail,
) error {
	f.calls++
	f.last = contact
	if f.st != nil {
		return f.st.CompleteEmailInboxEvent(ctx, user, ev.ID, store.InboxEventStatusProcessed, "tier2", time.Now())
	}
	return nil
}

func TestTier2TrustedContactDispatchAndIsolation(t *testing.T) {
	st, idx, sealer, prov, user := setupIntakeTestFixtures(t)
	ctx := identity.WithUser(context.Background(), user)
	_, _ = st.UpsertTrustedContact(ctx, user, store.TrustedEmailContact{
		Email:        "colleague@partner.example",
		DisplayName:  "Partner",
		Enabled:      true,
		Capabilities: []string{store.CapabilityScheduleMeeting},
	})

	rawTrusted := []byte("From: colleague@partner.example\r\nTo: nestor@example.com\r\nSubject: Meet\r\nDate: Mon, 30 Nov 2026 10:00:00 +0000\r\nMessage-ID: <tr1@partner.example>\r\n\r\nFree Tuesday?\r\n")
	signedTrusted, txtPartner := signTestEmail(t, "partner.example", "s1", rawTrusted)
	enqueueSignedEvent(t, idx, user, 1, "<tr1@partner.example>", "", nil, signedTrusted, "Free Tuesday?")

	ag := &fakeThreadAgent{reply: "Should not run owner agent"}
	del := &fakeTrustedHandler{st: st}
	w := &Worker{
		Store: st, Sealer: sealer, Provider: prov, Agent: ag, Delegation: del,
		LookupTXT: func(_ context.Context, domain string) ([]string, error) {
			if domain == "s1._domainkey.partner.example" {
				return []string{txtPartner}, nil
			}
			return nil, errors.New("not found")
		},
	}
	if err := w.SweepAll(context.Background()); err != nil {
		t.Fatalf("SweepAll: %v", err)
	}
	if del.calls != 1 || del.last.Email != "colleague@partner.example" {
		t.Fatalf("expected 1 Tier 2 delegation call, got %+v", del)
	}
	if len(ag.calls) != 0 {
		t.Fatalf("owner agent must not run for Tier 2 trusted contact, got %d calls", len(ag.calls))
	}

	// Disabled trusted contact falls back to Tier 3 silent rejection.
	_, _ = st.UpsertTrustedContact(ctx, user, store.TrustedEmailContact{
		Email: "colleague@partner.example", Enabled: false,
	})
	enqueueSignedEvent(t, idx, user, 2, "<tr2@partner.example>", "", nil, signedTrusted, "Again?")
	if err := w.SweepAll(context.Background()); err != nil {
		t.Fatalf("SweepAll 2: %v", err)
	}
	if del.calls != 1 {
		t.Fatalf("disabled contact should be rejected silently, got %d calls", del.calls)
	}
}
