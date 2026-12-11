package mail_test

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"fmt"
	"mime/quotedprintable"
	"net"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapserver/imapmemserver"
	"github.com/epierre/nestor/internal/mail"
)

func TestIMAPSyncClientFetchAndCondstore(t *testing.T) {
	serverTLS, clientTLS := selfSignedTLS(t)
	caps := imap.CapSet{
		imap.CapIMAP4rev1:  {},
		imap.CapIMAP4rev2:  {},
		imap.CapSpecialUse: {},
		imap.CapUIDPlus:    {},
	}
	mem, port := startMockIMAPServer(t, serverTLS, caps)
	u := imapmemserver.NewUser("alice@example.com", "imap-secret")
	mem.AddUser(u)
	if err := u.Create("INBOX", nil); err != nil {
		t.Fatal(err)
	}
	if err := u.Create("Archive", nil); err != nil {
		t.Fatal(err)
	}
	if err := u.Create("Trash", &imap.CreateOptions{SpecialUse: []imap.MailboxAttr{imap.MailboxAttrTrash}}); err != nil {
		t.Fatal(err)
	}
	if err := u.Create("Spam", &imap.CreateOptions{SpecialUse: []imap.MailboxAttr{imap.MailboxAttrJunk}}); err != nil {
		t.Fatal(err)
	}

	rawMsg := "Date: Mon, 30 Nov 2026 10:00:00 +0000\r\n" +
		"From: Billing <billing@example.com>\r\n" +
		"To: Alice <alice@example.com>\r\n" +
		"Subject: Facture PDF\r\n" +
		"Message-ID: <sync-1@example.com>\r\n" +
		"MIME-Version: 1.0\r\n" +
		"Content-Type: multipart/mixed; boundary=\"mix\"\r\n\r\n" +
		"--mix\r\n" +
		"Content-Type: text/plain; charset=utf-8\r\n\r\n" +
		"Unseen plain body.\r\n" +
		"--mix\r\n" +
		"Content-Type: application/pdf; name=\"facture.pdf\"\r\n" +
		"Content-Disposition: attachment; filename=\"facture.pdf\"\r\n" +
		"Content-Transfer-Encoding: base64\r\n\r\n" +
		"JVBERi0xLjQK\r\n" +
		"--mix--\r\n"
	uid1 := appendMemMessage(t, u, "INBOX", rawMsg, imap.Flag("tax-2026"))
	appendMemMessage(t, u, "Trash", rawMsg)

	prov := mail.NewIMAPSMTPProvider()
	cfg := mail.IMAPConfig{
		Host:       "127.0.0.1",
		Port:       port,
		Username:   "alice@example.com",
		Secret:     "imap-secret",
		AuthMethod: mail.AuthPlain,
		TLSConfig:  clientTLS,
	}
	ctx := context.Background()

	// 1. ListSyncFolders skips Trash and Spam.
	folders, err := prov.ListSyncFolders(ctx, cfg)
	if err != nil {
		t.Fatalf("ListSyncFolders: %v", err)
	}
	var names []string
	for _, f := range folders {
		names = append(names, f.Name)
	}
	if !slices.Equal(names, []string{"INBOX", "Archive"}) {
		t.Errorf("ListSyncFolders = %v, want [INBOX Archive]", names)
	}

	// 2. ExamineFolder + FetchMessageBatch leaves \Seen unset and fetches custom keywords + attachment.
	state, err := prov.ExamineFolder(ctx, cfg, "INBOX")
	if err != nil {
		t.Fatalf("ExamineFolder: %v", err)
	}
	if !slices.Equal(state.AllUIDs, []uint32{uid1}) {
		t.Fatalf("AllUIDs = %v, want [%d]", state.AllUIDs, uid1)
	}

	batch, err := prov.FetchMessageBatch(ctx, cfg, "INBOX", state.AllUIDs, state.CondStore, 1<<20, func(mimeType, _ string, _ int64) bool {
		return mimeType == "application/pdf"
	})
	if err != nil {
		t.Fatalf("FetchMessageBatch: %v", err)
	}
	if len(batch) != 1 {
		t.Fatalf("batch len = %d, want 1", len(batch))
	}
	got := batch[0]
	if slices.Contains(got.Flags, `\Seen`) || !slices.Contains(got.Flags, "tax-2026") {
		t.Errorf("Flags = %v, want tax-2026 without \\Seen", got.Flags)
	}
	if got.Body != "Unseen plain body." {
		t.Errorf("Body = %q", got.Body)
	}
	if len(got.Attachments) != 1 || got.Attachments[0].Filename != "facture.pdf" || string(got.Attachments[0].Raw) != "%PDF-1.4\n" {
		t.Errorf("Attachments = %+v", got.Attachments)
	}

	// Verify \Seen is STILL unset on IMAP after Examine + FetchMessageBatch.
	listed, err := prov.ListMessages(ctx, cfg, mail.ListRequest{Folder: "INBOX", UnreadOnly: true, Limit: 10})
	if err != nil || len(listed) != 1 || !listed[0].Unread {
		t.Errorf("message should remain unread on IMAP, got %+v (err=%v)", listed, err)
	}

	// Verify FetchAttachmentPart works independently (for pending PDF retry).
	attRaw, tooLarge, err := prov.FetchAttachmentPart(ctx, cfg, "INBOX", uid1, got.Attachments[0].PartID, 1<<20)
	if err != nil || tooLarge || string(attRaw) != "%PDF-1.4\n" {
		t.Errorf("FetchAttachmentPart = (%q, %v, %v)", string(attRaw), tooLarge, err)
	}

	// 3. Test CONDSTORE CHANGEDSINCE path using a lightweight CONDSTORE-capable TLS mock session.
	csPort, csMem := startMockCondStoreIMAPServer(t, serverTLS)
	csCfg := cfg
	csCfg.Port = csPort

	csState, err := prov.ExamineFolder(ctx, csCfg, "INBOX")
	if err != nil {
		t.Fatalf("ExamineFolder CONDSTORE: %v", err)
	}
	if !csState.CondStore || csState.HighestModSeq != 10 {
		t.Errorf("CONDSTORE Examine = %+v, want CondStore=true HighestModSeq=10", csState)
	}
	csMem.setUpdate(2, []string{`\Seen`, "tax-2026"}, 15)
	updates, highest, err := prov.FetchFlagsSince(ctx, csCfg, "INBOX", 5, 10, true)
	if err != nil {
		t.Fatalf("FetchFlagsSince CONDSTORE: %v", err)
	}
	if highest != 15 || len(updates) != 1 || updates[0].UID != 2 || !slices.Contains(updates[0].Flags, "tax-2026") {
		t.Errorf("FetchFlagsSince = (%+v, %d), want UID 2 with modseq 15", updates, highest)
	}
	if csMem.lastChangedSince() != "10" {
		t.Errorf("server received CHANGEDSINCE %q, want \"10\"", csMem.lastChangedSince())
	}
}

