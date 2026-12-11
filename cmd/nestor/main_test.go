package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/cookiejar"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/time/rate"

	"github.com/epierre/nestor/internal/agent"
	"github.com/epierre/nestor/internal/appconv"
	"github.com/epierre/nestor/internal/approval"
	"github.com/epierre/nestor/internal/briefings"
	"github.com/epierre/nestor/internal/channel"
	"github.com/epierre/nestor/internal/config"
	"github.com/epierre/nestor/internal/credentials"
	"github.com/epierre/nestor/internal/httpapi"
	"github.com/epierre/nestor/internal/httpauth"
	"github.com/epierre/nestor/internal/identity"
	"github.com/epierre/nestor/internal/mail"
	"github.com/epierre/nestor/internal/maildelegation"
	"github.com/epierre/nestor/internal/model"
	"github.com/epierre/nestor/internal/prompt"
	"github.com/epierre/nestor/internal/store"
	"github.com/epierre/nestor/internal/store/postgres"
	"github.com/epierre/nestor/internal/testutil"
	"github.com/epierre/nestor/internal/tools"
	"github.com/epierre/nestor/web"
)

// fakeNotifier records the messages sent to chats.
type fakeNotifier struct {
	chats []int64
	texts []string
}

func (f *fakeNotifier) Notify(_ context.Context, chatID int64, text string) error {
	f.chats = append(f.chats, chatID)
	f.texts = append(f.texts, text)
	return nil
}

