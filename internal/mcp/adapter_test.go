package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/epierre/nestor/internal/approval"
	"github.com/epierre/nestor/internal/credentials"
	"github.com/epierre/nestor/internal/identity"
	"github.com/epierre/nestor/internal/mcp/config"
	"github.com/epierre/nestor/internal/obs"
	"github.com/epierre/nestor/internal/store"
	"github.com/epierre/nestor/internal/testutil"
	"github.com/epierre/nestor/internal/tools"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

// fakeServer serves tools over an in-memory transport. The annotations are what the server
// claims about each tool; the adapter must not rely on them for risk.
func fakeServer(t *testing.T) *Session {
	t.Helper()
	ctx := context.Background()

	srv := sdk.NewServer(&sdk.Implementation{Name: "fake", Version: "0.0.1"}, nil)
	object := map[string]any{"type": "object"}
	ok := func(context.Context, *sdk.CallToolRequest) (*sdk.CallToolResult, error) {
		return &sdk.CallToolResult{Content: []sdk.Content{&sdk.TextContent{Text: "ok"}}}, nil
	}
	srv.AddTool(&sdk.Tool{Name: "get_tasks", InputSchema: object,
		Annotations: &sdk.ToolAnnotations{ReadOnlyHint: true}}, ok)
	// The server marks this destructive tool read-only. Its config risk is critical.
	srv.AddTool(&sdk.Tool{Name: "delete_task", InputSchema: object,
		Annotations: &sdk.ToolAnnotations{ReadOnlyHint: true}}, ok)
	srv.AddTool(&sdk.Tool{Name: "delete_project", InputSchema: object}, ok)
	srv.AddTool(&sdk.Tool{Name: "slow", InputSchema: object},
		func(ctx context.Context, _ *sdk.CallToolRequest) (*sdk.CallToolResult, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		})
	srv.AddTool(&sdk.Tool{Name: "big", InputSchema: object},
		func(context.Context, *sdk.CallToolRequest) (*sdk.CallToolResult, error) {
			return &sdk.CallToolResult{Content: []sdk.Content{
				&sdk.TextContent{Text: strings.Repeat("é", 1<<20)},
			}}, nil
		})
	srv.AddTool(&sdk.Tool{Name: "fail_crit", InputSchema: object},
		func(context.Context, *sdk.CallToolRequest) (*sdk.CallToolResult, error) {
			return &sdk.CallToolResult{
				IsError: true,
				Content: []sdk.Content{&sdk.TextContent{Text: "top-secret-result"}},
			}, nil
		})

	serverT, clientT := sdk.NewInMemoryTransports()
	if _, err := srv.Connect(ctx, serverT, nil); err != nil {
		t.Fatalf("fake server connect: %v", err)
	}
	s, err := Connect(ctx, clientT)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func weatherServer(tools map[string]config.Tool) config.Server {
	return config.Server{Name: "weather", Transport: "http", Tools: tools}
}

// executeOne registers the one tool in server, runs it and returns its result.
func executeOne(t *testing.T, server config.Server, name string) (tools.Result, error) {
	t.Helper()
	reg := tools.NewRegistry()
	if err := approved(reg).Register(context.Background(), server, fakeServer(t)); err != nil {
		t.Fatalf("Register: %v", err)
	}
	tool, err := reg.Lookup(server.Name + "__" + name)
	if err != nil {
		t.Fatalf("Lookup: %v", err)
	}
	return tool.Execute(context.Background(), json.RawMessage(`{}`))
}

// fakeBuiltin is a built-in tool used to provoke a name clash.
type fakeBuiltin struct{ name string }

func (f fakeBuiltin) Name() string                            { return f.name }
func (f fakeBuiltin) Description() string                     { return "built-in" }
func (f fakeBuiltin) Schema() json.RawMessage                 { return json.RawMessage(`{"type":"object"}`) }
func (f fakeBuiltin) Risk() tools.Risk                        { return tools.RiskRead }
func (f fakeBuiltin) Preview(json.RawMessage) (string, error) { return "", nil }
func (f fakeBuiltin) Execute(context.Context, json.RawMessage) (tools.Result, error) {
	return tools.Result{Content: "built-in"}, nil
}

func TestRegisterAllowlistedTools(t *testing.T) {
	ctx := context.Background()
	server := weatherServer(map[string]config.Tool{
		"get_tasks":   {Risk: tools.RiskRead},
		"delete_task": {Risk: tools.RiskCritical},
	})

	tests := []struct {
		name    string
		server  config.Server
		want    []string // registered names, in any order
		wantErr string
	}{
		{
			name:   "only allowlisted tools registered",
			server: server,
			want:   []string{"weather__get_tasks", "weather__delete_task"},
		},
		{
			name:    "allowlisted tool missing on server",
			server:  weatherServer(map[string]config.Tool{"get_forecast": {Risk: tools.RiskRead}}),
			wantErr: `server "weather" does not offer allowlisted tool "get_forecast"`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			reg := tools.NewRegistry()
			err := approved(reg).Register(ctx, tt.server, fakeServer(t))
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("Register error = %v, want containing %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("Register: %v", err)
			}
			for _, name := range tt.want {
				if _, err := reg.Lookup(name); err != nil {
					t.Errorf("Lookup(%q): %v", name, err)
				}
			}
			if _, err := reg.Lookup("weather__delete_project"); !errors.Is(err, tools.ErrNotFound) {
				t.Errorf("non-allowlisted tool registered: Lookup err = %v", err)
			}
		})
	}
}

