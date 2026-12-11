package mail_test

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

func testSealer(t *testing.T) *credentials.Sealer {
	t.Helper()
	s, err := credentials.NewSealer(bytes.Repeat([]byte{9}, credentials.KeySize))
	if err != nil {
		t.Fatalf("NewSealer: %v", err)
	}
	return s
}

func seedCredential(t *testing.T, st *testutil.FakeStore, sealer *credentials.Sealer, user identity.UserID, key, secret string) {
	t.Helper()
	ctx := identity.WithUser(context.Background(), user)
	ct, nonce, err := sealer.Seal(user, key, []byte(secret))
	if err != nil {
		t.Fatalf("Seal: %v", err)
	}
	if err := st.SetCredential(ctx, user, key, ct, nonce); err != nil {
		t.Fatalf("SetCredential: %v", err)
	}
}

func seedAccount(t *testing.T, st *testutil.FakeStore, user identity.UserID, acct store.MailAccount) store.MailAccount {
	t.Helper()
	ctx := identity.WithUser(context.Background(), user)
	got, err := st.UpsertMailAccount(ctx, user, acct)
	if err != nil {
		t.Fatalf("UpsertMailAccount: %v", err)
	}
	return got
}

func registerMailTools(t *testing.T, st mail.Store, sealer *credentials.Sealer, prov mail.Provider, now func() time.Time) *tools.Registry {
	t.Helper()
	reg := tools.NewRegistry()
	for _, tl := range mail.Tools(st, sealer, prov, time.UTC, now) {
		if err := reg.Register(tl); err != nil {
			t.Fatalf("Register %s: %v", tl.Name(), err)
		}
	}
	return reg
}

func toolNames(defs []modelToolName) []string {
	var out []string
	for _, d := range defs {
		out = append(out, d.Name)
	}
	return out
}

type modelToolName = struct {
	Name string
}

func enabledToolNames(ctx context.Context, reg *tools.Registry, user identity.UserID) map[string]bool {
	out := make(map[string]bool)
	for _, d := range reg.ToolsFor(ctx, user) {
		out[d.Name] = true
	}
	return out
}

func TestMailToolsScopingAndIsolation(t *testing.T) {
	st := testutil.NewFakeStore()
	sealer := testSealer(t)
	prov := &testutil.FakeMailProvider{}
	const alice = identity.UserID(1)
	const bob = identity.UserID(2)
	const carol = identity.UserID(3)

	// Nil sealer disables all mail tools.
	regNoSealer := registerMailTools(t, st, nil, prov, time.Now)
	if got := enabledToolNames(identity.WithUser(context.Background(), alice), regNoSealer, alice); len(got) != 0 {
		t.Errorf("nil sealer enabled tools: %v", got)
	}

	// Alice has personal account with IMAP only; Bob has assistant-only account with IMAP+SMTP; Carol has nothing.
	seedAccount(t, st, alice, store.MailAccount{
		Account:      "primary",
		Role:         store.MailRolePersonal,
		Address:      "alice@example.com",
		IMAPHost:     "imap.migadu.com",
		IMAPPort:     993,
		IMAPUsername: "alice+imap@example.com",
	})
	seedCredential(t, st, sealer, alice, mail.IMAPCredentialKey("primary"), "alice-imap-pw")

	seedAccount(t, st, bob, store.MailAccount{
		Account:      "nestor",
		Role:         store.MailRoleAssistant,
		Address:      "nestor@example.com",
		IMAPHost:     "imap.migadu.com",
		IMAPPort:     993,
		IMAPUsername: "nestor@example.com",
		SMTPHost:     "smtp.migadu.com",
		SMTPPort:     465,
		SMTPTLS:      store.SMTPTLSImplicit,
		SMTPUsername: "nestor@example.com",
	})
	seedCredential(t, st, sealer, bob, mail.IMAPCredentialKey("nestor"), "bob-imap-pw")
	seedCredential(t, st, sealer, bob, mail.SMTPCredentialKey("nestor"), "bob-smtp-pw")

	reg := registerMailTools(t, st, sealer, prov, time.Now)

	aliceTools := enabledToolNames(identity.WithUser(context.Background(), alice), reg, alice)
	for _, want := range []string{"mail_list_accounts", "mail_list", "mail_read", "mail_search", "mail_read_attachment", "mail_update_labels", "mail_create_draft"} {
		if !aliceTools[want] {
			t.Errorf("Alice missing %s", want)
		}
	}
	if aliceTools["mail_send"] {
		t.Error("Alice has mail_send enabled without SMTP credential")
	}

	bobTools := enabledToolNames(identity.WithUser(context.Background(), bob), reg, bob)
	for _, want := range []string{"mail_list_accounts", "mail_list", "mail_read", "mail_search", "mail_read_attachment", "mail_update_labels", "mail_create_draft"} {
		if !bobTools[want] {
			t.Errorf("Bob missing %s", want)
		}
	}
	if bobTools["mail_send"] {
		t.Error("Bob has mail_send enabled with assistant-only account")
	}

	carolTools := enabledToolNames(identity.WithUser(context.Background(), carol), reg, carol)
	if len(carolTools) != 0 {
		t.Errorf("Carol has mail tools enabled: %v", carolTools)
	}
}

