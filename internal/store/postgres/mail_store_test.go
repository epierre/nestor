//go:build integration

package postgres

import (
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/epierre/nestor/internal/store"
)

func TestMailStoreIsolationAndRateLimits(t *testing.T) {
	st, _, a, b, ctxA, ctxB := twoScoped(t)

	// Both users can configure accounts with the same slug ("primary") independently.
	acctA, err := st.UpsertMailAccount(ctxA, a, store.MailAccount{
		Account:      "primary",
		Role:         store.MailRolePersonal,
		Address:      "alice@example.com",
		DisplayName:  "Alice",
		IMAPHost:     "imap.migadu.com",
		IMAPPort:     993,
		IMAPUsername: "alice+imap@example.com",
		SMTPHost:     "smtp.migadu.com",
		SMTPPort:     465,
		SMTPTLS:      store.SMTPTLSImplicit,
		SMTPUsername: "alice@example.com",
	})
	if err != nil {
		t.Fatalf("UpsertMailAccount A primary: %v", err)
	}
	if acctA.UserID != a || acctA.MaxSendsPerHour != 10 || acctA.MaxSendsPerDay != 20 || acctA.Provider != store.MailProviderIMAPSMTP {
		t.Fatalf("unexpected UpsertMailAccount defaults: %+v", acctA)
	}

	if _, err := st.UpsertMailAccount(ctxA, a, store.MailAccount{
		Account:         "work",
		Role:            store.MailRolePersonal,
		Address:         "alice@work.example",
		IMAPHost:        "imap.work.example",
		IMAPPort:        993,
		IMAPUsername:    "alice@work.example",
		SMTPHost:        "smtp.work.example",
		SMTPPort:        587,
		SMTPTLS:         store.SMTPTLSStartTLS,
		SMTPUsername:    "alice@work.example",
		MaxSendsPerHour: 5,
		MaxSendsPerDay:  15,
	}); err != nil {
		t.Fatalf("UpsertMailAccount A work: %v", err)
	}

	if _, err := st.UpsertMailAccount(ctxB, b, store.MailAccount{
		Account:      "primary",
		Role:         store.MailRolePersonal,
		Address:      "bob@example.com",
		IMAPHost:     "imap.migadu.com",
		IMAPPort:     993,
		IMAPUsername: "bob@example.com",
	}); err != nil {
		t.Fatalf("UpsertMailAccount B primary: %v", err)
	}

	// Store split credentials for both users under identical keys.
	if err := st.SetCredential(ctxA, a, "mail_imap_primary", []byte("ct-imap-a"), []byte("n1")); err != nil {
		t.Fatalf("SetCredential A imap: %v", err)
	}
	if err := st.SetCredential(ctxA, a, "mail_smtp_primary", []byte("ct-smtp-a"), []byte("n2")); err != nil {
		t.Fatalf("SetCredential A smtp: %v", err)
	}
	if err := st.SetCredential(ctxB, b, "mail_imap_primary", []byte("ct-imap-b"), []byte("n3")); err != nil {
		t.Fatalf("SetCredential B imap: %v", err)
	}

	listA, err := st.ListMailAccounts(ctxA, a)
	if err != nil {
		t.Fatalf("ListMailAccounts A: %v", err)
	}
	if len(listA) != 2 || listA[0].Account != "primary" || listA[1].Account != "work" {
		t.Errorf("ListMailAccounts A = %+v", listA)
	}
	listB, err := st.ListMailAccounts(ctxB, b)
	if err != nil {
		t.Fatalf("ListMailAccounts B: %v", err)
	}
	if len(listB) != 1 || listB[0].Address != "bob@example.com" {
		t.Errorf("ListMailAccounts B = %+v", listB)
	}

	// User B cannot read or delete user A's "work" account.
	if _, err := st.GetMailAccount(ctxB, b, "work"); !errors.Is(err, store.ErrMailAccountNotFound) {
		t.Errorf("B GetMailAccount(work) = %v, want ErrMailAccountNotFound", err)
	}
	if err := st.DeleteMailAccount(ctxB, b, "work"); !errors.Is(err, store.ErrMailAccountNotFound) {
		t.Errorf("B DeleteMailAccount(work) = %v, want ErrMailAccountNotFound", err)
	}

	// Send log counts are isolated per user and per account.
	now := time.Now().UTC().Truncate(time.Second)
	if err := st.RecordMailSend(ctxA, a, "primary", now.Add(-2*time.Hour)); err != nil {
		t.Fatalf("RecordMailSend old: %v", err)
	}
	if err := st.RecordMailSend(ctxA, a, "primary", now.Add(-10*time.Minute)); err != nil {
		t.Fatalf("RecordMailSend recent primary: %v", err)
	}
	if err := st.RecordMailSend(ctxA, a, "work", now.Add(-5*time.Minute)); err != nil {
		t.Fatalf("RecordMailSend recent work: %v", err)
	}
	if err := st.RecordMailSend(ctxB, b, "primary", now.Add(-5*time.Minute)); err != nil {
		t.Fatalf("RecordMailSend B primary: %v", err)
	}

	if n, err := st.CountMailSendsSince(ctxA, a, "primary", now.Add(-time.Hour)); err != nil || n != 1 {
		t.Errorf("CountMailSendsSince A primary 1h = (%d, %v), want 1", n, err)
	}
	if n, err := st.CountMailSendsSince(ctxA, a, "primary", now.Add(-24*time.Hour)); err != nil || n != 2 {
		t.Errorf("CountMailSendsSince A primary 24h = (%d, %v), want 2", n, err)
	}
	if n, err := st.CountMailSendsSince(ctxA, a, "work", now.Add(-24*time.Hour)); err != nil || n != 1 {
		t.Errorf("CountMailSendsSince A work 24h = (%d, %v), want 1", n, err)
	}
	if n, err := st.CountMailSendsSince(ctxB, b, "primary", now.Add(-24*time.Hour)); err != nil || n != 1 {
		t.Errorf("CountMailSendsSince B primary 24h = (%d, %v), want 1", n, err)
	}

	// DeleteMailAccount for A removes A's account, send log, and split credentials without touching B.
	if err := st.DeleteMailAccount(ctxA, a, "primary"); err != nil {
		t.Fatalf("DeleteMailAccount A primary: %v", err)
	}
	if _, err := st.GetMailAccount(ctxA, a, "primary"); !errors.Is(err, store.ErrMailAccountNotFound) {
		t.Errorf("GetMailAccount after delete = %v, want ErrMailAccountNotFound", err)
	}
	if _, err := st.GetCredential(ctxA, a, "mail_imap_primary"); !errors.Is(err, store.ErrCredentialNotFound) {
		t.Errorf("mail_imap_primary after delete = %v, want ErrCredentialNotFound", err)
	}
	if _, err := st.GetCredential(ctxA, a, "mail_smtp_primary"); !errors.Is(err, store.ErrCredentialNotFound) {
		t.Errorf("mail_smtp_primary after delete = %v, want ErrCredentialNotFound", err)
	}
	if n, err := st.CountMailSendsSince(ctxA, a, "primary", now.Add(-24*time.Hour)); err != nil || n != 0 {
		t.Errorf("send log count after delete = (%d, %v), want 0", n, err)
	}
	// User B's account, credential, and send log remain intact.
	if gotB, err := st.GetMailAccount(ctxB, b, "primary"); err != nil || !reflect.DeepEqual(gotB.Address, "bob@example.com") {
		t.Errorf("B GetMailAccount after A delete = (%+v, %v)", gotB, err)
	}
	if _, err := st.GetCredential(ctxB, b, "mail_imap_primary"); err != nil {
		t.Errorf("B mail_imap_primary after A delete = %v", err)
	}
	if n, err := st.CountMailSendsSince(ctxB, b, "primary", now.Add(-24*time.Hour)); err != nil || n != 1 {
		t.Errorf("B send log after A delete = (%d, %v), want 1", n, err)
	}
}