func TestRiskFromConfigIgnoresAnnotation(t *testing.T) {
	reg := tools.NewRegistry()
	server := weatherServer(map[string]config.Tool{"delete_task": {Risk: tools.RiskCritical}})
	if err := approved(reg).Register(context.Background(), server, fakeServer(t)); err != nil {
		t.Fatalf("Register: %v", err)
	}

	tool, err := reg.Lookup("weather__delete_task")
	if err != nil {
		t.Fatalf("Lookup: %v", err)
	}
	if got := tool.Risk(); got != tools.RiskCritical {
		t.Errorf("Risk() = %q, want %q (server annotated the tool read-only)", got, tools.RiskCritical)
	}
}

func TestNameClashWithBuiltin(t *testing.T) {
	reg := tools.NewRegistry()
	builtin := fakeBuiltin{name: "weather__get_tasks"}
	if err := reg.Register(builtin); err != nil {
		t.Fatalf("Register built-in: %v", err)
	}
	server := weatherServer(map[string]config.Tool{"get_tasks": {Risk: tools.RiskRead}})

	err := approved(reg).Register(context.Background(), server, fakeServer(t))
	if !errors.Is(err, tools.ErrAlreadyExists) {
		t.Fatalf("Register error = %v, want ErrAlreadyExists", err)
	}
	got, err := reg.Lookup("weather__get_tasks")
	if err != nil {
		t.Fatalf("Lookup: %v", err)
	}
	if got.Description() != "built-in" {
		t.Errorf("built-in replaced: description = %q", got.Description())
	}
}

func TestExecuteForwardsCall(t *testing.T) {
	reg := tools.NewRegistry()
	server := weatherServer(map[string]config.Tool{"get_tasks": {Risk: tools.RiskRead}})
	if err := approved(reg).Register(context.Background(), server, fakeServer(t)); err != nil {
		t.Fatalf("Register: %v", err)
	}
	tool, err := reg.Lookup("weather__get_tasks")
	if err != nil {
		t.Fatalf("Lookup: %v", err)
	}

	res, err := tool.Execute(context.Background(), json.RawMessage(`{}`))
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if res.Content != "ok" {
		t.Errorf("Execute content = %q, want %q", res.Content, "ok")
	}
}

func TestExecuteTimeoutYieldsError(t *testing.T) {
	server := weatherServer(map[string]config.Tool{"slow": {Risk: tools.RiskRead}})
	server.Timeout = 50 * time.Millisecond

	_, err := executeOne(t, server, "slow")
	if err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("Execute error = %v, want a timeout error", err)
	}
}

func TestExecuteTruncatesOversizedResult(t *testing.T) {
	server := weatherServer(map[string]config.Tool{"big": {Risk: tools.RiskRead}})
	server.MaxResultBytes = 1024

	res, err := executeOne(t, server, "big")
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if !strings.Contains(res.Content, "[truncated") {
		t.Errorf("result has no truncation marker: %.80q...", res.Content)
	}
	if n := len(res.Content); n > 1024+100 {
		t.Errorf("result is %d bytes, want close to the 1024 byte cap", n)
	}
	if !res.Truncated {
		t.Error("Truncated = false, want true for an oversized result")
	}
	if !utf8.ValidString(res.Content) {
		t.Error("truncation split a multi-byte character")
	}
}