func TestMissingBotTokenExitsNonZero(t *testing.T) {
	const secret = "api-key-sentinel"
	if os.Getenv("NESTOR_TEST_RUN_MAIN") == "1" {
		main()
		return
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestMissingBotTokenExitsNonZero$")
	cmd.Env = []string{
		"NESTOR_TEST_RUN_MAIN=1",
		"ALLOWED_TELEGRAM_USERS=123:Owner",
		"DATABASE_URL=postgres://nestor:test-password@127.0.0.1:1/nestor",
		"LLM_BASE_URL=http://127.0.0.1:1/v1",
		"LLM_API_KEY=" + secret,
	}

	out, err := cmd.CombinedOutput()

	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 1 {
		t.Fatalf("got error %v, want exit status 1; output: %s", err, out)
	}
	if !strings.Contains(string(out), "TELEGRAM_BOT_TOKEN") {
		t.Errorf("output %s does not name the variable", out)
	}
	if strings.Contains(string(out), secret) || strings.Contains(string(out), "test-password") {
		t.Errorf("output contains a secret: %s", out)
	}
}

func TestAgentOptionsComeFromConfig(t *testing.T) {
	reg := tools.NewRegistry()
	loc, err := time.LoadLocation("Europe/Zurich")
	if err != nil {
		t.Fatalf("LoadLocation: %v", err)
	}
	const wantPrompt = "You are Nestor."
	got := agentOptions(config.Config{LLMModel: "strong", HistoryLimit: 12, MaxLoopIterations: 3}, wantPrompt, reg, loc)

	if got.Model != "strong" || got.SystemPrompt != wantPrompt || got.HistoryLimit != 12 ||
		got.MaxIterations != 3 || got.Tools != reg || got.Location != loc {
		t.Errorf("got %+v, want strong/12/3 with prompt, registry and Europe/Zurich", got)
	}
}

func TestAllowedIdentities(t *testing.T) {
	got := allowedIdentities([]config.TelegramUser{
		{ID: 123, DisplayName: "Owner"},
		{ID: 456, DisplayName: "Ana"},
	})

	want := []postgres.AllowedIdentity{
		{ExternalID: "123", DisplayName: "Owner"},
		{ExternalID: "456", DisplayName: "Ana"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v, want %+v", got, want)
	}
}

func TestBuiltInToolsAlwaysRegistered(t *testing.T) {
	st := testutil.NewFakeStore()
	reg := toolRegistry(false, &fakeNotifier{}, st, &testutil.FakeModel{}, "web-search", time.UTC, nil, &testutil.FakeMailProvider{}, nil, true)
	var got []string
	for _, def := range reg.Tools() {
		got = append(got, def.Name)
	}
	want := []string{
		"task_add", "task_list", "task_complete", "task_delete",
		"reminder_add", "reminder_list", "reminder_cancel",
		"web_search",
		"people_search", "person_get", "people_list_tags",
		"person_save", "person_add_note", "person_delete_note", "person_tag",
		"person_delete",
		"mail_list_accounts", "mail_list", "mail_read", "mail_search", "mail_read_attachment",
		"mail_update_labels", "mail_create_draft", "mail_send",
		"briefing_list", "briefing_configure", "briefing_run",
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("tools %v, want %v", got, want)
	}
	wantRisks := map[string]tools.Risk{
		"web_search":           tools.RiskRead,
		"people_search":        tools.RiskRead,
		"person_get":           tools.RiskRead,
		"people_list_tags":     tools.RiskRead,
		"person_save":          tools.RiskReversible,
		"person_add_note":      tools.RiskReversible,
		"person_delete_note":   tools.RiskReversible,
		"person_tag":           tools.RiskReversible,
		"person_delete":        tools.RiskCritical,
		"mail_list_accounts":   tools.RiskRead,
		"mail_list":            tools.RiskRead,
		"mail_read":            tools.RiskRead,
		"mail_search":          tools.RiskRead,
		"mail_read_attachment": tools.RiskRead,
		"mail_update_labels":   tools.RiskReversible,
		"mail_create_draft":    tools.RiskReversible,
		"mail_send":            tools.RiskCritical,
		"briefing_list":        tools.RiskRead,
		"briefing_configure":   tools.RiskReversible,
		"briefing_run":         tools.RiskReversible,
	}
	for name, wantRisk := range wantRisks {
		tl, err := reg.Lookup(name)
		if err != nil {
			t.Fatalf("Lookup %s: %v", name, err)
		}
		if tl.Risk() != wantRisk {
			t.Errorf("%s risk %v, want %v", name, tl.Risk(), wantRisk)
		}
	}
}

func TestDemoToolsOfferedOnlyWhenEnabled(t *testing.T) {
	names := func(reg *tools.Registry) []string {
		var got []string
		for _, def := range reg.Tools() {
			got = append(got, def.Name)
		}
		return got
	}

	st := testutil.NewFakeStore()
	on := toolRegistry(true, &fakeNotifier{}, st, &testutil.FakeModel{}, "web-search", time.UTC, nil, &testutil.FakeMailProvider{}, nil, true)
	if got := names(on); !slices.Contains(got, "current_time") || !slices.Contains(got, "notify_self") {
		t.Errorf("enabled: tools %v, want current_time and notify_self", got)
	}
	notify, err := on.Lookup("notify_self")
	if err != nil {
		t.Fatalf("Lookup notify_self: %v", err)
	}
	if notify.Risk() != tools.RiskCritical {
		t.Errorf("notify_self risk %v, want critical", notify.Risk())
	}

	if got := names(toolRegistry(false, &fakeNotifier{}, st, &testutil.FakeModel{}, "web-search", time.UTC, nil, &testutil.FakeMailProvider{}, nil, true)); slices.Contains(got, "notify_self") || slices.Contains(got, "current_time") {
		t.Errorf("disabled: tools %v, want no demo tools", got)
	}
}

func TestDemoToolsReachTheModel(t *testing.T) {
	cfg := config.Config{EnableDemoTools: true, LLMModel: "cheap", WebSearchModel: "web-search", HistoryLimit: 5, MaxLoopIterations: 2}
	st := testutil.NewFakeStore()
	client := &testutil.FakeModel{Reply: func(model.CompletionRequest) (model.CompletionResponse, error) {
		return model.CompletionResponse{Content: "ok"}, nil
	}}
	reg := toolRegistry(true, &fakeNotifier{}, st, client, cfg.WebSearchModel, time.UTC, nil, &testutil.FakeMailProvider{}, nil, true)
	a := agent.New(client, st, agentOptions(cfg, "test prompt", reg, time.UTC))

	if _, err := a.HandleMessage(identity.WithUser(context.Background(), 1), "hello"); err != nil {
		t.Fatalf("HandleMessage: %v", err)
	}
	var offered []string
	for _, def := range client.Requests()[0].Tools {
		offered = append(offered, def.Name)
	}
	if !slices.Contains(offered, "notify_self") || !slices.Contains(offered, "task_add") {
		t.Errorf("model was offered %v, want the demo and task tools", offered)
	}
}

func TestNotifySelfSendsToTheRequestChat(t *testing.T) {
	notifier := &fakeNotifier{}
	reg := toolRegistry(true, notifier, testutil.NewFakeStore(), &testutil.FakeModel{}, "web-search", time.UTC, nil, &testutil.FakeMailProvider{}, nil, true)
	tool, err := reg.Lookup("notify_self")
	if err != nil {
		t.Fatalf("Lookup: %v", err)
	}
	args := json.RawMessage(`{"text": "Dentist at 3pm"}`)

	ctx := channel.WithChat(identity.WithUser(context.Background(), 1), 777)
	if _, err := tool.Execute(ctx, args); err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if !reflect.DeepEqual(notifier.chats, []int64{777}) || !strings.Contains(notifier.texts[0], "Dentist at 3pm") {
		t.Errorf("sent to %v %q, want the text to chat 777", notifier.chats, notifier.texts)
	}

	if _, err := tool.Execute(identity.WithUser(context.Background(), 1), args); err == nil {
		t.Error("Execute without a chat succeeded, want an error")
	}
	if len(notifier.chats) != 1 {
		t.Errorf("a message was sent without a chat: %v", notifier.chats)
	}
}

func TestWebSearchEndToEndWithAgent(t *testing.T) {
	st := testutil.NewFakeStore()
	cfg := config.Config{
		LLMModel:          "cheap",
		WebSearchModel:    "custom-search",
		HistoryLimit:      10,
		MaxLoopIterations: 4,
	}
	client := &testutil.FakeModel{Reply: func(req model.CompletionRequest) (model.CompletionResponse, error) {
		if req.Model == "custom-search" {
			return model.CompletionResponse{
				Content:   "Grounded answer for " + req.Messages[1].Content,
				Citations: []model.Citation{{Title: "Official Docs", URL: "https://example.org/docs"}},
				Usage:     model.Usage{PromptTokens: 11, CompletionTokens: 7},
			}, nil
		}
		last := req.Messages[len(req.Messages)-1]
		if last.Role == model.RoleTool {
			return model.CompletionResponse{
				Content: "Reply from tool: " + last.Content,
				Usage:   model.Usage{PromptTokens: 30, CompletionTokens: 12},
			}, nil
		}
		return model.CompletionResponse{
			ToolCalls: []model.ToolCall{{
				ID:        "call_ws_" + last.Content,
				Name:      "web_search",
				Arguments: json.RawMessage(`{"query":"` + last.Content + `"}`),
			}},
			Usage: model.Usage{PromptTokens: 20, CompletionTokens: 8},
		}, nil
	}}

	reg := toolRegistry(false, &fakeNotifier{}, st, client, cfg.WebSearchModel, time.UTC, nil, &testutil.FakeMailProvider{}, nil, true)
	a := agent.New(client, st, agentOptions(cfg, "test prompt", reg, time.UTC))

	reply1, err := a.HandleMessage(identity.WithUser(context.Background(), 1), "alpha")
	if err != nil {
		t.Fatalf("HandleMessage user 1: %v", err)
	}
	reply2, err := a.HandleMessage(identity.WithUser(context.Background(), 2), "beta")
	if err != nil {
		t.Fatalf("HandleMessage user 2: %v", err)
	}

	if !strings.Contains(reply1, "[data]") || !strings.Contains(reply1, "Grounded answer for alpha") || !strings.Contains(reply1, "Official Docs (https://example.org/docs)") {
		t.Errorf("reply1 = %q", reply1)
	}
	if !strings.Contains(reply2, "Grounded answer for beta") || strings.Contains(reply2, "alpha") {
		t.Errorf("reply2 = %q", reply2)
	}

	// Each user should have 3 model calls: main turn 1 -> web_search (custom-search) -> main turn 2,
	// and 1 web_search tool call under their own user ID and conversation.
	for _, tc := range []struct {
		user  identity.UserID
		query string
	}{
		{1, "alpha"},
		{2, "beta"},
	} {
		mcalls := st.ModelCalls(tc.user)
		if len(mcalls) != 3 {
			t.Fatalf("user %d model calls = %d, want 3: %+v", tc.user, len(mcalls), mcalls)
		}
		if mcalls[0].Model != "cheap" || mcalls[1].Model != "custom-search" || mcalls[2].Model != "cheap" {
			t.Errorf("user %d model sequence = [%s, %s, %s]", tc.user, mcalls[0].Model, mcalls[1].Model, mcalls[2].Model)
		}
		if mcalls[1].ConversationID != mcalls[0].ConversationID {
			t.Errorf("user %d search conversation %d != main %d", tc.user, mcalls[1].ConversationID, mcalls[0].ConversationID)
		}
		tcalls := st.ToolCalls(tc.user)
		if len(tcalls) != 1 || tcalls[0].ToolName != "web_search" || tcalls[0].Status != "executed" {
			t.Errorf("user %d tool calls = %+v", tc.user, tcalls)
		}
	}

	// Verify search request had no tools and no conversation history from the other user.
	reqs := client.Requests()
	if len(reqs) != 6 {
		t.Fatalf("total model requests = %d, want 6", len(reqs))
	}
	for _, idx := range []int{1, 4} {
		if len(reqs[idx].Tools) != 0 || len(reqs[idx].Messages) != 2 {
			t.Errorf("search req[%d] not isolated: tools=%d msgs=%d", idx, len(reqs[idx].Tools), len(reqs[idx].Messages))
		}
	}
}

func TestLoadSystemPromptAndAgentOptions(t *testing.T) {
	const sentinel = "SENTINEL-PROMPT-SECRET-TEXT"
	raw := []byte("\n  You are Nestor. " + sentinel + "  \n")
	sum := sha256.Sum256(raw)
	wantSHA := "sha256:" + hex.EncodeToString(sum[:])

	promptPath := filepath.Join(t.TempDir(), "system_prompt.md")
	if err := os.WriteFile(promptPath, raw, 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	var logBuf bytes.Buffer
	prevLogger := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logBuf, nil)))
	t.Cleanup(func() { slog.SetDefault(prevLogger) })

	cfg := config.Config{
		LLMModel:          "cheap",
		HistoryLimit:      10,
		MaxLoopIterations: 2,
		SystemPromptPath:  promptPath,
	}
	loaded, err := loadSystemPrompt(cfg)
	if err != nil {
		t.Fatalf("loadSystemPrompt: %v", err)
	}
	if loaded.Text != "You are Nestor. "+sentinel || loaded.Bytes != len(raw) || loaded.SHA256 != wantSHA {
		t.Fatalf("loaded = %+v, want trimmed text, bytes=%d, sha256=%s", loaded, len(raw), wantSHA)
	}

	logOutput := logBuf.String()
	if strings.Contains(logOutput, sentinel) {
		t.Errorf("startup log leaked prompt text: %s", logOutput)
	}
	var logEntry map[string]any
	if err := json.Unmarshal([]byte(strings.TrimSpace(logOutput)), &logEntry); err != nil {
		t.Fatalf("unmarshal log line %q: %v", logOutput, err)
	}
	if logEntry["msg"] != "system prompt loaded" {
		t.Errorf("msg = %v, want %q", logEntry["msg"], "system prompt loaded")
	}
	if logEntry["path"] != promptPath {
		t.Errorf("path = %v, want %q", logEntry["path"], promptPath)
	}
	if int(logEntry["bytes"].(float64)) != len(raw) {
		t.Errorf("bytes = %v, want %d", logEntry["bytes"], len(raw))
	}
	if logEntry["sha256"] != wantSHA {
		t.Errorf("sha256 = %v, want %q", logEntry["sha256"], wantSHA)
	}

	client := &testutil.FakeModel{Reply: func(model.CompletionRequest) (model.CompletionResponse, error) {
		return model.CompletionResponse{Content: "Bonjour."}, nil
	}}
	st := testutil.NewFakeStore()
	reg := tools.NewRegistry()
	a := agent.New(client, st, agentOptions(cfg, loaded.Text, reg, time.UTC))
	if _, err := a.HandleMessage(identity.WithUser(context.Background(), 1), "hello"); err != nil {
		t.Fatalf("HandleMessage: %v", err)
	}
	reqs := client.Requests()
	if len(reqs) != 1 || len(reqs[0].Messages) == 0 {
		t.Fatalf("unexpected requests: %+v", reqs)
	}
	sysMsg := reqs[0].Messages[0]
	if sysMsg.Role != model.RoleSystem || !strings.HasPrefix(sysMsg.Content, loaded.Text) {
		t.Errorf("system message = %+v, want RoleSystem starting with %q", sysMsg, loaded.Text)
	}
}

