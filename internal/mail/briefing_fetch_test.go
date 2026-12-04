package mail_test

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapserver"
	"github.com/emersion/go-imap/v2/imapserver/imapmemserver"
	"github.com/epierre/nestor/internal/mail"
)

func TestScanInboxWindowReadOnlyAndBodyPeekPreservesSeen(t *testing.T) {
	serverTLS, clientTLS := selfSignedTLS(t)
	mem := imapmemserver.New()
	u := imapmemserver.NewUser("owner@example.com", "secret-pw")
	if err := u.Create("INBOX", nil); err != nil {
		t.Fatalf("create INBOX: %v", err)
	}
	now := time.Now().UTC()
	appendMsg := func(raw string, flags []imap.Flag, internalDate time.Time) {
		t.Helper()
		if _, err := u.Append("INBOX", bytes.NewReader([]byte(raw)), &imap.AppendOptions{
			Flags: flags,
			Time:  internalDate,
		}); err != nil {
			t.Fatalf("append: %v", err)
		}
	}
	appendMsg(
		"From: Alice <alice@example.com>\r\nTo: Owner <owner@example.com>\r\nSubject: Unread fresh\r\nContent-Type: text/plain; charset=utf-8\r\n\r\nFresh body text.",
		nil,
		now.Add(-time.Hour),
	)
	appendMsg(
		"From: Bob <bob@example.com>\r\nTo: Owner <owner@example.com>\r\nSubject: Already read\r\nContent-Type: text/plain; charset=utf-8\r\n\r\nRead body text.",
		[]imap.Flag{imap.FlagSeen},
		now.Add(-2*time.Hour),
	)
	mem.AddUser(u)

	srv := imapserver.New(&imapserver.Options{
		NewSession: func(*imapserver.Conn) (imapserver.Session, *imapserver.GreetingData, error) {
			return mem.NewSession(), nil, nil
		},
	})
	ln, err := tls.Listen("tcp", "127.0.0.1:0", serverTLS)
	if err != nil {
		t.Fatalf("tls.Listen: %v", err)
	}
	defer ln.Close()
	go func() { _ = srv.Serve(ln) }()

	_, portStr, _ := net.SplitHostPort(ln.Addr().String())
	port := 0
	for _, ch := range portStr {
		port = port*10 + int(ch-'0')
	}

	prov := mail.NewIMAPSMTPProvider()
	cfg := mail.IMAPConfig{
		Host:      "127.0.0.1",
		Port:      port,
		Username:  "owner@example.com",
		Secret:    "secret-pw",
		TLSConfig: clientTLS,
	}

	// Request BODY.PEEK only for the unread message (UID 1).
	res, err := prov.ScanInboxWindow(context.Background(), cfg, mail.InboxScanRequest{
		Folder: "INBOX",
		Since:  now.Add(-24 * time.Hour),
		SelectBodiesFor: func(_ uint32, headers []mail.InboxMessageHeader) []uint32 {
			var want []uint32
			for _, h := range headers {
				if h.Unread {
					want = append(want, h.UID)
				}
			}
			return want
		},
	})
	if err != nil {
		t.Fatalf("ScanInboxWindow: %v", err)
	}
	if res.UIDValidity == 0 || len(res.Messages) != 2 {
		t.Fatalf("res = %+v, want UIDValidity>0 and 2 messages", res)
	}
	var sawFresh bool
	for _, m := range res.Messages {
		if m.Subject == "Unread fresh" {
			sawFresh = true
			if !m.Unread || !strings.Contains(m.Body, "Fresh body text.") {
				t.Errorf("fresh message = %+v", m)
			}
		}
		if m.Subject == "Already read" && m.Body != "" {
			t.Errorf("expected read message body not fetched via BODY.PEEK, got %q", m.Body)
		}
	}
	if !sawFresh {
		t.Fatal("missing Unread fresh message")
	}

	// Re-scan to verify \Seen was NOT altered on the unread message!
	res2, err := prov.ScanInboxWindow(context.Background(), cfg, mail.InboxScanRequest{
		Folder: "INBOX",
		Since:  now.Add(-24 * time.Hour),
	})
	if err != nil {
		t.Fatalf("second ScanInboxWindow: %v", err)
	}
	for _, m := range res2.Messages {
		if m.Subject == "Unread fresh" && !m.Unread {
			t.Error("ScanInboxWindow + BODY.PEEK altered \\Seen flag on unread message")
		}
	}

	// Bad credentials return ErrIMAPAuthFailed.
	badCfg := cfg
	badCfg.Secret = "wrong-password"
	if _, err := prov.ScanInboxWindow(context.Background(), badCfg, mail.InboxScanRequest{}); !errors.Is(err, mail.ErrIMAPAuthFailed) {
		t.Errorf("bad password err = %v, want ErrIMAPAuthFailed", err)
	}
}