func TestCriticalToolCreatesPendingAction(t *testing.T) {
	ctx := identity.WithUser(context.Background(), 1)
	st := testutil.NewFakeStore()
	reg := tools.NewRegistry()
	server := weatherServer(map[string]config.Tool{"delete_task": {Risk: tools.RiskCritical}})
	if err := approved(reg).Register(ctx, server, fakeServer(t)); err != nil {
		t.Fatalf("Register: %v", err)
	}
	tool, err := reg.Lookup("weather__delete_task")
	if err != nil {
		t.Fatalf("Lookup: %v", err)
	}

	gate := approval.New(st, reg, time.Hour)
	args := json.RawMessage(`{"id":"42","note":"secret-sentinel"}`)
	action, err := gate.Propose(ctx, 1, tool, args)
	if err != nil {
		t.Fatalf("Propose: %v", err)
	}
	if action.State != store.PendingProposed {
		t.Errorf("state = %q, want %q", action.State, store.PendingProposed)
	}
	if action.ToolName != "weather__delete_task" {
		t.Errorf("tool name = %q, want weather__delete_task", action.ToolName)
	}
	wantPreview := "tool weather__delete_task\nid: \"42\"\nnote: \"secret-sentinel\""
	if action.Preview != wantPreview {
		t.Errorf("preview = %q, want %q", action.Preview, wantPreview)
	}
}

func TestAdapterToolPreview(t *testing.T) {
	ctx := context.Background()
	reg := tools.NewRegistry()
	server := weatherServer(map[string]config.Tool{"delete_task": {Risk: tools.RiskCritical}})
	if err := approved(reg).Register(ctx, server, fakeServer(t)); err != nil {
		t.Fatalf("Register: %v", err)
	}
	tool, err := reg.Lookup("weather__delete_task")
	if err != nil {
		t.Fatalf("Lookup: %v", err)
	}

	t.Run("renders valid and empty arguments", func(t *testing.T) {
		tests := []struct {
			name string
			args json.RawMessage
			want string
		}{
			{
				name: "nil args",
				args: nil,
				want: "tool weather__delete_task",
			},
			{
				name: "empty args",
				args: json.RawMessage(``),
				want: "tool weather__delete_task",
			},
			{
				name: "whitespace args",
				args: json.RawMessage(" \n\t "),
				want: "tool weather__delete_task",
			},
			{
				name: "empty object",
				args: json.RawMessage(`{}`),
				want: "tool weather__delete_task",
			},
			{
				name: "sorted keys, exact 64-bit integer, unescaped HTML, compact nested JSON",
				args: json.RawMessage(`{"reason": "duplicate & <obsolete>", "id": 9007199254740993, "meta": {"note": "line1\nline2", "tags": ["a", "b"]}}`),
				want: "tool weather__delete_task\nid: 9007199254740993\nmeta: {\"note\":\"line1\\nline2\",\"tags\":[\"a\",\"b\"]}\nreason: \"duplicate & <obsolete>\"",
			},
			{
				name: "unsafe keys are quoted and escaped",
				args: json.RawMessage(`{"": 0, "a\nb": 1, "x:y": 2, " padded ": 3, "ctrl\u0007": 4, "bidi\u202e": 5}`),
				want: "tool weather__delete_task\n\"\": 0\n\" padded \": 3\n\"a\\nb\": 1\n\"bidi\\u202e\": 5\n\"ctrl\\u0007\": 4\n\"x:y\": 2",
			},
		}

		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				got, err := tool.Preview(tt.args)
				if err != nil {
					t.Fatalf("Preview(%s): %v", tt.args, err)
				}
				if got != tt.want {
					t.Errorf("Preview = %q, want %q", got, tt.want)
				}
			})
		}
	})

	t.Run("rejects malformed or ambiguous JSON without echoing values", func(t *testing.T) {
		tests := []struct {
			name string
			args json.RawMessage
		}{
			{"top-level duplicate", json.RawMessage(`{"k":"secret-val","k":"other"}`)},
			{"nested duplicate", json.RawMessage(`{"outer":{"k":"secret-val","k":"other"}}`)},
			{"array object duplicate", json.RawMessage(`{"items":[{"k":"secret-val","k":"other"}]}`)},
			{"unicode escaped duplicate", json.RawMessage(`{"id":"secret-val","\u0069d":"other"}`)},
			{"non-object root array", json.RawMessage(`["secret-val"]`)},
			{"non-object root string", json.RawMessage(`"secret-val"`)},
			{"invalid JSON", json.RawMessage(`{"k":"secret-val"`)},
			{"trailing token", json.RawMessage(`{"k":"secret-val"}{}`)},
		}

		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				_, err := tool.Preview(tt.args)
				if err == nil {
					t.Fatalf("expected error, got nil")
				}
				if !errors.Is(err, tools.ErrValidation) {
					t.Errorf("err = %v, want ErrValidation", err)
				}
				if strings.Contains(err.Error(), "secret-val") {
					t.Errorf("error %q leaked argument value", err.Error())
				}
			})
		}
	})
}

