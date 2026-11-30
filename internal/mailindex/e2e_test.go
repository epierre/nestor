//go:build integration

package mailindex_test

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapserver"
	"github.com/emersion/go-imap/v2/imapserver/imapmemserver"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/epierre/nestor/internal/credentials"
	"github.com/epierre/nestor/internal/identity"
	"github.com/epierre/nestor/internal/mail"
	"github.com/epierre/nestor/internal/mailindex"
	"github.com/epierre/nestor/internal/mailindex/extract"
	"github.com/epierre/nestor/internal/sandbox"
	"github.com/epierre/nestor/internal/store"
	"github.com/epierre/nestor/internal/store/postgres"
	"github.com/epierre/nestor/internal/tools"
)

func openIntegrationDB(t *testing.T) *pgxpool.Pool {
	t.Helper()
	ctx := context.Background()
	serverURL := os.Getenv("TEST_DATABASE_URL")
	if serverURL == "" {
		data, err := os.ReadFile("../../deploy/docker-compose.yml")
		if err != nil {
			t.Fatalf("read compose file: %v", err)
		}
		match := regexp.MustCompile(`(?m)^\s*image:\s*(pgvector/\S+)`).FindSubmatch(data)
		if match == nil {
			t.Fatal("no pgvector image in deploy/docker-compose.yml")
		}
		out, err := exec.Command("docker", "run", "-d", "--rm",
			"-e", "POSTGRES_PASSWORD=test-password",
			"-p", "127.0.0.1::5432",
			string(match[1])).Output()
		if err != nil {
			t.Fatalf("docker run postgres: %v", err)
		}
		id := strings.TrimSpace(string(out))
		t.Cleanup(func() { _ = exec.Command("docker", "rm", "-f", id).Run() })

		portOut, err := exec.Command("docker", "port", id, "5432/tcp").Output()
		if err != nil {
			t.Fatalf("docker port: %v", err)
		}
		addr, _, _ := strings.Cut(strings.TrimSpace(string(portOut)), "\n")
		serverURL = "postgres://postgres:test-password@" + addr + "/postgres?sslmode=disable"

		deadline := time.Now().Add(time.Minute)
		for {
			c, err := pgx.Connect(ctx, serverURL)
			if err == nil {
				_ = c.Close(ctx)
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("wait for Postgres: %v", err)
			}
			time.Sleep(200 * time.Millisecond)
		}
	}

	pool, err := pgxpool.New(ctx, serverURL)
	if err != nil {
		t.Fatalf("pgxpool.New: %v", err)
	}
	t.Cleanup(pool.Close)
	if err := postgres.Migrate(ctx, pool); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	return pool
}

func e2eSelfSignedTLS(t *testing.T) (serverCfg, clientCfg *tls.Config) {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	serial, _ := rand.Int(rand.Reader, big.NewInt(1<<62))
	tmpl := x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: "127.0.0.1"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageKeyEncipherment | x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
	}
	der, err := x509.CreateCertificate(rand.Reader, &tmpl, &tmpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatal(err)
	}
	cert := tls.Certificate{Certificate: [][]byte{der}, PrivateKey: priv}
	pool := x509.NewCertPool()
	parsed, _ := x509.ParseCertificate(der)
	pool.AddCert(parsed)
	return &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12},
		&tls.Config{RootCAs: pool, ServerName: "127.0.0.1", MinVersion: tls.VersionTLS12}
}

func startE2EIMAP(t *testing.T, serverTLS *tls.Config, username, password string) (*imapmemserver.User, int) {
	t.Helper()
	mem := imapmemserver.New()
	u := imapmemserver.NewUser(username, password)
	mem.AddUser(u)
	if err := u.Create("INBOX", nil); err != nil {
		t.Fatal(err)
	}
	srv := imapserver.New(&imapserver.Options{
		NewSession: func(*imapserver.Conn) (imapserver.Session, *imapserver.GreetingData, error) {
			return mem.NewSession(), nil, nil
		},
		Caps: imap.CapSet{
			imap.CapIMAP4rev1:  {},
			imap.CapIMAP4rev2:  {},
			imap.CapSpecialUse: {},
			imap.CapUIDPlus:    {},
		},
	})
	ln, err := tls.Listen("tcp", "127.0.0.1:0", serverTLS)
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() {
		_ = srv.Close()
		_ = ln.Close()
	})
	return u, ln.Addr().(*net.TCPAddr).Port
}

