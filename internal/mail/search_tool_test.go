package mail_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/epierre/nestor/internal/identity"
	"github.com/epierre/nestor/internal/mail"
	"github.com/epierre/nestor/internal/store"
	"github.com/epierre/nestor/internal/testutil"
	"github.com/epierre/nestor/internal/tools"
)

func execMailSearch(ctx context.Context, reg *tools.Registry, raw json.RawMessage) (tools.Result, error) {
	if err := reg.Validate("mail_search", raw); err != nil {
		return tools.Result{}, err
	}
	tl, err := reg.Lookup("mail_search")
	if err != nil {
		return tools.Result{}, err
	}
	return tl.Execute(ctx, raw)
}

func TestMailSearchToolValidationAndQueryBuilder(t *testing.T) {
	st := testutil.NewFakeStore()
	sealer := testSealer(t)
	reg := registerMailTools(t, st, sealer, &testutil.FakeMailProvider{}, nil)

	tl, err := reg.Lookup("mail_search")
	if err != nil {
		t.Fatalf("Lookup mail_search: %v", err)
	}
	if tl.Risk() != tools.RiskRead {
		t.Errorf("mail_search risk = %v, want read", tl.Risk())
	}

	ctx := identity.WithUser(context.Background(), 1)
	seedAccount(t, st, 1, store.MailAccount{
		Account:      "primary",
		Role:         store.MailRolePersonal,
		Address:      "alice@example.com",
		IMAPHost:     "imap.migadu.com",
		IMAPPort:     993,
		IMAPUsername: "alice@example.com",
	})
	seedCredential(t, st, sealer, 1, "mail_imap_primary", "pw")

	cases := []struct {
		name string
		args string
	}{
		{"empty object rejected", `{}`},
		{"unknown field rejected", `{"queries":[{"lang":"en","q":"invoice"}],"user_id":2}`},
		{"invalid lang rejected", `{"queries":[{"lang":"es","q":"factura"}]}`},
		{"multiline query rejected", "{\"queries\":[{\"lang\":\"en\",\"q\":\"line1\\nline2\"}]}"},
		{"invalid account slug rejected", `{"queries":[{"lang":"en","q":"ok"}],"account":"BAD!"}`},
		{"invalid after date rejected", `{"after":"not-a-date"}`},
		{"after >= before rejected", `{"after":"2026-05-10","before":"2026-05-09"}`},
		{"invalid label rejected", `{"labels":["Invalid Label"]}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := execMailSearch(ctx, reg, json.RawMessage(tc.args)); !errors.Is(err, tools.ErrValidation) {
				t.Errorf("execMailSearch(%s) = %v, want ErrValidation", tc.args, err)
			}
		})
	}
}

func TestMailSearchToolUserScoped(t *testing.T) {
	st := testutil.NewFakeStore()
	sealer := testSealer(t)
	reg := registerMailTools(t, st, sealer, &testutil.FakeMailProvider{}, nil)

	ctxA := identity.WithUser(context.Background(), 1)
	ctxB := identity.WithUser(context.Background(), 2)

	seedAccount(t, st, 1, store.MailAccount{
		Account:      "primary",
		Role:         store.MailRolePersonal,
		Address:      "alice@example.com",
		IMAPHost:     "imap.migadu.com",
		IMAPPort:     993,
		IMAPUsername: "alice@example.com",
	})
	seedCredential(t, st, sealer, 1, "mail_imap_primary", "pw-a")

	st.SeedIndexedMail(1, store.IndexedEmailInput{
		Account:      "primary",
		Folder:       "INBOX",
		UIDValidity:  1,
		UID:          10,
		From:         "edf@edf.fr",
		To:           []string{"alice@example.com"},
		Subject:      "Facture d'électricité",
		SentAt:       time.Date(2026, 2, 10, 12, 0, 0, 0, time.UTC),
		Flags:        []string{"\\Seen", "tax-2026"},
		BodyText:     "Votre facture d'électricité est disponible.",
		DetectedLang: "french",
	})
	st.SeedIndexedMail(2, store.IndexedEmailInput{
		Account:      "primary",
		Folder:       "INBOX",
		UIDValidity:  1,
		UID:          99,
		From:         "bob@example.com",
		To:           []string{"bob@example.com"},
		Subject:      "Bob secret electricity invoice",
		SentAt:       time.Date(2026, 2, 11, 12, 0, 0, 0, time.UTC),
		Flags:        []string{"tax-2026"},
		BodyText:     "Bob secret data",
		DetectedLang: "english",
	})

	enabledA := enabledToolNames(ctxA, reg, 1)
	if !enabledA["mail_search"] {
		t.Error("mail_search must be enabled for configured user A")
	}
	enabledB := enabledToolNames(ctxB, reg, 2)
	if enabledB["mail_search"] {
		t.Error("mail_search must be omitted for unconfigured user B")
	}

	// Also verify tool description explicitly instructs FR/EN/DE expansion.
	tl, _ := reg.Lookup("mail_search")
	desc := tl.Description()
	if !strings.Contains(desc, "fr") || !strings.Contains(desc, "en") || !strings.Contains(desc, "de") {
		t.Errorf("mail_search description should mention fr/en/de expansion: %q", desc)
	}

	res, err := execMailSearch(ctxA, reg, json.RawMessage(`{
		"queries": [
			{"lang": "fr", "q": "electricite"},
			{"lang": "en", "q": "electricity"},
			{"lang": "de", "q": "stromrechnung"}
		],
		"labels": ["tax-2026"]
	}`))
	if err != nil {
		t.Fatalf("Execute mail_search: %v", err)
	}
	if !strings.Contains(res.Content, "Facture d'électricité") || strings.Contains(res.Content, "Bob") {
		t.Errorf("unexpected mail_search content: %q", res.Content)
	}
}

func TestMailSearchToolAttachmentAttributionAndTruncation(t *testing.T) {
	st := testutil.NewFakeStore()
	sealer := testSealer(t)
	reg := registerMailTools(t, st, sealer, &testutil.FakeMailProvider{}, nil)
	ctx := identity.WithUser(context.Background(), 1)

	seedAccount(t, st, 1, store.MailAccount{
		Account:      "primary",
		Role:         store.MailRolePersonal,
		Address:      "alice@example.com",
		IMAPHost:     "imap.migadu.com",
		IMAPPort:     993,
		IMAPUsername: "alice@example.com",
	})
	seedCredential(t, st, sealer, 1, "mail_imap_primary", "pw")

	// Seed an email with control/bidi characters and an attachment hit.
	st.SeedIndexedMail(1, store.IndexedEmailInput{
		Account:      "primary",
		Folder:       "INBOX",
		UIDValidity:  1,
		UID:          7,
		From:         "Stadtwerke <billing\u202e@stadtwerke.de>",
		To:           []string{"alice@example.com"},
		Subject:      "Abrechnung\x07 2025",
		SentAt:       time.Date(2026, 3, 1, 9, 0, 0, 0, time.UTC),
		Flags:        []string{"receipt"},
		BodyText:     "Bitte beachten Sie den Anhang.",
		DetectedLang: "german",
		Attachments: []store.IndexedAttachmentInput{{
			PartID:           "1.2",
			Filename:         "facture_\u202e2025.pdf",
			MIMEType:         "application/pdf",
			SizeBytes:        1234,
			ExtractionStatus: store.AttachmentStatusOK,
			ExtractedText:    "Jahresabrechnung Stromtarif 2025",
			DetectedLang:     "german",
		}},
	})

	res, err := execMailSearch(ctx, reg, json.RawMessage(`{
		"queries": [{"lang": "de", "q": "Jahresabrechnung"}],
		"after": "2026-02-28",
		"before": "2026-03-01"
	}`))
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if strings.ContainsRune(res.Content, '\u202e') || strings.ContainsRune(res.Content, '\x07') {
		t.Errorf("unsanitized control/bidi chars in output: %q", res.Content)
	}
	if !strings.Contains(res.Content, `matched in attachment "facture_2025.pdf" (application/pdf): Jahresabrechnung Stromtarif 2025`) {
		t.Errorf("missing attachment attribution in output: %q", res.Content)
	}

	// Seed many large messages to verify 32 KiB UTF-8 rune-boundary truncation.
	for uid := uint32(100); uid < 130; uid++ {
		st.SeedIndexedMail(1, store.IndexedEmailInput{
			Account:      "primary",
			Folder:       "Archive",
			UIDValidity:  1,
			UID:          uid,
			From:         "sender@example.com",
			Subject:      "Bulk match " + strings.Repeat("é", 1200),
			SentAt:       time.Date(2026, 4, 1, 0, int(uid-100), 0, 0, time.UTC),
			BodyText:     "bulkmatch " + strings.Repeat("ä", 200),
			DetectedLang: "german",
		})
	}

	bigRes, err := execMailSearch(ctx, reg, json.RawMessage(`{
		"queries": [{"lang": "simple", "q": "bulkmatch"}],
		"limit": 30
	}`))
	if err != nil {
		t.Fatalf("Execute bigRes: %v", err)
	}
	if !bigRes.Truncated {
		t.Error("expected Truncated=true for >32 KiB search output")
	}
	if len(bigRes.Content) > mail.MaxOutputBytes {
		t.Errorf("output bytes = %d, want <= %d", len(bigRes.Content), mail.MaxOutputBytes)
	}
}