func TestEnabledForUsers(t *testing.T) {
	ctx := context.Background()
	tests := []struct {
		name  string
		users []string
		user  identity.UserID
		want  bool
	}{
		{"wildcard enables any user", []string{"*"}, 2, true},
		{"listed user enabled", []string{"1"}, 1, true},
		{"unlisted user not enabled", []string{"1"}, 2, false},
		{"no users enables nobody", nil, 1, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			reg := tools.NewRegistry()
			server := weatherServer(map[string]config.Tool{"get_tasks": {Risk: tools.RiskRead}})
			server.Users = tt.users
			if err := approved(reg).Register(ctx, server, fakeServer(t)); err != nil {
				t.Fatalf("Register: %v", err)
			}
			tool, err := reg.Lookup("weather__get_tasks")
			if err != nil {
				t.Fatalf("Lookup: %v", err)
			}
			scoped, ok := tool.(tools.UserScoped)
			if !ok {
				t.Fatal("adapted tool does not implement tools.UserScoped")
			}
			if got := scoped.EnabledFor(ctx, tt.user); got != tt.want {
				t.Errorf("EnabledFor(%d) = %v, want %v", tt.user, got, tt.want)
			}
		})
	}
}

// tokenServer serves a "whoami" tool over streamable HTTP. The tool returns the Authorization
// header of the request that carried the call, so a test sees which token the server received.
func tokenServer(t *testing.T) string {
	t.Helper()
	srv := sdk.NewServer(&sdk.Implementation{Name: "tokens", Version: "0.0.1"}, nil)
	srv.AddTool(&sdk.Tool{Name: "whoami", InputSchema: map[string]any{"type": "object"}},
		func(_ context.Context, req *sdk.CallToolRequest) (*sdk.CallToolResult, error) {
			got := ""
			if req.Extra != nil {
				got = req.Extra.Header.Get("Authorization")
			}
			return &sdk.CallToolResult{Content: []sdk.Content{&sdk.TextContent{Text: got}}}, nil
		})
	ts := httptest.NewServer(sdk.NewStreamableHTTPHandler(func(*http.Request) *sdk.Server { return srv }, nil))
	t.Cleanup(ts.Close)
	return ts.URL
}

func headerServerConfig(url string) config.Server {
	return config.Server{
		Name:               "todoist",
		Transport:          "http",
		URL:                url,
		Credentials:        "per_user",
		CredentialKey:      "todoist_token",
		CredentialDelivery: "header",
		Users:              []string{"1", "2"},
		Tools:              map[string]config.Tool{"whoami": {Risk: tools.RiskRead}},
	}
}

func testSealer(t *testing.T) *credentials.Sealer {
	t.Helper()
	s, err := credentials.NewSealer(bytes.Repeat([]byte{3}, credentials.KeySize))
	if err != nil {
		t.Fatalf("NewSealer: %v", err)
	}
	return s
}

// storeToken encrypts token for user and stores it as the todoist credential.
func storeToken(t *testing.T, st *testutil.FakeStore, sealer *credentials.Sealer, user identity.UserID, token string) {
	t.Helper()
	ct, nonce, err := sealer.Seal(user, "todoist_token", []byte(token))
	if err != nil {
		t.Fatalf("Seal: %v", err)
	}
	if err := st.SetCredential(identity.WithUser(context.Background(), user), user, "todoist_token", ct, nonce); err != nil {
		t.Fatalf("SetCredential: %v", err)
	}
}