func TestMissingOrInvalidSystemPromptExitsNonZero(t *testing.T) {
	const (
		botTokenSecret = "bot-token-sentinel"
		apiKeySecret   = "api-key-sentinel"
		dbSecret       = "test-password"
	)
	if os.Getenv("NESTOR_TEST_RUN_MAIN") == "1" {
		main()
		return
	}

	cases := []struct {
		name  string
		setup func(t *testing.T) (set bool, val string)
	}{
		{
			name:  "unset",
			setup: func(*testing.T) (bool, string) { return false, "" },
		},
		{
			name: "missing file",
			setup: func(t *testing.T) (bool, string) {
				return true, filepath.Join(t.TempDir(), "missing.md")
			},
		},
		{
			name: "directory",
			setup: func(t *testing.T) (bool, string) {
				return true, t.TempDir()
			},
		},
		{
			name: "whitespace only",
			setup: func(t *testing.T) (bool, string) {
				p := filepath.Join(t.TempDir(), "blank.md")
				if err := os.WriteFile(p, []byte(" \t\n "), 0o600); err != nil {
					t.Fatal(err)
				}
				return true, p
			},
		},
		{
			name: "nul byte",
			setup: func(t *testing.T) (bool, string) {
				p := filepath.Join(t.TempDir(), "nul.md")
				if err := os.WriteFile(p, []byte("hello\x00world"), 0o600); err != nil {
					t.Fatal(err)
				}
				return true, p
			},
		},
		{
			name: "invalid utf8",
			setup: func(t *testing.T) (bool, string) {
				p := filepath.Join(t.TempDir(), "badutf8.md")
				if err := os.WriteFile(p, []byte{0xff, 0xfe, 'a'}, 0o600); err != nil {
					t.Fatal(err)
				}
				return true, p
			},
		},
		{
			name: "oversized 4097 bytes",
			setup: func(t *testing.T) (bool, string) {
				p := filepath.Join(t.TempDir(), "big.md")
				if err := os.WriteFile(p, []byte(strings.Repeat("a", prompt.MaxBytes+1)), 0o600); err != nil {
					t.Fatal(err)
				}
				return true, p
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			set, val := tc.setup(t)
			cmd := exec.Command(os.Args[0], "-test.run=^TestMissingOrInvalidSystemPromptExitsNonZero$")
			env := []string{
				"NESTOR_TEST_RUN_MAIN=1",
				"TELEGRAM_BOT_TOKEN=" + botTokenSecret,
				"ALLOWED_TELEGRAM_USERS=123:Owner",
				"DATABASE_URL=postgres://nestor:" + dbSecret + "@127.0.0.1:1/nestor",
				"LLM_BASE_URL=http://127.0.0.1:1/v1",
				"LLM_API_KEY=" + apiKeySecret,
			}
			if set {
				env = append(env, "SYSTEM_PROMPT_FILE="+val)
			}
			cmd.Env = env

			out, err := cmd.CombinedOutput()
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.ExitCode() != 1 {
				t.Fatalf("got error %v, want exit status 1; output: %s", err, out)
			}
			if !strings.Contains(string(out), "SYSTEM_PROMPT_FILE") {
				t.Errorf("output %s does not name SYSTEM_PROMPT_FILE", out)
			}
			for _, secret := range []string{botTokenSecret, apiKeySecret, dbSecret} {
				if strings.Contains(string(out), secret) {
					t.Errorf("output leaked secret %q: %s", secret, out)
				}
			}
		})
	}
}

