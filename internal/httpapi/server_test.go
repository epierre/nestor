package httpapi_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	"golang.org/x/time/rate"

	"github.com/epierre/nestor/internal/agent"
	"github.com/epierre/nestor/internal/appconv"
	"github.com/epierre/nestor/internal/channel"
	"github.com/epierre/nestor/internal/httpapi"
	"github.com/epierre/nestor/internal/httpauth"
	"github.com/epierre/nestor/internal/identity"
	"github.com/epierre/nestor/internal/model"
	"github.com/epierre/nestor/internal/obs"
	"github.com/epierre/nestor/internal/store"
	"github.com/epierre/nestor/internal/testutil"
)

type apiErrorBody struct {
	Error struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

func newTestServer(t *testing.T, insecureCookie bool, logger *slog.Logger) (*httpapi.Server, *httpauth.FakeStore, *testutil.FakeStore) {
	return newTestServerWithConfig(t, insecureCookie, logger, nil, 0, 0)
}

func newTestServerWithConfig(
	t *testing.T,
	insecureCookie bool,
	logger *slog.Logger,
	conversations httpapi.ConversationService,
	writeRate rate.Limit,
	writeBurst int,
) (*httpapi.Server, *httpauth.FakeStore, *testutil.FakeStore) {
	t.Helper()
	authStore := httpauth.NewFakeStore()
	dataStore := testutil.NewFakeStore()

	authStore.UpsertUser(1, "Ana", true)
	authStore.UpsertUser(2, "Ben", true)

	pwHash, err := httpauth.HashPassword("test-passphrase-123")
	if err != nil {
		t.Fatalf("HashPassword: %v", err)
	}
	if err := authStore.UpsertWebCredential(context.Background(), 1, "ana", pwHash); err != nil {
		t.Fatalf("UpsertWebCredential A: %v", err)
	}
	if err := authStore.UpsertWebCredential(context.Background(), 2, "ben", pwHash); err != nil {
		t.Fatalf("UpsertWebCredential B: %v", err)
	}

	auth, err := httpauth.NewAuthenticator(httpauth.Options{
		Store:          authStore,
		SessionTTL:     24 * time.Hour,
		InsecureCookie: insecureCookie,
		IPRateLimit:    rate.Limit(100),
		IPBurst:        100,
		LoginRateLimit: rate.Limit(100),
		LoginBurst:     100,
		Logger:         logger,
	})
	if err != nil {
		t.Fatalf("NewAuthenticator: %v", err)
	}

	staticFS := fstest.MapFS{
		"index.html": {Data: []byte(`<!doctype html><html><body><div id="app"></div></body></html>`)},
		"app.js":     {Data: []byte(`console.log("nestor");`)},
		"styles.css": {Data: []byte(`body { margin: 0; }`)},
	}
	srv, err := httpapi.NewServer(httpapi.ServerOptions{
		Auth:           auth,
		Store:          dataStore,
		StaticFS:       staticFS,
		Conversations:  conversations,
		WriteRateLimit: writeRate,
		WriteBurst:     writeBurst,
		Logger:         logger,
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	return srv, authStore, dataStore
}

func newTestServerWithRunner(
	t *testing.T,
	logger *slog.Logger,
	handlerFactory func(*testutil.FakeStore) appconv.AppTurnHandler,
	titleModel model.ModelClient,
) (*httpapi.Server, *httpauth.FakeStore, *testutil.FakeStore, *appconv.Runner) {
	t.Helper()
	_, authStore, dataStore := newTestServerWithConfig(t, true, logger, nil, rate.Limit(100), 100)
	runner := appconv.NewRunner(appconv.Options{
		Agent:      handlerFactory(dataStore),
		Store:      dataStore,
		Model:      titleModel,
		TitleModel: "cheap",
		DMContext: func(c context.Context, _ identity.UserID) (context.Context, error) {
			return channel.WithChat(c, 555), nil
		},
		Logger: logger,
	})
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = runner.Shutdown(ctx)
	})

	auth, err := httpauth.NewAuthenticator(httpauth.Options{
		Store:          authStore,
		SessionTTL:     24 * time.Hour,
		InsecureCookie: true,
		IPRateLimit:    rate.Limit(100),
		IPBurst:        100,
		LoginRateLimit: rate.Limit(100),
		LoginBurst:     100,
		Logger:         logger,
	})
	if err != nil {
		t.Fatalf("NewAuthenticator: %v", err)
	}
	srv, err := httpapi.NewServer(httpapi.ServerOptions{
		Auth:           auth,
		Store:          dataStore,
		StaticFS:       fstest.MapFS{"index.html": {Data: []byte(`<!doctype html><html><body><div id="app"></div></body></html>`)}},
		Conversations:  runner,
		WriteRateLimit: rate.Limit(100),
		WriteBurst:     100,
		Logger:         logger,
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	return srv, authStore, dataStore, runner
}

type stubHTTPAppAgent struct {
	fn func(ctx context.Context, conversationID int64) (agent.AppTurnOutcome, error)
}

func (s *stubHTTPAppAgent) HandleAppTurn(ctx context.Context, conversationID int64) (agent.AppTurnOutcome, error) {
	return s.fn(ctx, conversationID)
}

func loginCookie(t *testing.T, srv http.Handler, loginName string) *http.Cookie {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/api/auth/login", strings.NewReader(`{"login_name":"`+loginName+`","password":"test-passphrase-123"}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("login %q failed: status=%d body=%s", loginName, rec.Code, rec.Body.String())
	}
	return rec.Result().Cookies()[0]
}

func doJSONReq(srv http.Handler, method, path string, cookie *http.Cookie, body string, headers map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if _, hasCT := headers["Content-Type"]; !hasCT {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		if v == "" {
			req.Header.Del(k)
			continue
		}
		req.Header.Set(k, v)
	}
	if cookie != nil {
		req.AddCookie(cookie)
	}
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	return rec
}

func decodeError(t *testing.T, body []byte) apiErrorBody {
	t.Helper()
	var out apiErrorBody
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatalf("decode error JSON %q: %v", string(body), err)
	}
	return out
}

func TestHTTPAuthLifecycleAndCrossOriginCSRF(t *testing.T) {
	t.Run("HTTPS __Host- cookie lifecycle", func(t *testing.T) {
		srv, authStore, _ := newTestServer(t, false, slog.Default())

		// 1. Login with invalid credentials returns uniform 401.
		reqBad := httptest.NewRequest(http.MethodPost, "/api/auth/login", strings.NewReader(`{"login_name":"ana","password":"wrong-password-123"}`))
		reqBad.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, reqBad)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("bad login status = %d, want 401; body=%s", rec.Code, rec.Body.String())
		}
		errBody := decodeError(t, rec.Body.Bytes())
		if errBody.Error.Code != "invalid_credentials" {
			t.Errorf("bad login code = %q, want invalid_credentials", errBody.Error.Code)
		}

		// 2. Valid login sets __Host-nestor_session cookie.
		reqLogin := httptest.NewRequest(http.MethodPost, "/api/auth/login", strings.NewReader(`{"login_name":"ana","password":"test-passphrase-123"}`))
		reqLogin.Header.Set("Content-Type", "application/json")
		rec = httptest.NewRecorder()
		srv.ServeHTTP(rec, reqLogin)
		if rec.Code != http.StatusOK {
			t.Fatalf("login status = %d, want 200; body=%s", rec.Code, rec.Body.String())
		}
		cookies := rec.Result().Cookies()
		if len(cookies) != 1 {
			t.Fatalf("expected 1 cookie, got %d", len(cookies))
		}
		c := cookies[0]
		if c.Name != "__Host-nestor_session" || !c.HttpOnly || !c.Secure || c.Path != "/" || c.SameSite != http.SameSiteLaxMode || c.Domain != "" {
			t.Fatalf("unexpected cookie attributes: %+v", c)
		}

		var loginResp struct {
			User struct {
				ID          int64  `json:"id"`
				DisplayName string `json:"display_name"`
				LoginName   string `json:"login_name"`
			} `json:"user"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &loginResp); err != nil {
			t.Fatalf("decode login response: %v", err)
		}
		if loginResp.User.ID != 1 || loginResp.User.DisplayName != "Ana" || loginResp.User.LoginName != "ana" {
			t.Errorf("login user = %+v", loginResp.User)
		}

		// 3. GET /api/auth/me returns 200 with session cookie.
		reqMe := httptest.NewRequest(http.MethodGet, "/api/auth/me", nil)
		reqMe.AddCookie(c)
		rec = httptest.NewRecorder()
		srv.ServeHTTP(rec, reqMe)
		if rec.Code != http.StatusOK {
			t.Fatalf("/api/auth/me status = %d, want 200; body=%s", rec.Code, rec.Body.String())
		}

		// 4. Cross-origin and sibling tailnet POST requests rejected with 403 or 415 without mutating session.
		csrfCases := []struct {
			name     string
			path     string
			body     string
			ct       string
			origin   string
			fetch    string
			wantCode int
		}{
			{
				name:     "sibling tailnet node Origin",
				path:     "/api/auth/logout",
				body:     `{}`,
				ct:       "application/json",
				origin:   "https://other-node.example-tailnet.ts.net",
				wantCode: http.StatusForbidden,
			},
			{
				name:     "evil Sec-Fetch-Site cross-site",
				path:     "/api/auth/login",
				body:     `{"login_name":"ana","password":"test-passphrase-123"}`,
				ct:       "application/json",
				origin:   "https://evil.example",
				fetch:    "cross-site",
				wantCode: http.StatusForbidden,
			},
			{
				name:     "form urlencoded rejected 415",
				path:     "/api/auth/logout",
				body:     `foo=bar`,
				ct:       "application/x-www-form-urlencoded",
				wantCode: http.StatusUnsupportedMediaType,
			},
			{
				name:     "oversized body rejected 413",
				path:     "/api/auth/login",
				body:     `{"login_name":"ana","password":"` + strings.Repeat("a", 5000) + `"}`,
				ct:       "application/json",
				wantCode: http.StatusRequestEntityTooLarge,
			},
		}
		for _, tc := range csrfCases {
			t.Run(tc.name, func(t *testing.T) {
				req := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(tc.body))
				req.Host = "nestor-node.example-tailnet.ts.net"
				req.AddCookie(c)
				if tc.ct != "" {
					req.Header.Set("Content-Type", tc.ct)
				}
				if tc.origin != "" {
					req.Header.Set("Origin", tc.origin)
				}
				if tc.fetch != "" {
					req.Header.Set("Sec-Fetch-Site", tc.fetch)
				}
				r := httptest.NewRecorder()
				srv.ServeHTTP(r, req)
				if r.Code != tc.wantCode {
					t.Errorf("got status %d, want %d; body=%s", r.Code, tc.wantCode, r.Body.String())
				}
				if r.Header().Get("Access-Control-Allow-Origin") != "" {
					t.Errorf("Access-Control-Allow-Origin must never be set")
				}
			})
		}

		// Session still valid after rejected cross-origin requests.
		rec = httptest.NewRecorder()
		srv.ServeHTTP(rec, reqMe)
		if rec.Code != http.StatusOK {
			t.Fatalf("session unexpectedly invalidated after CSRF rejections: %d", rec.Code)
		}

		// 5. Same-origin POST /api/auth/logout revokes session and subsequent /api/auth/me returns 401.
		reqLogout := httptest.NewRequest(http.MethodPost, "/api/auth/logout", strings.NewReader(`{}`))
		reqLogout.Host = "nestor-node.example-tailnet.ts.net"
		reqLogout.Header.Set("Content-Type", "application/json")
		reqLogout.Header.Set("Origin", "https://nestor-node.example-tailnet.ts.net")
		reqLogout.AddCookie(c)
		rec = httptest.NewRecorder()
		srv.ServeHTTP(rec, reqLogout)
		if rec.Code != http.StatusOK || authStore.SessionCount(1) != 0 {
			t.Fatalf("logout status=%d sessions=%d", rec.Code, authStore.SessionCount(1))
		}
		cleared := rec.Result().Cookies()
		if len(cleared) != 1 || cleared[0].MaxAge != -1 {
			t.Fatalf("expected clearing cookie MaxAge=-1, got %+v", cleared)
		}

		rec = httptest.NewRecorder()
		srv.ServeHTTP(rec, reqMe)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("logged-out /api/auth/me status = %d, want 401", rec.Code)
		}
	})

	t.Run("loopback insecure cookie over httptest HTTP server", func(t *testing.T) {
		srv, _, _ := newTestServer(t, true, slog.Default())
		ts := httptest.NewServer(srv)
		defer ts.Close()

		jar, _ := cookiejar.New(nil)
		client := &http.Client{Jar: jar}

		resp, err := client.Post(ts.URL+"/api/auth/login", "application/json", strings.NewReader(`{"login_name":"ana","password":"test-passphrase-123"}`))
		if err != nil {
			t.Fatalf("POST login: %v", err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("login status = %d", resp.StatusCode)
		}
		u, _ := url.Parse(ts.URL)
		if cookies := jar.Cookies(u); len(cookies) != 1 || cookies[0].Name != "nestor_session" {
			t.Fatalf("loopback jar cookies = %+v", cookies)
		}
		meResp, err := client.Get(ts.URL + "/api/auth/me")
		if err != nil {
			t.Fatalf("GET me: %v", err)
		}
		meResp.Body.Close()
		if meResp.StatusCode != http.StatusOK {
			t.Fatalf("GET /api/auth/me status = %d, want 200", meResp.StatusCode)
		}
	})
}

func TestHTTPConversationsTwoUserIsolationPaginationAndReadOnlyGuards(t *testing.T) {
	srv, _, dataStore := newTestServer(t, true, slog.Default())

	ctxA := identity.WithUser(context.Background(), 1)
	ctxB := identity.WithUser(context.Background(), 2)
	base := time.Date(2026, 12, 8, 9, 0, 0, 0, time.UTC)

	// Seed User A conversations:
	// 1) closed telegram
	cClosed, _ := dataStore.ActiveConversation(ctxA, 1)
	mClosed, _ := dataStore.AppendMessage(ctxA, 1, cClosed.ID, model.RoleUser, "Old telegram question")
	_ = dataStore.CloseConversation(ctxA, 1)
	endedAt := base.Add(10 * time.Minute)
	dataStore.SetConversationTimes(cClosed.ID, base, &endedAt)
	dataStore.SetMessageCreatedAt(mClosed.ID, base.Add(time.Minute))
	// 2) open telegram (newest activity)
	cOpen, _ := dataStore.ActiveConversation(ctxA, 1)
	mOpen, _ := dataStore.AppendMessage(ctxA, 1, cOpen.ID, model.RoleUser, "Open telegram ping")
	dataStore.SetConversationTimes(cOpen.ID, base.Add(time.Minute), nil)
	dataStore.SetMessageCreatedAt(mOpen.ID, base.Add(40*time.Minute))
	// 3) owner email conversation with 4 messages covering all roles/kinds
	cEmail, _ := dataStore.EmailThreadConversation(ctxA, 1, "<tax-thread@example.com>")
	dataStore.SetConversationTimes(cEmail.ID, base.Add(5*time.Minute), nil)
	dataStore.SeedIndexedMail(1, store.IndexedEmailInput{
		Account: "primary", Folder: "INBOX", UIDValidity: 1, UID: 1,
		MessageID: "<tax-thread@example.com>", Subject: "Tax documents",
		SentAt: base.Add(20 * time.Minute), BodyText: "Please see attached",
	})
	em1, _ := dataStore.AppendMessage(ctxA, 1, cEmail.ID, model.RoleUser, "[Owner forwarded an email without additional commentary. Inspect the untrusted email data below.]")
	em2, _ := dataStore.AppendMessage(ctxA, 1, cEmail.ID, model.RoleTool, "[data]\nSubject: Invoice\nBody:\nPlease review")
	em3, _ := dataStore.AppendMessage(ctxA, 1, cEmail.ID, model.RoleAssistant, "Reviewed your tax invoice.")
	em4, _ := dataStore.AppendMessage(ctxA, 1, cEmail.ID, model.RoleSystem, "Pending action abc was approved and ran.")
	dataStore.SetMessageCreatedAt(em1.ID, base.Add(20*time.Minute))
	dataStore.SetMessageCreatedAt(em2.ID, base.Add(21*time.Minute))
	dataStore.SetMessageCreatedAt(em3.ID, base.Add(22*time.Minute))
	dataStore.SetMessageCreatedAt(em4.ID, base.Add(23*time.Minute))
	// 4) trusted_email conversation (must be excluded everywhere)
	cTrusted, _ := dataStore.TrustedEmailThreadConversation(ctxA, 1, "friend@example.com", "<trusted@example.com>")
	_, _ = dataStore.AppendMessage(ctxA, 1, cTrusted.ID, model.RoleUser, "Tier 2 secret")
	// 5) User B telegram conversation
	cB, _ := dataStore.ActiveConversation(ctxB, 2)
	_, _ = dataStore.AppendMessage(ctxB, 2, cB.ID, model.RoleUser, "User B secret")

	// Sign in as User A.
	loginReq := httptest.NewRequest(http.MethodPost, "/api/auth/login", strings.NewReader(`{"login_name":"ana","password":"test-passphrase-123"}`))
	loginReq.Header.Set("Content-Type", "application/json")
	loginRec := httptest.NewRecorder()
	srv.ServeHTTP(loginRec, loginReq)
	cookieA := loginRec.Result().Cookies()[0]

	doGet := func(path string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.AddCookie(cookieA)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec
	}

	// Paginate GET /api/conversations?limit=2 -> 2 pages totaling 3 conversations.
	p1 := doGet("/api/conversations?limit=2")
	if p1.Code != http.StatusOK {
		t.Fatalf("GET /api/conversations?limit=2 = %d: %s", p1.Code, p1.Body.String())
	}
	var list1 struct {
		Conversations []struct {
			ID           int64   `json:"id"`
			Channel      string  `json:"channel"`
			Title        string  `json:"title"`
			Preview      string  `json:"preview"`
			MessageCount int     `json:"message_count"`
			EndedAt      *string `json:"ended_at"`
		} `json:"conversations"`
		NextCursor string `json:"next_cursor"`
	}
	if err := json.Unmarshal(p1.Body.Bytes(), &list1); err != nil {
		t.Fatalf("decode list1: %v", err)
	}
	if len(list1.Conversations) != 2 || list1.NextCursor == "" {
		t.Fatalf("list1 = (%d items, next=%q)", len(list1.Conversations), list1.NextCursor)
	}
	if list1.Conversations[0].ID != cOpen.ID || list1.Conversations[0].EndedAt != nil {
		t.Errorf("first conversation = %+v, want open telegram %d", list1.Conversations[0], cOpen.ID)
	}
	if list1.Conversations[1].ID != cEmail.ID || list1.Conversations[1].Title != "Tax documents" || list1.Conversations[1].MessageCount != 4 {
		t.Errorf("second conversation = %+v", list1.Conversations[1])
	}

	p2 := doGet("/api/conversations?limit=2&cursor=" + url.QueryEscape(list1.NextCursor))
	if p2.Code != http.StatusOK {
		t.Fatalf("GET /api/conversations page2 = %d: %s", p2.Code, p2.Body.String())
	}
	var list2 struct {
		Conversations []struct {
			ID int64 `json:"id"`
		} `json:"conversations"`
		NextCursor string `json:"next_cursor"`
	}
	_ = json.Unmarshal(p2.Body.Bytes(), &list2)
	if len(list2.Conversations) != 1 || list2.Conversations[0].ID != cClosed.ID || list2.NextCursor != "" {
		t.Fatalf("list2 = %+v, want [%d] with empty next_cursor", list2, cClosed.ID)
	}

	// Indistinguishable 404 across missing, user B, trusted_email, and non-numeric IDs.
	var bodies []string
	for _, target := range []string{
		"/api/conversations/999999",
		"/api/conversations/" + itoa64(cB.ID),
		"/api/conversations/" + itoa64(cTrusted.ID),
		"/api/conversations/not-a-number",
		"/api/conversations/" + itoa64(cB.ID) + "/messages",
		"/api/conversations/" + itoa64(cTrusted.ID) + "/messages",
	} {
		rec := doGet(target)
		if rec.Code != http.StatusNotFound {
			t.Errorf("GET %s = %d, want 404", target, rec.Code)
		}
		bodies = append(bodies, strings.TrimSpace(rec.Body.String()))
	}
	for i := 1; i < len(bodies); i++ {
		if bodies[i] != bodies[0] {
			t.Errorf("404 bodies differ: %q vs %q", bodies[0], bodies[i])
		}
	}

	// Paginate GET /api/conversations/{email}/messages?limit=2.
	mp1 := doGet("/api/conversations/" + itoa64(cEmail.ID) + "/messages?limit=2")
	if mp1.Code != http.StatusOK {
		t.Fatalf("messages p1 = %d: %s", mp1.Code, mp1.Body.String())
	}
	var msgPage1 struct {
		Messages []struct {
			ID      int64  `json:"id"`
			Role    string `json:"role"`
			Kind    string `json:"kind"`
			Content string `json:"content"`
		} `json:"messages"`
		HasMore      bool  `json:"has_more"`
		NextBeforeID int64 `json:"next_before_id"`
	}
	_ = json.Unmarshal(mp1.Body.Bytes(), &msgPage1)
	if len(msgPage1.Messages) != 2 || !msgPage1.HasMore || msgPage1.NextBeforeID != em3.ID {
		t.Fatalf("msgPage1 = %+v, want 2 msgs NextBeforeID=%d", msgPage1, em3.ID)
	}
	mp2 := doGet("/api/conversations/" + itoa64(cEmail.ID) + "/messages?limit=2&before_id=" + itoa64(msgPage1.NextBeforeID))
	var msgPage2 struct {
		Messages []struct {
			ID      int64  `json:"id"`
			Role    string `json:"role"`
			Kind    string `json:"kind"`
			Content string `json:"content"`
		} `json:"messages"`
		HasMore bool `json:"has_more"`
	}
	_ = json.Unmarshal(mp2.Body.Bytes(), &msgPage2)
	if len(msgPage2.Messages) != 2 || msgPage2.HasMore {
		t.Fatalf("msgPage2 = %+v", msgPage2)
	}
	if msgPage2.Messages[0].Kind != "synthetic_trigger" ||
		msgPage2.Messages[1].Kind != "email_data" ||
		msgPage2.Messages[1].Content != "Subject: Invoice\nBody:\nPlease review" {
		t.Errorf("msgPage2 = %+v", msgPage2.Messages)
	}

	// Unsupported HTTP methods on conversation routes return 405 JSON; unknown /api/ paths return 404 JSON.
	for _, tc := range []struct {
		method string
		path   string
	}{
		{http.MethodPut, "/api/conversations"},
		{http.MethodPatch, "/api/conversations"},
		{http.MethodDelete, "/api/conversations"},
		{http.MethodPost, "/api/conversations/" + itoa64(cOpen.ID)},
		{http.MethodPut, "/api/conversations/" + itoa64(cOpen.ID)},
		{http.MethodDelete, "/api/conversations/" + itoa64(cOpen.ID)},
		{http.MethodPut, "/api/conversations/" + itoa64(cOpen.ID) + "/messages"},
		{http.MethodPatch, "/api/conversations/" + itoa64(cOpen.ID) + "/messages"},
		{http.MethodDelete, "/api/conversations/" + itoa64(cOpen.ID) + "/messages"},
	} {
		req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(`{}`))
		req.Header.Set("Content-Type", "application/json")
		req.AddCookie(cookieA)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if rec.Code != http.StatusMethodNotAllowed {
			t.Errorf("%s %s = %d, want 405; body=%s", tc.method, tc.path, rec.Code, rec.Body.String())
		}
		errBody := decodeError(t, rec.Body.Bytes())
		if errBody.Error.Code != "method_not_allowed" {
			t.Errorf("%s %s code = %q, want method_not_allowed", tc.method, tc.path, errBody.Error.Code)
		}
	}
	unknown := doGet("/api/unknown")
	if unknown.Code != http.StatusNotFound || !strings.Contains(unknown.Header().Get("Content-Type"), "application/json") {
		t.Fatalf("GET /api/unknown = (%d, %q, %s), want 404 JSON", unknown.Code, unknown.Header().Get("Content-Type"), unknown.Body.String())
	}
	if errBody := decodeError(t, unknown.Body.Bytes()); errBody.Error.Code != "not_found" {
		t.Errorf("unknown /api code = %q", errBody.Error.Code)
	}
}

func TestHTTPLoggingRedactsPasswordsCookiesThreadKeysAndTranscripts(t *testing.T) {
	var logBuf bytes.Buffer
	logger := slog.New(obs.NewHandler(slog.NewJSONHandler(&logBuf, nil)))

	srv, authStore, dataStore := newTestServer(t, true, logger)
	const (
		pw          = "super-secret-pass-987"
		threadKey   = "<secret-thread@example.com>"
		privateBody = "private-transcript-body"
	)
	pwHash, err := httpauth.HashPassword(pw)
	if err != nil {
		t.Fatalf("HashPassword: %v", err)
	}
	_ = authStore.UpsertWebCredential(context.Background(), 1, "ana", pwHash)

	ctxA := identity.WithUser(context.Background(), 1)
	cEmail, _ := dataStore.EmailThreadConversation(ctxA, 1, threadKey)
	_, _ = dataStore.AppendMessage(ctxA, 1, cEmail.ID, model.RoleUser, privateBody)

	// Login
	loginReq := httptest.NewRequest(http.MethodPost, "/api/auth/login", strings.NewReader(`{"login_name":"ana","password":"`+pw+`"}`))
	loginReq.Header.Set("Content-Type", "application/json")
	loginRec := httptest.NewRecorder()
	srv.ServeHTTP(loginRec, loginReq)
	if loginRec.Code != http.StatusOK {
		t.Fatalf("login failed: %d", loginRec.Code)
	}
	cookie := loginRec.Result().Cookies()[0]

	// List conversations + messages
	for _, p := range []string{"/api/conversations", "/api/conversations/" + itoa64(cEmail.ID) + "/messages"} {
		req := httptest.NewRequest(http.MethodGet, p, nil)
		req.AddCookie(cookie)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s = %d", p, rec.Code)
		}
	}

	rawLogs := logBuf.String()
	for _, secret := range []string{pw, pwHash, cookie.Value, "nestor_session=", threadKey, privateBody} {
		if strings.Contains(rawLogs, secret) {
			t.Errorf("logs leaked sensitive string %q:\n%s", secret, rawLogs)
		}
	}

	// Verify structured JSON request log entries carry request_id, user_id, method, route, status, latency_ms.
	var sawConvReq, sawMsgReq bool
	for _, line := range strings.Split(strings.TrimSpace(rawLogs), "\n") {
		var entry map[string]any
		if err := json.Unmarshal([]byte(line), &entry); err != nil {
			t.Fatalf("invalid JSON log line %q: %v", line, err)
		}
		if entry["msg"] != "http request" {
			continue
		}
		if entry["request_id"] == "" || entry["request_id"] == nil {
			t.Errorf("missing request_id in log line: %s", line)
		}
		if entry["route"] == "GET /api/conversations" {
			sawConvReq = true
			if uid, ok := entry["user_id"].(float64); !ok || int64(uid) != 1 {
				t.Errorf("conversations log user_id = %v, want 1", entry["user_id"])
			}
			if _, ok := entry["latency_ms"]; !ok {
				t.Errorf("missing latency_ms in log line: %s", line)
			}
		}
		if entry["route"] == "GET /api/conversations/{id}/messages" {
			sawMsgReq = true
			if uid, ok := entry["user_id"].(float64); !ok || int64(uid) != 1 {
				t.Errorf("messages log user_id = %v, want 1", entry["user_id"])
			}
		}
	}
	if !sawConvReq || !sawMsgReq {
		t.Errorf("missing expected request log entries (conv=%v msg=%v) in:\n%s", sawConvReq, sawMsgReq, rawLogs)
	}
}

func TestHTTPSecurityHeadersAndCSP(t *testing.T) {
	srv, _, _ := newTestServer(t, false, slog.Default())

	for _, tc := range []struct {
		path           string
		wantCode       int
		wantNoStore    bool
		wantContentTyp string
	}{
		{"/", http.StatusOK, false, "text/html"},
		{"/app.js", http.StatusOK, false, "javascript"},
		{"/api/auth/me", http.StatusUnauthorized, true, "application/json"},
	} {
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, tc.path, nil))
		if rec.Code != tc.wantCode {
			t.Fatalf("%s status = %d, want %d", tc.path, rec.Code, tc.wantCode)
		}
		csp := rec.Header().Get("Content-Security-Policy")
		for _, dir := range []string{"default-src 'none'", "script-src 'self'", "style-src 'self'", "frame-ancestors 'none'"} {
			if !strings.Contains(csp, dir) {
				t.Errorf("%s CSP %q missing %q", tc.path, csp, dir)
			}
		}
		if rec.Header().Get("X-Content-Type-Options") != "nosniff" {
			t.Errorf("%s X-Content-Type-Options = %q", tc.path, rec.Header().Get("X-Content-Type-Options"))
		}
		if rec.Header().Get("X-Frame-Options") != "DENY" {
			t.Errorf("%s X-Frame-Options = %q", tc.path, rec.Header().Get("X-Frame-Options"))
		}
		if rec.Header().Get("Referrer-Policy") != "no-referrer" {
			t.Errorf("%s Referrer-Policy = %q", tc.path, rec.Header().Get("Referrer-Policy"))
		}
		if rec.Header().Get("Access-Control-Allow-Origin") != "" {
			t.Errorf("%s unexpected CORS header", tc.path)
		}
		if tc.wantNoStore && rec.Header().Get("Cache-Control") != "no-store" {
			t.Errorf("%s Cache-Control = %q, want no-store", tc.path, rec.Header().Get("Cache-Control"))
		}
		if !strings.Contains(rec.Header().Get("Content-Type"), tc.wantContentTyp) {
			t.Errorf("%s Content-Type = %q, want %q", tc.path, rec.Header().Get("Content-Type"), tc.wantContentTyp)
		}
		if rec.Header().Get("X-Request-Id") == "" {
			t.Errorf("%s missing X-Request-Id", tc.path)
		}
	}

	// Internal DB error returns 500 JSON on API while static / continues serving 200.
	srv, authStore, _ := newTestServer(t, true, slog.Default())
	authStore.ForceErr = errors.New("postgres down")
	apiRec := httptest.NewRecorder()
	loginReq := httptest.NewRequest(http.MethodPost, "/api/auth/login", strings.NewReader(`{"login_name":"ana","password":"test-passphrase-123"}`))
	loginReq.Header.Set("Content-Type", "application/json")
	srv.ServeHTTP(apiRec, loginReq)
	if apiRec.Code != http.StatusInternalServerError {
		t.Fatalf("DB failure /api/auth/login = %d, want 500", apiRec.Code)
	}
	if errBody := decodeError(t, apiRec.Body.Bytes()); errBody.Error.Code != "internal_error" {
		t.Errorf("DB failure code = %q", errBody.Error.Code)
	}
	uiRec := httptest.NewRecorder()
	srv.ServeHTTP(uiRec, httptest.NewRequest(http.MethodGet, "/", nil))
	if uiRec.Code != http.StatusOK {
		t.Fatalf("static / during DB outage = %d, want 200", uiRec.Code)
	}
	_ = slices.Contains([]string{}, "")
	_ = io.Discard
}

func TestHTTPCreateAndMessageAppConversationEndToEnd(t *testing.T) {
	var turns atomic.Int32
	doneCh := make(chan int64, 4)

	srv, _, st, runner := newTestServerWithRunner(t, slog.Default(), func(st *testutil.FakeStore) appconv.AppTurnHandler {
		return &stubHTTPAppAgent{
			fn: func(turnCtx context.Context, convID int64) (agent.AppTurnOutcome, error) {
				n := turns.Add(1)
				uid, _ := identity.UserFrom(turnCtx)
				reply := "Turn 1 reply"
				if n == 2 {
					reply = "Turn 2 reply"
				}
				if _, err := st.AppendMessage(turnCtx, uid, convID, model.RoleAssistant, reply); err != nil {
					return agent.AppTurnOutcome{}, err
				}
				doneCh <- convID
				return agent.AppTurnOutcome{Reply: reply}, nil
			},
		}
	}, nil)
	cookieA := loginCookie(t, srv, "ana")
	ctxA := identity.WithUser(context.Background(), 1)

	// Unauthenticated POST returns 401.
	if rec := doJSONReq(srv, http.MethodPost, "/api/conversations", nil, `{"message":"hello"}`, nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauth POST /api/conversations = %d, want 401", rec.Code)
	}
	// Missing Content-Type returns 415.
	if rec := doJSONReq(srv, http.MethodPost, "/api/conversations", cookieA, `{"message":"hello"}`, map[string]string{"Content-Type": ""}); rec.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("missing CT = %d, want 415", rec.Code)
	}
	// Cross-origin request returns 403 csrf_rejected.
	if rec := doJSONReq(srv, http.MethodPost, "/api/conversations", cookieA, `{"message":"hello"}`, map[string]string{"Sec-Fetch-Site": "cross-site"}); rec.Code != http.StatusForbidden {
		t.Fatalf("CSRF POST = %d, want 403", rec.Code)
	}
	// Oversized body (> 64 KiB) returns 413 request_too_large.
	oversize := `{"message":"` + strings.Repeat("a", 66*1024) + `"}`
	if rec := doJSONReq(srv, http.MethodPost, "/api/conversations", cookieA, oversize, nil); rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversize POST = %d, want 413", rec.Code)
	}
	// Blank input returns 400 and inserts zero conversations.
	blankRec := doJSONReq(srv, http.MethodPost, "/api/conversations", cookieA, `{"message":"   \n\t "}`, nil)
	if blankRec.Code != http.StatusBadRequest {
		t.Fatalf("blank POST /api/conversations = %d, want 400; body=%s", blankRec.Code, blankRec.Body.String())
	}
	if page, _ := st.ListConversations(ctxA, 1, store.ConversationListFilter{Limit: 10}); len(page.Conversations) != 0 {
		t.Fatalf("expected 0 conversations after blank POST, got %d", len(page.Conversations))
	}

	// Valid creation returns 202 with fallback title and enqueues turn 1.
	createRec := doJSONReq(srv, http.MethodPost, "/api/conversations", cookieA, `{"message":"Summarize my open tasks","client_message_id":"req-1"}`, nil)
	if createRec.Code != http.StatusAccepted {
		t.Fatalf("POST /api/conversations = %d, want 202; body=%s", createRec.Code, createRec.Body.String())
	}
	var createResp struct {
		Conversation struct {
			ID            int64  `json:"id"`
			Channel       string `json:"channel"`
			Title         string `json:"title"`
			TitleSource   string `json:"title_source"`
			MessageCount  int    `json:"message_count"`
			ActiveTurn    bool   `json:"active_turn"`
			LastTurnError string `json:"last_turn_error"`
		} `json:"conversation"`
		UserMessage struct {
			ID      int64  `json:"id"`
			Role    string `json:"role"`
			Kind    string `json:"kind"`
			Content string `json:"content"`
		} `json:"user_message"`
	}
	if err := json.Unmarshal(createRec.Body.Bytes(), &createResp); err != nil {
		t.Fatalf("unmarshal createResp: %v", err)
	}
	if createResp.Conversation.Channel != store.ChannelApp ||
		createResp.Conversation.Title != "Summarize my open tasks" ||
		createResp.Conversation.TitleSource != store.TitleSourceFallback ||
		createResp.Conversation.MessageCount != 1 ||
		!createResp.Conversation.ActiveTurn ||
		createResp.UserMessage.Role != string(model.RoleUser) ||
		createResp.UserMessage.Content != "Summarize my open tasks" {
		t.Fatalf("unexpected createResp = %+v", createResp)
	}

	select {
	case <-doneCh:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for turn 1")
	}
	deadline := time.Now().Add(time.Second)
	for runner.IsTurnActive(1, createResp.Conversation.ID) && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}

	// Idempotent replay with same client_message_id returns 200 with same conversation ID and no duplicate turn.
	replayRec := doJSONReq(srv, http.MethodPost, "/api/conversations", cookieA, `{"message":"Summarize my open tasks","client_message_id":"req-1"}`, nil)
	if replayRec.Code != http.StatusOK {
		t.Fatalf("replay POST /api/conversations = %d, want 200; body=%s", replayRec.Code, replayRec.Body.String())
	}
	var replayResp struct {
		Conversation struct {
			ID int64 `json:"id"`
		} `json:"conversation"`
	}
	_ = json.Unmarshal(replayRec.Body.Bytes(), &replayResp)
	if replayResp.Conversation.ID != createResp.Conversation.ID {
		t.Fatalf("replay convID = %d, want %d", replayResp.Conversation.ID, createResp.Conversation.ID)
	}
	if got := turns.Load(); got != 1 {
		t.Fatalf("turns after replay = %d, want 1", got)
	}

	// Follow-up message on idle 'app' conversation returns 202 and executes turn 2.
	followRec := doJSONReq(srv, http.MethodPost, "/api/conversations/"+itoa64(createResp.Conversation.ID)+"/messages", cookieA, `{"message":"And prioritize today"}`, nil)
	if followRec.Code != http.StatusAccepted {
		t.Fatalf("POST follow-up = %d, want 202; body=%s", followRec.Code, followRec.Body.String())
	}
	select {
	case <-doneCh:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for turn 2")
	}
	if got := turns.Load(); got != 2 {
		t.Fatalf("turns after follow-up = %d, want 2", got)
	}
}

func TestHTTPAppConversationBusy409ReadOnlyChannel409AndTrustedEmail404(t *testing.T) {
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	var closeOnce sync.Once
	defer closeOnce.Do(func() { close(release) })

	srv, _, st, _ := newTestServerWithRunner(t, slog.Default(), func(st *testutil.FakeStore) appconv.AppTurnHandler {
		return &stubHTTPAppAgent{
			fn: func(turnCtx context.Context, convID int64) (agent.AppTurnOutcome, error) {
				started <- struct{}{}
				<-release
				uid, _ := identity.UserFrom(turnCtx)
				_, err := st.AppendMessage(turnCtx, uid, convID, model.RoleAssistant, "Turn finished")
				return agent.AppTurnOutcome{Reply: "Turn finished"}, err
			},
		}
	}, nil)
	cookieA := loginCookie(t, srv, "ana")
	ctxA := identity.WithUser(context.Background(), 1)
	ctxB := identity.WithUser(context.Background(), 2)

	cTG, _ := st.ActiveConversation(ctxA, 1)
	cEmail, _ := st.EmailThreadConversation(ctxA, 1, "<ro@example.com>")
	cTrusted, _ := st.TrustedEmailThreadConversation(ctxA, 1, "friend@example.com", "<tr@example.com>")
	cBen, _ := st.ActiveConversation(ctxB, 2)

	// Client 1 starts an app conversation and disconnects immediately.
	ts := httptest.NewServer(srv)
	defer ts.Close()
	reqCtx, cancelReq := context.WithCancel(context.Background())
	req, _ := http.NewRequestWithContext(reqCtx, http.MethodPost, ts.URL+"/api/conversations", strings.NewReader(`{"message":"Plan my week"}`))
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(cookieA)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST /api/conversations: %v", err)
	}
	var created struct {
		Conversation struct {
			ID int64 `json:"id"`
		} `json:"conversation"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&created)
	resp.Body.Close()
	cancelReq()
	<-started

	// Concurrent send while active returns 409 turn_in_progress without inserting message.
	busyRec := doJSONReq(srv, http.MethodPost, "/api/conversations/"+itoa64(created.Conversation.ID)+"/messages", cookieA, `{"message":"Another question"}`, nil)
	if busyRec.Code != http.StatusConflict {
		t.Fatalf("busy POST = %d, want 409; body=%s", busyRec.Code, busyRec.Body.String())
	}
	if errBody := decodeError(t, busyRec.Body.Bytes()); errBody.Error.Code != "turn_in_progress" {
		t.Errorf("busy code = %q, want turn_in_progress", errBody.Error.Code)
	}
	msgs, _ := st.ListConversationMessages(ctxA, 1, created.Conversation.ID, 0, 50)
	if len(msgs.Messages) != 1 {
		t.Fatalf("messages count during busy turn = %d, want 1", len(msgs.Messages))
	}

	closeOnce.Do(func() { close(release) })

	// Messaging telegram or email returns 409 read_only_conversation without appending.
	for _, cid := range []int64{cTG.ID, cEmail.ID} {
		roRec := doJSONReq(srv, http.MethodPost, "/api/conversations/"+itoa64(cid)+"/messages", cookieA, `{"message":"hello"}`, nil)
		if roRec.Code != http.StatusConflict {
			t.Fatalf("read-only POST conv %d = %d, want 409; body=%s", cid, roRec.Code, roRec.Body.String())
		}
		if errBody := decodeError(t, roRec.Body.Bytes()); errBody.Error.Code != "read_only_conversation" {
			t.Errorf("read-only code = %q, want read_only_conversation", errBody.Error.Code)
		}
	}

	// Indistinguishable 404 across nonexistent, user B, and trusted_email on GET, POST .../messages, and PATCH.
	targets := []int64{999999, cBen.ID, cTrusted.ID}
	for _, cid := range targets {
		getRec := doJSONReq(srv, http.MethodGet, "/api/conversations/"+itoa64(cid), cookieA, "", nil)
		postRec := doJSONReq(srv, http.MethodPost, "/api/conversations/"+itoa64(cid)+"/messages", cookieA, `{"message":"hi"}`, nil)
		patchRec := doJSONReq(srv, http.MethodPatch, "/api/conversations/"+itoa64(cid), cookieA, `{"title":"Rename"}`, nil)
		for _, rec := range []*httptest.ResponseRecorder{getRec, postRec, patchRec} {
			if rec.Code != http.StatusNotFound {
				t.Errorf("conv %d status = %d, want 404; body=%s", cid, rec.Code, rec.Body.String())
			}
			if errBody := decodeError(t, rec.Body.Bytes()); errBody.Error.Code != "not_found" {
				t.Errorf("conv %d code = %q, want not_found", cid, errBody.Error.Code)
			}
		}
	}

	// Per-user write rate limiting returns 429 rate_limited cleanly before touching DB.
	limitedSrv, _, limitedStore := newTestServerWithConfig(t, true, slog.Default(), nil, rate.Limit(0.01), 1)
	limitedCookie := loginCookie(t, limitedSrv, "ana")
	first := doJSONReq(limitedSrv, http.MethodPost, "/api/conversations", limitedCookie, `{"message":"first ok"}`, nil)
	if first.Code != http.StatusAccepted {
		t.Fatalf("first limited POST = %d, want 202", first.Code)
	}
	second := doJSONReq(limitedSrv, http.MethodPost, "/api/conversations", limitedCookie, `{"message":"rate limited"}`, nil)
	if second.Code != http.StatusTooManyRequests {
		t.Fatalf("second limited POST = %d, want 429; body=%s", second.Code, second.Body.String())
	}
	if errBody := decodeError(t, second.Body.Bytes()); errBody.Error.Code != "rate_limited" {
		t.Errorf("limited code = %q, want rate_limited", errBody.Error.Code)
	}
	if page, _ := limitedStore.ListConversations(ctxA, 1, store.ConversationListFilter{Limit: 10}); len(page.Conversations) != 1 {
		t.Errorf("conversations after 429 = %d, want 1", len(page.Conversations))
	}
}

type scriptedTitleModel struct {
	mu      sync.Mutex
	calls   int
	onCall1 func() (string, error)
}

func (m *scriptedTitleModel) Complete(_ context.Context, _ model.CompletionRequest) (model.CompletionResponse, error) {
	m.mu.Lock()
	m.calls++
	n := m.calls
	fn := m.onCall1
	m.mu.Unlock()
	if n == 1 && fn != nil {
		text, err := fn()
		if err != nil {
			return model.CompletionResponse{}, err
		}
		return model.CompletionResponse{Content: text}, nil
	}
	return model.CompletionResponse{}, errors.New("HTTP 503 title service unavailable")
}

func TestHTTPRenameConversationAcrossChannelsRejectsBlankAndProtectsTrustedEmail(t *testing.T) {
	titleStarted := make(chan struct{})
	releaseTitle := make(chan struct{})
	titleDone := make(chan struct{})
	tm := &scriptedTitleModel{
		onCall1: func() (string, error) {
			close(titleStarted)
			<-releaseTitle
			close(titleDone)
			return "Auto Suggested Title", nil
		},
	}

	srv, _, st, runner := newTestServerWithRunner(t, slog.Default(), func(*testutil.FakeStore) appconv.AppTurnHandler {
		return &stubHTTPAppAgent{
			fn: func(turnCtx context.Context, convID int64) (agent.AppTurnOutcome, error) {
				return agent.AppTurnOutcome{Reply: "ok"}, nil
			},
		}
	}, tm)
	cookieA := loginCookie(t, srv, "ana")
	ctxA := identity.WithUser(context.Background(), 1)
	ctxB := identity.WithUser(context.Background(), 2)

	cTG, _ := st.ActiveConversation(ctxA, 1)
	cEmail, _ := st.EmailThreadConversation(ctxA, 1, "<tax-rename@example.com>")
	cTrusted, _ := st.TrustedEmailThreadConversation(ctxA, 1, "friend@example.com", "<tr-rename@example.com>")
	cBen, _ := st.ActiveConversation(ctxB, 2)

	createRec := doJSONReq(srv, http.MethodPost, "/api/conversations", cookieA, `{"message":"Draft quarterly goals"}`, nil)
	if createRec.Code != http.StatusAccepted {
		t.Fatalf("create POST = %d", createRec.Code)
	}
	var createResp struct {
		Conversation struct {
			ID int64 `json:"id"`
		} `json:"conversation"`
	}
	_ = json.Unmarshal(createRec.Body.Bytes(), &createResp)
	<-titleStarted

	// Blank title, NUL byte, or >120 runes rejected 400; >4 KiB PATCH body rejected 413.
	for _, badTitle := range []string{"   \t\n", "Bad\x00Title", strings.Repeat("a", 121)} {
		if blank := doJSONReq(srv, http.MethodPatch, "/api/conversations/"+itoa64(createResp.Conversation.ID), cookieA, `{"title":`+mustJSON(badTitle)+`}`, nil); blank.Code != http.StatusBadRequest {
			t.Fatalf("bad PATCH (%q) = %d, want 400; body=%s", badTitle, blank.Code, blank.Body.String())
		}
	}
	if oversize := doJSONReq(srv, http.MethodPatch, "/api/conversations/"+itoa64(createResp.Conversation.ID), cookieA, `{"title":"`+strings.Repeat("x", 5000)+`"}`, nil); oversize.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversize PATCH = %d, want 413", oversize.Code)
	}

	// Cross-channel rename succeeds across app, telegram, and email with control chars sanitized out.
	for _, tc := range []struct {
		id    int64
		raw   string
		clean string
	}{
		{createResp.Conversation.ID, "  My Q4\tGoals \n", "My Q4 Goals"},
		{cTG.ID, "Telegram Daily Check-In", "Telegram Daily Check-In"},
		{cEmail.ID, "Tax Review 2026", "Tax Review 2026"},
	} {
		rec := doJSONReq(srv, http.MethodPatch, "/api/conversations/"+itoa64(tc.id), cookieA, `{"title":`+mustJSON(tc.raw)+`}`, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("PATCH %d = %d, want 200; body=%s", tc.id, rec.Code, rec.Body.String())
		}
		var out struct {
			Conversation struct {
				Title       string `json:"title"`
				TitleSource string `json:"title_source"`
			} `json:"conversation"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		if out.Conversation.Title != tc.clean || out.Conversation.TitleSource != store.TitleSourceManual {
			t.Errorf("PATCH %d got %+v, want title=%q source=manual", tc.id, out.Conversation, tc.clean)
		}
	}

	// Let async TITLE_MODEL finish after manual rename and enqueue C2 while TITLE_MODEL returns 503.
	close(releaseTitle)
	<-titleDone

	create2Rec := doJSONReq(srv, http.MethodPost, "/api/conversations", cookieA, `{"message":"Fallback survives 503 failure"}`, nil)
	if create2Rec.Code != http.StatusAccepted {
		t.Fatalf("create2 POST = %d", create2Rec.Code)
	}
	var create2Resp struct {
		Conversation struct {
			ID int64 `json:"id"`
		} `json:"conversation"`
	}
	_ = json.Unmarshal(create2Rec.Body.Bytes(), &create2Resp)

	// Drain runner so both async TITLE_MODEL tasks finish before asserting final store state.
	drainCtx, cancelDrain := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancelDrain()
	if err := runner.Shutdown(drainCtx); err != nil {
		t.Fatalf("runner.Shutdown: %v", err)
	}
	sum1, _ := st.GetConversationSummary(ctxA, 1, createResp.Conversation.ID)
	if sum1.Title != "My Q4 Goals" || sum1.TitleSource != store.TitleSourceManual {
		t.Fatalf("auto-title overwrote manual rename: %+v", sum1)
	}
	sum2, _ := st.GetConversationSummary(ctxA, 1, create2Resp.Conversation.ID)
	if sum2.Title != "Fallback survives 503 failure" || sum2.TitleSource != store.TitleSourceFallback {
		t.Fatalf("C2 after TITLE_MODEL failure got %+v", sum2)
	}

	// Verify GET /api/conversations reflects all renamed titles.
	listRec := doJSONReq(srv, http.MethodGet, "/api/conversations", cookieA, "", nil)
	if listRec.Code != http.StatusOK {
		t.Fatalf("GET /api/conversations = %d", listRec.Code)
	}
	for _, want := range []string{"My Q4 Goals", "Telegram Daily Check-In", "Tax Review 2026"} {
		if !strings.Contains(listRec.Body.String(), want) {
			t.Errorf("GET /api/conversations missing %q: %s", want, listRec.Body.String())
		}
	}

	// Other user and trusted_email remain 404.
	for _, cid := range []int64{cTrusted.ID, cBen.ID} {
		if rec := doJSONReq(srv, http.MethodPatch, "/api/conversations/"+itoa64(cid), cookieA, `{"title":"Blocked"}`, nil); rec.Code != http.StatusNotFound {
			t.Errorf("PATCH conv %d = %d, want 404", cid, rec.Code)
		}
	}
}

func TestHTTPConversationMessagesAfterIDDeltaAndActiveTurnStatus(t *testing.T) {
	gate := make(chan struct{})
	failNext := atomic.Bool{}
	srv, _, st, runner := newTestServerWithRunner(t, slog.Default(), func(st *testutil.FakeStore) appconv.AppTurnHandler {
		return &stubHTTPAppAgent{
			fn: func(turnCtx context.Context, convID int64) (agent.AppTurnOutcome, error) {
				if failNext.Load() {
					return agent.AppTurnOutcome{TurnNotice: "All configured AI models failed to respond. Please try again in a moment."}, nil
				}
				<-gate
				uid, _ := identity.UserFrom(turnCtx)
				_, err := st.AppendMessage(turnCtx, uid, convID, model.RoleAssistant, "Delta assistant reply")
				return agent.AppTurnOutcome{Reply: "Delta assistant reply"}, err
			},
		}
	}, nil)
	cookieA := loginCookie(t, srv, "ana")

	createRec := doJSONReq(srv, http.MethodPost, "/api/conversations", cookieA, `{"message":"Initial prompt"}`, nil)
	if createRec.Code != http.StatusAccepted {
		t.Fatalf("create = %d", createRec.Code)
	}
	var createResp struct {
		Conversation struct {
			ID int64 `json:"id"`
		} `json:"conversation"`
		UserMessage struct {
			ID int64 `json:"id"`
		} `json:"user_message"`
	}
	_ = json.Unmarshal(createRec.Body.Bytes(), &createResp)

	// Reject combining before_id and after_id.
	bothRec := doJSONReq(srv, http.MethodGet, "/api/conversations/"+itoa64(createResp.Conversation.ID)+"/messages?before_id=10&after_id=1", cookieA, "", nil)
	if bothRec.Code != http.StatusBadRequest {
		t.Fatalf("before_id+after_id = %d, want 400", bothRec.Code)
	}

	// Mid-turn delta poll sees active_turn=true and zero new messages after user_message.ID.
	midRec := doJSONReq(srv, http.MethodGet, "/api/conversations/"+itoa64(createResp.Conversation.ID)+"/messages?after_id="+itoa64(createResp.UserMessage.ID), cookieA, "", nil)
	if midRec.Code != http.StatusOK {
		t.Fatalf("mid GET after_id = %d", midRec.Code)
	}
	var msgPage struct {
		Conversation struct {
			Title         string `json:"title"`
			TitleSource   string `json:"title_source"`
			ActiveTurn    bool   `json:"active_turn"`
			LastTurnError string `json:"last_turn_error"`
		} `json:"conversation"`
		Messages []struct {
			ID      int64  `json:"id"`
			Role    string `json:"role"`
			Content string `json:"content"`
		} `json:"messages"`
	}
	_ = json.Unmarshal(midRec.Body.Bytes(), &msgPage)
	if !msgPage.Conversation.ActiveTurn || len(msgPage.Messages) != 0 {
		t.Fatalf("mid poll = %+v, want active_turn=true and 0 delta messages", msgPage)
	}

	// Finish turn 1 and confirm after_id returns only the assistant reply with active_turn=false.
	close(gate)
	deadline := time.Now().Add(2 * time.Second)
	for runner.IsTurnActive(1, createResp.Conversation.ID) && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	afterRec := doJSONReq(srv, http.MethodGet, "/api/conversations/"+itoa64(createResp.Conversation.ID)+"/messages?after_id="+itoa64(createResp.UserMessage.ID), cookieA, "", nil)
	if afterRec.Code != http.StatusOK {
		t.Fatalf("after GET = %d", afterRec.Code)
	}
	msgPage = struct {
		Conversation struct {
			Title         string `json:"title"`
			TitleSource   string `json:"title_source"`
			ActiveTurn    bool   `json:"active_turn"`
			LastTurnError string `json:"last_turn_error"`
		} `json:"conversation"`
		Messages []struct {
			ID      int64  `json:"id"`
			Role    string `json:"role"`
			Content string `json:"content"`
		} `json:"messages"`
	}{}
	_ = json.Unmarshal(afterRec.Body.Bytes(), &msgPage)
	if msgPage.Conversation.ActiveTurn || len(msgPage.Messages) != 1 || msgPage.Messages[0].Content != "Delta assistant reply" {
		t.Fatalf("after poll = %+v", msgPage)
	}

	// Turn 2 fails out-of-band: last_turn_error surfaces on GET without storing assistant error row.
	failNext.Store(true)
	followRec := doJSONReq(srv, http.MethodPost, "/api/conversations/"+itoa64(createResp.Conversation.ID)+"/messages", cookieA, `{"message":"Trigger model error"}`, nil)
	if followRec.Code != http.StatusAccepted {
		t.Fatalf("followRec = %d", followRec.Code)
	}
	deadline = time.Now().Add(2 * time.Second)
	for (runner.IsTurnActive(1, createResp.Conversation.ID) || func() bool {
		ctxA := identity.WithUser(context.Background(), 1)
		sum, _ := st.GetConversationSummary(ctxA, 1, createResp.Conversation.ID)
		return sum.LastTurnError == ""
	}()) && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	errPoll := doJSONReq(srv, http.MethodGet, "/api/conversations/"+itoa64(createResp.Conversation.ID)+"/messages?after_id="+itoa64(msgPage.Messages[0].ID), cookieA, "", nil)
	_ = json.Unmarshal(errPoll.Body.Bytes(), &msgPage)
	if msgPage.Conversation.ActiveTurn || !strings.Contains(msgPage.Conversation.LastTurnError, "All configured AI models failed") {
		t.Fatalf("expected out-of-band last_turn_error, got %+v", msgPage.Conversation)
	}
	for _, m := range msgPage.Messages {
		if m.Role == string(model.RoleAssistant) {
			t.Errorf("unexpected assistant error message persisted: %+v", m)
		}
	}
}

func TestHTTPLoggingRedactsAppMessagesErrorsAndTitles(t *testing.T) {
	var logBuf bytes.Buffer
	logger := slog.New(obs.NewHandler(slog.NewJSONHandler(&logBuf, nil)))

	const (
		secretMsg   = "top-secret-user-message-xyz"
		secretTitle = "top-secret-manual-title-abc"
		secretErr   = "All configured AI models failed to respond. Please try again in a moment."
	)
	srv, _, st, runner := newTestServerWithRunner(t, logger, func(*testutil.FakeStore) appconv.AppTurnHandler {
		return &stubHTTPAppAgent{
			fn: func(ctx context.Context, convID int64) (agent.AppTurnOutcome, error) {
				return agent.AppTurnOutcome{TurnNotice: secretErr}, nil
			},
		}
	}, nil)
	cookieA := loginCookie(t, srv, "ana")

	createRec := doJSONReq(srv, http.MethodPost, "/api/conversations", cookieA, `{"message":"`+secretMsg+`"}`, nil)
	if createRec.Code != http.StatusAccepted {
		t.Fatalf("POST /api/conversations = %d", createRec.Code)
	}
	var createResp struct {
		Conversation struct {
			ID int64 `json:"id"`
		} `json:"conversation"`
	}
	_ = json.Unmarshal(createRec.Body.Bytes(), &createResp)

	deadline := time.Now().Add(2 * time.Second)
	for (runner.IsTurnActive(1, createResp.Conversation.ID) || func() bool {
		sum, _ := st.GetConversationSummary(identity.WithUser(context.Background(), 1), 1, createResp.Conversation.ID)
		return sum.LastTurnError == ""
	}()) && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}

	patchRec := doJSONReq(srv, http.MethodPatch, "/api/conversations/"+itoa64(createResp.Conversation.ID), cookieA, `{"title":"`+secretTitle+`"}`, nil)
	if patchRec.Code != http.StatusOK {
		t.Fatalf("PATCH = %d", patchRec.Code)
	}

	rawLogs := logBuf.String()
	for _, secret := range []string{secretMsg, secretTitle, secretErr} {
		if strings.Contains(rawLogs, secret) {
			t.Errorf("logs leaked %q:\n%s", secret, rawLogs)
		}
	}
	for _, wantRoute := range []string{"POST /api/conversations", "PATCH /api/conversations/{id}"} {
		if !strings.Contains(rawLogs, wantRoute) {
			t.Errorf("logs missing route %q:\n%s", wantRoute, rawLogs)
		}
	}
}

func mustJSON(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

func itoa64(v int64) string {
	return string(jsonAppendInt(v))
}

func jsonAppendInt(v int64) []byte {
	b, _ := json.Marshal(v)
	return b
}