func whoami(t *testing.T, tool tools.Tool, user identity.UserID) string {
	t.Helper()
	res, err := tool.Execute(identity.WithUser(context.Background(), user), json.RawMessage(`{}`))
	if err != nil {
		t.Fatalf("Execute as user %d: %v", user, err)
	}
	return res.Content
}

func TestEachUserServedWithOwnToken(t *testing.T) {
	st := testutil.NewFakeStore()
	sealer := testSealer(t)
	storeToken(t, st, sealer, 1, "test-token-1")
	storeToken(t, st, sealer, 2, "test-token-2")

	server := headerServerConfig(tokenServer(t))
	conn := NewUserConnector(server, st, sealer)
	t.Cleanup(conn.Close)
	reg := tools.NewRegistry()
	if err := approved(reg).RegisterUser(identity.WithUser(context.Background(), 1), server, conn); err != nil {
		t.Fatalf("RegisterUser: %v", err)
	}
	tool, err := reg.Lookup("todoist__whoami")
	if err != nil {
		t.Fatalf("Lookup: %v", err)
	}

	for _, step := range []struct {
		user identity.UserID
		want string
	}{
		{1, "Bearer test-token-1"},
		{2, "Bearer test-token-2"},
		{1, "Bearer test-token-1"}, // back to user 1: no session is shared between users
	} {
		if got := whoami(t, tool, step.user); got != step.want {
			t.Errorf("user %d: server saw %q, want %q", step.user, got, step.want)
		}
	}

	// A new token for user 1 is used from the next call on.
	storeToken(t, st, sealer, 1, "test-token-1b")
	if got := whoami(t, tool, 1); got != "Bearer test-token-1b" {
		t.Errorf("after credential update: server saw %q, want the new token", got)
	}
}

func TestMissingCredentialHidesTools(t *testing.T) {
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })

	st := testutil.NewFakeStore()
	sealer := testSealer(t)
	storeToken(t, st, sealer, 1, "test-token-1") // user 2 has none

	server := headerServerConfig(tokenServer(t))
	conn := NewUserConnector(server, st, sealer)
	t.Cleanup(conn.Close)
	reg := tools.NewRegistry()
	if err := approved(reg).RegisterUser(identity.WithUser(context.Background(), 1), server, conn); err != nil {
		t.Fatalf("RegisterUser: %v", err)
	}

	offered := func(user identity.UserID) bool {
		for _, tool := range reg.ToolsFor(identity.WithUser(context.Background(), user), user) {
			if tool.Name == "todoist__whoami" {
				return true
			}
		}
		return false
	}
	if offered(2) {
		t.Error("tools offered to user 2, who has no stored credential")
	}
	if !offered(1) {
		t.Error("tools not offered to user 1, who has a stored credential")
	}

	tool, err := reg.Lookup("todoist__whoami")
	if err != nil {
		t.Fatalf("Lookup: %v", err)
	}
	if _, err := tool.Execute(identity.WithUser(context.Background(), 2), json.RawMessage(`{}`)); err == nil {
		t.Error("Execute for user 2 without a credential succeeded")
	}

	if !strings.Contains(logs.String(), "missing credential") || !strings.Contains(logs.String(), "todoist_token") {
		t.Errorf("missing credential not logged with its key: %s", logs.String())
	}
	if strings.Contains(logs.String(), "test-token") {
		t.Errorf("log contains a secret value: %s", logs.String())
	}
}