func TestAdminSubcommandsRunWithoutSystemPromptFile(t *testing.T) {
	env := map[string]string{
		"TELEGRAM_BOT_TOKEN":     "bot-token",
		"ALLOWED_TELEGRAM_USERS": "123:Owner",
		"DATABASE_URL":           "postgres://nestor:pw@127.0.0.1:1/nestor?connect_timeout=1",
		"LLM_BASE_URL":           "http://127.0.0.1:1/v1",
		"LLM_API_KEY":            "sk-test",
	}
	getenv := func(k string) string { return env[k] }

	t.Run("credentials", func(t *testing.T) {
		var out bytes.Buffer
		err := runCredentials(context.Background(), []string{"set", "1", "tok"}, getenv, strings.NewReader("val"), &out)
		if err == nil || strings.Contains(err.Error(), "SYSTEM_PROMPT_FILE") {
			t.Fatalf("runCredentials error = %v, should not require SYSTEM_PROMPT_FILE", err)
		}
		if !strings.Contains(err.Error(), "CREDENTIALS_KEY") {
			t.Errorf("runCredentials error = %v, want CREDENTIALS_KEY check after config.Load", err)
		}
	})

	t.Run("mcp", func(t *testing.T) {
		var out bytes.Buffer
		err := runMCP(context.Background(), []string{"approve", "srv", "tool"}, getenv, strings.NewReader(""), &out)
		if err == nil || strings.Contains(err.Error(), "SYSTEM_PROMPT_FILE") {
			t.Fatalf("runMCP error = %v, should not require SYSTEM_PROMPT_FILE", err)
		}
		if !strings.Contains(err.Error(), "open store") {
			t.Errorf("runMCP error = %v, want open store error", err)
		}
	})

	t.Run("skills", func(t *testing.T) {
		root := t.TempDir()
		skillDir := filepath.Join(root, "demo")
		if err := os.MkdirAll(skillDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte("---\nname: demo\ndescription: Demo.\n---\nHi.\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		if err := skillsCommand(root, []string{"pin", "demo"}, &out); err != nil {
			t.Fatalf("skillsCommand: %v", err)
		}
		if !strings.Contains(out.String(), "hash: sha256:") {
			t.Errorf("skillsCommand output = %q, want hash", out.String())
		}
	})
}

func TestAdminSubcommandsSkipPromptAndBriefingsFiles(t *testing.T) {
	dbOnlyEnv := func(k string) string {
		if k == "DATABASE_URL" {
			return "postgres://nestor:pw@127.0.0.1:1/nestor?connect_timeout=1"
		}
		// Explicitly leave SYSTEM_PROMPT_FILE, BRIEFINGS_DIR, TITLE_MODEL, TELEGRAM_BOT_TOKEN, LLM_*, CREDENTIALS_KEY unset.
		return ""
	}
	fullBotEnv := func(k string) string {
		switch k {
		case "TELEGRAM_BOT_TOKEN":
			return "bot-token"
		case "ALLOWED_TELEGRAM_USERS":
			return "123:Owner"
		case "DATABASE_URL":
			return "postgres://nestor:pw@127.0.0.1:1/nestor?connect_timeout=1"
		case "LLM_BASE_URL":
			return "http://127.0.0.1:1/v1"
		case "LLM_API_KEY":
			return "sk-test"
		default:
			return ""
		}
	}

	assertSkipsPromptAndBriefings := func(t *testing.T, name string, err error, wantSubstr string) {
		t.Helper()
		if err == nil {
			t.Fatalf("%s unexpectedly succeeded without DB", name)
		}
		if strings.Contains(err.Error(), "SYSTEM_PROMPT_FILE") || strings.Contains(err.Error(), "BRIEFINGS_DIR") {
			t.Fatalf("%s error = %v, must not require SYSTEM_PROMPT_FILE or BRIEFINGS_DIR", name, err)
		}
		if !strings.Contains(err.Error(), wantSubstr) {
			t.Errorf("%s error = %v, want substring %q", name, err, wantSubstr)
		}
	}

	t.Run("auth", func(t *testing.T) {
		err := runAuth(context.Background(), []string{"list"}, dbOnlyEnv, strings.NewReader(""), &bytes.Buffer{})
		assertSkipsPromptAndBriefings(t, "auth", err, "open store")
	})

	t.Run("db", func(t *testing.T) {
		err := runDB(context.Background(), []string{"provision-mail-indexer"}, dbOnlyEnv, strings.NewReader("pw\n"), &bytes.Buffer{})
		assertSkipsPromptAndBriefings(t, "db", err, "connect to database")
	})

	t.Run("mcp", func(t *testing.T) {
		err := runMCP(context.Background(), []string{"approve", "srv", "tool"}, dbOnlyEnv, strings.NewReader(""), &bytes.Buffer{})
		assertSkipsPromptAndBriefings(t, "mcp", err, "open store")
	})

	t.Run("credentials", func(t *testing.T) {
		err := runCredentials(context.Background(), []string{"set", "1", "tok"}, fullBotEnv, strings.NewReader("val"), &bytes.Buffer{})
		assertSkipsPromptAndBriefings(t, "credentials", err, "CREDENTIALS_KEY")
	})

	t.Run("skills", func(t *testing.T) {
		root := t.TempDir()
		skillDir := filepath.Join(root, "demo")
		if err := os.MkdirAll(skillDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte("---\nname: demo\ndescription: Demo.\n---\nHi.\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		if err := skillsCommand(root, []string{"pin", "demo"}, &out); err != nil {
			t.Fatalf("skillsCommand: %v", err)
		}
	})
}

func TestRetryUnsentCardsRunsWithoutCredentialsKey(t *testing.T) {
	st := testutil.NewFakeStore()
	const user identity.UserID = 1
	ctx := identity.WithUser(context.Background(), user)
	appConv, _, _, err := st.CreateAppConversation(ctx, user, "send email", "send email", "")
	if err != nil {
		t.Fatalf("CreateAppConversation: %v", err)
	}
	now := time.Now().UTC()
	if err := st.ProposeAction(ctx, user, store.PendingAction{
		ID:             "unsent-no-creds",
		ConversationID: &appConv.ID,
		ToolName:       "notify_self",
		ArgsJSON:       json.RawMessage(`{"text":"hi"}`),
		ArgsHash:       "h",
		Preview:        "Notify hi",
		State:          store.PendingProposed,
		CreatedAt:      now,
		ExpiresAt:      now.Add(time.Hour),
	}); err != nil {
		t.Fatalf("ProposeAction: %v", err)
	}

	delivered := make(chan int64, 4)
	cards := &dmRecordingCardSender{onSend: func(c context.Context, _ store.PendingAction) error {
		chatID, _ := channel.ChatFrom(c)
		delivered <- chatID
		return nil
	}}
	dmCtx := func(c context.Context, _ identity.UserID) (context.Context, error) {
		return channel.WithChat(c, 77701), nil
	}

	runCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// sealer is nil (CREDENTIALS_KEY unset): startCardRetrySweeper must still run periodically.
	done := make(chan struct{})
	go func() {
		defer close(done)
		startCardRetrySweeper(runCtx, nil, st, cards, dmCtx, 10*time.Millisecond)
	}()

	select {
	case chatID := <-delivered:
		if chatID != 77701 {
			t.Fatalf("delivered chatID = %d, want 77701", chatID)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for RetryUnsentCards sweep without CREDENTIALS_KEY")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("card retry sweeper did not exit on cancel")
	}

	got, err := st.GetPendingAction(ctx, user, "unsent-no-creds")
	if err != nil || got.CardSentAt == nil || got.NotifyChatID != 77701 {
		t.Fatalf("pending action after retry = (%+v, %v), want CardSentAt set and NotifyChatID=77701", got, err)
	}
}

type dmRecordingCardSender struct {
	onSend func(context.Context, store.PendingAction) error
}

func (d *dmRecordingCardSender) SendApprovalCard(ctx context.Context, action store.PendingAction) error {
	return d.onSend(ctx, action)
}

func TestAppRunnerDrainRunsBeforeMCPAndStoreClose(t *testing.T) {
	var events []string
	var mu sync.Mutex
	record := func(ev string) {
		mu.Lock()
		defer mu.Unlock()
		events = append(events, ev)
	}

	func() {
		defer record("store_close")
		defer record("stop_mcp")
		defer drainAppRunner(&orderedShutdownStub{onShutdown: func() { record("app_drain") }}, time.Second)
		defer drainTelegramApprovals(&orderedWaitStub{onWait: func() { record("tg_approval_drain") }}, time.Second)
	}()

	want := []string{"tg_approval_drain", "app_drain", "stop_mcp", "store_close"}
	if !reflect.DeepEqual(events, want) {
		t.Fatalf("LIFO shutdown sequence = %v, want %v", events, want)
	}
}

type orderedShutdownStub struct {
	onShutdown func()
}

func (o *orderedShutdownStub) Shutdown(context.Context) error {
	o.onShutdown()
	return nil
}

type orderedWaitStub struct {
	onWait func()
}

func (o *orderedWaitStub) Wait(context.Context) error {
	o.onWait()
	return nil
}

type fakeCardSender struct {
	cards []store.PendingAction
}

func (f *fakeCardSender) SendApprovalCard(_ context.Context, action store.PendingAction) error {
	f.cards = append(f.cards, action)
	return nil
}

func TestPeopleToolsEndToEndWithAgentAndApproval(t *testing.T) {
	st := testutil.NewFakeStore()
	reg := toolRegistry(false, &fakeNotifier{}, st, &testutil.FakeModel{}, "web-search", time.UTC, nil, &testutil.FakeMailProvider{}, nil, true)
	gate := approval.New(st, reg, time.Hour)
	cards := &fakeCardSender{}

	user1Ctx := channel.WithChat(identity.WithUser(context.Background(), 1), 101)
	user2Ctx := channel.WithChat(identity.WithUser(context.Background(), 2), 202)

	// Scripted model responses driving save, tag, add_note, delete_note, search, truncated search, and critical delete.
	var step int
	client := &testutil.FakeModel{Reply: func(req model.CompletionRequest) (model.CompletionResponse, error) {
		last := req.Messages[len(req.Messages)-1]
		if last.Role == model.RoleTool {
			return model.CompletionResponse{Content: "tool_reply: " + last.Content}, nil
		}
		step++
		switch step {
		case 1:
			return model.CompletionResponse{ToolCalls: []model.ToolCall{{
				ID:        "c1",
				Name:      "person_save",
				Arguments: json.RawMessage(`{"display_name":"Marc","tags":["Lyon"],"note":"Drinks Barolo"}`),
			}}}, nil
		case 2:
			list, err := st.SearchPeople(user1Ctx, 1, store.PersonFilter{})
			if err != nil || len(list) == 0 {
				return model.CompletionResponse{Content: "missing"}, nil
			}
			return model.CompletionResponse{ToolCalls: []model.ToolCall{{
				ID:        "c2",
				Name:      "person_tag",
				Arguments: json.RawMessage(fmt.Sprintf(`{"person_id":%d,"add":["Wine Lover"]}`, list[0].ID)),
			}}}, nil
		case 3:
			list, err := st.SearchPeople(user1Ctx, 1, store.PersonFilter{})
			if err != nil || len(list) == 0 {
				return model.CompletionResponse{Content: "missing"}, nil
			}
			return model.CompletionResponse{ToolCalls: []model.ToolCall{{
				ID:        "c3",
				Name:      "person_add_note",
				Arguments: json.RawMessage(fmt.Sprintf(`{"person_id":%d,"note":"Temporary typo note"}`, list[0].ID)),
			}}}, nil
		case 4:
			list, err := st.SearchPeople(user1Ctx, 1, store.PersonFilter{})
			if err != nil || len(list) == 0 || len(list[0].Notes) == 0 {
				return model.CompletionResponse{Content: "missing"}, nil
			}
			return model.CompletionResponse{ToolCalls: []model.ToolCall{{
				ID:        "c4",
				Name:      "person_delete_note",
				Arguments: json.RawMessage(fmt.Sprintf(`{"note_id":%d}`, list[0].Notes[0].ID)),
			}}}, nil
		case 5:
			return model.CompletionResponse{ToolCalls: []model.ToolCall{{
				ID:        "c5",
				Name:      "people_search",
				Arguments: json.RawMessage(`{"query":"Barolo"}`),
			}}}, nil
		case 6:
			// User 2 searches: must see none of user 1's people.
			return model.CompletionResponse{ToolCalls: []model.ToolCall{{
				ID:        "c6",
				Name:      "people_search",
				Arguments: json.RawMessage(`{}`),
			}}}, nil
		case 7:
			list, err := st.SearchPeople(user1Ctx, 1, store.PersonFilter{})
			if err != nil || len(list) == 0 {
				return model.CompletionResponse{Content: "missing"}, nil
			}
			// User 1 triggers oversized person_get (>32 KiB) to verify status=truncated in tool_calls.
			return model.CompletionResponse{ToolCalls: []model.ToolCall{{
				ID:        "c7",
				Name:      "person_get",
				Arguments: json.RawMessage(fmt.Sprintf(`{"id":%d}`, list[0].ID)),
			}}}, nil
		case 8:
			list, err := st.SearchPeople(user1Ctx, 1, store.PersonFilter{})
			if err != nil || len(list) == 0 {
				return model.CompletionResponse{Content: "missing"}, nil
			}
			// User 1 proposes critical person_delete.
			return model.CompletionResponse{ToolCalls: []model.ToolCall{{
				ID:        "c8",
				Name:      "person_delete",
				Arguments: json.RawMessage(fmt.Sprintf(`{"id":%d}`, list[0].ID)),
			}}}, nil
		default:
			return model.CompletionResponse{Content: "done"}, nil
		}
	}}

	opts := agentOptions(config.Config{
		LLMModel:          "cheap",
		HistoryLimit:      20,
		MaxLoopIterations: 4,
	}, "test prompt", reg, time.UTC)
	opts.Approvals = gate
	opts.Cards = cards
	a := agent.New(client, st, opts)

	// Steps 1-5 for user 1.
	for i := range 5 {
		reply, err := a.HandleMessage(user1Ctx, "msg")
		if err != nil {
			t.Fatalf("user 1 turn %d: %v", i+1, err)
		}
		if !strings.HasPrefix(reply, "tool_reply: [data]\n") {
			t.Fatalf("turn %d reply = %q, want [data]-marked tool output", i+1, reply)
		}
		if i == 4 && !strings.Contains(reply, "Marc") {
			t.Errorf("search reply = %q, want Marc", reply)
		}
	}
	if len(cards.cards) != 0 {
		t.Fatalf("unexpected approval cards for read/reversible tools: %+v", cards.cards)
	}

	// Step 6: user 2 isolation check.
	reply2, err := a.HandleMessage(user2Ctx, "who do you know?")
	if err != nil {
		t.Fatalf("user 2 search: %v", err)
	}
	if !strings.Contains(reply2, "No people found.") || strings.Contains(reply2, "Marc") {
		t.Errorf("user 2 saw unexpected search result: %q", reply2)
	}

	// Seed 40 long notes on Marc so step 7 triggers >32 KiB truncation in tool_calls.
	peopleList, err := st.SearchPeople(user1Ctx, 1, store.PersonFilter{})
	if err != nil || len(peopleList) != 1 {
		t.Fatalf("SearchPeople user 1 = (%+v, %v)", peopleList, err)
	}
	marcID := peopleList[0].ID
	longBody := strings.Repeat("é", 900)
	for range 40 {
		if _, err := st.AddPersonNote(user1Ctx, 1, marcID, longBody); err != nil {
			t.Fatalf("AddPersonNote: %v", err)
		}
	}
	truncReply, err := a.HandleMessage(user1Ctx, "show marc")
	if err != nil {
		t.Fatalf("user 1 truncated get: %v", err)
	}
	if !strings.Contains(truncReply, "[truncated:") {
		t.Errorf("expected truncation marker in %q", truncReply)
	}
	tcalls := st.ToolCalls(1)
	if last := tcalls[len(tcalls)-1]; last.ToolName != "person_get" || last.Status != store.ToolCallStatusTruncated {
		t.Errorf("last tool_call = %+v, want person_get status=truncated", last)
	}

	// Step 8: propose person_delete -> card preview names Marc + counts, record still exists.
	delReply, err := a.HandleMessage(user1Ctx, "delete marc")
	if err != nil {
		t.Fatalf("user 1 delete proposal: %v", err)
	}
	if !strings.Contains(delReply, "pending approval") || len(cards.cards) != 1 {
		t.Fatalf("expected pending approval card, reply=%q cards=%+v", delReply, cards.cards)
	}
	card := cards.cards[0]
	if card.Preview != "Delete person: Marc (2 tags, 41 notes)" {
		t.Errorf("preview = %q, want %q", card.Preview, "Delete person: Marc (2 tags, 41 notes)")
	}
	if _, err := st.GetPerson(user1Ctx, 1, marcID); err != nil {
		t.Fatalf("Marc deleted before approval: %v", err)
	}

	// User 2 cannot approve user 1's card.
	if _, err := gate.Decide(user2Ctx, 2, card.ID, approval.Approve); !errors.Is(err, approval.ErrNoPendingAction) {
		t.Errorf("user 2 approve err = %v, want ErrNoPendingAction", err)
	}

	// User 1 approves -> Marc and tags/notes are hard-deleted.
	decided, err := gate.Decide(user1Ctx, 1, card.ID, approval.Approve)
	if err != nil || decided.State != store.PendingExecuted {
		t.Fatalf("user 1 Decide = (%+v, %v), want PendingExecuted", decided, err)
	}
	if _, err := st.GetPerson(user1Ctx, 1, marcID); !errors.Is(err, store.ErrPersonNotFound) {
		t.Errorf("Marc still exists after approval: %v", err)
	}
	if tags, _ := st.ListPersonTags(user1Ctx, 1); len(tags) != 0 {
		t.Errorf("tags remained after cascading delete: %+v", tags)
	}
}

func TestMailToolsEndToEndWithAgentAndApproval(t *testing.T) {
	st := testutil.NewFakeStore()
	sealer, err := credentials.NewSealer(bytes.Repeat([]byte{3}, credentials.KeySize))
	if err != nil {
		t.Fatalf("NewSealer: %v", err)
	}
	prov := &testutil.FakeMailProvider{
		OnList: func(_ context.Context, _ mail.IMAPConfig, _ mail.ListRequest) ([]mail.MessageSummary, error) {
			return []mail.MessageSummary{{
				UID:     11,
				Date:    time.Date(2026, 11, 30, 9, 0, 0, 0, time.UTC),
				From:    "bob@example.com",
				Subject: "Dinner",
				Unread:  true,
			}}, nil
		},
		OnRead: func(_ context.Context, _ mail.IMAPConfig, _ mail.ReadRequest) (mail.MessageDetail, error) {
			return mail.MessageDetail{
				UID:       11,
				From:      "bob@example.com",
				To:        []string{"alice@example.com"},
				Subject:   "Dinner",
				MessageID: "<msg-11@example.com>",
				Body:      "Friday at 19:00?",
			}, nil
		},
	}

	user1Ctx := channel.WithChat(identity.WithUser(context.Background(), 1), 101)
	user2Ctx := channel.WithChat(identity.WithUser(context.Background(), 2), 202)

	// Configure mail for user 1 only; user 2 has no mail credentials.
	if _, err := st.UpsertMailAccount(user1Ctx, 1, store.MailAccount{
		Account:      "primary",
		Role:         store.MailRolePersonal,
		Address:      "alice@example.com",
		DisplayName:  "Alice",
		IMAPHost:     "imap.migadu.com",
		IMAPPort:     993,
		IMAPUsername: "alice+imap@example.com",
		SMTPHost:     "smtp.migadu.com",
		SMTPPort:     465,
		SMTPTLS:      store.SMTPTLSImplicit,
		SMTPUsername: "alice@example.com",
	}); err != nil {
		t.Fatalf("UpsertMailAccount: %v", err)
	}
	ctIMAP, nIMAP, _ := sealer.Seal(1, mail.IMAPCredentialKey("primary"), []byte("imap-pw"))
	_ = st.SetCredential(user1Ctx, 1, mail.IMAPCredentialKey("primary"), ctIMAP, nIMAP)
	ctSMTP, nSMTP, _ := sealer.Seal(1, mail.SMTPCredentialKey("primary"), []byte("smtp-pw"))
	_ = st.SetCredential(user1Ctx, 1, mail.SMTPCredentialKey("primary"), ctSMTP, nSMTP)

	reg := toolRegistry(false, &fakeNotifier{}, st, &testutil.FakeModel{}, "web-search", time.UTC, sealer, prov, nil, true)
	gate := approval.New(st, reg, time.Hour)
	cards := &fakeCardSender{}

	var (
		turn           int
		seenUser2Tools []string
	)
	client := &testutil.FakeModel{Reply: func(req model.CompletionRequest) (model.CompletionResponse, error) {
		if len(req.Messages) > 0 && req.Messages[len(req.Messages)-1].Role == model.RoleTool {
			return model.CompletionResponse{Content: "tool_reply: " + req.Messages[len(req.Messages)-1].Content}, nil
		}
		turn++
		switch turn {
		case 1:
			// User 2 has no mail tools offered.
			for _, tl := range req.Tools {
				seenUser2Tools = append(seenUser2Tools, tl.Name)
			}
			return model.CompletionResponse{Content: "no mail"}, nil
		case 2:
			return model.CompletionResponse{ToolCalls: []model.ToolCall{{
				ID: "m1", Name: "mail_list_accounts", Arguments: json.RawMessage(`{}`),
			}}}, nil
		case 3:
			return model.CompletionResponse{ToolCalls: []model.ToolCall{{
				ID: "m2", Name: "mail_list", Arguments: json.RawMessage(`{}`),
			}}}, nil
		case 4:
			return model.CompletionResponse{ToolCalls: []model.ToolCall{{
				ID: "m3", Name: "mail_read", Arguments: json.RawMessage(`{"uid":11}`),
			}}}, nil
		case 5:
			return model.CompletionResponse{ToolCalls: []model.ToolCall{{
				ID: "m4", Name: "mail_update_labels", Arguments: json.RawMessage(`{"uid":11,"add":["dinner"]}`),
			}}}, nil
		case 6:
			return model.CompletionResponse{ToolCalls: []model.ToolCall{{
				ID: "m5", Name: "mail_create_draft", Arguments: json.RawMessage(`{"to":["bob@example.com"],"subject":"Re: Dinner","body":"Sounds good","in_reply_to":"<msg-11@example.com>"}`),
			}}}, nil
		case 7:
			return model.CompletionResponse{ToolCalls: []model.ToolCall{{
				ID: "m6", Name: "mail_send", Arguments: json.RawMessage(`{"to":["bob@example.com"],"subject":"Re: Dinner","body":"See you at 19:00","in_reply_to":"<msg-11@example.com>"}`),
			}}}, nil
		default:
			return model.CompletionResponse{Content: "done"}, nil
		}
	}}

	opts := agentOptions(config.Config{LLMModel: "cheap", HistoryLimit: 20, MaxLoopIterations: 4}, "test prompt", reg, time.UTC)
	opts.Approvals = gate
	opts.Cards = cards
	a := agent.New(client, st, opts)

	// Turn 1 (user 2): no mail tools offered.
	if _, err := a.HandleMessage(user2Ctx, "check mail"); err != nil {
		t.Fatalf("user 2 turn: %v", err)
	}
	for _, name := range seenUser2Tools {
		if strings.HasPrefix(name, "mail_") {
			t.Errorf("user 2 offered mail tool %s without credentials", name)
		}
	}

	// Turns 2-6 (user 1): read, label, and draft tools execute directly without cards.
	for i := range 5 {
		reply, err := a.HandleMessage(user1Ctx, "mail step")
		if err != nil {
			t.Fatalf("user 1 mail turn %d: %v", i+1, err)
		}
		if !strings.HasPrefix(reply, "tool_reply: [data]\n") {
			t.Fatalf("turn %d reply = %q, want [data]", i+1, reply)
		}
	}
	if len(cards.cards) != 0 || len(prov.SendCalls()) != 0 {
		t.Fatalf("unexpected cards=%d or sends=%d during read/label/draft", len(cards.cards), len(prov.SendCalls()))
	}

	// Turn 7 (user 1): mail_send proposes an approval card without sending yet.
	sendReply, err := a.HandleMessage(user1Ctx, "send it")
	if err != nil {
		t.Fatalf("user 1 send proposal: %v", err)
	}
	if !strings.Contains(sendReply, "pending approval") || len(cards.cards) != 1 || len(prov.SendCalls()) != 0 {
		t.Fatalf("expected 1 card and 0 sends, reply=%q cards=%d sends=%d", sendReply, len(cards.cards), len(prov.SendCalls()))
	}
	card := cards.cards[0]
	if !strings.Contains(card.Preview, "From: Alice <alice@example.com>") || !strings.Contains(card.Preview, "See you at 19:00") {
		t.Errorf("unexpected mail_send preview: %q", card.Preview)
	}

	// User 2 cannot approve user 1's send card.
	if _, err := gate.Decide(user2Ctx, 2, card.ID, approval.Approve); !errors.Is(err, approval.ErrNoPendingAction) {
		t.Errorf("user 2 approve err = %v, want ErrNoPendingAction", err)
	}
	if len(prov.SendCalls()) != 0 {
		t.Fatal("user 2 approval executed send")
	}

	// User 1 approves -> SMTP send executes once.
	decided, err := gate.Decide(user1Ctx, 1, card.ID, approval.Approve)
	if err != nil || decided.State != store.PendingExecuted || len(prov.SendCalls()) != 1 {
		t.Fatalf("user 1 Decide = (%+v, %v) sends=%d", decided, err, len(prov.SendCalls()))
	}
}

func TestMCPCLIUsesDatabaseURLWithoutBotEnv(t *testing.T) {
	err := runMCP(context.Background(), []string{"status"}, func(string) string { return "" }, strings.NewReader(""), &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), "DATABASE_URL") {
		t.Fatalf("missing DATABASE_URL err = %v, want DATABASE_URL error without bot/LLM env check", err)
	}

	err = runMCP(context.Background(), []string{"unknown"}, func(string) string { return "" }, strings.NewReader(""), &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), "usage") {
		t.Fatalf("invalid subcommand err = %v, want usage error before env check", err)
	}

	err = runMCP(
		context.Background(),
		[]string{"approve", "weather", "get_forecast"},
		func(k string) string {
			if k == "DATABASE_URL" {
				return "postgres://nestor@127.0.0.1:1/nestor"
			}
			return ""
		},
		strings.NewReader(""),
		&bytes.Buffer{},
	)
	if err == nil || !strings.Contains(err.Error(), "open store") {
		t.Fatalf("with DATABASE_URL only err = %v, want open store failure (not bot/LLM config error)", err)
	}
}

type fakeBriefingNotifier struct {
	sent []string
}

func (f *fakeBriefingNotifier) NotifyUser(_ context.Context, _ identity.UserID, text string) error {
	f.sent = append(f.sent, text)
	return nil
}

func TestBriefingToolsExcludedFromReceptionistAndBriefingRuns(t *testing.T) {
	st := testutil.NewFakeStore()
	// 1. Tier 2 maildelegation receptionist registry must never include briefing tools.
	recReg := maildelegation.NewReceptionistRegistry(maildelegation.ReceptionistDeps{
		Store: st,
		Loc:   time.UTC,
		Now:   time.Now,
	})
	for _, def := range recReg.Tools() {
		if strings.HasPrefix(def.Name, "briefing_") {
			t.Errorf("maildelegation receptionist registry must not include %s", def.Name)
		}
	}

	// 2. Briefing synthesis runner must send Tools: nil even when registry has briefing tools.
	const user identity.UserID = 1
	st.AddIdentity("telegram", "1001", user)
	ctx := identity.WithUser(context.Background(), user)
	_, _ = st.AddTask(ctx, user, store.Task{Title: "Check dentist"})

	fm := &testutil.FakeModel{
		Reply: func(req model.CompletionRequest) (model.CompletionResponse, error) {
			if len(req.Tools) != 0 {
				t.Errorf("briefing synthesis received %d tools, want 0", len(req.Tools))
			}
			return model.CompletionResponse{Content: "Morning plan ready."}, nil
		},
	}
	reg := toolRegistry(false, &fakeNotifier{}, st, fm, "web-search", time.UTC, nil, &testutil.FakeMailProvider{}, nil, true)
	notifier := &fakeBriefingNotifier{}
	runner := briefings.NewRunner(briefings.RunnerOptions{
		Store:            st,
		Model:            fm,
		ModelAlias:       "cheap",
		BaseSystemPrompt: "You are Nestor.",
		BriefingPrompts: prompt.BriefingPrompts{
			Morning:   prompt.Loaded{Text: "Morning."},
			Afternoon: prompt.Loaded{Text: "Afternoon."},
		},
		ReadTools:       reg,
		Notifier:        notifier,
		Locker:          agent.NewConversationLocker(),
		DefaultLocation: time.UTC,
	})
	run, err := st.EnqueueManualBriefingRun(ctx, user, store.BriefingKindMorning)
	if err != nil {
		t.Fatalf("EnqueueManualBriefingRun: %v", err)
	}
	claimed, ok, err := st.ClaimNextBriefingRun(ctx, user, time.Now(), time.Now().Add(-time.Minute))
	if err != nil || !ok || claimed.ID != run.ID {
		t.Fatalf("ClaimNextBriefingRun = (%+v, %v, %v)", claimed, ok, err)
	}
	runner.ExecuteRun(ctx, user, claimed)
	if len(notifier.sent) != 1 || notifier.sent[0] != "Morning plan ready." {
		t.Fatalf("notifier.sent = %v", notifier.sent)
	}

	// 3. loadBriefingPrompts fails fast when BRIEFINGS_DIR is invalid and skips when empty.
	if _, enabled, err := loadBriefingPrompts(config.Config{}); err != nil || enabled {
		t.Errorf("empty BRIEFINGS_DIR = (enabled=%v, err=%v), want (false, nil)", enabled, err)
	}
	if _, _, err := loadBriefingPrompts(config.Config{BriefingsDir: t.TempDir()}); err == nil {
		t.Error("invalid BRIEFINGS_DIR succeeded, want error")
	}
}

func TestDaemonHTTPDisabledByDefaultAndGracefulShutdown(t *testing.T) {
	t.Run("disabled when HTTP_LISTEN_ADDR empty", func(t *testing.T) {
		var listened bool
		var botCalled bool
		err := runDaemon(
			context.Background(),
			"",
			http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }),
			nil,
			time.Hour,
			func(net.Addr) { listened = true },
			func(context.Context) error {
				botCalled = true
				return nil
			},
		)
		if err != nil {
			t.Fatalf("runDaemon disabled: %v", err)
		}
		if listened || !botCalled {
			t.Errorf("listened=%v botCalled=%v, want listened=false botCalled=true", listened, botCalled)
		}
	})

	t.Run("starts HTTP server on ephemeral loopback port and drains cleanly", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		addrCh := make(chan string, 1)
		sweepCh := make(chan struct{}, 4)

		done := make(chan error, 1)
		go func() {
			done <- runDaemon(
				ctx,
				"127.0.0.1:0",
				http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					w.WriteHeader(http.StatusOK)
					_, _ = w.Write([]byte("ok"))
				}),
				func(context.Context, time.Time) (int64, error) {
					select {
					case sweepCh <- struct{}{}:
					default:
					}
					return 0, nil
				},
				15*time.Millisecond,
				func(addr net.Addr) {
					addrCh <- addr.String()
				},
				func(botCtx context.Context) error {
					<-botCtx.Done()
					return nil
				},
			)
		}()

		addr := <-addrCh
		resp, err := http.Get("http://" + addr + "/")
		if err != nil {
			t.Fatalf("GET http://%s/: %v", addr, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("status = %d, want 200", resp.StatusCode)
		}

		select {
		case <-sweepCh:
		case <-time.After(time.Second):
			t.Fatal("expected periodic session sweep to run")
		}

		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("runDaemon shutdown error = %v", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("runDaemon did not drain within 2s")
		}
	})
}

