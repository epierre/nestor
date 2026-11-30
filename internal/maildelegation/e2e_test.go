//go:build integration

package maildelegation_test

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
	"errors"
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

	"github.com/epierre/nestor/internal/approval"
	"github.com/epierre/nestor/internal/channel"
	"github.com/epierre/nestor/internal/credentials"
	"github.com/epierre/nestor/internal/identity"
	"github.com/epierre/nestor/internal/mail"
	"github.com/epierre/nestor/internal/maildelegation"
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
	dbName := fmt.Sprintf("nestor_test_%d", time.Now().UnixNano())
	if _, err := pool.Exec(ctx, "CREATE DATABASE "+dbName); err != nil {
		pool.Close()
		t.Fatalf("CREATE DATABASE: %v", err)
	}
	pool.Close()

	dbURL := strings.Replace(serverURL, "/postgres?", "/"+dbName+"?", 1)
	if dbURL == serverURL {
		dbURL = strings.TrimSuffix(serverURL, "/postgres") + "/" + dbName
	}
	dbPool, err := pgxpool.New(ctx, dbURL)
	if err != nil {
		t.Fatalf("pgxpool.New(db): %v", err)
	}
	if err := postgres.Migrate(ctx, dbPool); err != nil {
		dbPool.Close()
		t.Fatalf("postgres.Migrate: %v", err)
	}
	t.Cleanup(func() {
		dbPool.Close()
		admin, err := pgxpool.New(context.Background(), serverURL)
		if err == nil {
			_, _ = admin.Exec(context.Background(), "DROP DATABASE IF EXISTS "+dbName+" WITH (FORCE)")
			admin.Close()
		}
	})
	return dbPool, dbURL
}

func selfSignedTLS(t *testing.T) (*tls.Config, *tls.Config) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "127.0.0.1"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageKeyEncipherment | x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert := tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
	pool := x509.NewCertPool()
	parsed, _ := x509.ParseCertificate(der)
	pool.AddCert(parsed)
	return &tls.Config{Certificates: []tls.Certificate{cert}}, &tls.Config{RootCAs: pool, ServerName: "127.0.0.1"}
}

func signTestEmail(t *testing.T, domain, selector string, raw []byte) ([]byte, string) {
	t.Helper()
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	pubDER, err := x509.MarshalPKIXPublicKey(&priv.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	txt := "v=DKIM1; k=rsa; p=" + base64.StdEncoding.EncodeToString(pubDER)
	var out bytes.Buffer
	if err := dkim.Sign(&out, bytes.NewReader(raw), &dkim.SignOptions{
		Domain: domain, Selector: selector, Signer: priv,
	}); err != nil {
		t.Fatalf("dkim.Sign: %v", err)
	}
	return out.Bytes(), txt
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

type e2eCalendar struct {
	mu      sync.Mutex
	busy    []maildelegation.BusyWindow
	created []maildelegation.CalendarEventInput
}

func (c *e2eCalendar) ListBusyWindows(_ context.Context, _ identity.UserID, _, _ time.Time) ([]maildelegation.BusyWindow, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]maildelegation.BusyWindow(nil), c.busy...), nil
}

func (c *e2eCalendar) CreateEvent(_ context.Context, _ identity.UserID, ev maildelegation.CalendarEventInput) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.created = append(c.created, ev)
	return nil
}

type e2eNotifier struct {
	mu   sync.Mutex
	msgs []string
}

func (n *e2eNotifier) NotifyUser(_ context.Context, _ identity.UserID, text string) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.msgs = append(n.msgs, text)
	return nil
}

