package main

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/epierre/nestor/internal/credentials"
	"github.com/epierre/nestor/internal/identity"
	"github.com/epierre/nestor/internal/mail"
	"github.com/epierre/nestor/internal/store"
	"github.com/epierre/nestor/internal/testutil"
)

func TestMailCredentialsCLI(t *testing.T) {
	st := testutil.NewFakeStore()
	sealer, err := credentials.NewSealer(bytes.Repeat([]byte{5}, credentials.KeySize))
	if err != nil {
		t.Fatalf("NewSealer: %v", err)
	}
	prov := &testutil.FakeMailProvider{}
	ctx := context.Background()

	// 1. Upsert account (personal) with Migadu defaults.
	var out bytes.Buffer
	err = runMailCommand(ctx, st, sealer, prov, []string{
		"upsert", "1", "primary",
		"--role", "personal",
		"--address", "alice@example.com",
		"--display-name", "Alice",
		"--imap-username", "alice+imap@example.com",
	}, strings.NewReader(""), &out)
	if err != nil {
		t.Fatalf("upsert: %v", err)
	}
	acct, err := st.GetMailAccount(identity.WithUser(ctx, 1), 1, "primary")
	if err != nil {
		t.Fatalf("GetMailAccount: %v", err)
	}
	if acct.IMAPHost != "imap.migadu.com" || acct.IMAPPort != 993 || acct.SMTPHost != "smtp.migadu.com" || acct.SMTPPort != 465 || acct.SMTPUsername != "alice@example.com" {
		t.Errorf("unexpected defaults on upserted account: %+v", acct)
	}

	// Secret flags are explicitly rejected.
	if err := runMailCommand(ctx, st, sealer, prov, []string{
		"set-secret", "1", "primary", "--kind", "imap", "--password", "nope",
	}, strings.NewReader("pw\n"), &out); err == nil {
		t.Error("expected secret flag to be rejected")
	}

	// 2. set-secret reads from stdin and never echoes secrets.
	const imapSecret = "imap-super-secret-xyz"
	const smtpSecret = "smtp-super-secret-xyz"
	out.Reset()
	if err := runMailCommand(ctx, st, sealer, prov, []string{
		"set-secret", "1", "primary", "--kind", "imap",
	}, strings.NewReader(imapSecret+"\n"), &out); err != nil {
		t.Fatalf("set-secret imap: %v", err)
	}
	if strings.Contains(out.String(), imapSecret) {
		t.Errorf("set-secret echoed secret: %q", out.String())
	}

	out.Reset()
	if err := runMailCommand(ctx, st, sealer, prov, []string{
		"set-secret", "1", "primary", "--kind", "smtp",
	}, strings.NewReader(smtpSecret+"\n"), &out); err != nil {
		t.Fatalf("set-secret smtp: %v", err)
	}
	if strings.Contains(out.String(), smtpSecret) {
		t.Errorf("set-secret echoed smtp secret: %q", out.String())
	}

	// Empty stdin is rejected.
	if err := runMailCommand(ctx, st, sealer, prov, []string{
		"set-secret", "1", "primary", "--kind", "imap",
	}, strings.NewReader("\n"), &out); err == nil {
		t.Error("expected empty secret stdin to fail")
	}

	// 3. list prints metadata & status without secrets.
	out.Reset()
	if err := runMailCommand(ctx, st, sealer, prov, []string{"list", "1"}, strings.NewReader(""), &out); err != nil {
		t.Fatalf("list: %v", err)
	}
	listOut := out.String()
	if !strings.Contains(listOut, "primary") || !strings.Contains(listOut, "alice@example.com") || !strings.Contains(listOut, "imap=imap.migadu.com:993 (set)") || !strings.Contains(listOut, "smtp=smtp.migadu.com:465/implicit (set)") {
		t.Errorf("unexpected list output: %q", listOut)
	}
	if strings.Contains(listOut, imapSecret) || strings.Contains(listOut, smtpSecret) {
		t.Errorf("list output leaked secret: %q", listOut)
	}

	// 4. test checks IMAP and (with --smtp) SMTP without sending email.
	out.Reset()
	if err := runMailCommand(ctx, st, sealer, prov, []string{"test", "1", "primary", "--smtp"}, strings.NewReader(""), &out); err != nil {
		t.Fatalf("test --smtp: %v", err)
	}
	if len(prov.TestIMAPCalls()) != 1 || len(prov.TestSMTPCalls()) != 1 || len(prov.SendCalls()) != 0 {
		t.Errorf("test calls: imap=%d smtp=%d send=%d", len(prov.TestIMAPCalls()), len(prov.TestSMTPCalls()), len(prov.SendCalls()))
	}
	if prov.TestIMAPCalls()[0].Secret != imapSecret || prov.TestSMTPCalls()[0].Secret != smtpSecret {
		t.Errorf("test passed wrong decrypted secrets")
	}
	if strings.Contains(out.String(), imapSecret) || strings.Contains(out.String(), smtpSecret) {
		t.Errorf("test output leaked secret: %q", out.String())
	}

	// 5. delete removes account and split credentials.
	out.Reset()
	if err := runMailCommand(ctx, st, sealer, prov, []string{"delete", "1", "primary"}, strings.NewReader(""), &out); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if _, err := st.GetMailAccount(identity.WithUser(ctx, 1), 1, "primary"); !errors.Is(err, store.ErrMailAccountNotFound) {
		t.Errorf("GetMailAccount after delete = %v, want ErrMailAccountNotFound", err)
	}
	if _, err := st.GetCredential(identity.WithUser(ctx, 1), 1, mail.IMAPCredentialKey("primary")); !errors.Is(err, store.ErrCredentialNotFound) {
		t.Errorf("IMAP credential after delete = %v, want ErrCredentialNotFound", err)
	}

	// 6. Invoking runCredentials("mail", ...) with invalid/empty args does not require SYSTEM_PROMPT_FILE.
	err = runCredentials(ctx, []string{"mail"}, func(string) string { return "" }, strings.NewReader(""), &out)
	if err == nil || strings.Contains(err.Error(), "SYSTEM_PROMPT_FILE") {
		t.Errorf("runCredentials mail usage err = %v", err)
	}
}