func TestMailListAccountsAndCapabilities(t *testing.T) {
	st := testutil.NewFakeStore()
	sealer := testSealer(t)
	prov := &testutil.FakeMailProvider{}
	const alice = identity.UserID(1)
	const bob = identity.UserID(2)

	seedAccount(t, st, alice, store.MailAccount{
		Account:      "primary",
		Role:         store.MailRolePersonal,
		Address:      "alice@example.com",
		DisplayName:  "Alice",
		IMAPHost:     "imap.secret-host.internal",
		IMAPPort:     993,
		IMAPUsername: "alice-imap-user",
		SMTPHost:     "smtp.secret-host.internal",
		SMTPPort:     465,
		SMTPTLS:      store.SMTPTLSImplicit,
		SMTPUsername: "alice-smtp-user",
	})
	seedCredential(t, st, sealer, alice, mail.IMAPCredentialKey("primary"), "super-secret-imap")
	seedCredential(t, st, sealer, alice, mail.SMTPCredentialKey("primary"), "super-secret-smtp")

	seedAccount(t, st, alice, store.MailAccount{
		Account:      "nestor",
		Role:         store.MailRoleAssistant,
		Address:      "nestor@example.com",
		IMAPHost:     "imap.secret-host.internal",
		IMAPPort:     993,
		IMAPUsername: "nestor-imap-user",
		SMTPHost:     "smtp.secret-host.internal",
		SMTPPort:     465,
		SMTPTLS:      store.SMTPTLSImplicit,
		SMTPUsername: "nestor-smtp-user",
	})
	seedCredential(t, st, sealer, alice, mail.IMAPCredentialKey("nestor"), "nestor-secret-imap")
	seedCredential(t, st, sealer, alice, mail.SMTPCredentialKey("nestor"), "nestor-secret-smtp")

	seedAccount(t, st, bob, store.MailAccount{
		Account:      "other",
		Role:         store.MailRolePersonal,
		Address:      "bob@other.example",
		IMAPHost:     "imap.other.example",
		IMAPPort:     993,
		IMAPUsername: "bob-user",
	})
	seedCredential(t, st, sealer, bob, mail.IMAPCredentialKey("other"), "bob-secret")

	reg := registerMailTools(t, st, sealer, prov, time.Now)
	tl, err := reg.Lookup("mail_list_accounts")
	if err != nil {
		t.Fatalf("Lookup mail_list_accounts: %v", err)
	}
	res, err := tl.Execute(identity.WithUser(context.Background(), alice), json.RawMessage(`{}`))
	if err != nil {
		t.Fatalf("Execute mail_list_accounts: %v", err)
	}
	for _, want := range []string{
		"primary", "role: personal", "alice@example.com", "can_read: true", "can_send: true",
		"nestor", "role: assistant", "nestor@example.com", "can_send: false",
	} {
		if !strings.Contains(res.Content, want) {
			t.Errorf("output missing %q in:\n%s", want, res.Content)
		}
	}
	for _, secret := range []string{
		"super-secret-imap", "super-secret-smtp", "nestor-secret",
		"imap.secret-host.internal", "smtp.secret-host.internal",
		"alice-imap-user", "alice-smtp-user", "bob@other.example", "other",
	} {
		if strings.Contains(res.Content, secret) {
			t.Errorf("output leaked %q in:\n%s", secret, res.Content)
		}
	}
}