func TestDaemonHTTPAppConversationEndToEnd(t *testing.T) {
	st := testutil.NewFakeStore()
	authStore := httpauth.NewFakeStore()
	const (
		userAna identity.UserID = 1
		userBen identity.UserID = 2
	)
	ctxAna := identity.WithUser(context.Background(), userAna)
	ctxBen := identity.WithUser(context.Background(), userBen)

	// Ana has Telegram linked; Ben is web-only at first, then links Telegram later.
	st.AddIdentity("telegram", "1001", userAna)
	authStore.UpsertUser(userAna, "Ana", true)
	authStore.UpsertUser(userBen, "Ben", true)
	pwHash, err := httpauth.HashPassword("e2e-passphrase-123")
	if err != nil {
		t.Fatalf("HashPassword: %v", err)
	}
	if err := authStore.UpsertWebCredential(context.Background(), userAna, "ana", pwHash); err != nil {
		t.Fatalf("UpsertWebCredential ana: %v", err)
	}
	if err := authStore.UpsertWebCredential(context.Background(), userBen, "ben", pwHash); err != nil {
		t.Fatalf("UpsertWebCredential ben: %v", err)
	}

	taskAna, err := st.AddTask(ctxAna, userAna, store.Task{Title: "Old duplicate task"})
	if err != nil {
		t.Fatalf("AddTask Ana: %v", err)
	}
	taskBen, err := st.AddTask(ctxBen, userBen, store.Task{Title: "Ben private task"})
	if err != nil {
		t.Fatalf("AddTask Ben: %v", err)
	}

	var dmMu sync.Mutex
	dmChats := map[identity.UserID]int64{userAna: 9001}
	dmCtx := func(c context.Context, u identity.UserID) (context.Context, error) {
		dmMu.Lock()
		chatID, ok := dmChats[u]
		dmMu.Unlock()
		if !ok {
			return c, errors.New("no linked telegram chat")
		}
		return channel.WithChat(c, chatID), nil
	}

	type sentCard struct {
		chatID int64
		action store.PendingAction
	}
	var cardMu sync.Mutex
	var sentCards []sentCard
	cards := &dmRecordingCardSender{onSend: func(c context.Context, a store.PendingAction) error {
		chatID, _ := channel.ChatFrom(c)
		cardMu.Lock()
		sentCards = append(sentCards, sentCard{chatID: chatID, action: a})
		cardMu.Unlock()
		return nil
	}}

	fm := &testutil.FakeModel{Reply: func(req model.CompletionRequest) (model.CompletionResponse, error) {
		if len(req.Tools) == 0 {
			return model.CompletionResponse{Content: "Task Cleanup"}, nil
		}
		last := req.Messages[len(req.Messages)-1]
		if last.Role == model.RoleTool {
			if strings.Contains(last.Content, "no linked Telegram DM chat yet") {
				return model.CompletionResponse{Content: "Message the Telegram bot first so I can send the approval button."}, nil
			}
			return model.CompletionResponse{Content: "Queued that deletion for Telegram approval."}, nil
		}
		switch {
		case strings.Contains(last.Content, "Clean up old task"):
			return model.CompletionResponse{Content: "Ready to help clean up tasks."}, nil
		case strings.Contains(last.Content, "Delete Ana task"):
			return model.CompletionResponse{ToolCalls: []model.ToolCall{{
				ID:        "del-ana",
				Name:      "task_delete",
				Arguments: json.RawMessage(fmt.Sprintf(`{"id":%d}`, taskAna.ID)),
			}}}, nil
		case strings.Contains(last.Content, "Delete Ben task"):
			return model.CompletionResponse{ToolCalls: []model.ToolCall{{
				ID:        "del-ben",
				Name:      "task_delete",
				Arguments: json.RawMessage(fmt.Sprintf(`{"id":%d}`, taskBen.ID)),
			}}}, nil
		default:
			return model.CompletionResponse{Content: "Done."}, nil
		}
	}}

	reg := toolRegistry(false, &fakeNotifier{}, st, fm, "web-search", time.UTC, nil, nil, nil, false)
	gate := approval.New(st, reg, time.Hour)
	ag := agent.New(fm, st, agent.Options{
		Model:         "cheap",
		SystemPrompt:  "You are Nestor.",
		HistoryLimit:  20,
		MaxIterations: 8,
		Tools:         reg,
		Approvals:     gate,
		Cards:         cards,
	})
	appRunner := appconv.NewRunner(appconv.Options{
		Agent:      ag,
		Store:      st,
		Model:      fm,
		TitleModel: "cheap",
		DMContext:  dmCtx,
	})
	defer drainAppRunner(appRunner, 5*time.Second)

	auth, err := httpauth.NewAuthenticator(httpauth.Options{
		Store:          authStore,
		SessionTTL:     time.Hour,
		InsecureCookie: true,
		IPRateLimit:    rate.Limit(100),
		IPBurst:        100,
		LoginRateLimit: rate.Limit(100),
		LoginBurst:     100,
	})
	if err != nil {
		t.Fatalf("NewAuthenticator: %v", err)
	}
	srv, err := httpapi.NewServer(httpapi.ServerOptions{
		Auth:          auth,
		Store:         st,
		StaticFS:      web.DistFS(),
		Conversations: appRunner,
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}

	daemonCtx, cancelDaemon := context.WithCancel(context.Background())
	defer cancelDaemon()
	addrCh := make(chan string, 1)
	daemonDone := make(chan error, 1)
	go func() {
		daemonDone <- runDaemon(
			daemonCtx,
			"127.0.0.1:0",
			srv,
			nil,
			time.Hour,
			func(a net.Addr) { addrCh <- a.String() },
			func(botCtx context.Context) error {
				<-botCtx.Done()
				return nil
			},
		)
	}()
	baseURL := "http://" + <-addrCh

	// 1. Ana signs in, creates 'app' conversation (202), polls for turn 1 reply & async auto-title.
	jarA, _ := cookiejar.New(nil)
	clientA := &http.Client{Jar: jarA}
	loginResp, err := clientA.Post(baseURL+"/api/auth/login", "application/json", strings.NewReader(`{"login_name":"ana","password":"e2e-passphrase-123"}`))
	if err != nil || loginResp.StatusCode != http.StatusOK {
		t.Fatalf("Ana login = (%v, %v)", loginResp, err)
	}
	loginResp.Body.Close()

	createResp, err := clientA.Post(baseURL+"/api/conversations", "application/json", strings.NewReader(`{"message":"Clean up old task","client_message_id":"e2e-1"}`))
	if err != nil || createResp.StatusCode != http.StatusAccepted {
		t.Fatalf("Ana POST /api/conversations = (%v, %v)", createResp, err)
	}
	var created struct {
		Conversation struct {
			ID          int64  `json:"id"`
			Title       string `json:"title"`
			TitleSource string `json:"title_source"`
		} `json:"conversation"`
		UserMessage struct {
			ID int64 `json:"id"`
		} `json:"user_message"`
	}
	_ = json.NewDecoder(createResp.Body).Decode(&created)
	createResp.Body.Close()
	if created.Conversation.TitleSource != store.TitleSourceFallback {
		t.Fatalf("initial title_source = %q, want fallback", created.Conversation.TitleSource)
	}

	var assistantMsgID int64
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		r, err := clientA.Get(fmt.Sprintf("%s/api/conversations/%d/messages?after_id=%d", baseURL, created.Conversation.ID, created.UserMessage.ID))
		if err != nil {
			t.Fatalf("poll messages: %v", err)
		}
		var page struct {
			Conversation struct {
				Title       string `json:"title"`
				TitleSource string `json:"title_source"`
				ActiveTurn  bool   `json:"active_turn"`
			} `json:"conversation"`
			Messages []struct {
				ID      int64  `json:"id"`
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&page)
		r.Body.Close()
		if !page.Conversation.ActiveTurn && page.Conversation.TitleSource == store.TitleSourceAuto && len(page.Messages) == 1 {
			if page.Conversation.Title != "Task Cleanup" || page.Messages[0].Content != "Ready to help clean up tasks." {
				t.Fatalf("unexpected page = %+v", page)
			}
			assistantMsgID = page.Messages[0].ID
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if assistantMsgID == 0 {
		t.Fatal("timed out waiting for async reply + auto-title")
	}

	var sawChat, sawTitle bool
	for _, mc := range st.ModelCalls(userAna) {
		if mc.Purpose == store.ModelPurposeChat {
			sawChat = true
		}
		if mc.Purpose == store.ModelPurposeTitle {
			sawTitle = true
		}
	}
	if !sawChat || !sawTitle {
		t.Errorf("Ana model calls missing chat=%v title=%v", sawChat, sawTitle)
	}

	// 2. Follow-up critical tool call -> card sent to Telegram DM; task deleted only after Telegram Decide.
	followResp, err := clientA.Post(fmt.Sprintf("%s/api/conversations/%d/messages", baseURL, created.Conversation.ID), "application/json", strings.NewReader(`{"message":"Delete Ana task"}`))
	if err != nil || followResp.StatusCode != http.StatusAccepted {
		t.Fatalf("Ana POST follow-up = (%v, %v)", followResp, err)
	}
	followResp.Body.Close()

	deadline = time.Now().Add(3 * time.Second)
	var anaActionID string
	for time.Now().Before(deadline) {
		cardMu.Lock()
		n := len(sentCards)
		if n == 1 {
			anaActionID = sentCards[0].action.ID
		}
		cardMu.Unlock()
		if anaActionID != "" && !appRunner.IsTurnActive(userAna, created.Conversation.ID) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if anaActionID == "" {
		t.Fatal("expected Telegram DM approval card for Ana's critical task_delete")
	}
	if tasks, _ := st.ListTasks(ctxAna, userAna, false); len(tasks) != 1 {
		t.Fatalf("task deleted before Telegram approval: %+v", tasks)
	}

	decided, err := gate.Decide(ctxAna, userAna, anaActionID, approval.Approve)
	if err != nil || decided.State != store.PendingExecuted {
		t.Fatalf("gate.Decide = (%+v, %v)", decided, err)
	}
	if tasks, _ := st.ListTasks(ctxAna, userAna, false); len(tasks) != 0 {
		t.Fatalf("expected Ana task deleted after Telegram approval, got %+v", tasks)
	}
	afterApproveResp, err := clientA.Get(fmt.Sprintf("%s/api/conversations/%d/messages?after_id=%d", baseURL, created.Conversation.ID, assistantMsgID))
	if err != nil {
		t.Fatalf("GET after approve: %v", err)
	}
	var postApprovePage struct {
		Messages []struct {
			Role string `json:"role"`
		} `json:"messages"`
	}
	_ = json.NewDecoder(afterApproveResp.Body).Decode(&postApprovePage)
	afterApproveResp.Body.Close()
	var sawSystem bool
	for _, m := range postApprovePage.Messages {
		if m.Role == string(model.RoleSystem) {
			sawSystem = true
		}
	}
	if !sawSystem {
		t.Fatalf("expected RoleSystem approval notice in 'app' transcript: %+v", postApprovePage.Messages)
	}

	// 3. Unlinked Ben triggers critical tool -> deferred card (no immediate send), guidance reply, retry delivers once linked.
	jarB, _ := cookiejar.New(nil)
	clientB := &http.Client{Jar: jarB}
	loginB, err := clientB.Post(baseURL+"/api/auth/login", "application/json", strings.NewReader(`{"login_name":"ben","password":"e2e-passphrase-123"}`))
	if err != nil || loginB.StatusCode != http.StatusOK {
		t.Fatalf("Ben login = (%v, %v)", loginB, err)
	}
	loginB.Body.Close()

	createB, err := clientB.Post(baseURL+"/api/conversations", "application/json", strings.NewReader(`{"message":"Delete Ben task"}`))
	if err != nil || createB.StatusCode != http.StatusAccepted {
		t.Fatalf("Ben POST /api/conversations = (%v, %v)", createB, err)
	}
	var createdBen struct {
		Conversation struct {
			ID int64 `json:"id"`
		} `json:"conversation"`
		UserMessage struct {
			ID int64 `json:"id"`
		} `json:"user_message"`
	}
	_ = json.NewDecoder(createB.Body).Decode(&createdBen)
	createB.Body.Close()

	deadline = time.Now().Add(3 * time.Second)
	var benReply string
	for time.Now().Before(deadline) {
		r, _ := clientB.Get(fmt.Sprintf("%s/api/conversations/%d/messages?after_id=%d", baseURL, createdBen.Conversation.ID, createdBen.UserMessage.ID))
		var page struct {
			Conversation struct {
				ActiveTurn bool `json:"active_turn"`
			} `json:"conversation"`
			Messages []struct {
				Content string `json:"content"`
			} `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&page)
		r.Body.Close()
		if !page.Conversation.ActiveTurn && len(page.Messages) == 1 {
			benReply = page.Messages[0].Content
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !strings.Contains(benReply, "Message the Telegram bot first") {
		t.Fatalf("Ben reply = %q, want link-Telegram guidance", benReply)
	}
	cardMu.Lock()
	cardsBeforeLink := len(sentCards)
	cardMu.Unlock()
	if cardsBeforeLink != 1 {
		t.Fatalf("sentCards before Ben links Telegram = %d, want 1 (deferred for Ben)", cardsBeforeLink)
	}

	// Link Ben's Telegram DM chat and invoke RetryUnsentCards -> deferred card delivers to chat 9002.
	dmMu.Lock()
	dmChats[userBen] = 9002
	dmMu.Unlock()
	if err := approval.RetryUnsentCards(context.Background(), st, cards, dmCtx, time.Now()); err != nil {
		t.Fatalf("RetryUnsentCards: %v", err)
	}
	cardMu.Lock()
	defer cardMu.Unlock()
	if len(sentCards) != 2 || sentCards[1].chatID != 9002 {
		t.Fatalf("sentCards after RetryUnsentCards = %+v, want chatID 9002", sentCards)
	}

	cancelDaemon()
	select {
	case err := <-daemonDone:
		if err != nil {
			t.Fatalf("runDaemon shutdown error = %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("runDaemon did not shut down within 2s")
	}
}