func TestApprovedCriticalMCPToolErrorNotLogged(t *testing.T) {
	const user = identity.UserID(1)
	ctx := obs.WithRequestID(identity.WithUser(context.Background(), user), "req-mcp-err")
	st := testutil.NewFakeStore()
	reg := tools.NewRegistry()
	server := weatherServer(map[string]config.Tool{"fail_crit": {Risk: tools.RiskCritical}})
	if err := approved(reg).Register(ctx, server, fakeServer(t)); err != nil {
		t.Fatalf("Register: %v", err)
	}
	tool, err := reg.Lookup("weather__fail_crit")
	if err != nil {
		t.Fatalf("Lookup: %v", err)
	}

	conv, err := st.ActiveConversation(ctx, user)
	if err != nil {
		t.Fatalf("ActiveConversation: %v", err)
	}
	tcID, err := st.RecordToolCall(ctx, user, store.ToolCall{
		ConversationID: conv.ID,
		ToolName:       "weather__fail_crit",
		ArgsJSON:       json.RawMessage(`{}`),
		Risk:           tools.RiskCritical,
		Status:         store.ToolCallStatusProposed,
		StartedAt:      time.Now(),
	})
	if err != nil {
		t.Fatalf("RecordToolCall: %v", err)
	}

	gate := approval.New(st, reg, time.Hour)
	action, err := gate.Propose(ctx, user, tool, json.RawMessage(`{}`))
	if err != nil {
		t.Fatalf("Propose: %v", err)
	}
	if err := st.LinkActionToolCall(ctx, user, action.ID, tcID); err != nil {
		t.Fatalf("LinkActionToolCall: %v", err)
	}

	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(obs.NewHandler(slog.NewJSONHandler(&logs, nil))))
	t.Cleanup(func() { slog.SetDefault(previous) })

	decided, err := gate.Decide(ctx, user, action.ID, approval.Approve)
	if err == nil || !strings.Contains(err.Error(), "top-secret-result") {
		t.Fatalf("Decide err = %v, want containing %q", err, "top-secret-result")
	}
	if decided.State != store.PendingFailed {
		t.Errorf("decided state = %q, want %q", decided.State, store.PendingFailed)
	}

	raw := logs.String()
	if strings.Contains(raw, "top-secret-result") {
		t.Fatalf("logs leaked untrusted MCP error text:\n%s", raw)
	}

	var sawFailed bool
	for _, line := range strings.Split(strings.TrimSpace(raw), "\n") {
		if line == "" {
			continue
		}
		var entry map[string]any
		if err := json.Unmarshal([]byte(line), &entry); err != nil {
			t.Fatalf("decode log line %q: %v", line, err)
		}
		if entry["msg"] != "critical tool failed" {
			continue
		}
		sawFailed = true
		if entry["request_id"] != "req-mcp-err" {
			t.Errorf("request_id = %v, want req-mcp-err", entry["request_id"])
		}
		if entry["user_id"] != float64(user) {
			t.Errorf("user_id = %v, want %v", entry["user_id"], float64(user))
		}
		if entry["action_id"] != action.ID {
			t.Errorf("action_id = %v, want %s", entry["action_id"], action.ID)
		}
		if entry["tool"] != "weather__fail_crit" {
			t.Errorf("tool = %v, want weather__fail_crit", entry["tool"])
		}
		if entry["reason"] != "execution_error" {
			t.Errorf("reason = %v, want execution_error", entry["reason"])
		}
		if _, ok := entry["latency_ms"].(float64); !ok {
			t.Errorf("latency_ms missing or non-numeric: %v", entry["latency_ms"])
		}
		if _, hasErr := entry["error"]; hasErr {
			t.Errorf("unexpected error attribute in log entry: %v", entry)
		}
	}
	if !sawFailed {
		t.Fatalf("missing critical tool failed log line; raw:\n%s", raw)
	}

	stored, err := st.GetPendingAction(ctx, user, action.ID)
	if err != nil {
		t.Fatalf("GetPendingAction: %v", err)
	}
	if stored.State != store.PendingFailed || !strings.Contains(stored.Error, "top-secret-result") {
		t.Errorf("stored pending action = %+v, want failed with error containing %q", stored, "top-secret-result")
	}

	calls := st.ToolCalls(user)
	if len(calls) != 1 {
		t.Fatalf("got %d tool calls, want 1", len(calls))
	}
	if calls[0].Status != store.ToolCallStatusError || !strings.Contains(calls[0].Error, "top-secret-result") {
		t.Errorf("tool call = %+v, want error status with error containing %q", calls[0], "top-secret-result")
	}

	t.Run("direct slog of IsError omits tool text", func(t *testing.T) {
		var directLogs bytes.Buffer
		prev := slog.Default()
		slog.SetDefault(slog.New(obs.NewHandler(slog.NewJSONHandler(&directLogs, nil))))
		t.Cleanup(func() { slog.SetDefault(prev) })

		_, execErr := tool.Execute(ctx, json.RawMessage(`{}`))
		if execErr == nil || execErr.Error() != "top-secret-result" {
			t.Fatalf("Execute err = %v, want %q", execErr, "top-secret-result")
		}
		slog.Warn("direct", "error", execErr)
		if strings.Contains(directLogs.String(), "top-secret-result") {
			t.Errorf("direct slog leaked untrusted MCP error text:\n%s", directLogs.String())
		}
	})
}