func TestMailUpsertOwnerAddressesCLI(t *testing.T) {
	st := testutil.NewFakeStore()
	sealer, err := credentials.NewSealer(bytes.Repeat([]byte{7}, credentials.KeySize))
	if err != nil {
		t.Fatalf("NewSealer: %v", err)
	}
	prov := &testutil.FakeMailProvider{}
	ctx := context.Background()

	var out bytes.Buffer
	err = runMailCommand(ctx, st, sealer, prov, []string{
		"upsert", "1", "nestor",
		"--role", "assistant",
		"--address", "nestor@example.com",
		"--owner-addresses", "Owner@Example.com, alias@example.com, owner@example.com",
	}, strings.NewReader(""), &out)
	if err != nil {
		t.Fatalf("upsert assistant: %v", err)
	}

	acct, err := st.GetMailAccount(identity.WithUser(ctx, 1), 1, "nestor")
	if err != nil {
		t.Fatalf("GetMailAccount: %v", err)
	}
	want := []string{"alias@example.com", "owner@example.com"}
	if len(acct.OwnerAddresses) != len(want) || acct.OwnerAddresses[0] != want[0] || acct.OwnerAddresses[1] != want[1] {
		t.Fatalf("OwnerAddresses = %v, want %v", acct.OwnerAddresses, want)
	}

	out.Reset()
	if err := runMailCommand(ctx, st, sealer, prov, []string{"list", "1"}, strings.NewReader(""), &out); err != nil {
		t.Fatalf("list: %v", err)
	}
	if !strings.Contains(out.String(), "owner_addresses=alias@example.com,owner@example.com") {
		t.Errorf("list output missing normalized owner_addresses: %q", out.String())
	}

	if err := runMailCommand(ctx, st, sealer, prov, []string{
		"upsert", "1", "nestor",
		"--role", "assistant",
		"--address", "nestor@example.com",
		"--owner-addresses", "not-an-email",
	}, strings.NewReader(""), &out); err == nil {
		t.Error("expected invalid --owner-addresses to fail")
	}
}