type mockCondStoreState struct {
	mu           sync.Mutex
	uid          uint32
	flags        []string
	modseq       uint64
	changedSince string
}

func (m *mockCondStoreState) setUpdate(uid uint32, flags []string, modseq uint64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.uid = uid
	m.flags = flags
	m.modseq = modseq
}

func (m *mockCondStoreState) lastChangedSince() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.changedSince
}

func startMockCondStoreIMAPServer(t *testing.T, serverTLS *tls.Config) (int, *mockCondStoreState) {
	t.Helper()
	st := &mockCondStoreState{modseq: 10}
	ln, err := tls.Listen("tcp", "127.0.0.1:0", serverTLS)
	if err != nil {
		t.Fatalf("tls.Listen condstore: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go handleCondStoreConn(conn, st)
		}
	}()
	return ln.Addr().(*net.TCPAddr).Port, st
}

func handleCondStoreConn(conn net.Conn, st *mockCondStoreState) {
	defer conn.Close()
	_, _ = fmt.Fprint(conn, "* OK [CAPABILITY IMAP4rev1 CONDSTORE] Mock CONDSTORE ready\r\n")
	sc := bufio.NewScanner(conn)
	for sc.Scan() {
		line := sc.Text()
		tag, rest, ok := strings.Cut(line, " ")
		if !ok {
			continue
		}
		upper := strings.ToUpper(rest)
		switch {
		case strings.HasPrefix(upper, "CAPABILITY"):
			_, _ = fmt.Fprintf(conn, "* CAPABILITY IMAP4rev1 CONDSTORE\r\n%s OK CAPABILITY completed\r\n", tag)
		case strings.HasPrefix(upper, "LOGIN "):
			_, _ = fmt.Fprintf(conn, "%s OK LOGIN completed\r\n", tag)
		case strings.HasPrefix(upper, "EXAMINE "):
			st.mu.Lock()
			ms := st.modseq
			st.mu.Unlock()
			_, _ = fmt.Fprintf(conn, "* 2 EXISTS\r\n* OK [UIDVALIDITY 42] UIDs valid\r\n* OK [HIGHESTMODSEQ %d] Highest\r\n%s OK [READ-ONLY] EXAMINE completed\r\n", ms, tag)
		case strings.HasPrefix(upper, "UID SEARCH "):
			_, _ = fmt.Fprintf(conn, "* SEARCH 1 2\r\n%s OK UID SEARCH completed\r\n", tag)
		case strings.HasPrefix(upper, "UID FETCH "):
			if idx := strings.Index(upper, "CHANGEDSINCE "); idx >= 0 {
				tail := strings.TrimSpace(rest[idx+len("CHANGEDSINCE "):])
				tail = strings.TrimSuffix(tail, ")")
				st.mu.Lock()
				st.changedSince = tail
				uid := st.uid
				flags := slices.Clone(st.flags)
				ms := st.modseq
				st.mu.Unlock()
				if uid > 0 {
					_, _ = fmt.Fprintf(conn, "* 1 FETCH (UID %d FLAGS (%s) MODSEQ (%d))\r\n", uid, strings.Join(flags, " "), ms)
				}
			}
			_, _ = fmt.Fprintf(conn, "%s OK UID FETCH completed\r\n", tag)
		case strings.HasPrefix(upper, "LOGOUT"):
			_, _ = fmt.Fprintf(conn, "* BYE logging out\r\n%s OK LOGOUT completed\r\n", tag)
			return
		default:
			_, _ = fmt.Fprintf(conn, "%s BAD unsupported in mock\r\n", tag)
		}
	}
}

