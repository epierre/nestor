//go:build integration

package mailintake_test

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math/big"
	"net"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapserver"
	"github.com/emersion/go-imap/v2/imapserver/imapmemserver"
	"github.com/emersion/go-msgauth/dkim"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/epierre/nestor/internal/agent"
	"github.com/epierre/nestor/internal/approval"
	"github.com/epierre/nestor/internal/channel"
	"github.com/epierre/nestor/internal/credentials"
	"github.com/epierre/nestor/internal/identity"
	"github.com/epierre/nestor/internal/mail"
	"github.com/epierre/nestor/internal/mailindex"
	"github.com/epierre/nestor/internal/mailintake"
	"github.com/epierre/nestor/internal/model"
	"github.com/epierre/nestor/internal/store"
	"github.com/epierre/nestor/internal/store/postgres"
	"github.com/epierre/nestor/internal/testutil"
	"github.com/epierre/nestor/internal/tools"
)

func openIntegrationDB(t *testing.T) (*pgxpool.Pool, string) {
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
	return pool, serverURL
}

func selfSignedTLS(t *testing.T) (*tls.Config, *tls.Config) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	tmpl := x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "127.0.0.1"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageKeyEncipherment | x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
	}
	der, err := x509.CreateCertificate(rand.Reader, &tmpl, &tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("CreateCertificate: %v", err)
	}
	cert := tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
	pool := x509.NewCertPool()
	parsed, _ := x509.ParseCertificate(der)
	pool.AddCert(parsed)
	return &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12},
		&tls.Config{RootCAs: pool, ServerName: "127.0.0.1", MinVersion: tls.VersionTLS12}
}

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

type e2eCards struct {
	mu    sync.Mutex
	cards []struct {
		user   identity.UserID
		chatID int64
		action store.PendingAction
	}
}

func (c *e2eCards) SendApprovalCard(ctx context.Context, action store.PendingAction) error {
	user, _ := identity.UserFrom(ctx)
	chatID, _ := channel.ChatFrom(ctx)
	c.mu.Lock()
	defer c.mu.Unlock()
	c.cards = append(c.cards, struct {
		user   identity.UserID
		chatID int64
		action store.PendingAction
	}{user: user, chatID: chatID, action: action})
	return nil
}

type e2eNotifier struct {
	mu    sync.Mutex
	notes []string
}

func (n *e2eNotifier) NotifyUser(_ context.Context, _ identity.UserID, text string) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.notes = append(n.notes, text)
	return nil
}