func TestMailListAndReadTruncation(t *testing.T) {
	st := testutil.NewFakeStore()
	sealer := testSealer(t)
	const alice = identity.UserID(1)

	seedAccount(t, st, alice, store.MailAccount{
		Account:      "primary",
		Role:         store.MailRolePersonal,
		Address:      "alice@example.com",
		IMAPHost:     "imap.migadu.com",
		IMAPPort:     993,
		IMAPUsername: "alice+imap@example.com",
	})
	seedCredential(t, st, sealer, alice, mail.IMAPCredentialKey("primary"), "pw1")

	seedAccount(t, st, alice, store.MailAccount{
		Account:      "work",
		Role:         store.MailRolePersonal,
		Address:      "alice@work.example",
		IMAPHost:     "imap.migadu.com",
		IMAPPort:     993,
		IMAPUsername: "alice+work@work.example",
	})
	seedCredential(t, st, sealer, alice, mail.IMAPCredentialKey("work"), "pw2")

	prov := &testutil.FakeMailProvider{
		OnList: func(_ context.Context, _ mail.IMAPConfig, _ mail.ListRequest) ([]mail.MessageSummary, error) {
			return []mail.MessageSummary{{
				UID:            7,
				Date:           time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC),
				From:           "Bob <bob@example.com>",
				Subject:        "Invoice\u202e",
				Unread:         true,
				HasAttachments: true,
				Keywords:       []string{"receipt"},
			}}, nil
		},
		OnRead: func(_ context.Context, _ mail.IMAPConfig, _ mail.ReadRequest) (mail.MessageDetail, error) {
			return mail.MessageDetail{
				UID:        7,
				Date:       time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC),
				From:       "Bob <bob@example.com>",
				To:         []string{"alice@example.com"},
				Subject:    "Big report",
				MessageID:  "<m7@example.com>",
				InReplyTo:  "<m6@example.com>",
				References: []string{"<m5@example.com>", "<m6@example.com>"},
				Keywords:   []string{"receipt"},
				Body:       strings.Repeat("é", 20000),
				Attachments: []mail.AttachmentMeta{{
					PartID:    "2",
					Filename:  "invoice.pdf",
					MIMEType:  "application/pdf",
					SizeBytes: 12345,
				}},
			}, nil
		},
	}

	reg := registerMailTools(t, st, sealer, prov, time.Now)
	ctx := identity.WithUser(context.Background(), alice)

	// Omitting account when user has 2 personal accounts returns ErrValidation listing slugs.
	listTool, _ := reg.Lookup("mail_list")
	if _, err := listTool.Execute(ctx, json.RawMessage(`{}`)); !errors.Is(err, tools.ErrValidation) || !strings.Contains(err.Error(), "primary") || !strings.Contains(err.Error(), "work") {
		t.Errorf("ambiguous account err = %v", err)
	}
	if len(prov.ListCalls()) != 0 {
		t.Error("provider called despite ambiguous account")
	}

	// Explicit account lists sanitized summaries.
	listRes, err := listTool.Execute(ctx, json.RawMessage(`{"account":"primary","unread_only":true}`))
	if err != nil {
		t.Fatalf("mail_list: %v", err)
	}
	if strings.Contains(listRes.Content, "\u202e") || !strings.Contains(listRes.Content, "receipt") {
		t.Errorf("unexpected mail_list output: %s", listRes.Content)
	}

	// mail_read truncates cleanly to <= 32 KiB and includes attachment metadata only.
	readTool, _ := reg.Lookup("mail_read")
	readRes, err := readTool.Execute(ctx, json.RawMessage(`{"account":"primary","uid":7}`))
	if err != nil {
		t.Fatalf("mail_read: %v", err)
	}
	if !readRes.Truncated || len(readRes.Content) > mail.MaxOutputBytes {
		t.Errorf("Truncated=%v len=%d", readRes.Truncated, len(readRes.Content))
	}
	if !strings.Contains(readRes.Content, "invoice.pdf") || !strings.Contains(readRes.Content, "application/pdf") {
		t.Errorf("missing attachment metadata in:\n%s", readRes.Content[:min(500, len(readRes.Content))])
	}
}