func TestUnifiedBodyStructureIncludesMessageRFC822(t *testing.T) {
	serverTLS, clientTLS := selfSignedTLS(t)
	caps := imap.CapSet{
		imap.CapIMAP4rev1: {},
		imap.CapIMAP4rev2: {},
		imap.CapUIDPlus:   {},
	}
	mem, port := startMockIMAPServer(t, serverTLS, caps)
	u := imapmemserver.NewUser("alice@example.com", "pw")
	mem.AddUser(u)
	if err := u.Create("INBOX", nil); err != nil {
		t.Fatal(err)
	}

	nestedEML := "From: Carol <carol@example.com>\r\n" +
		"To: Bob <bob@example.com>\r\n" +
		"Subject: Nested RFC822\r\n" +
		"Message-ID: <nested-1@example.com>\r\n" +
		"Content-Type: text/plain; charset=utf-8\r\n\r\n" +
		"Nested content.\r\n"

	rawMsg := "Date: Mon, 30 Nov 2026 10:00:00 +0000\r\n" +
		"From: Bob <bob@example.com>\r\n" +
		"To: Alice <alice@example.com>\r\n" +
		"Subject: Mixed attachments with nested email\r\n" +
		"Message-ID: <parent-1@example.com>\r\n" +
		"MIME-Version: 1.0\r\n" +
		"Content-Type: multipart/mixed; boundary=\"mix\"\r\n\r\n" +
		"--mix\r\n" +
		"Content-Type: text/plain; charset=utf-8\r\n\r\n" +
		"Main message body.\r\n" +
		"--mix\r\n" +
		"Content-Type: message/rfc822\r\n\r\n" +
		nestedEML +
		"--mix\r\n" +
		"Content-Type: application/pdf; name=\"doc.pdf\"\r\n" +
		"Content-Disposition: attachment; filename=\"doc.pdf\"\r\n" +
		"Content-Transfer-Encoding: base64\r\n\r\n" +
		"JVBERi0xLjQK\r\n" +
		"--mix\r\n" +
		"Content-Type: text/plain; charset=utf-8; name=\"notes.txt\"\r\n" +
		"Content-Disposition: inline; filename=\"notes.txt\"\r\n\r\n" +
		"Inline attachment notes.\r\n" +
		"--mix--\r\n"

	uid := appendMemMessage(t, u, "INBOX", rawMsg)
	prov := mail.NewIMAPSMTPProvider()
	cfg := mail.IMAPConfig{
		Host:       "127.0.0.1",
		Port:       port,
		Username:   "alice@example.com",
		Secret:     "pw",
		AuthMethod: mail.AuthPlain,
		TLSConfig:  clientTLS,
	}
	ctx := context.Background()

	listed, err := prov.ListMessages(ctx, cfg, mail.ListRequest{Folder: "INBOX", Limit: 10})
	if err != nil {
		t.Fatalf("ListMessages: %v", err)
	}
	if len(listed) != 1 || listed[0].UIDValidity == 0 || !listed[0].HasAttachments {
		t.Fatalf("ListMessages = %+v, want 1 unread message with UIDValidity and HasAttachments", listed)
	}

	detail, err := prov.ReadMessage(ctx, cfg, mail.ReadRequest{Folder: "INBOX", UID: uid})
	if err != nil {
		t.Fatalf("ReadMessage: %v", err)
	}
	if detail.UIDValidity != listed[0].UIDValidity {
		t.Errorf("ReadMessage UIDValidity = %d, want %d", detail.UIDValidity, listed[0].UIDValidity)
	}
	if !strings.Contains(detail.Body, "Main message body.") || strings.Contains(detail.Body, "Nested content.") {
		t.Errorf("unexpected body = %q", detail.Body)
	}

	batch, err := prov.FetchMessageBatch(ctx, cfg, "INBOX", []uint32{uid}, false, 25<<20, func(string, string, int64) bool { return true })
	if err != nil || len(batch) != 1 {
		t.Fatalf("FetchMessageBatch = (%+v, %v)", batch, err)
	}
	if len(detail.Attachments) != 3 || len(batch[0].Attachments) != 3 {
		t.Fatalf("ReadMessage atts = %+v, batch atts = %+v, want 3 each", detail.Attachments, batch[0].Attachments)
	}
	var rfcPartID string
	for i := range detail.Attachments {
		da := detail.Attachments[i]
		ba := batch[0].Attachments[i]
		if da.PartID != ba.PartID || da.MIMEType != ba.MIMEType || da.Filename != ba.Filename || da.SizeBytes != ba.SizeBytes {
			t.Errorf("attachment[%d] mismatch: read=%+v batch=%+v", i, da, ba)
		}
		if da.MIMEType == "message/rfc822" {
			rfcPartID = da.PartID
		}
	}
	if rfcPartID == "" {
		t.Fatalf("missing message/rfc822 attachment in %+v", detail.Attachments)
	}

	fetched, err := prov.FetchAttachment(ctx, cfg, mail.FetchAttachmentRequest{
		Folder:              "INBOX",
		ExpectedUIDValidity: detail.UIDValidity,
		UID:                 uid,
		PartID:              rfcPartID,
		MaxBytes:            25 << 20,
	})
	if err != nil {
		t.Fatalf("FetchAttachment message/rfc822: %v", err)
	}
	if fetched.TooLarge || fetched.MIMEType != "message/rfc822" || !strings.Contains(string(fetched.Raw), "Nested content.") {
		t.Errorf("fetched message/rfc822 = (mime=%q tooLarge=%v raw=%q)", fetched.MIMEType, fetched.TooLarge, string(fetched.Raw))
	}

	// Verify \Seen remained unset after ListMessages, ReadMessage, FetchMessageBatch, and FetchAttachment.
	unread, err := prov.ListMessages(ctx, cfg, mail.ListRequest{Folder: "INBOX", UnreadOnly: true, Limit: 10})
	if err != nil || len(unread) != 1 || unread[0].UID != uid {
		t.Errorf("message was unexpectedly marked seen: unread=%+v err=%v", unread, err)
	}
}

