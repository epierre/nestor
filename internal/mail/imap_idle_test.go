package mail_test

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapserver/imapmemserver"
	"github.com/epierre/nestor/internal/mail"
)

func TestIMAPIdleWatcherSignalsArrivalAndFetchRaw(t *testing.T) {
	serverTLS, clientTLS := selfSignedTLS(t)
	caps := imap.CapSet{
		imap.CapIMAP4rev1: {},
		imap.CapIdle:      {},
	}
	mem, port := startMockIMAPServer(t, serverTLS, caps)
	u := imapmemserver.NewUser("nestor@example.com", "imap-secret")
	mem.AddUser(u)
	if err := u.Create("INBOX", nil); err != nil {
		t.Fatal(err)
	}

	prov := mail.NewIMAPSMTPProvider()
	cfg := mail.IMAPConfig{
		Host:       "127.0.0.1",
		Port:       port,
		Username:   "nestor@example.com",
		Secret:     "imap-secret",
		AuthMethod: mail.AuthPlain,
		TLSConfig:  clientTLS,
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var signals atomic.Int32
	signaled := make(chan struct{}, 4)
	errCh := make(chan error, 1)
	go func() {
		errCh <- prov.WatchInbox(ctx, cfg, "INBOX", 200*time.Millisecond, func() {
			signals.Add(1)
			select {
			case signaled <- struct{}{}:
			default:
			}
		})
	}()

	// Give IDLE a moment to enter IDLE state, then append a new message.
	time.Sleep(80 * time.Millisecond)
	rawMsg := "From: owner@example.com\r\nTo: nestor@example.com\r\nSubject: Ping\r\nMessage-ID: <idle-1@example.com>\r\n\r\nHello\r\n"
	uid1 := appendMemMessage(t, u, "INBOX", rawMsg)

	select {
	case <-signaled:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for IDLE arrival signal")
	}

	rawMap, err := prov.FetchRawMessages(ctx, cfg, "INBOX", []uint32{uid1}, 1<<20)
	if err != nil {
		t.Fatalf("FetchRawMessages: %v", err)
	}
	if got := string(rawMap[uid1].Raw); got != rawMsg {
		t.Errorf("FetchRawMessages raw = %q, want %q", got, rawMsg)
	}

	// Verify \Seen remained unset.
	listed, err := prov.ListMessages(ctx, cfg, mail.ListRequest{Folder: "INBOX", UnreadOnly: true, Limit: 10})
	if err != nil || len(listed) != 1 || !listed[0].Unread {
		t.Errorf("message should remain unread after IDLE + FetchRawMessages: %+v (%v)", listed, err)
	}

	cancel()
	select {
	case err := <-errCh:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("WatchInbox err = %v, want context.Canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("WatchInbox did not exit on cancel")
	}
}

func TestIMAPIdleUnsupportedReturnsErrIdleUnsupported(t *testing.T) {
	serverTLS, clientTLS := selfSignedTLS(t)
	ln, err := tls.Listen("tcp", "127.0.0.1:0", serverTLS)
	if err != nil {
		t.Fatalf("tls.Listen: %v", err)
	}
	defer ln.Close()

	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		_, _ = fmt.Fprint(conn, "* OK [CAPABILITY IMAP4rev1 AUTH=PLAIN] Ready\r\n")
		sc := bufio.NewScanner(conn)
		for sc.Scan() {
			line := sc.Text()
			tag, rest, _ := strings.Cut(line, " ")
			upper := strings.ToUpper(rest)
			switch {
			case strings.HasPrefix(upper, "AUTHENTICATE") || strings.HasPrefix(upper, "LOGIN"):
				_, _ = fmt.Fprintf(conn, "%s OK Logged in\r\n", tag)
			case strings.HasPrefix(upper, "CAPABILITY"):
				_, _ = fmt.Fprint(conn, "* CAPABILITY IMAP4rev1\r\n")
				_, _ = fmt.Fprintf(conn, "%s OK CAPABILITY completed\r\n", tag)
			default:
				_, _ = fmt.Fprintf(conn, "%s OK done\r\n", tag)
			}
		}
	}()

	prov := mail.NewIMAPSMTPProvider()
	cfg := mail.IMAPConfig{
		Host: "127.0.0.1", Port: ln.Addr().(*net.TCPAddr).Port, Username: "nestor@example.com",
		Secret: "imap-secret", AuthMethod: mail.AuthPlain, TLSConfig: clientTLS,
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	err = prov.WatchInbox(ctx, cfg, "INBOX", time.Minute, nil)
	if !errors.Is(err, mail.ErrIdleUnsupported) {
		t.Fatalf("err = %v, want ErrIdleUnsupported", err)
	}
}