func TestMailUpdateLabelsValidation(t *testing.T) {
	st := testutil.NewFakeStore()
	sealer := testSealer(t)
	prov := &testutil.FakeMailProvider{}
	const alice = identity.UserID(1)

	seedAccount(t, st, alice, store.MailAccount{
		Account:      "primary",
		Role:         store.MailRolePersonal,
		Address:      "alice@example.com",
		IMAPHost:     "imap.migadu.com",
		IMAPPort:     993,
		IMAPUsername: "alice+imap@example.com",
	})
	seedCredential(t, st, sealer, alice, mail.IMAPCredentialKey("primary"), "pw1")

	reg := registerMailTools(t, st, sealer, prov, time.Now)
	tl, _ := reg.Lookup("mail_update_labels")
	if tl.Risk() != tools.RiskReversible {
		t.Errorf("mail_update_labels Risk = %s, want reversible", tl.Risk())
	}

	ctx := identity.WithUser(context.Background(), alice)
	for _, badArgs := range []string{
		`{"uid":42,"add":["\\Deleted"]}`,
		`{"uid":42,"add":["Tax"]}`,
		`{"uid":42,"add":["tax 2026"]}`,
		`{"uid":42,"add":["receipt"],"remove":["receipt"]}`,
		`{"uid":42}`,
	} {
		if _, err := tl.Execute(ctx, json.RawMessage(badArgs)); !errors.Is(err, tools.ErrValidation) {
			t.Errorf("args %s err = %v, want ErrValidation", badArgs, err)
		}
	}
	if len(prov.LabelCalls()) != 0 {
		t.Fatalf("provider called %d times on invalid labels", len(prov.LabelCalls()))
	}

	res, err := tl.Execute(ctx, json.RawMessage(`{"uid":42,"add":["receipt","tax-2026"],"remove":["waiting"]}`))
	if err != nil {
		t.Fatalf("valid mail_update_labels: %v", err)
	}
	if !strings.Contains(res.Content, "receipt") || !strings.Contains(res.Content, "tax-2026") {
		t.Errorf("unexpected output: %s", res.Content)
	}
}

func TestMailCreateDraftThreading(t *testing.T) {
	st := testutil.NewFakeStore()
	sealer := testSealer(t)
	prov := &testutil.FakeMailProvider{}
	const alice = identity.UserID(1)

	seedAccount(t, st, alice, store.MailAccount{
		Account:      "primary",
		Role:         store.MailRolePersonal,
		Address:      "alice@example.com",
		DisplayName:  "Alice",
		IMAPHost:     "imap.migadu.com",
		IMAPPort:     993,
		IMAPUsername: "alice+imap@example.com",
	})
	seedCredential(t, st, sealer, alice, mail.IMAPCredentialKey("primary"), "pw1")

	reg := registerMailTools(t, st, sealer, prov, time.Now)
	tl, _ := reg.Lookup("mail_create_draft")
	if tl.Risk() != tools.RiskReversible {
		t.Errorf("mail_create_draft Risk = %s, want reversible", tl.Risk())
	}

	ctx := identity.WithUser(context.Background(), alice)
	if _, err := tl.Execute(ctx, json.RawMessage(`{"to":["bob@example.com"],"subject":"Hi\nBcc: evil@example.com","body":"hi"}`)); !errors.Is(err, tools.ErrValidation) {
		t.Errorf("header injection err = %v, want ErrValidation", err)
	}

	res, err := tl.Execute(ctx, json.RawMessage(`{"to":["bob@example.com"],"subject":"Re: Hello","body":"Draft reply","in_reply_to":"<m2@example.com>","references":["<m1@example.com>"]}`))
	if err != nil {
		t.Fatalf("mail_create_draft: %v", err)
	}
	if !strings.Contains(res.Content, "Drafts") {
		t.Errorf("draft output = %q", res.Content)
	}
	if len(prov.DraftCalls()) != 1 {
		t.Fatalf("DraftCalls = %d, want 1", len(prov.DraftCalls()))
	}
	raw := string(prov.DraftCalls()[0].Req.Raw)
	if !strings.Contains(raw, "In-Reply-To: <m2@example.com>") || !strings.Contains(raw, "References: <m1@example.com> <m2@example.com>") {
		t.Errorf("draft missing threading headers:\n%s", raw)
	}

	// Missing Drafts folder error surfaces cleanly.
	prov.OnDraft = func(context.Context, mail.IMAPConfig, mail.AppendDraftRequest) (mail.AppendDraftResult, error) {
		return mail.AppendDraftResult{}, mail.ErrDraftsFolderNotFound
	}
	if _, err := tl.Execute(ctx, json.RawMessage(`{"to":["bob@example.com"],"subject":"Test","body":"Body"}`)); !errors.Is(err, mail.ErrDraftsFolderNotFound) {
		t.Errorf("missing Drafts err = %v, want ErrDraftsFolderNotFound", err)
	}
}

