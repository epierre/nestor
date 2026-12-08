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
	"testing"
	"testing/fstest"
	"time"

	"golang.org/x/time/rate"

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
		Auth:     auth,
		Store:    dataStore,
		StaticFS: staticFS,
		Logger:   logger,
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	return srv, authStore, dataStore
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

	// Read-only boundary: mutating methods on conversation routes return 405 JSON; unknown /api/ paths return 404 JSON.
	for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete} {
		for _, p := range []string{"/api/conversations", "/api/conversations/" + itoa64(cOpen.ID)} {
			req := httptest.NewRequest(method, p, strings.NewReader(`{}`))
			req.Header.Set("Content-Type", "application/json")
			req.AddCookie(cookieA)
			rec := httptest.NewRecorder()
			srv.ServeHTTP(rec, req)
			if rec.Code != http.StatusMethodNotAllowed {
				t.Errorf("%s %s = %d, want 405; body=%s", method, p, rec.Code, rec.Body.String())
			}
			errBody := decodeError(t, rec.Body.Bytes())
			if errBody.Error.Code != "method_not_allowed" {
				t.Errorf("%s %s code = %q, want method_not_allowed", method, p, errBody.Error.Code)
			}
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

func itoa64(v int64) string {
	return string(jsonAppendInt(v))
}

func jsonAppendInt(v int64) []byte {
	b, _ := json.Marshal(v)
	return b
}
