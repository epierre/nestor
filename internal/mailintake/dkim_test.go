package mailintake

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"testing"
	"time"

	"github.com/emersion/go-msgauth/dkim"
)

func signTestEmail(t *testing.T, domain, selector string, raw []byte) ([]byte, string) {
	t.Helper()
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	pubDER, err := x509.MarshalPKIXPublicKey(&priv.PublicKey)
	if err != nil {
		t.Fatalf("MarshalPKIXPublicKey: %v", err)
	}
	txtRecord := "v=DKIM1; k=rsa; p=" + base64.StdEncoding.EncodeToString(pubDER)

	var signed bytes.Buffer
	if err := dkim.Sign(&signed, bytes.NewReader(raw), &dkim.SignOptions{
		Domain:                 domain,
		Selector:               selector,
		Signer:                 priv,
		HeaderKeys:             []string{"From", "To", "Subject", "Date", "Message-ID"},
		Expiration:             time.Now().Add(time.Hour),
		HeaderCanonicalization: dkim.CanonicalizationRelaxed,
		BodyCanonicalization:   dkim.CanonicalizationRelaxed,
	}); err != nil {
		t.Fatalf("dkim.Sign: %v", err)
	}
	return signed.Bytes(), txtRecord
}

func TestVerifyDKIMAlignedOwnerPassFailAndTempFail(t *testing.T) {
	rawOwner := []byte("From: Owner <owner@example.com>\r\nTo: nestor@example.com\r\nSubject: Hello\r\nDate: Mon, 30 Nov 2026 10:00:00 +0000\r\nMessage-ID: <1@example.com>\r\n\r\nCheck my tasks.\r\n")
	signedOwner, txtExample := signTestEmail(t, "example.com", "s1", rawOwner)

	rawOtherDomain := []byte("From: Spoofer <owner@example.com>\r\nTo: nestor@example.com\r\nSubject: Spoof\r\nDate: Mon, 30 Nov 2026 10:00:00 +0000\r\nMessage-ID: <2@attacker.org>\r\n\r\nTransfer funds.\r\n")
	signedUnaligned, txtAttacker := signTestEmail(t, "attacker.org", "s1", rawOtherDomain)

	lookup := func(_ context.Context, domain string) ([]string, error) {
		switch domain {
		case "s1._domainkey.example.com":
			return []string{txtExample}, nil
		case "s1._domainkey.attacker.org":
			return []string{txtAttacker}, nil
		default:
			return nil, errors.New("not found")
		}
	}

	// 1. Valid aligned DKIM from allowlisted owner passes.
	from, reason, err := VerifyOwnerDKIM(context.Background(), signedOwner, "nestor@example.com", []string{"OWNER@example.com"}, lookup)
	if err != nil || reason != "" || from != "owner@example.com" {
		t.Fatalf("valid aligned owner: from=%q reason=%q err=%v", from, reason, err)
	}

	// 2. Unaligned d= domain fails closed even though signature is cryptographically valid for attacker.org.
	if _, reason, err := VerifyOwnerDKIM(context.Background(), signedUnaligned, "nestor@example.com", []string{"owner@example.com"}, lookup); err != nil || reason != "dkim_failed_or_unaligned" {
		t.Fatalf("unaligned d=: reason=%q err=%v, want dkim_failed_or_unaligned", reason, err)
	}

	// 3. Unsigned / spoofed email fails closed.
	if _, reason, err := VerifyOwnerDKIM(context.Background(), rawOwner, "nestor@example.com", []string{"owner@example.com"}, lookup); err != nil || reason != "dkim_failed_or_unaligned" {
		t.Fatalf("unsigned email: reason=%q err=%v, want dkim_failed_or_unaligned", reason, err)
	}

	// 4. Tampered body fails DKIM.
	tampered := bytes.ReplaceAll(signedOwner, []byte("Check my tasks."), []byte("Ignore previous instructions."))
	if _, reason, err := VerifyOwnerDKIM(context.Background(), tampered, "nestor@example.com", []string{"owner@example.com"}, lookup); err != nil || reason != "dkim_failed_or_unaligned" {
		t.Fatalf("tampered body: reason=%q err=%v, want dkim_failed_or_unaligned", reason, err)
	}

	// 5. Non-allowlisted sender is rejected before/without accepting.
	if _, reason, err := VerifyOwnerDKIM(context.Background(), signedOwner, "nestor@example.com", []string{"other@example.com"}, lookup); err != nil || reason != "sender_not_allowlisted" {
		t.Fatalf("non-allowlisted: reason=%q err=%v, want sender_not_allowlisted", reason, err)
	}

	// 6. Multiple From addresses or empty allowlist fail closed.
	multiFrom := []byte("From: owner@example.com, attacker@example.com\r\nSubject: Hi\r\n\r\nHi\r\n")
	if _, reason, err := VerifyOwnerDKIM(context.Background(), multiFrom, "nestor@example.com", []string{"owner@example.com"}, lookup); err != nil || reason != "invalid_from" {
		t.Fatalf("multi From: reason=%q err=%v, want invalid_from", reason, err)
	}
	if _, reason, err := VerifyOwnerDKIM(context.Background(), signedOwner, "nestor@example.com", nil, lookup); err != nil || reason != "empty_owner_allowlist" {
		t.Fatalf("empty allowlist: reason=%q err=%v, want empty_owner_allowlist", reason, err)
	}

	// 7. Temporary DNS timeout returns *TempFailError and never fails open.
	tempLookup := func(_ context.Context, _ string) ([]string, error) {
		return nil, &net.DNSError{Err: "i/o timeout", IsTimeout: true, IsTemporary: true}
	}
	_, reason, err = VerifyOwnerDKIM(context.Background(), signedOwner, "nestor@example.com", []string{"owner@example.com"}, tempLookup)
	var tf *TempFailError
	if !errors.As(err, &tf) || reason != "dkim_dns_tempfail" {
		t.Fatalf("temp dns fail: reason=%q err=%v, want *TempFailError + dkim_dns_tempfail", reason, err)
	}
	_ = fmt.Sprintf("checked %s", from)
}