func buildDOCXBytes(t *testing.T, text string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	w, err := zw.Create("word/document.xml")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = fmt.Fprintf(w, `<w:document xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main"><w:body><w:p><w:r><w:t>%s</w:t></w:r></w:p></w:body></w:document>`, text)
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestEndToEndSyncAndMultilingualSearch(t *testing.T) {
	ctx := context.Background()
	pool := openIntegrationDB(t)
	st := postgres.New(pool)

	const indexerPassword = "e2e-indexer-password-xyz"
	if err := postgres.ProvisionMailIndexerRole(ctx, pool, indexerPassword); err != nil {
		t.Fatalf("ProvisionMailIndexerRole: %v", err)
	}

	idxCfg := pool.Config().Copy()
	idxCfg.ConnConfig.User = "mail_indexer"
	idxCfg.ConnConfig.Password = indexerPassword
	idxPool, err := pgxpool.NewWithConfig(ctx, idxCfg)
	if err != nil {
		t.Fatalf("connect as mail_indexer: %v", err)
	}
	t.Cleanup(idxPool.Close)
	idxStore := postgres.NewMailIndexStore(idxPool)

	if err := st.SyncAllowlist(ctx, "telegram", []postgres.AllowedIdentity{
		{ExternalID: "101", DisplayName: "Alice"},
		{ExternalID: "102", DisplayName: "Bob"},
	}); err != nil {
		t.Fatalf("SyncAllowlist: %v", err)
	}
	aliceID, err := st.ResolveIdentity(ctx, "telegram", "101")
	if err != nil {
		t.Fatal(err)
	}
	bobID, err := st.ResolveIdentity(ctx, "telegram", "102")
	if err != nil {
		t.Fatal(err)
	}
	ctxA := identity.WithUser(ctx, aliceID)
	ctxB := identity.WithUser(ctx, bobID)

	sealer, err := credentials.NewSealer(bytes.Repeat([]byte{9}, credentials.KeySize))
	if err != nil {
		t.Fatal(err)
	}

	serverTLS, clientTLS := e2eSelfSignedTLS(t)
	userAlice, portAlice := startE2EIMAP(t, serverTLS, "alice@example.com", "alice-imap-pw")
	userBob, portBob := startE2EIMAP(t, serverTLS, "bob@example.com", "bob-imap-pw")

	for _, tc := range []struct {
		ctx    context.Context
		user   identity.UserID
		addr   string
		port   int
		secret string
	}{
		{ctxA, aliceID, "alice@example.com", portAlice, "alice-imap-pw"},
		{ctxB, bobID, "bob@example.com", portBob, "bob-imap-pw"},
	} {
		if _, err := st.UpsertMailAccount(tc.ctx, tc.user, store.MailAccount{
			Account:      "primary",
			Role:         store.MailRolePersonal,
			Address:      tc.addr,
			IMAPHost:     "127.0.0.1",
			IMAPPort:     tc.port,
			IMAPUsername: tc.addr,
		}); err != nil {
			t.Fatal(err)
		}
		ct, nonce, err := sealer.Seal(tc.user, mail.IMAPCredentialKey("primary"), []byte(tc.secret))
		if err != nil {
			t.Fatal(err)
		}
		if err := st.SetCredential(tc.ctx, tc.user, mail.IMAPCredentialKey("primary"), ct, nonce); err != nil {
			t.Fatal(err)
		}
	}

	// Seed Alice's mailbox (French email, English .docx attachment, German PDF + scanned PDF, .ics).
	frRaw := "Date: Mon, 30 Nov 2026 08:00:00 +0000\r\nFrom: EDF <facturation@edf.fr>\r\nTo: alice@example.com\r\nSubject: Relevé d'électricité\r\nMessage-ID: <fr@e2e.test>\r\nContent-Type: text/plain; charset=utf-8\r\n\r\nVotre facture d'électricité est disponible.\r\n"
	if _, err := userAlice.Append("INBOX", strings.NewReader(frRaw), &imap.AppendOptions{}); err != nil {
		t.Fatal(err)
	}

	docxB64 := base64.StdEncoding.EncodeToString(buildDOCXBytes(t, "Annual electricity invoice total 240 EUR"))
	enRaw := "Date: Mon, 30 Nov 2026 09:00:00 +0000\r\nFrom: PowerCo <support@power.example>\r\nTo: alice@example.com\r\nSubject: Annual statement\r\nMessage-ID: <en@e2e.test>\r\nMIME-Version: 1.0\r\nContent-Type: multipart/mixed; boundary=\"enmix\"\r\n\r\n--enmix\r\nContent-Type: text/plain; charset=utf-8\r\n\r\nPlease see the Word attachment.\r\n--enmix\r\nContent-Type: application/vnd.openxmlformats-officedocument.wordprocessingml.document; name=\"summary.docx\"\r\nContent-Disposition: attachment; filename=\"summary.docx\"\r\nContent-Transfer-Encoding: base64\r\n\r\n" + docxB64 + "\r\n--enmix--\r\n"
	if _, err := userAlice.Append("INBOX", strings.NewReader(enRaw), &imap.AppendOptions{}); err != nil {
		t.Fatal(err)
	}

	pdfTextB64 := base64.StdEncoding.EncodeToString([]byte("%PDF-1.4\nTEXT_LAYER_MARKER"))
	pdfScanB64 := base64.StdEncoding.EncodeToString([]byte("%PDF-1.4\nSCANNED_IMAGE_ONLY"))
	deRaw := "Date: Mon, 30 Nov 2026 10:00:00 +0000\r\nFrom: Stadtwerke <billing@stadtwerke.de>\r\nTo: alice@example.com\r\nSubject: Ihre Dokumente\r\nMessage-ID: <de@e2e.test>\r\nMIME-Version: 1.0\r\nContent-Type: multipart/mixed; boundary=\"demix\"\r\n\r\n--demix\r\nContent-Type: text/plain; charset=utf-8\r\n\r\nAnbei finden Sie zwei PDFs.\r\n--demix\r\nContent-Type: application/pdf; name=\"Stromrechnung_2025.pdf\"\r\nContent-Disposition: attachment; filename=\"Stromrechnung_2025.pdf\"\r\nContent-Transfer-Encoding: base64\r\n\r\n" + pdfTextB64 + "\r\n--demix\r\nContent-Type: application/pdf; name=\"scan_2026.pdf\"\r\nContent-Disposition: attachment; filename=\"scan_2026.pdf\"\r\nContent-Transfer-Encoding: base64\r\n\r\n" + pdfScanB64 + "\r\n--demix--\r\n"
	if _, err := userAlice.Append("INBOX", strings.NewReader(deRaw), &imap.AppendOptions{Flags: []imap.Flag{"tax-2026"}}); err != nil {
		t.Fatal(err)
	}

	// Seed Bob's mailbox with overlapping terms so isolation is proven end-to-end.
	bobRaw := "Date: Mon, 30 Nov 2026 11:00:00 +0000\r\nFrom: Secret <bob-secret@example.com>\r\nTo: bob@example.com\r\nSubject: Bob secret electricity Stromrechnung électricité\r\nMessage-ID: <bob@e2e.test>\r\nContent-Type: text/plain; charset=utf-8\r\n\r\nOnly Bob should see this.\r\n"
	if _, err := userBob.Append("INBOX", strings.NewReader(bobRaw), &imap.AppendOptions{Flags: []imap.Flag{"tax-2026"}}); err != nil {
		t.Fatal(err)
	}

	// Fake sandboxd /extract-pdf endpoint simulating pdftotext output for text-layer vs scanned PDFs.
	sandboxSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/extract-pdf" || r.Method != http.MethodPost {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		raw, _ := io.ReadAll(r.Body)
		var res sandbox.PDFResult
		if bytes.Contains(raw, []byte("TEXT_LAYER_MARKER")) {
			res.Text = "Jahresabrechnung Verbrauch 2025"
		}
		_ = json.NewEncoder(w).Encode(res)
	}))
	defer sandboxSrv.Close()

	prov := mail.NewIMAPSMTPProvider()
	worker := &mailindex.Worker{
		Store:     idxStore,
		Sealer:    sealer,
		Provider:  prov,
		PDF:       extract.NewPDFClient(sandboxSrv.URL),
		TLSConfig: clientTLS,
	}
	if err := worker.SyncOnce(ctx); err != nil {
		t.Fatalf("SyncOnce: %v", err)
	}

	// Wire mail_search tool through tools.Registry for Alice and Bob.
	reg := tools.NewRegistry()
	for _, tl := range mail.Tools(st, sealer, prov, time.UTC, time.Now) {
		if err := reg.Register(tl); err != nil {
			t.Fatal(err)
		}
	}
	searchTool, err := reg.Lookup("mail_search")
	if err != nil {
		t.Fatal(err)
	}

	// 1. Alice searches FR/EN/DE in one call: matches FR unaccent, EN .docx, and DE PDF + filename compound.
	argsAll := json.RawMessage(`{
		"queries": [
			{"lang": "fr", "q": "electricite"},
			{"lang": "en", "q": "electricity"},
			{"lang": "de", "q": "rechnung"}
		]
	}`)
	if err := reg.Validate("mail_search", argsAll); err != nil {
		t.Fatalf("Validate argsAll: %v", err)
	}
	resA, err := searchTool.Execute(ctxA, argsAll)
	if err != nil {
		t.Fatalf("Execute mail_search Alice: %v", err)
	}
	for _, want := range []string{
		"Relevé d'électricité",
		`matched in attachment "summary.docx"`,
		`matched in attachment "Stromrechnung_2025.pdf"`,
	} {
		if !strings.Contains(resA.Content, want) {
			t.Errorf("Alice mail_search missing %q in:\n%s", want, resA.Content)
		}
	}
	if strings.Contains(resA.Content, "Bob") {
		t.Errorf("Alice mail_search leaked Bob's email:\n%s", resA.Content)
	}

	// 2. Scanned PDF recorded as empty and still searchable by filename; label tax-2026 filters properly.
	argsLabel := json.RawMessage(`{"filename": "scan_2026", "labels": ["tax-2026"]}`)
	if err := reg.Validate("mail_search", argsLabel); err != nil {
		t.Fatal(err)
	}
	resLabel, err := searchTool.Execute(ctxA, argsLabel)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(resLabel.Content, `matched in attachment "scan_2026.pdf"`) {
		t.Errorf("expected scanned PDF filename match in:\n%s", resLabel.Content)
	}

	// 3. Bob sees only Bob's email.
	resB, err := searchTool.Execute(ctxB, argsAll)
	if err != nil {
		t.Fatalf("Execute mail_search Bob: %v", err)
	}
	if !strings.Contains(resB.Content, "Only Bob should see this") || strings.Contains(resB.Content, "EDF") {
		t.Errorf("unexpected Bob mail_search output:\n%s", resB.Content)
	}

	// 4. Verify \Seen flag was never modified on Alice's IMAP messages.
	listed, err := prov.ListMessages(ctx, mail.IMAPConfig{
		Host: "127.0.0.1", Port: portAlice, Username: "alice@example.com", Secret: "alice-imap-pw", TLSConfig: clientTLS,
	}, mail.ListRequest{Folder: "INBOX", UnreadOnly: true, Limit: 10})
	if err != nil || len(listed) != 3 {
		t.Errorf("expected all 3 Alice messages to remain unread on IMAP, got %d (err=%v)", len(listed), err)
	}
}
