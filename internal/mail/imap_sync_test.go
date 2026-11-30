package mail_test

import (
	"bufio"
	"context"
	"crypto/tls"
	"fmt"
	"net"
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