func TestFetchAttachment25MiBBase64AndQuotedPrintableNoWireTruncation(t *testing.T) {
	const max25MiB = 25 << 20

	encodeBase64Wrapped := func(data []byte) string {
		raw := base64.StdEncoding.EncodeToString(data)
		const cols = 76
		var b strings.Builder
		b.Grow(len(raw) + (len(raw)/cols+1)*2)
		for i := 0; i < len(raw); i += cols {
			end := min(i+cols, len(raw))
			b.WriteString(raw[i:end])
			b.WriteString("\r\n")
		}
		return b.String()
	}

	buildMsg := func(encoding, filename, mimeType, bodyPayload string) string {
		return fmt.Sprintf("Date: Mon, 30 Nov 2026 10:00:00 +0000\r\n"+
			"From: Bob <bob@example.com>\r\n"+
			"To: Alice <alice@example.com>\r\n"+
			"Subject: Large Attachment Test\r\n"+
			"Message-ID: <large-1@example.com>\r\n"+
			"MIME-Version: 1.0\r\n"+
			"Content-Type: multipart/mixed; boundary=\"mix\"\r\n\r\n"+
			"--mix\r\n"+
			"Content-Type: text/plain; charset=utf-8\r\n\r\n"+
			"See attached.\r\n"+
			"--mix\r\n"+
			"Content-Type: %s; name=%q\r\n"+
			"Content-Disposition: attachment; filename=%q\r\n"+
			"Content-Transfer-Encoding: %s\r\n\r\n"+
			"%s\r\n--mix--\r\n", mimeType, filename, filename, encoding, bodyPayload)
	}

	t.Run("25 MiB base64 succeeds without wireCap clipping", func(t *testing.T) {
		defer runtime.GC()
		serverTLS, clientTLS := selfSignedTLS(t)
		mem, port := startMockIMAPServer(t, serverTLS, imap.CapSet{imap.CapIMAP4rev1: {}, imap.CapUIDPlus: {}})
		u := imapmemserver.NewUser("alice@example.com", "pw")
		mem.AddUser(u)
		_ = u.Create("INBOX", nil)

		payload := make([]byte, max25MiB)
		for i := range payload {
			payload[i] = byte(i*31 + 7)
		}
		wantSum := sha256.Sum256(payload)
		rawMsg := buildMsg("base64", "exact25.pdf", "application/pdf", encodeBase64Wrapped(payload))
		payload = nil
		uid := appendMemMessage(t, u, "INBOX", rawMsg)
		rawMsg = ""
		runtime.GC()

		prov := mail.NewIMAPSMTPProvider()
		cfg := mail.IMAPConfig{Host: "127.0.0.1", Port: port, Username: "alice@example.com", Secret: "pw", TLSConfig: clientTLS}
		got, err := prov.FetchAttachment(context.Background(), cfg, mail.FetchAttachmentRequest{
			Folder: "INBOX", UID: uid, PartID: "2", MaxBytes: max25MiB,
		})
		if err != nil {
			t.Fatalf("FetchAttachment 25MiB base64: %v", err)
		}
		if got.TooLarge || len(got.Raw) != max25MiB || sha256.Sum256(got.Raw) != wantSum {
			t.Fatalf("got tooLarge=%v len=%d shaMatch=%v", got.TooLarge, len(got.Raw), sha256.Sum256(got.Raw) == wantSum)
		}
	})

	t.Run("25 MiB + 1 byte base64 reports TooLarge", func(t *testing.T) {
		defer runtime.GC()
		serverTLS, clientTLS := selfSignedTLS(t)
		mem, port := startMockIMAPServer(t, serverTLS, imap.CapSet{imap.CapIMAP4rev1: {}, imap.CapUIDPlus: {}})
		u := imapmemserver.NewUser("alice@example.com", "pw")
		mem.AddUser(u)
		_ = u.Create("INBOX", nil)

		payload := make([]byte, max25MiB+1)
		payload[max25MiB] = 0xAA
		rawMsg := buildMsg("base64", "over25.pdf", "application/pdf", encodeBase64Wrapped(payload))
		payload = nil
		uid := appendMemMessage(t, u, "INBOX", rawMsg)
		rawMsg = ""
		runtime.GC()

		prov := mail.NewIMAPSMTPProvider()
		cfg := mail.IMAPConfig{Host: "127.0.0.1", Port: port, Username: "alice@example.com", Secret: "pw", TLSConfig: clientTLS}
		got, err := prov.FetchAttachment(context.Background(), cfg, mail.FetchAttachmentRequest{
			Folder: "INBOX", UID: uid, PartID: "2", MaxBytes: max25MiB,
		})
		if err != nil {
			t.Fatalf("FetchAttachment 25MiB+1 base64 err: %v", err)
		}
		if !got.TooLarge {
			t.Fatalf("expected TooLarge=true for 25MiB+1 base64, got len=%d", len(got.Raw))
		}
	})

	t.Run("25 MiB quoted-printable succeeds without wireCap clipping", func(t *testing.T) {
		defer runtime.GC()
		serverTLS, clientTLS := selfSignedTLS(t)
		mem, port := startMockIMAPServer(t, serverTLS, imap.CapSet{imap.CapIMAP4rev1: {}, imap.CapUIDPlus: {}})
		u := imapmemserver.NewUser("alice@example.com", "pw")
		mem.AddUser(u)
		_ = u.Create("INBOX", nil)

		payload := bytes.Repeat([]byte{0xC3, 0xA9, 0xE2, 0x82}, max25MiB/4)
		wantSum := sha256.Sum256(payload)
		var qpBuf bytes.Buffer
		qpBuf.Grow(max25MiB * 3)
		w := quotedprintable.NewWriter(&qpBuf)
		_, _ = w.Write(payload)
		_ = w.Close()
		payload = nil
		rawMsg := buildMsg("quoted-printable", "exact25.txt", "text/plain", qpBuf.String())
		qpBuf = bytes.Buffer{}
		uid := appendMemMessage(t, u, "INBOX", rawMsg)
		rawMsg = ""
		runtime.GC()

		prov := mail.NewIMAPSMTPProvider()
		cfg := mail.IMAPConfig{Host: "127.0.0.1", Port: port, Username: "alice@example.com", Secret: "pw", TLSConfig: clientTLS}
		got, err := prov.FetchAttachment(context.Background(), cfg, mail.FetchAttachmentRequest{
			Folder: "INBOX", UID: uid, PartID: "2", MaxBytes: max25MiB,
		})
		if err != nil {
			t.Fatalf("FetchAttachment 25MiB quoted-printable: %v", err)
		}
		if got.TooLarge || len(got.Raw) != max25MiB || sha256.Sum256(got.Raw) != wantSum {
			t.Fatalf("got tooLarge=%v len=%d shaMatch=%v", got.TooLarge, len(got.Raw), sha256.Sum256(got.Raw) == wantSum)
		}
	})
}