func TestMailSendApprovalPreviewAndRateLimit(t *testing.T) {
	st := testutil.NewFakeStore()
	sealer := testSealer(t)
	prov := &testutil.FakeMailProvider{}
	const alice = identity.UserID(1)

	seedAccount(t, st, alice, store.MailAccount{
		Account:         "primary",
		Role:            store.MailRolePersonal,
		Address:         "alice@example.com",
		DisplayName:     "Alice",
		IMAPHost:        "imap.migadu.com",
		IMAPPort:        993,
		IMAPUsername:    "alice+imap@example.com",
		SMTPHost:        "smtp.migadu.com",
		SMTPPort:        465,
		SMTPTLS:         store.SMTPTLSImplicit,
		SMTPUsername:    "alice@example.com",
		MaxSendsPerHour: 2,
		MaxSendsPerDay:  2,
	})
	seedCredential(t, st, sealer, alice, mail.SMTPCredentialKey("primary"), "smtp-secret-1")

	seedAccount(t, st, alice, store.MailAccount{
		Account:         "work",
		Role:            store.MailRolePersonal,
		Address:         "alice@work.example",
		IMAPHost:        "imap.migadu.com",
		IMAPPort:        993,
		IMAPUsername:    "alice+work@work.example",
		SMTPHost:        "smtp.migadu.com",
		SMTPPort:        465,
		SMTPTLS:         store.SMTPTLSImplicit,
		SMTPUsername:    "alice@work.example",
		MaxSendsPerHour: 2,
		MaxSendsPerDay:  2,
	})
	seedCredential(t, st, sealer, alice, mail.SMTPCredentialKey("work"), "smtp-secret-2")

	seedAccount(t, st, alice, store.MailAccount{
		Account:      "nestor",
		Role:         store.MailRoleAssistant,
		Address:      "nestor@example.com",
		IMAPHost:     "imap.migadu.com",
		IMAPPort:     993,
		IMAPUsername: "nestor@example.com",
		SMTPHost:     "smtp.migadu.com",
		SMTPPort:     465,
		SMTPTLS:      store.SMTPTLSImplicit,
		SMTPUsername: "nestor@example.com",
	})
	seedCredential(t, st, sealer, alice, mail.SMTPCredentialKey("nestor"), "smtp-secret-nestor")

	now := time.Date(2026, 11, 30, 15, 0, 0, 0, time.UTC)
	reg := registerMailTools(t, st, sealer, prov, func() time.Time { return now })
	gate := approval.New(st, reg, time.Hour)
	sendTool, _ := reg.Lookup("mail_send")
	if sendTool.Risk() != tools.RiskCritical {
		t.Fatalf("mail_send Risk = %s, want critical", sendTool.Risk())
	}

	ctx := identity.WithUser(context.Background(), alice)

	// Assistant account is rejected during proposal preview with tools.ErrValidation.
	if _, err := gate.Propose(ctx, alice, sendTool, json.RawMessage(`{"account":"nestor","to":["bob@example.com"],"subject":"Hi","body":"Hello"}`)); !errors.Is(err, tools.ErrValidation) {
		t.Errorf("assistant account propose err = %v, want ErrValidation", err)
	}

	// Valid proposal builds preview and does not send yet.
	action1, err := gate.Propose(ctx, alice, sendTool, json.RawMessage(`{"account":"primary","to":["bob@example.com"],"cc":["carol@example.com"],"subject":"Hello","body":"First body","in_reply_to":"<prev@example.com>"}`))
	if err != nil {
		t.Fatalf("Propose valid: %v", err)
	}
	for _, want := range []string{"From: Alice <alice@example.com>", "To: bob@example.com", "Cc: carol@example.com", "Subject: Hello", "In-Reply-To: <prev@example.com>", "First body"} {
		if !strings.Contains(action1.Preview, want) {
			t.Errorf("preview missing %q in:\n%s", want, action1.Preview)
		}
	}
	if len(prov.SendCalls()) != 0 {
		t.Fatal("SMTP called during Propose")
	}

	// Oversized preview (>3900 UTF-16 units) is rejected without superseding action1.
	oversizedArgs, _ := json.Marshal(map[string]any{
		"account": "primary",
		"to":      []string{"bob@example.com"},
		"subject": "Too long",
		"body":    strings.Repeat("a", 3900),
	})
	if _, err := gate.Propose(ctx, alice, sendTool, oversizedArgs); !errors.Is(err, approval.ErrPreviewTooLong) {
		t.Errorf("oversized Propose err = %v, want ErrPreviewTooLong", err)
	}
	stillProposed, err := st.GetPendingAction(ctx, alice, action1.ID)
	if err != nil || stillProposed.State != store.PendingProposed {
		t.Errorf("action1 state = (%+v, %v), want proposed", stillProposed, err)
	}

	// Approving action1 executes SMTP once and logs send.
	decided1, err := gate.Decide(ctx, alice, action1.ID, approval.Approve)
	if err != nil || decided1.State != store.PendingExecuted {
		t.Fatalf("Decide action1 = (%+v, %v)", decided1, err)
	}
	if len(prov.SendCalls()) != 1 {
		t.Fatalf("SendCalls = %d, want 1", len(prov.SendCalls()))
	}

	// Second send on primary succeeds (count hits 2 == max 2).
	action2, err := gate.Propose(ctx, alice, sendTool, json.RawMessage(`{"account":"primary","to":["bob@example.com"],"subject":"Second","body":"Second body"}`))
	if err != nil {
		t.Fatalf("Propose action2: %v", err)
	}
	decided2, err := gate.Decide(ctx, alice, action2.ID, approval.Approve)
	if err != nil || decided2.State != store.PendingExecuted {
		t.Fatalf("Decide action2 = (%+v, %v)", decided2, err)
	}

	// Third send on primary is blocked by per-account rate limit before dialing SMTP.
	action3, err := gate.Propose(ctx, alice, sendTool, json.RawMessage(`{"account":"primary","to":["bob@example.com"],"subject":"Third","body":"Third body"}`))
	if err != nil {
		t.Fatalf("Propose action3: %v", err)
	}
	decided3, err := gate.Decide(ctx, alice, action3.ID, approval.Approve)
	if err == nil || !strings.Contains(err.Error(), "hourly send limit") || decided3.State != store.PendingFailed {
		t.Fatalf("Decide action3 = (%+v, %v), want PendingFailed with hourly send limit error", decided3, err)
	}
	if len(prov.SendCalls()) != 2 {
		t.Fatalf("SendCalls after rate limit = %d, want 2", len(prov.SendCalls()))
	}

	// Exhausting primary does NOT block "work" (independent per-account quota).
	actionWork, err := gate.Propose(ctx, alice, sendTool, json.RawMessage(`{"account":"work","to":["bob@example.com"],"subject":"Work","body":"Work body"}`))
	if err != nil {
		t.Fatalf("Propose actionWork: %v", err)
	}
	decidedWork, err := gate.Decide(ctx, alice, actionWork.ID, approval.Approve)
	if err != nil || decidedWork.State != store.PendingExecuted {
		t.Fatalf("Decide actionWork = (%+v, %v), want PendingExecuted", decidedWork, err)
	}
	if len(prov.SendCalls()) != 3 {
		t.Fatalf("SendCalls after work = %d, want 3", len(prov.SendCalls()))
	}

	// Advancing clock by 2 hours clears hourly window, but daily limit (2/day) still blocks primary.
	now = now.Add(2 * time.Hour)
	action4, err := gate.Propose(ctx, alice, sendTool, json.RawMessage(`{"account":"primary","to":["bob@example.com"],"subject":"Fourth","body":"Fourth body"}`))
	if err != nil {
		t.Fatalf("Propose action4: %v", err)
	}
	decided4, err := gate.Decide(ctx, alice, action4.ID, approval.Approve)
	if err == nil || !strings.Contains(err.Error(), "daily send limit") || decided4.State != store.PendingFailed {
		t.Fatalf("Decide action4 = (%+v, %v), want PendingFailed with daily send limit error", decided4, err)
	}
	if len(prov.SendCalls()) != 3 {
		t.Fatalf("SendCalls after daily limit = %d, want 3", len(prov.SendCalls()))
	}

	// Store error during PreviewFor propagates unwrapped (not tools.ErrValidation).
	unscopedErrCtx := context.Background()
	if _, err := sendTool.(tools.ContextPreviewer).PreviewFor(unscopedErrCtx, json.RawMessage(`{"account":"work","to":["bob@example.com"],"subject":"X","body":"Y"}`)); !errors.Is(err, identity.ErrNoUser) || errors.Is(err, tools.ErrValidation) {
		t.Errorf("unscoped PreviewFor err = %v, want identity.ErrNoUser without ErrValidation", err)
	}
}