func TestTrustedDelegationE2ETwoUsers(t *testing.T) {
	pool, _ := openIntegrationDB(t)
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

	sealer, _ := credentials.NewSealer(bytes.Repeat([]byte{4}, credentials.KeySize))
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

	ctxA := identity.WithUser(ctx, userA)
	ctxB := identity.WithUser(ctx, userB)
	if _, err := st.UpsertTrustedContact(ctxA, userA, store.TrustedEmailContact{
		Email:        "colleague@partner.example",
		DisplayName:  "Partner",
		Enabled:      true,
		Capabilities: []string{store.CapabilityScheduleMeeting, store.CapabilityIntakeRequest},
	}); err != nil {
		t.Fatalf("UpsertTrustedContact A: %v", err)
	}

	// User B must not see User A's trusted contact.
	if bList, err := st.ListTrustedContacts(ctxB, userB); err != nil || len(bList) != 0 {
		t.Fatalf("expected User B trusted contacts empty, got %+v, err=%v", bList, err)
	}

	rawA := []byte("From: colleague@partner.example\r\nTo: nestor-a@example.com\r\nSubject: Meet & Deck\r\nDate: " +
		time.Now().UTC().Format(time.RFC1123Z) + "\r\nMessage-ID: <p1@partner.example>\r\n\r\nCan we meet Dec 2 at 14:00? Also send me the Q4 deck.\r\n")
	signedA, txtPartner := signTestEmail(t, "partner.example", "s1", rawA)
	rawB := []byte("From: colleague@partner.example\r\nTo: nestor-b@example.org\r\nSubject: Bob probe\r\nDate: " +
		time.Now().UTC().Format(time.RFC1123Z) + "\r\nMessage-ID: <p2@partner.example>\r\n\r\nMeet?\r\n")
	signedB, _ := signTestEmail(t, "partner.example", "s1", rawB)

	_, _ = imapUsers[userA].Append("INBOX", bytes.NewReader(signedA), &imap.AppendOptions{Time: time.Now()})
	_, _ = imapUsers[userB].Append("INBOX", bytes.NewReader(signedB), &imap.AppendOptions{Time: time.Now()})

	imapProv := mail.NewIMAPSMTPProvider()
	idxWorker := &mailindex.Worker{Store: idx, Sealer: sealer, Provider: imapProv, TLSConfig: clientTLS}
	if err := idxWorker.SyncOnce(ctx); err != nil {
		t.Fatalf("idxWorker.SyncOnce: %v", err)
	}

	smtpFake := &testutil.FakeMailProvider{}
	cal := &e2eCalendar{
		busy: []maildelegation.BusyWindow{{
			Start: time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC),
			End:   time.Date(2026, 12, 2, 11, 0, 0, 0, time.UTC),
		}},
	}
	notifier := &e2eNotifier{}
	deps := maildelegation.ReceptionistDeps{
		Store: st, Sealer: sealer, Provider: smtpFake, Calendar: cal, Notifier: notifier, Loc: time.UTC,
	}

	reg := tools.NewRegistry()
	if err := reg.Register(maildelegation.NewProposeMeetingTool(deps)); err != nil {
		t.Fatalf("Register propose_trusted_meeting: %v", err)
	}
	gate := approval.New(st, reg, time.Hour)
	cards := &e2eCards{}

	turn := 0
	modelClient := &testutil.FakeModel{Reply: func(req model.CompletionRequest) (model.CompletionResponse, error) {
		turn++
		switch turn {
		case 1:
			return model.CompletionResponse{ToolCalls: []model.ToolCall{{
				ID:        "t1",
				Name:      "calendar_free_busy",
				Arguments: json.RawMessage(`{"start_date":"2026-12-02","end_date":"2026-12-02"}`),
			}}}, nil
		case 2:
			return model.CompletionResponse{ToolCalls: []model.ToolCall{{
				ID:        "t2",
				Name:      "intake_add_request",
				Arguments: json.RawMessage(`{"summary":"Send Q4 deck to Partner"}`),
			}}}, nil
		case 3:
			return model.CompletionResponse{ToolCalls: []model.ToolCall{{
				ID:   "t3",
				Name: "propose_trusted_meeting",
				Arguments: json.RawMessage(`{
					"start":"2026-12-02T14:00:00Z",
					"end":"2026-12-02T15:00:00Z",
					"title":"Sync with Partner",
					"confirmation_note":"Confirmed for Dec 2 at 14:00 UTC.",
					"contact_email":"colleague@partner.example",
					"account":"nestor",
					"thread_key":"<p1@partner.example>"
				}`),
			}}}, nil
		default:
			return model.CompletionResponse{Content: "Pending owner confirmation for 14:00 UTC; Q4 deck request noted."}, nil
		}
	}}

	delHandler := maildelegation.NewHandler(deps, modelClient, "cheap", 20, 6, gate, cards, nil)
	dmCtxFn := func(c context.Context, user identity.UserID) (context.Context, error) {
		ext, err := st.ExternalIdentity(identity.WithUser(c, user), user, "telegram")
		if err != nil {
			return c, err
		}
		var chatID int64
		_, _ = fmt.Sscan(ext, &chatID)
		return channel.WithChat(identity.WithUser(c, user), chatID), nil
	}

	intakeWorker := &mailintake.Worker{
		Store:      st,
		Sealer:     sealer,
		Provider:   smtpFake,
		Delegation: delHandler,
		Notifier:   notifier,
		DMContext:  dmCtxFn,
		LookupTXT: func(_ context.Context, domain string) ([]string, error) {
			if domain == "s1._domainkey.partner.example" {
				return []string{txtPartner}, nil
			}
			return nil, errors.New("not found")
		},
	}

	if err := intakeWorker.SweepAll(ctx); err != nil {
		t.Fatalf("SweepAll: %v", err)
	}

	// User A gets 1 Telegram approval card, 0 calendar writes before tap, 1 intake task.
	cards.mu.Lock()
	if len(cards.cards) != 1 || cards.cards[0].user != userA || cards.cards[0].chatID != 1001 || cards.cards[0].action.ToolName != "propose_trusted_meeting" {
		t.Fatalf("unexpected approval cards: %+v", cards.cards)
	}
	actionID := cards.cards[0].action.ID
	cards.mu.Unlock()

	cal.mu.Lock()
	if len(cal.created) != 0 {
		t.Fatalf("expected 0 calendar events before approval, got %d", len(cal.created))
	}
	cal.mu.Unlock()

	tasksA, err := st.ListTasks(ctxA, userA, false)
	if err != nil || len(tasksA) != 1 || !strings.Contains(tasksA[0].Title, "[From Partner]") {
		t.Fatalf("expected 1 intake task for User A, got %+v, err=%v", tasksA, err)
	}
	if tasksB, err := st.ListTasks(ctxB, userB, false); err != nil || len(tasksB) != 0 {
		t.Fatalf("User B must not see User A's intake tasks, got %+v, err=%v", tasksB, err)
	}

	// Approve in User A's Telegram DM -> creates calendar event and sends confirmation email to colleague@partner.example.
	dmCtxA, err := dmCtxFn(ctx, userA)
	if err != nil {
		t.Fatalf("dmCtxFn(A): %v", err)
	}
	res, err := gate.Decide(dmCtxA, userA, actionID, approval.Approve)
	if err != nil {
		t.Fatalf("Decide approve: %v", err)
	}
	if res.Error != "" {
		t.Fatalf("approved execution error: %s", res.Error)
	}

	cal.mu.Lock()
	if len(cal.created) != 1 || cal.created[0].Title != "Sync with Partner" {
		t.Fatalf("expected 1 created calendar event after approval, got %+v", cal.created)
	}
	cal.mu.Unlock()

	sends := smtpFake.SendCalls()
	if len(sends) != 2 {
		t.Fatalf("expected 2 emails (initial reply + approved confirmation) to colleague@partner.example, got %d: %+v", len(sends), sends)
	}
	for i, sc := range sends {
		if len(sc.Req.Recipients) != 1 || sc.Req.Recipients[0] != "colleague@partner.example" {
			t.Fatalf("send[%d] unexpected recipients %+v, want [colleague@partner.example]", i, sc.Req.Recipients)
		}
	}
}