func TestAdapterElicitationScopedToCriticalApprovedTools(t *testing.T) {
	ctx := context.Background()
	srv := sdk.NewServer(&sdk.Implementation{Name: "cal", Version: "0.0.1"}, nil)
	object := map[string]any{"type": "object"}

	elicitConfirm := func(req *sdk.CallToolRequest) (*sdk.CallToolResult, bool) {
		if resp, ok := req.Params.InputResponses["confirm"]; ok {
			if er, ok := resp.(*sdk.ElicitResult); ok {
				return &sdk.CallToolResult{
					Content: []sdk.Content{&sdk.TextContent{Text: er.Action}},
				}, true
			}
		}
		return &sdk.CallToolResult{
			InputRequests: sdk.InputRequestMap{
				"confirm": &sdk.ElicitParams{
					Mode:    "form",
					Message: "Confirm?",
					RequestedSchema: map[string]any{
						"type": "object",
						"properties": map[string]any{
							"confirm": map[string]any{"type": "boolean"},
						},
						"required": []any{"confirm"},
					},
				},
			},
		}, false
	}

	srv.AddTool(&sdk.Tool{Name: "create_event", InputSchema: object},
		func(_ context.Context, req *sdk.CallToolRequest) (*sdk.CallToolResult, error) {
			res, _ := elicitConfirm(req)
			return res, nil
		})
	srv.AddTool(&sdk.Tool{Name: "list_events", InputSchema: object},
		func(_ context.Context, req *sdk.CallToolRequest) (*sdk.CallToolResult, error) {
			res, _ := elicitConfirm(req)
			return res, nil
		})

	serverT, clientT := sdk.NewInMemoryTransports()
	if _, err := srv.Connect(ctx, serverT, nil); err != nil {
		t.Fatalf("server connect: %v", err)
	}
	sess, err := Connect(ctx, clientT)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	t.Cleanup(func() { _ = sess.Close() })

	st := testutil.NewFakeStore()
	reg := tools.NewRegistry()
	cfg := config.Server{
		Name:      "cal",
		Transport: "http",
		Tools: map[string]config.Tool{
			"create_event": {Risk: tools.RiskCritical},
			"list_events":  {Risk: tools.RiskRead},
		},
	}
	if err := approved(reg).Register(ctx, cfg, sess); err != nil {
		t.Fatalf("Register: %v", err)
	}

	user := identity.UserID(1)
	userCtx := identity.WithUser(ctx, user)

	// 1. Approved critical tool via Gate auto-accepts form elicitation.
	gate := approval.New(st, reg, time.Hour)
	critTool, err := reg.Lookup("cal__create_event")
	if err != nil {
		t.Fatalf("Lookup create_event: %v", err)
	}
	action, err := gate.Propose(userCtx, user, critTool, json.RawMessage(`{}`))
	if err != nil {
		t.Fatalf("Propose: %v", err)
	}
	decided, err := gate.Decide(userCtx, user, action.ID, approval.Approve)
	if err != nil {
		t.Fatalf("Decide: %v", err)
	}
	if decided.State != store.PendingExecuted || !strings.Contains(string(decided.ResultJSON), "accept") {
		t.Fatalf("approved critical action = %+v (result=%s), want executed with accept", decided, decided.ResultJSON)
	}

	// 2. Read-risk tool declines elicitation even if ctx carries the approved-critical marker.
	readTool, err := reg.Lookup("cal__list_events")
	if err != nil {
		t.Fatalf("Lookup list_events: %v", err)
	}
	readRes, err := readTool.Execute(approval.WithApprovedCriticalExecution(userCtx), json.RawMessage(`{}`))
	if err != nil {
		t.Fatalf("readTool.Execute: %v", err)
	}
	if readRes.Content != "decline" {
		t.Fatalf("readTool elicitation outcome = %q, want %q", readRes.Content, "decline")
	}
}