func TestMailOwnerIntakeE2ETwoUsersListenNotifyAndRestartRecovery(t *testing.T) {
	pool, dbURL := openIntegrationDB(t)
	ctx := context.Background()
	st := postgres.New(pool)
	idx := postgres.NewMailIndexStore(pool)

	if err := st.SyncAllowlist(ctx, "telegram", []postgres.AllowedIdentity{
		{ExternalID: "1001", DisplayName: "Alice"},
		{ExternalID: "1002", DisplayName: "Bob"},
	}); err != nil {
		t.Fatalf("SyncAllowlist: %v", err)
	}
	userA, _ := st.ResolveIdentity(ctx, "telegram", "1001")
	userB, _ := st.ResolveIdentity(ctx, "telegram", "1002")

	sealer, _ := credentials.NewSealer(bytes.Repeat([]byte{3}, credentials.KeySize))
	serverTLS, clientTLS := selfSignedTLS(t)
	mem := imapmemserver.New()
	srv := imapserver.New(&imapserver.Options{
		NewSession: func(*imapserver.Conn) (imapserver.Session, *imapserver.GreetingData, error) {
			return mem.NewSession(), nil, nil
		},
		Caps: imap.CapSet{imap.CapIMAP4rev1: {}, imap.CapIMAP4rev2: {}, imap.CapIdle: {}},
	})
	ln, err := tls.Listen("tcp", "127.0.0.1:0", serverTLS)
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close(); _ = ln.Close() })
	imapPort := ln.Addr().(*net.TCPAddr).Port

	imapUsers := make(map[identity.UserID]*imapmemserver.User)
	for _, tc := range []struct {
		user      identity.UserID
		ownerAddr string
		nestAddr  string
	}{
		{userA, "alice@example.com", "nestor-a@example.com"},
		{userB, "bob@example.org", "nestor-b@example.org"},
	} {
		uCtx := identity.WithUser(ctx, tc.user)
		u := imapmemserver.NewUser(tc.nestAddr, "imap-pw")
		mem.AddUser(u)
		_ = u.Create("INBOX", nil)
		imapUsers[tc.user] = u

		_, _ = st.UpsertMailAccount(uCtx, tc.user, store.MailAccount{
			Account: "personal", Role: store.MailRolePersonal, Address: tc.ownerAddr,
			IMAPHost: "127.0.0.1", IMAPPort: imapPort, IMAPUsername: tc.ownerAddr,
		})
		_, _ = st.UpsertMailAccount(uCtx, tc.user, store.MailAccount{
			Account: "nestor", Role: store.MailRoleAssistant, Address: tc.nestAddr, DisplayName: "Nestor",
			IMAPHost: "127.0.0.1", IMAPPort: imapPort, IMAPUsername: tc.nestAddr,
			SMTPHost: "smtp.example.com", SMTPPort: 465, SMTPTLS: store.SMTPTLSImplicit, SMTPUsername: tc.nestAddr,
		})
		ctI, nI, _ := sealer.Seal(tc.user, mail.IMAPCredentialKey("nestor"), []byte("imap-pw"))
		_ = st.SetCredential(uCtx, tc.user, mail.IMAPCredentialKey("nestor"), ctI, nI)
		ctS, nS, _ := sealer.Seal(tc.user, mail.SMTPCredentialKey("nestor"), []byte("smtp-pw"))
		_ = st.SetCredential(uCtx, tc.user, mail.SMTPCredentialKey("nestor"), ctS, nS)
	}

	rawA := []byte("From: alice@example.com\r\nTo: nestor-a@example.com\r\nSubject: Forwarded task\r\nDate: " +
		time.Now().UTC().Format(time.RFC1123Z) + "\r\nMessage-ID: <a1@example.com>\r\n\r\nNotify me.\r\n")
	signedA, txtA := signTestEmail(t, "example.com", "s1", rawA)
	rawB := []byte("From: bob@example.org\r\nTo: nestor-b@example.org\r\nSubject: Bob task\r\nDate: " +
		time.Now().UTC().Format(time.RFC1123Z) + "\r\nMessage-ID: <b1@example.org>\r\n\r\nBob ping.\r\n")
	signedB, txtB := signTestEmail(t, "example.org", "s1", rawB)

	uA := imapUsers[userA]
	_, _ = uA.Append("INBOX", bytes.NewReader(signedA), &imap.AppendOptions{Time: time.Now()})

	imapProv := mail.NewIMAPSMTPProvider()
	idxWorker := &mailindex.Worker{Store: idx, Sealer: sealer, Provider: imapProv, TLSConfig: clientTLS}

	// Sync User A arrival while nestor listener is running (LISTEN/NOTIFY path).
	reg := tools.NewRegistry()
	var criticalExecutions int
	_ = tools.RegisterDemoTools(reg, true, func(context.Context, identity.UserID, string) error {
		criticalExecutions++
		return nil
	})
	gate := approval.New(st, reg, time.Hour)
	cards := &e2eCards{}
	smtpFake := &testutil.FakeMailProvider{}
	dmCtxFn := func(c context.Context, user identity.UserID) (context.Context, error) {
		ext, err := st.ExternalIdentity(identity.WithUser(c, user), user, "telegram")
		if err != nil {
			return c, err
		}
		var chatID int64
		_, _ = fmt.Sscan(ext, &chatID)
		return channel.WithChat(identity.WithUser(c, user), chatID), nil
	}

	modelClient := &testutil.FakeModel{Reply: func(req model.CompletionRequest) (model.CompletionResponse, error) {
		last := req.Messages[len(req.Messages)-1]
		if last.Role == model.RoleUser && strings.Contains(last.Content, "Notify me.") {
			return model.CompletionResponse{ToolCalls: []model.ToolCall{{
				ID: "tc1", Name: "notify_self", Arguments: json.RawMessage(`{"text":"Approve me"}`),
			}}}, nil
		}
		return model.CompletionResponse{Content: "Approval card sent to Telegram."}, nil
	}}
	ag := agent.New(modelClient, st, agent.Options{
		Model: "cheap", SystemPrompt: "You are Nestor.", HistoryLimit: 20, MaxIterations: 4,
		Tools: reg, Approvals: gate, Cards: cards,
	})
	intakeWorker := &mailintake.Worker{
		Store: st, Sealer: sealer, Provider: smtpFake, Agent: ag, Notifier: &e2eNotifier{},
		DMContext: dmCtxFn,
		LookupTXT: func(_ context.Context, domain string) ([]string, error) {
			if domain == "s1._domainkey.example.com" {
				return []string{txtA}, nil
			}
			return []string{txtB}, nil
		},
	}

	lCtx, lCancel := context.WithCancel(ctx)
	lDone := make(chan struct{})
	go func() {
		mailintake.RunListenerAndSweeper(lCtx, dbURL, intakeWorker, st, cards, dmCtxFn, 10*time.Second, nil)
		close(lDone)
	}()

	time.Sleep(150 * time.Millisecond)
	if err := idxWorker.SyncOnce(ctx); err != nil {
		t.Fatalf("idxWorker.SyncOnce A: %v", err)
	}

	deadline := time.After(5 * time.Second)
	for len(smtpFake.SendCalls()) < 1 {
		select {
		case <-deadline:
			lCancel()
			<-lDone
			t.Fatal("timed out waiting for LISTEN/NOTIFY delivery for user A")
		case <-time.After(25 * time.Millisecond):
		}
	}
	lCancel()
	<-lDone

	if criticalExecutions != 0 {
		t.Fatalf("criticalExecutions = %d, want 0 without Telegram tap", criticalExecutions)
	}
	cards.mu.Lock()
	if len(cards.cards) != 1 || cards.cards[0].user != userA || cards.cards[0].chatID != 1001 {
		t.Fatalf("unexpected cards: %+v", cards.cards)
	}
	cards.mu.Unlock()

	// Missed-NOTIFY recovery: append User B email while listener is stopped, sync, then restart sweeper.
	uB := imapUsers[userB]
	_, _ = uB.Append("INBOX", bytes.NewReader(signedB), &imap.AppendOptions{Time: time.Now()})
	if err := idxWorker.SyncOnce(ctx); err != nil {
		t.Fatalf("idxWorker.SyncOnce B: %v", err)
	}
	if err := intakeWorker.SweepAll(ctx); err != nil {
		t.Fatalf("restart SweepAll B: %v", err)
	}
	sends := smtpFake.SendCalls()
	if len(sends) != 2 || !slicesContains(sends[1].Req.Recipients, "bob@example.org") {
		t.Fatalf("expected 2nd reply to bob@example.org, got %+v", sends)
	}
}

func slicesContains(s []string, v string) bool {
	for _, x := range s {
		if x == v {
			return true
		}
	}
	return false
}