func TestMailReadSearchAndIntakeIncludeUIDValidityAndPartID(t *testing.T) {
	st := testutil.NewFakeStore()
	sealer := testSealer(t)
	const alice = identity.UserID(1)

	seedAccount(t, st, alice, store.MailAccount{
		Account:      "primary",
		Role:         store.MailRolePersonal,
		Address:      "alice@example.com",
		IMAPHost:     "imap.migadu.com",
		IMAPPort:     993,
		IMAPUsername: "alice@example.com",
	})
	seedCredential(t, st, sealer, alice, mail.IMAPCredentialKey("primary"), "pw")

	prov := &testutil.FakeMailProvider{
		OnList: func(context.Context, mail.IMAPConfig, mail.ListRequest) ([]mail.MessageSummary, error) {
			return []mail.MessageSummary{{
				UID:            7,
				UIDValidity:    4242,
				Subject:        "Invoice",
				HasAttachments: true,
			}}, nil
		},
		OnRead: func(context.Context, mail.IMAPConfig, mail.ReadRequest) (mail.MessageDetail, error) {
			return mail.MessageDetail{
				UID:         7,
				UIDValidity: 4242,
				Subject:     "Invoice",
				Body:        "See attached.",
				Attachments: []mail.AttachmentMeta{{
					PartID:    "1.2",
					Filename:  "invoice.pdf",
					MIMEType:  "application/pdf",
					SizeBytes: 5678,
				}},
			}, nil
		},
	}

	st.SeedIndexedMail(alice, store.IndexedEmailInput{
		Account:      "primary",
		Folder:       "INBOX",
		UIDValidity:  4242,
		UID:          7,
		From:         "billing@example.com",
		Subject:      "Invoice PDF",
		SentAt:       time.Date(2026, 3, 1, 9, 0, 0, 0, time.UTC),
		BodyText:     "See attached invoice.",
		DetectedLang: "english",
		Attachments: []store.IndexedAttachmentInput{
			{
				PartID:           "1.2",
				Filename:         "invoice.pdf",
				MIMEType:         "application/pdf",
				SizeBytes:        5678,
				ExtractionStatus: store.AttachmentStatusOK,
				ExtractedText:    "Total due 99 EUR",
				DetectedLang:     "english",
			},
			{
				PartID:           "1.3",
				Filename:         "notes.txt",
				MIMEType:         "text/plain",
				SizeBytes:        111,
				ExtractionStatus: store.AttachmentStatusOK,
				ExtractedText:    "Unmatched companion file",
				DetectedLang:     "english",
			},
		},
	})

	reg := registerMailTools(t, st, sealer, prov, time.Now)
	ctx := identity.WithUser(context.Background(), alice)

	listTl, _ := reg.Lookup("mail_list")
	listRes, err := listTl.Execute(ctx, json.RawMessage(`{"account":"primary"}`))
	if err != nil {
		t.Fatalf("mail_list: %v", err)
	}
	if !strings.Contains(listRes.Content, "UIDValidity: 4242") {
		t.Errorf("mail_list missing UIDValidity: %q", listRes.Content)
	}

	readTl, _ := reg.Lookup("mail_read")
	readRes, err := readTl.Execute(ctx, json.RawMessage(`{"account":"primary","uid":7}`))
	if err != nil {
		t.Fatalf("mail_read: %v", err)
	}
	if !strings.Contains(readRes.Content, "UIDValidity: 4242") || !strings.Contains(readRes.Content, "part_id: 1.2") || !strings.Contains(readRes.Content, "size_bytes: 5678") {
		t.Errorf("mail_read missing locators: %q", readRes.Content)
	}

	searchTl, _ := reg.Lookup("mail_search")
	searchRes, err := searchTl.Execute(ctx, json.RawMessage(`{"queries":[{"lang":"en","q":"Total"}]}`))
	if err != nil {
		t.Fatalf("mail_search: %v", err)
	}
	for _, want := range []string{
		"uid=7 uidvalidity=4242 account=primary folder=INBOX",
		"part_id=1.2 size_bytes=5678",
		"part_id=1.3 size_bytes=111",
	} {
		if !strings.Contains(searchRes.Content, want) {
			t.Errorf("mail_search missing %q in:\n%s", want, searchRes.Content)
		}
	}
}
