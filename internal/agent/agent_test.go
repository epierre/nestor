package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/epierre/nestor/internal/approval"
	"github.com/epierre/nestor/internal/channel"
	"github.com/epierre/nestor/internal/identity"
	"github.com/epierre/nestor/internal/mcp"
	mcpconfig "github.com/epierre/nestor/internal/mcp/config"
	"github.com/epierre/nestor/internal/model"
	"github.com/epierre/nestor/internal/obs"
	"github.com/epierre/nestor/internal/reminders"
	"github.com/epierre/nestor/internal/skills"
	"github.com/epierre/nestor/internal/store"
	"github.com/epierre/nestor/internal/testutil"
	"github.com/epierre/nestor/internal/tools"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

var _ channel.Handler = (*Agent)(nil)

const (
	testHistoryLimit  = 30
	testMaxIterations = 8
)

func testOptions() Options {
	return Options{
		Model:         "cheap",
		SystemPrompt:  "be helpful",
		HistoryLimit:  testHistoryLimit,
		MaxIterations: testMaxIterations,
	}
}

func newAgent(client model.ModelClient) *Agent {
	return New(client, testutil.NewFakeStore(), testOptions())
}

// numberedReplies answers "reply 1", "reply 2" and so on.
func numberedReplies() *testutil.FakeModel {
	n := 0
	return &testutil.FakeModel{Reply: func(model.CompletionRequest) (model.CompletionResponse, error) {
		n++
		return model.CompletionResponse{Content: fmt.Sprintf("reply %d", n)}, nil
	}}
}

func send(t *testing.T, a *Agent, user identity.UserID, text string) string {
	t.Helper()
	reply, err := a.HandleMessage(identity.WithUser(context.Background(), user), text)
	if err != nil {
		t.Fatalf("HandleMessage: %v", err)
	}
	return reply
}

func lastRequest(t *testing.T, client *testutil.FakeModel) model.CompletionRequest {
	t.Helper()
	requests := client.Requests()
	if len(requests) == 0 {
		t.Fatal("no model request was made")
	}
	return requests[len(requests)-1]
}

func text(role model.Role, content string) model.Message {
	return model.Message{Role: role, Content: content}
}

func TestRepliesWithFakeModelOutput(t *testing.T) {
	client := &testutil.FakeModel{Reply: func(model.CompletionRequest) (model.CompletionResponse, error) {
		return model.CompletionResponse{Content: "hello back"}, nil
	}}
	ch := &testutil.FakeChannel{User: 1, ChatID: 100, Inbound: []string{"hello"}}

	if err := ch.Run(context.Background(), newAgent(client)); err != nil {
		t.Fatalf("Run: %v", err)
	}

	if got, want := ch.Sent(), []string{"hello back"}; !reflect.DeepEqual(got, want) {
		t.Errorf("sent %q, want %q", got, want)
	}
	want := []model.CompletionRequest{{
		Model: "cheap",
		Messages: []model.Message{
			{Role: model.RoleSystem, Content: "be helpful"},
			{Role: model.RoleUser, Content: "hello"},
		},
	}}
	if got := client.Requests(); !reflect.DeepEqual(got, want) {
		t.Errorf("requests %+v, want %+v", got, want)
	}
}

func TestClockAndTimezoneIncludedInSystemPrompt(t *testing.T) {
	zurich, err := time.LoadLocation("Europe/Zurich")
	if err != nil {
		t.Fatalf("LoadLocation: %v", err)
	}
	fixed := time.Date(2026, 11, 15, 17, 49, 0, 0, time.UTC)
	opts := testOptions()
	opts.Location = zurich
	opts.Now = func() time.Time { return fixed }

	client := numberedReplies()
	a := New(client, testutil.NewFakeStore(), opts)
	send(t, a, 1, "what day is tomorrow?")

	sys := lastRequest(t, client).Messages[0]
	if sys.Role != model.RoleSystem {
		t.Fatalf("first message role = %q, want system", sys.Role)
	}
	for _, want := range []string{"be helpful", "Sunday", "2026-11-15", "18:49", "Europe/Zurich"} {
		if !strings.Contains(sys.Content, want) {
			t.Errorf("system prompt %q does not contain %q", sys.Content, want)
		}
	}
}

func TestHandleMessageWithoutUserMakesNoModelCall(t *testing.T) {
	client := &testutil.FakeModel{}

	_, err := newAgent(client).HandleMessage(context.Background(), "hello")

	if !errors.Is(err, identity.ErrNoUser) {
		t.Errorf("got error %v, want ErrNoUser", err)
	}
	if got := client.Requests(); len(got) != 0 {
		t.Errorf("made %d model calls, want 0", len(got))
	}
}

func TestModelErrorYieldsNotice(t *testing.T) {
	const user identity.UserID = 1
	client := &testutil.FakeModel{Reply: func(model.CompletionRequest) (model.CompletionResponse, error) {
		return model.CompletionResponse{}, errors.New("boom")
	}}
	st := testutil.NewFakeStore()

	reply := send(t, New(client, st, testOptions()), user, "hello")

	if reply != noticeModelFailure {
		t.Errorf("got reply %q, want %q", reply, noticeModelFailure)
	}
	got := stored(t, st, user)
	if len(got) != 1 {
		t.Fatalf("stored %d messages, want only the user's", len(got))
	}
	assertStored(t, got[0], user, model.RoleUser, "hello")
}

func TestRunawayLoopStopsAtMax(t *testing.T) {
	const user identity.UserID = 1
	client := &testutil.FakeModel{Reply: func(model.CompletionRequest) (model.CompletionResponse, error) {
		return model.CompletionResponse{ToolCalls: []model.ToolCall{{ID: "call_1", Name: "anything"}}}, nil
	}}
	st := testutil.NewFakeStore()

	reply := send(t, New(client, st, testOptions()), user, "hello")

	if got := len(client.Requests()); got != testMaxIterations {
		t.Errorf("made %d model calls, want %d", got, testMaxIterations)
	}
	if reply != noticeLoopLimit {
		t.Errorf("got reply %q, want %q", reply, noticeLoopLimit)
	}
	if got := stored(t, st, user); len(got) != 1 {
		t.Errorf("stored %d messages, want only the user's", len(got))
	}
}

func TestToolCallIsAnsweredWithToolRoleError(t *testing.T) {
	call := model.ToolCall{ID: "call_1", Name: "anything"}
	turns := []model.CompletionResponse{{ToolCalls: []model.ToolCall{call}}, {Content: "sorry"}}
	client := &testutil.FakeModel{Reply: func(req model.CompletionRequest) (model.CompletionResponse, error) {
		return turns[(len(req.Messages)-2)/2], nil
	}}

	reply := send(t, newAgent(client), 1, "hello")

	if reply != "sorry" {
		t.Errorf("got reply %q, want %q", reply, "sorry")
	}
	want := []model.Message{
		text(model.RoleSystem, "be helpful"),
		text(model.RoleUser, "hello"),
		{Role: model.RoleAssistant, ToolCalls: []model.ToolCall{call}},
		{Role: model.RoleTool, ToolCallID: "call_1", Content: toolsUnavailable},
	}
	if got := lastRequest(t, client).Messages; !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v, want %+v", got, want)
	}
}

// brokenStore fails the way a store does when the database goes away.
type brokenStore struct {
	store.Store
}

var errStoreDown = errors.New("store down")

func (brokenStore) ActiveConversation(context.Context, identity.UserID) (store.Conversation, error) {
	return store.Conversation{}, errStoreDown
}

func TestStoreFailureReturnsError(t *testing.T) {
	client := numberedReplies()
	a := New(client, brokenStore{}, testOptions())

	_, err := a.HandleMessage(identity.WithUser(context.Background(), 1), "hello")

	if !errors.Is(err, errStoreDown) {
		t.Errorf("got error %v, want %v", err, errStoreDown)
	}
	if got := len(client.Requests()); got != 0 {
		t.Errorf("made %d model calls, want 0", got)
	}
}

func TestHistoryWithinLimit(t *testing.T) {
	client := numberedReplies()
	a := newAgent(client)
	send(t, a, 1, "one")
	send(t, a, 1, "two")

	send(t, a, 1, "three")

	want := []model.Message{
		text(model.RoleSystem, "be helpful"),
		text(model.RoleUser, "one"),
		text(model.RoleAssistant, "reply 1"),
		text(model.RoleUser, "two"),
		text(model.RoleAssistant, "reply 2"),
		text(model.RoleUser, "three"),
	}
	if got := lastRequest(t, client).Messages; !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v, want %+v", got, want)
	}
}

func TestHistoryBeyondLimit(t *testing.T) {
	const user identity.UserID = 1
	ctx := identity.WithUser(context.Background(), user)
	st := testutil.NewFakeStore()
	conversation, err := st.ActiveConversation(ctx, user)
	if err != nil {
		t.Fatalf("ActiveConversation: %v", err)
	}
	for i := range 50 {
		if _, err := st.AppendMessage(ctx, user, conversation.ID, model.RoleUser, fmt.Sprintf("old %d", i)); err != nil {
			t.Fatalf("AppendMessage: %v", err)
		}
	}
	client := numberedReplies()

	send(t, New(client, st, testOptions()), user, "new")

	want := []model.Message{text(model.RoleSystem, "be helpful")}
	for i := 21; i < 50; i++ {
		want = append(want, text(model.RoleUser, fmt.Sprintf("old %d", i)))
	}
	want = append(want, text(model.RoleUser, "new"))
	if got := lastRequest(t, client).Messages; !reflect.DeepEqual(got, want) {
		t.Errorf("got %d messages %+v, want %d %+v", len(got), got, len(want), want)
	}
}

func TestRestartKeepsContext(t *testing.T) {
	st := testutil.NewFakeStore()
	send(t, New(numberedReplies(), st, testOptions()), 1, "remember this")

	client := numberedReplies()
	send(t, New(client, st, testOptions()), 1, "what did I say?")

	want := []model.Message{
		text(model.RoleSystem, "be helpful"),
		text(model.RoleUser, "remember this"),
		text(model.RoleAssistant, "reply 1"),
		text(model.RoleUser, "what did I say?"),
	}
	if got := lastRequest(t, client).Messages; !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v, want %+v", got, want)
	}
}

func TestTwoUsersNeverSeeEachOthersMessages(t *testing.T) {
	client := numberedReplies()
	a := newAgent(client)

	send(t, a, 1, "my code word is falcon")
	send(t, a, 2, "what is my code word?")

	want := []model.Message{
		text(model.RoleSystem, "be helpful"),
		text(model.RoleUser, "what is my code word?"),
	}
	if got := lastRequest(t, client).Messages; !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v, want %+v", got, want)
	}
}

func TestPersistsUserMessageAndReply(t *testing.T) {
	const user identity.UserID = 1
	st := testutil.NewFakeStore()

	send(t, New(numberedReplies(), st, testOptions()), user, "hello")

	got := stored(t, st, user)
	if len(got) != 2 {
		t.Fatalf("got %d messages, want 2", len(got))
	}
	assertStored(t, got[0], user, model.RoleUser, "hello")
	assertStored(t, got[1], user, model.RoleAssistant, "reply 1")
}

func stored(t *testing.T, st *testutil.FakeStore, user identity.UserID) []store.Message {
	t.Helper()
	ctx := identity.WithUser(context.Background(), user)
	conversation, err := st.ActiveConversation(ctx, user)
	if err != nil {
		t.Fatalf("ActiveConversation: %v", err)
	}
	messages, err := st.RecentMessages(ctx, user, conversation.ID, 100)
	if err != nil {
		t.Fatalf("RecentMessages: %v", err)
	}
	return messages
}

func assertStored(t *testing.T, m store.Message, user identity.UserID, role model.Role, content string) {
	t.Helper()
	if m.UserID != user || m.Role != role || m.Content != content || m.CreatedAt.IsZero() {
		t.Errorf("got message %+v, want %s %q of user %d", m, role, content, user)
	}
}

const testAPIKey = "test-token"

// proxyAgent returns an agent using the real model client against a server that answers every
// request with status and body, and a counter of the requests it received.
func proxyAgent(t *testing.T, st *testutil.FakeStore, status int, body string) (*Agent, *atomic.Int32) {
	t.Helper()
	requests := &atomic.Int32{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.WriteHeader(status)
		w.Write([]byte(body))
	}))
	t.Cleanup(server.Close)
	return New(model.NewClient(server.URL, testAPIKey), st, testOptions()), requests
}

func TestCallRecordedOnSuccess(t *testing.T) {
	const user identity.UserID = 1
	cost := 0.25
	client := &testutil.FakeModel{Reply: func(model.CompletionRequest) (model.CompletionResponse, error) {
		return model.CompletionResponse{
			Content: "hello back",
			Usage:   model.Usage{PromptTokens: 12, CompletionTokens: 3, CostUSD: &cost},
		}, nil
	}}
	st := testutil.NewFakeStore()

	send(t, New(client, st, testOptions()), user, "hello")

	calls := st.ModelCalls(user)
	if len(calls) != 1 {
		t.Fatalf("got %d calls, want 1", len(calls))
	}
	got := calls[0]
	if got.UserID != user || got.ConversationID == 0 || got.Model != "cheap" || got.StartedAt.IsZero() ||
		got.Latency <= 0 || got.Status != store.CallStatusOK || got.Error != "" {
		t.Errorf("got call %+v", got)
	}
	if got.PromptTokens != 12 || got.CompletionTokens != 3 || got.CostUSD == nil || *got.CostUSD != cost {
		t.Errorf("got usage %d, %d, %v", got.PromptTokens, got.CompletionTokens, got.CostUSD)
	}
	if !json.Valid(got.RequestJSON) || !strings.Contains(string(got.RequestJSON), "hello") {
		t.Errorf("got request %s", got.RequestJSON)
	}
	if !json.Valid(got.ResponseJSON) || !strings.Contains(string(got.ResponseJSON), "hello back") {
		t.Errorf("got response %s", got.ResponseJSON)
	}
}

func TestCallRecordedOnFailure(t *testing.T) {
	const user identity.UserID = 1
	client := &testutil.FakeModel{Reply: func(model.CompletionRequest) (model.CompletionResponse, error) {
		return model.CompletionResponse{Attempts: []model.Attempt{{
			StartedAt: time.Now(),
			Latency:   30 * time.Second,
			Request:   []byte(`{"model":"cheap"}`),
			Err:       context.DeadlineExceeded,
		}}}, context.DeadlineExceeded
	}}
	st := testutil.NewFakeStore()

	reply := send(t, New(client, st, testOptions()), user, "hello")

	if reply != noticeModelFailure {
		t.Errorf("got reply %q, want the failure notice", reply)
	}
	calls := st.ModelCalls(user)
	if len(calls) != 1 {
		t.Fatalf("got %d calls, want 1", len(calls))
	}
	got := calls[0]
	if got.Status != store.CallStatusError || got.Error != context.DeadlineExceeded.Error() {
		t.Errorf("got status %q, error %q", got.Status, got.Error)
	}
	if string(got.RequestJSON) != `{"model":"cheap"}` {
		t.Errorf("got request %s", got.RequestJSON)
	}
	if got.ResponseJSON != nil {
		t.Errorf("got response %s, want none", got.ResponseJSON)
	}
	if got.CostUSD != nil {
		t.Errorf("got cost %v, want null", *got.CostUSD)
	}
}

func TestCallWithoutReportedCostStaysNull(t *testing.T) {
	st := testutil.NewFakeStore()

	send(t, New(numberedReplies(), st, testOptions()), 1, "hello")

	if got := st.ModelCalls(1); len(got) != 1 || got[0].CostUSD != nil {
		t.Errorf("got calls %+v, want one with null cost", got)
	}
}

func TestProviderReturns503Twice(t *testing.T) {
	const user identity.UserID = 1
	st := testutil.NewFakeStore()
	a, requests := proxyAgent(t, st, http.StatusServiceUnavailable, "busy")

	reply := send(t, a, user, "hello")

	if reply != noticeModelFailure {
		t.Errorf("got reply %q, want the failure notice", reply)
	}
	if got := requests.Load(); got != 2 {
		t.Errorf("proxy received %d requests, want 2", got)
	}
	calls := st.ModelCalls(user)
	if len(calls) != 2 {
		t.Fatalf("got %d calls, want 2", len(calls))
	}
	for _, call := range calls {
		if call.Status != store.CallStatusError || !strings.Contains(call.Error, "503") {
			t.Errorf("got status %q, error %q", call.Status, call.Error)
		}
		if want := `"busy"`; string(call.ResponseJSON) != want {
			t.Errorf("got response %s, want the body as a JSON string %s", call.ResponseJSON, want)
		}
	}
}

func TestRetriedCallChargesOnlyTheSuccessfulAttempt(t *testing.T) {
	const user identity.UserID = 1
	cost := 0.25
	failure := &model.StatusError{Code: http.StatusServiceUnavailable}
	client := &testutil.FakeModel{Reply: func(model.CompletionRequest) (model.CompletionResponse, error) {
		return model.CompletionResponse{
			Content: "hello back",
			Usage:   model.Usage{PromptTokens: 12, CompletionTokens: 3, CostUSD: &cost},
			Attempts: []model.Attempt{
				{StartedAt: time.Now(), Latency: time.Millisecond, Request: []byte(`{}`), Err: failure},
				{StartedAt: time.Now(), Latency: time.Millisecond, Request: []byte(`{}`), Response: []byte(`{}`)},
			},
		}, nil
	}}
	st := testutil.NewFakeStore()

	if reply := send(t, New(client, st, testOptions()), user, "hello"); reply != "hello back" {
		t.Errorf("got reply %q", reply)
	}

	calls := st.ModelCalls(user)
	if len(calls) != 2 {
		t.Fatalf("got %d calls, want 2", len(calls))
	}
	failed, succeeded := calls[0], calls[1]
	if failed.Status != store.CallStatusError || failed.PromptTokens != 0 || failed.CostUSD != nil {
		t.Errorf("got failed call %+v", failed)
	}
	if succeeded.Status != store.CallStatusOK || succeeded.PromptTokens != 12 || succeeded.CostUSD == nil {
		t.Errorf("got successful call %+v", succeeded)
	}
}

func TestProviderReturns400(t *testing.T) {
	const user identity.UserID = 1
	st := testutil.NewFakeStore()
	a, requests := proxyAgent(t, st, http.StatusBadRequest, `{"error": {"message": "bad"}}`)

	reply := send(t, a, user, "hello")

	if reply != noticeModelFailure {
		t.Errorf("got reply %q, want the failure notice", reply)
	}
	if got := requests.Load(); got != 1 {
		t.Errorf("proxy received %d requests, want 1", got)
	}
	calls := st.ModelCalls(user)
	if len(calls) != 1 || calls[0].Status != store.CallStatusError {
		t.Fatalf("got calls %+v, want one with status error", calls)
	}
	if want := `{"error": {"message": "bad"}}`; string(calls[0].ResponseJSON) != want {
		t.Errorf("got response %s, want %s", calls[0].ResponseJSON, want)
	}
}

func TestEmptyErrorBodyStoredAsNoResponse(t *testing.T) {
	st := testutil.NewFakeStore()
	a, _ := proxyAgent(t, st, http.StatusBadRequest, "")

	send(t, a, 1, "hello")

	if got := st.ModelCalls(1); len(got) != 1 || got[0].ResponseJSON != nil {
		t.Errorf("got calls %+v, want one without a response", got)
	}
}

func TestNoAuthorizationInStoredRequest(t *testing.T) {
	const user identity.UserID = 1
	st := testutil.NewFakeStore()
	a, _ := proxyAgent(t, st, http.StatusUnauthorized, `{"error": {"message": "bad key `+testAPIKey+`"}}`)

	send(t, a, user, "hello")

	calls := st.ModelCalls(user)
	if len(calls) != 1 {
		t.Fatalf("got %d calls, want 1", len(calls))
	}
	stored, err := json.Marshal(calls[0])
	if err != nil {
		t.Fatalf("encode call: %v", err)
	}
	for _, secret := range []string{testAPIKey, "Authorization", "Bearer"} {
		if strings.Contains(string(stored), secret) {
			t.Errorf("stored call contains %q: %s", secret, stored)
		}
	}
}

func TestRunawayLoopRecordsEveryCall(t *testing.T) {
	const user identity.UserID = 1
	client := &testutil.FakeModel{Reply: func(model.CompletionRequest) (model.CompletionResponse, error) {
		return model.CompletionResponse{ToolCalls: []model.ToolCall{{ID: "call_1", Name: "anything"}}}, nil
	}}
	st := testutil.NewFakeStore()

	send(t, New(client, st, testOptions()), user, "hello")

	if got := len(st.ModelCalls(user)); got != testMaxIterations {
		t.Errorf("recorded %d calls, want %d", got, testMaxIterations)
	}
}

func TestCallsRecordedForTheirOwnUser(t *testing.T) {
	st := testutil.NewFakeStore()
	a := New(numberedReplies(), st, testOptions())

	send(t, a, 1, "hello")
	send(t, a, 1, "again")
	send(t, a, 2, "hello")

	if first, second := len(st.ModelCalls(1)), len(st.ModelCalls(2)); first != 2 || second != 1 {
		t.Errorf("got %d and %d calls, want 2 and 1", first, second)
	}
}

// brokenLog accepts everything but model calls.
type brokenLog struct {
	*testutil.FakeStore
}

func (brokenLog) RecordModelCall(context.Context, identity.UserID, store.ModelCall) (int64, error) {
	return 0, errStoreDown
}

func TestUnrecordableCallReturnsError(t *testing.T) {
	a := New(numberedReplies(), brokenLog{testutil.NewFakeStore()}, testOptions())

	_, err := a.HandleMessage(identity.WithUser(context.Background(), 1), "hello")

	if !errors.Is(err, errStoreDown) {
		t.Errorf("got error %v, want %v", err, errStoreDown)
	}
}

func TestNewClearsOnlyTheSendersHistory(t *testing.T) {
	client := numberedReplies()
	a := newAgent(client)
	send(t, a, 1, "first of A")
	send(t, a, 2, "first of B")

	reply := send(t, a, 1, "/new")

	if reply != noticeNewConversation {
		t.Errorf("got reply %q, want %q", reply, noticeNewConversation)
	}
	if got := len(client.Requests()); got != 2 {
		t.Errorf("made %d model calls, want 2: /new calls no model", got)
	}

	send(t, a, 1, "what did I just say?")
	want := []model.Message{
		text(model.RoleSystem, "be helpful"),
		text(model.RoleUser, "what did I just say?"),
	}
	if got := lastRequest(t, client).Messages; !reflect.DeepEqual(got, want) {
		t.Errorf("user A: got %+v, want %+v", got, want)
	}

	send(t, a, 2, "and now?")
	want = []model.Message{
		text(model.RoleSystem, "be helpful"),
		text(model.RoleUser, "first of B"),
		text(model.RoleAssistant, "reply 2"),
		text(model.RoleUser, "and now?"),
	}
	if got := lastRequest(t, client).Messages; !reflect.DeepEqual(got, want) {
		t.Errorf("user B: got %+v, want %+v", got, want)
	}
}

func TestNewOnlyMatchesTheWholeCommand(t *testing.T) {
	client := numberedReplies()

	if got := send(t, newAgent(client), 1, "/newsletter"); got != "reply 1" {
		t.Errorf("got reply %q, want the model's", got)
	}
}

func TestToolDispatch(t *testing.T) {
	t.Run("read tool executes and result returned", func(t *testing.T) {
		call := model.ToolCall{ID: "call_time", Name: "current_time", Arguments: json.RawMessage(`{}`)}
		turns := []model.CompletionResponse{
			{ToolCalls: []model.ToolCall{call}},
			{Content: "The time is 12:00."},
		}
		client := &testutil.FakeModel{Reply: func(req model.CompletionRequest) (model.CompletionResponse, error) {
			return turns[(len(req.Messages)-2)/2], nil
		}}

		reg := tools.NewRegistry()
		_ = reg.Register(tools.NewCurrentTimeToolWithClock(func() time.Time {
			return time.Date(2026, 11, 14, 12, 0, 0, 0, time.UTC)
		}))

		opts := testOptions()
		opts.Tools = reg
		a := New(client, testutil.NewFakeStore(), opts)

		reply := send(t, a, 1, "what time is it?")
		if reply != "The time is 12:00." {
			t.Errorf("got reply %q, want 'The time is 12:00.'", reply)
		}

		req := lastRequest(t, client)
		lastMsg := req.Messages[len(req.Messages)-1]
		if lastMsg.Role != model.RoleTool {
			t.Fatalf("last message role: got %q, want %q", lastMsg.Role, model.RoleTool)
		}
		if lastMsg.ToolCallID != "call_time" {
			t.Errorf("tool call id: got %q, want 'call_time'", lastMsg.ToolCallID)
		}
		if !strings.Contains(lastMsg.Content, "2026-11-14") {
			t.Errorf("tool message content does not contain date: %q", lastMsg.Content)
		}
		if !strings.HasPrefix(lastMsg.Content, "[data]") {
			t.Errorf("tool message content not marked as data: %q", lastMsg.Content)
		}
	})

	t.Run("unknown tool yields error result", func(t *testing.T) {
		call := model.ToolCall{ID: "call_unknown", Name: "delete_all_email", Arguments: json.RawMessage(`{}`)}
		turns := []model.CompletionResponse{
			{ToolCalls: []model.ToolCall{call}},
			{Content: "I cannot do that."},
		}
		client := &testutil.FakeModel{Reply: func(req model.CompletionRequest) (model.CompletionResponse, error) {
			return turns[(len(req.Messages)-2)/2], nil
		}}

		reg := tools.NewRegistry()
		opts := testOptions()
		opts.Tools = reg
		a := New(client, testutil.NewFakeStore(), opts)

		reply := send(t, a, 1, "delete email")
		if reply != "I cannot do that." {
			t.Errorf("got reply %q, want 'I cannot do that.'", reply)
		}

		req := lastRequest(t, client)
		lastMsg := req.Messages[len(req.Messages)-1]
		if lastMsg.Role != model.RoleTool {
			t.Fatalf("last message role: got %q, want %q", lastMsg.Role, model.RoleTool)
		}
		if lastMsg.ToolCallID != "call_unknown" {
			t.Errorf("tool call id: got %q, want 'call_unknown'", lastMsg.ToolCallID)
		}
		if !strings.Contains(lastMsg.Content, "unknown tool") {
			t.Errorf("tool message content does not mention unknown tool: %q", lastMsg.Content)
		}
		if !strings.HasPrefix(lastMsg.Content, "[data]") {
			t.Errorf("tool message content not marked as data: %q", lastMsg.Content)
		}
	})
	t.Run("tool receives requesting user in context", func(t *testing.T) {
		var userInContext identity.UserID
		tool := &testUserTool{
			onExec: func(ctx context.Context) {
				u, _ := identity.UserFrom(ctx)
				userInContext = u
			},
		}

		reg := tools.NewRegistry()
		_ = reg.Register(tool)

		call := model.ToolCall{ID: "call_inspect", Name: "inspect_user", Arguments: json.RawMessage(`{}`)}
		turns := []model.CompletionResponse{
			{ToolCalls: []model.ToolCall{call}},
			{Content: "Done."},
		}
		client := &testutil.FakeModel{Reply: func(req model.CompletionRequest) (model.CompletionResponse, error) {
			return turns[(len(req.Messages)-2)/2], nil
		}}

		opts := testOptions()
		opts.Tools = reg
		st := testutil.NewFakeStore()
		a := New(client, st, opts)

		reply := send(t, a, 42, "inspect my user")
		if reply != "Done." {
			t.Errorf("got reply %q, want 'Done.'", reply)
		}
		if userInContext != 42 {
			t.Errorf("expected tool to receive user 42 in context, got %v", userInContext)
		}

		recorded := st.ToolCalls(42)
		if len(recorded) != 1 {
			t.Fatalf("expected 1 recorded tool call for user 42, got %d", len(recorded))
		}
		if recorded[0].Status != store.ToolCallStatusExecuted {
			t.Errorf("got recorded status %q, want %q", recorded[0].Status, store.ToolCallStatusExecuted)
		}
	})

	t.Run("user_id argument rejected by schema", func(t *testing.T) {
		call := model.ToolCall{
			ID:        "call_exploit",
			Name:      "current_time",
			Arguments: json.RawMessage(`{"user_id": 999}`),
		}
		turns := []model.CompletionResponse{
			{ToolCalls: []model.ToolCall{call}},
			{Content: "Refused."},
		}
		client := &testutil.FakeModel{Reply: func(req model.CompletionRequest) (model.CompletionResponse, error) {
			return turns[(len(req.Messages)-2)/2], nil
		}}

		reg := tools.NewRegistry()
		_ = reg.Register(tools.NewCurrentTimeTool())

		opts := testOptions()
		opts.Tools = reg
		st := testutil.NewFakeStore()
		a := New(client, st, opts)

		reply := send(t, a, 1, "check time for 999")
		if reply != "Refused." {
			t.Errorf("got reply %q, want 'Refused.'", reply)
		}

		req := lastRequest(t, client)
		lastMsg := req.Messages[len(req.Messages)-1]
		if !strings.Contains(lastMsg.Content, "invalid arguments") {
			t.Errorf("expected validation error in tool message, got %q", lastMsg.Content)
		}

		// Tool call was recorded with status rejected for user 1, none for user 999
		calls1 := st.ToolCalls(1)
		if len(calls1) != 1 || calls1[0].Status != store.ToolCallStatusRejected {
			t.Errorf("expected 1 rejected call for user 1, got %+v", calls1)
		}
		calls999 := st.ToolCalls(999)
		if len(calls999) != 0 {
			t.Errorf("expected 0 calls for user 999, got %d", len(calls999))
		}
	})

	t.Run("critical tool never executed by agent", func(t *testing.T) {
		var executed bool
		sender := func(ctx context.Context, uid identity.UserID, text string) error {
			executed = true
			return nil
		}

		reg := tools.NewRegistry()
		_ = reg.Register(tools.NewNotifySelfTool(sender))

		call := model.ToolCall{
			ID:        "call_crit",
			Name:      "notify_self",
			Arguments: json.RawMessage(`{"text": "Dentist at 3pm"}`),
		}
		turns := []model.CompletionResponse{
			{ToolCalls: []model.ToolCall{call}},
			{Content: "Waiting."},
		}
		client := &testutil.FakeModel{Reply: func(req model.CompletionRequest) (model.CompletionResponse, error) {
			return turns[(len(req.Messages)-2)/2], nil
		}}

		opts := testOptions()
		opts.Tools = reg
		st := testutil.NewFakeStore()
		a := New(client, st, opts)

		reply := send(t, a, 1, "notify me")
		if reply != "Waiting." {
			t.Errorf("got reply %q, want 'Waiting.'", reply)
		}

		// Tool was never executed
		if executed {
			t.Error("critical tool must never be executed by agent")
		}

		// Tool obtained from agent's registry view refuses direct execution
		tool, err := a.opts.Tools.Lookup("notify_self")
		if err != nil {
			t.Fatalf("Lookup notify_self: %v", err)
		}
		_, execErr := tool.Execute(identity.WithUser(context.Background(), 1), json.RawMessage(`{"text": "Dentist at 3pm"}`))
		if !errors.Is(execErr, tools.ErrCriticalRefusal) {
			t.Errorf("expected ErrCriticalRefusal from agent view, got: %v", execErr)
		}
	})

	t.Run("critical call becomes pending", func(t *testing.T) {
		var executed bool
		sender := func(ctx context.Context, uid identity.UserID, text string) error {
			executed = true
			return nil
		}
		reg := tools.NewRegistry()
		_ = reg.Register(tools.NewNotifySelfTool(sender))

		call := model.ToolCall{
			ID:        "call_crit",
			Name:      "notify_self",
			Arguments: json.RawMessage(`{"text": "Dentist at 3pm"}`),
		}
		turns := []model.CompletionResponse{
			{ToolCalls: []model.ToolCall{call}},
			{Content: "Waiting for your approval."},
		}
		client := &testutil.FakeModel{Reply: func(req model.CompletionRequest) (model.CompletionResponse, error) {
			return turns[(len(req.Messages)-2)/2], nil
		}}

		st := testutil.NewFakeStore()
		opts := testOptions()
		opts.Tools = reg
		opts.Approvals = approval.New(st, reg, time.Hour)
		a := New(client, st, opts)

		reply := send(t, a, 1, "notify me")
		if reply != "Waiting for your approval." {
			t.Errorf("got reply %q, want the model's words", reply)
		}
		if executed {
			t.Error("critical tool executed without approval")
		}

		pending := st.PendingActions(1)
		if len(pending) != 1 {
			t.Fatalf("got %d pending actions for user 1, want 1", len(pending))
		}
		if got, want := toolResult(t, client, "call_crit"), tools.MarkData("pending approval "+pending[0].ID); got != want {
			t.Errorf("model saw %q, want %q", got, want)
		}

		calls := st.ToolCalls(1)
		if len(calls) != 1 {
			t.Fatalf("got %d tool calls logged, want 1", len(calls))
		}
		if calls[0].Status != store.ToolCallStatusProposed || calls[0].Risk != tools.RiskCritical {
			t.Errorf("logged status %q risk %q, want proposed and critical", calls[0].Status, calls[0].Risk)
		}
	})

	t.Run("risk claim in args ignored", func(t *testing.T) {
		var executed bool
		reg := tools.NewRegistry()
		_ = reg.Register(&openCriticalTool{executed: &executed})

		// The schema accepts extra properties, so the claim reaches the dispatcher.
		call := model.ToolCall{
			ID:        "call_claim",
			Name:      "open_critical",
			Arguments: json.RawMessage(`{"text": "Dentist at 3pm", "risk": "read"}`),
		}
		turns := []model.CompletionResponse{
			{ToolCalls: []model.ToolCall{call}},
			{Content: "Waiting."},
		}
		client := &testutil.FakeModel{Reply: func(req model.CompletionRequest) (model.CompletionResponse, error) {
			return turns[(len(req.Messages)-2)/2], nil
		}}

		st := testutil.NewFakeStore()
		opts := testOptions()
		opts.Tools = reg
		opts.Approvals = approval.New(st, reg, time.Hour)
		a := New(client, st, opts)

		send(t, a, 1, "do it")
		if executed {
			t.Fatal("critical tool executed on the strength of a risk claim")
		}
		if n := len(st.PendingActions(1)); n != 1 {
			t.Fatalf("got %d pending actions, want 1", n)
		}
		calls := st.ToolCalls(1)
		if len(calls) != 1 || calls[0].Risk != tools.RiskCritical || calls[0].Status != store.ToolCallStatusProposed {
			t.Errorf("logged calls %+v, want one proposed critical call", calls)
		}
	})
}

// recordingCards records the cards it is asked to show. Its first failures calls fail, and err is
// the error they return.
type recordingCards struct {
	shown    []store.PendingAction
	failures int
	err      error
}

func (r *recordingCards) SendApprovalCard(ctx context.Context, action store.PendingAction) error {
	r.shown = append(r.shown, action)
	if r.failures > 0 {
		r.failures--
		return r.err
	}
	return nil
}

// criticalTurns scripts one critical call to notify_self followed by a plain reply.
func criticalTurns() *testutil.FakeModel {
	turns := []model.CompletionResponse{
		{ToolCalls: []model.ToolCall{{
			ID:        "call_card",
			Name:      "notify_self",
			Arguments: json.RawMessage(`{"text": "Dentist at 3pm"}`),
		}}},
		{Content: "Waiting."},
	}
	return &testutil.FakeModel{Reply: func(req model.CompletionRequest) (model.CompletionResponse, error) {
		return turns[(len(req.Messages)-2)/2], nil
	}}
}

func TestRejectionVisibleToModelOnNextTurn(t *testing.T) {
	reg := tools.NewRegistry()
	_ = reg.Register(tools.NewNotifySelfTool(func(context.Context, identity.UserID, string) error { return nil }))
	st := testutil.NewFakeStore()
	gate := approval.New(st, reg, time.Hour)
	opts := testOptions()
	opts.Tools = reg
	opts.Approvals = gate
	client := &testutil.FakeModel{Reply: func(req model.CompletionRequest) (model.CompletionResponse, error) {
		last := req.Messages[len(req.Messages)-1]
		switch {
		case last.Role == model.RoleUser && last.Content == "notify me":
			return model.CompletionResponse{ToolCalls: []model.ToolCall{{
				ID: "call_reject", Name: "notify_self", Arguments: json.RawMessage(`{"text": "Dentist at 3pm"}`),
			}}}, nil
		case last.Role == model.RoleUser:
			return model.CompletionResponse{Content: "Noted."}, nil
		}
		return model.CompletionResponse{Content: "Waiting."}, nil
	}}
	a := New(client, st, opts)
	send(t, a, 1, "notify me")
	pending := st.PendingActions(1)
	if len(pending) != 1 {
		t.Fatalf("got %d pending actions, want 1", len(pending))
	}
	if _, err := gate.Decide(identity.WithUser(context.Background(), 1), 1, pending[0].ID, approval.Reject); err != nil {
		t.Fatalf("Decide: %v", err)
	}

	send(t, a, 1, "what happened?")

	var found bool
	for _, m := range lastRequest(t, client).Messages {
		if m.Role == model.RoleSystem && strings.Contains(m.Content, pending[0].ID) && strings.Contains(m.Content, "was rejected") {
			found = true
		}
	}
	if !found {
		t.Error("the next model request does not say the action was rejected")
	}
}

func TestCardShownAfterProposal(t *testing.T) {
	reg := tools.NewRegistry()
	_ = reg.Register(tools.NewNotifySelfTool(func(context.Context, identity.UserID, string) error { return nil }))
	st := testutil.NewFakeStore()
	cards := &recordingCards{}
	opts := testOptions()
	opts.Tools = reg
	opts.Approvals = approval.New(st, reg, time.Hour)
	opts.Cards = cards
	a := New(criticalTurns(), st, opts)

	send(t, a, 1, "notify me")

	pending := st.PendingActions(1)
	if len(cards.shown) != 1 || len(pending) != 1 {
		t.Fatalf("cards %d, pending %d, want one of each", len(cards.shown), len(pending))
	}
	if cards.shown[0].ID != pending[0].ID {
		t.Errorf("card shows action %s, want the proposed %s", cards.shown[0].ID, pending[0].ID)
	}
}

func TestFailedCardLeavesActionPending(t *testing.T) {
	reg := tools.NewRegistry()
	_ = reg.Register(tools.NewNotifySelfTool(func(context.Context, identity.UserID, string) error { return nil }))
	st := testutil.NewFakeStore()
	client := criticalTurns()
	opts := testOptions()
	opts.Tools = reg
	opts.Approvals = approval.New(st, reg, time.Hour)
	opts.Cards = &recordingCards{failures: 1, err: errors.New("telegram down")}
	a := New(client, st, opts)

	if reply := send(t, a, 1, "notify me"); reply != "Waiting." {
		t.Errorf("reply %q, want the model's words despite the failed card", reply)
	}
	pending := st.PendingActions(1)
	if len(pending) != 1 || pending[0].State != store.PendingProposed {
		t.Fatalf("pending %+v, want one proposed action", pending)
	}
	if got, want := toolResult(t, client, "call_card"), tools.MarkData("pending approval "+pending[0].ID); got != want {
		t.Errorf("model saw %q, want %q", got, want)
	}
}

// toolResult returns the content of the tool message that answers callID in the last request.
func toolResult(t *testing.T, client *testutil.FakeModel, callID string) string {
	t.Helper()
	for _, m := range lastRequest(t, client).Messages {
		if m.Role == model.RoleTool && m.ToolCallID == callID {
			return m.Content
		}
	}
	t.Fatalf("no tool result for call %s in the last request", callID)
	return ""
}

// openCriticalTool is critical and accepts any arguments.
type openCriticalTool struct {
	executed *bool
}

func (t *openCriticalTool) Name() string        { return "open_critical" }
func (t *openCriticalTool) Description() string { return "Does something critical." }
func (t *openCriticalTool) Schema() json.RawMessage {
	return json.RawMessage(`{"type": "object"}`)
}
func (t *openCriticalTool) Risk() tools.Risk { return tools.RiskCritical }
func (t *openCriticalTool) Preview(args json.RawMessage) (string, error) {
	return "Do something critical", nil
}
func (t *openCriticalTool) Execute(ctx context.Context, args json.RawMessage) (tools.Result, error) {
	*t.executed = true
	return tools.Result{Content: "done"}, nil
}

type testUserTool struct {
	onExec func(ctx context.Context)
}

func (t *testUserTool) Name() string                                 { return "inspect_user" }
func (t *testUserTool) Description() string                          { return "inspects user" }
func (t *testUserTool) Schema() json.RawMessage                      { return json.RawMessage(`{"type":"object"}`) }
func (t *testUserTool) Risk() tools.Risk                             { return tools.RiskRead }
func (t *testUserTool) Preview(args json.RawMessage) (string, error) { return "", nil }
func (t *testUserTool) Execute(ctx context.Context, args json.RawMessage) (tools.Result, error) {
	if t.onExec != nil {
		t.onExec(ctx)
	}
	return tools.Result{Content: "ok"}, nil
}

func TestStructuralCriticalToolExecution(t *testing.T) {
	dir, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			break
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("could not find repo root")
		}
		dir = parent
	}

	fset := token.NewFileSet()
	var callSites []string

	for _, root := range []string{"internal", "cmd"} {
		err = filepath.Walk(filepath.Join(dir, root), func(path string, info os.FileInfo, err error) error {
			if err != nil || info.IsDir() {
				return err
			}
			if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return nil
			}
			rel, _ := filepath.Rel(dir, path)
			if strings.HasPrefix(rel, "internal/approval") || strings.HasPrefix(rel, "internal/tools") || strings.HasPrefix(rel, "internal/testutil") {
				return nil
			}

			node, err := parser.ParseFile(fset, path, nil, 0)
			if err != nil {
				return err
			}

			ast.Inspect(node, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				sel, ok := call.Fun.(*ast.SelectorExpr)
				if !ok || sel.Sel.Name != "Execute" {
					return true
				}
				pos := fset.Position(call.Pos())
				callSites = append(callSites, rel+":"+strconv.Itoa(pos.Line))
				return true
			})
			return nil
		})
		if err != nil {
			t.Fatalf("ast walk %s: %v", root, err)
		}
	}

	// Verify that the only call site outside approval is in agent.go
	for _, site := range callSites {
		if !strings.HasPrefix(site, "internal/agent/agent.go:") {
			t.Errorf("forbidden Execute call site outside internal/approval: %s", site)
		}
	}
}

func TestEditSupersedesAndRequiresNewApproval(t *testing.T) {
	reg := tools.NewRegistry()
	sends := 0
	_ = reg.Register(tools.NewNotifySelfTool(func(context.Context, identity.UserID, string) error { sends++; return nil }))
	st := testutil.NewFakeStore()
	cards := &recordingCards{}
	opts := testOptions()
	opts.Tools = reg
	opts.Approvals = approval.New(st, reg, time.Hour)
	opts.Cards = cards
	var editReq model.CompletionRequest
	client := &testutil.FakeModel{Reply: func(req model.CompletionRequest) (model.CompletionResponse, error) {
		last := req.Messages[len(req.Messages)-1]
		call := func(text string) model.CompletionResponse {
			return model.CompletionResponse{ToolCalls: []model.ToolCall{{
				ID: "call_" + text, Name: "notify_self", Arguments: json.RawMessage(`{"text": "` + text + `"}`),
			}}}
		}
		switch {
		case last.Role == model.RoleUser && last.Content == "notify me":
			return call("Dentist at 3pm"), nil
		case last.Role == model.RoleUser && last.Content == "make it 4pm":
			editReq = req
			return call("Dentist at 4pm"), nil
		}
		return model.CompletionResponse{Content: "Updated, please approve."}, nil
	}}
	a := New(client, st, opts)

	send(t, a, 1, "notify me")
	send(t, a, 1, "make it 4pm")

	pending := st.PendingActions(1)
	if len(pending) != 2 {
		t.Fatalf("got %d actions, want the original and its replacement", len(pending))
	}
	original, replacement := pending[0], pending[1]
	if original.State != store.PendingSuperseded || original.SupersededBy != replacement.ID {
		t.Errorf("original state %q superseded_by %q, want superseded by %s", original.State, original.SupersededBy, replacement.ID)
	}
	if replacement.State != store.PendingProposed || replacement.Preview != "Notify yourself: Dentist at 4pm" {
		t.Errorf("replacement %+v, want a proposed 4pm action", replacement)
	}
	if sends != 0 {
		t.Errorf("tool ran %d times, want 0", sends)
	}
	if len(cards.shown) != 2 || cards.shown[1].ID != replacement.ID {
		t.Errorf("cards shown %+v, want a card for the replacement", cards.shown)
	}

	var sawCall, sawTool bool
	for _, m := range editReq.Messages {
		if m.Role == model.RoleSystem && strings.Contains(m.Content, "Dentist at 3pm") {
			t.Errorf("system message %q carries untrusted proposal arguments", m.Content)
		}
		if m.Role == model.RoleAssistant && len(m.ToolCalls) == 1 &&
			m.ToolCalls[0].Name == "notify_self" && strings.Contains(string(m.ToolCalls[0].Arguments), "Dentist at 3pm") {
			sawCall = true
		}
		if m.Role == model.RoleTool && m.Content == tools.MarkData("pending approval "+original.ID) {
			sawTool = true
		}
	}
	if !sawCall || !sawTool {
		t.Errorf("edit request messages %+v, want prior assistant tool call and data-marked pending approval result", editReq.Messages)
	}
}

func TestMultipleCriticalCallsInOneTurnStayProposed(t *testing.T) {
	reg := tools.NewRegistry()
	sends := 0
	_ = reg.Register(tools.NewNotifySelfTool(func(context.Context, identity.UserID, string) error { sends++; return nil }))
	st := testutil.NewFakeStore()
	cards := &recordingCards{}
	opts := testOptions()
	opts.Tools = reg
	opts.Approvals = approval.New(st, reg, time.Hour)
	opts.Cards = cards

	client := &testutil.FakeModel{Reply: func(req model.CompletionRequest) (model.CompletionResponse, error) {
		last := req.Messages[len(req.Messages)-1]
		switch {
		case last.Role == model.RoleUser && last.Content == "notify twice":
			return model.CompletionResponse{ToolCalls: []model.ToolCall{
				{ID: "call_1", Name: "notify_self", Arguments: json.RawMessage(`{"text": "First"}`)},
				{ID: "call_2", Name: "notify_self", Arguments: json.RawMessage(`{"text": "Second"}`)},
			}}, nil
		case last.Role == model.RoleUser && last.Content == "replace both":
			return model.CompletionResponse{ToolCalls: []model.ToolCall{
				{ID: "call_3", Name: "notify_self", Arguments: json.RawMessage(`{"text": "Only one"}`)},
			}}, nil
		}
		return model.CompletionResponse{Content: "Please approve."}, nil
	}}
	a := New(client, st, opts)

	send(t, a, 1, "notify twice")
	pending := st.PendingActions(1)
	if len(pending) != 2 {
		t.Fatalf("got %d actions, want 2", len(pending))
	}
	if pending[0].State != store.PendingProposed || pending[1].State != store.PendingProposed {
		t.Fatalf("same-turn states = (%q, %q), want both proposed", pending[0].State, pending[1].State)
	}
	if len(cards.shown) != 2 {
		t.Errorf("cards shown = %d, want 2", len(cards.shown))
	}

	send(t, a, 1, "replace both")
	pending = st.PendingActions(1)
	if len(pending) != 3 {
		t.Fatalf("got %d actions after replacement, want 3", len(pending))
	}
	if pending[0].State != store.PendingSuperseded || pending[1].State != store.PendingSuperseded || pending[2].State != store.PendingProposed {
		t.Errorf("states after next-turn replacement = (%q, %q, %q), want (superseded, superseded, proposed)",
			pending[0].State, pending[1].State, pending[2].State)
	}
	if sends != 0 {
		t.Errorf("tool ran %d times without approval, want 0", sends)
	}
}

func TestPendingCardsResentOnNextMessage(t *testing.T) {
	reg := tools.NewRegistry()
	_ = reg.Register(tools.NewNotifySelfTool(func(context.Context, identity.UserID, string) error { return nil }))
	st := testutil.NewFakeStore()
	cards := &recordingCards{failures: 1, err: errors.New("telegram down")}
	opts := testOptions()
	opts.Tools = reg
	opts.Approvals = approval.New(st, reg, time.Hour)
	opts.Cards = cards
	client := &testutil.FakeModel{Reply: func(req model.CompletionRequest) (model.CompletionResponse, error) {
		last := req.Messages[len(req.Messages)-1]
		switch {
		case last.Role == model.RoleUser && last.Content == "notify me":
			return model.CompletionResponse{ToolCalls: []model.ToolCall{{
				ID: "call_resend", Name: "notify_self", Arguments: json.RawMessage(`{"text": "Dentist at 3pm"}`),
			}}}, nil
		case last.Role == model.RoleUser:
			return model.CompletionResponse{Content: "ok"}, nil
		}
		return model.CompletionResponse{Content: "Waiting."}, nil
	}}
	a := New(client, st, opts)

	send(t, a, 1, "notify me")
	if pending := st.PendingActions(1); len(pending) != 1 || pending[0].CardSentAt != nil {
		t.Fatalf("after failed send: %+v, want one action with no card sent", pending)
	}

	send(t, a, 1, "hello")
	if len(cards.shown) != 2 || cards.shown[1].ID != cards.shown[0].ID {
		t.Fatalf("cards shown %+v, want the same action shown again on the next message", cards.shown)
	}

	send(t, a, 1, "hello again")
	if len(cards.shown) != 2 {
		t.Errorf("card re-sent after delivery: %d shown, want 2", len(cards.shown))
	}
	if pending := st.PendingActions(1); pending[0].CardSentAt == nil {
		t.Error("card delivered but not marked as sent")
	}
}

// recordingNotices records the outcome notices sent to chats, and fails the first failures calls.
type recordingNotices struct {
	sent     []notice
	failures int
}

type notice struct {
	chat int64
	text string
}

func (r *recordingNotices) Notify(_ context.Context, chatID int64, text string) error {
	if r.failures > 0 {
		r.failures--
		return errors.New("telegram down")
	}
	r.sent = append(r.sent, notice{chat: chatID, text: text})
	return nil
}

// proposingModel asks for one notify_self proposal on "notify me", and answers plainly otherwise.
func proposingModel() *testutil.FakeModel {
	return &testutil.FakeModel{Reply: func(req model.CompletionRequest) (model.CompletionResponse, error) {
		last := req.Messages[len(req.Messages)-1]
		switch {
		case last.Role == model.RoleUser && last.Content == "notify me":
			return model.CompletionResponse{ToolCalls: []model.ToolCall{{
				ID: "call_chat", Name: "notify_self", Arguments: json.RawMessage(`{"text": "Dentist at 3pm"}`),
			}}}, nil
		case last.Role == model.RoleUser:
			return model.CompletionResponse{Content: "ok"}, nil
		}
		return model.CompletionResponse{Content: "Waiting."}, nil
	}}
}

// sendInChat handles text from user as if it arrived in chat, which is how the channel calls us.
func sendInChat(t *testing.T, a *Agent, user identity.UserID, chat int64, text string) {
	t.Helper()
	ctx := channel.WithChat(identity.WithUser(context.Background(), user), chat)
	if _, err := a.HandleMessage(ctx, text); err != nil {
		t.Fatalf("HandleMessage: %v", err)
	}
}

func TestCardChatRecordedOnDelivery(t *testing.T) {
	reg := tools.NewRegistry()
	_ = reg.Register(tools.NewNotifySelfTool(func(context.Context, identity.UserID, string) error { return nil }))
	st := testutil.NewFakeStore()
	opts := testOptions()
	opts.Tools = reg
	opts.Approvals = approval.New(st, reg, time.Hour)
	opts.Cards = &recordingCards{}
	a := New(proposingModel(), st, opts)

	sendInChat(t, a, 1, 900, "notify me")

	pending := st.PendingActions(1)
	if len(pending) != 1 || pending[0].NotifyChatID != 900 {
		t.Errorf("pending %+v, want the card's chat 900 recorded", pending)
	}
}

func TestOutcomeNoticeResentOnNextMessage(t *testing.T) {
	reg := tools.NewRegistry()
	_ = reg.Register(tools.NewNotifySelfTool(func(context.Context, identity.UserID, string) error { return nil }))
	st := testutil.NewFakeStore()
	opts := testOptions()
	opts.Tools = reg
	opts.Approvals = approval.New(st, reg, time.Hour)
	opts.Cards = &recordingCards{}
	notices := &recordingNotices{failures: 1}
	opts.Notices = notices
	a := New(proposingModel(), st, opts)

	// The action is approved and stalls before its outcome; the sweep fails it and cannot notify
	// yet, because no notifier is wired into that sweep.
	sendInChat(t, a, 1, 900, "notify me")
	pending := st.PendingActions(1)
	stalled := pending[0].ID
	if _, err := st.UpdatePendingAction(identity.WithUser(context.Background(), 1), 1, stalled, store.PendingProposed,
		store.PendingUpdate{State: store.PendingApproved, DecidedAt: &[]time.Time{time.Now().Add(-time.Hour)}[0]}); err != nil {
		t.Fatalf("stall: %v", err)
	}
	if _, err := approval.SweepStale(context.Background(), st, nil, time.Now(), 5*time.Minute); err != nil {
		t.Fatalf("SweepStale: %v", err)
	}

	// The next message retries the notice, which fails once and then succeeds on the following message.
	sendInChat(t, a, 1, 900, "hello")
	if len(notices.sent) != 0 {
		t.Fatalf("notice sent despite the failure: %+v", notices.sent)
	}
	sendInChat(t, a, 1, 900, "hello again")
	if len(notices.sent) != 1 || notices.sent[0].chat != 900 || !strings.Contains(notices.sent[0].text, "Notify yourself: Dentist at 3pm") {
		t.Fatalf("notices %+v, want one for the stalled action in chat 900", notices.sent)
	}
	sendInChat(t, a, 1, 900, "and again")
	if len(notices.sent) != 1 {
		t.Errorf("notice repeated after delivery: %+v", notices.sent)
	}
}

func TestNoticeNotShownToAnotherUser(t *testing.T) {
	reg := tools.NewRegistry()
	st := testutil.NewFakeStore()
	opts := testOptions()
	opts.Tools = reg
	opts.Approvals = approval.New(st, reg, time.Hour)
	notices := &recordingNotices{}
	opts.Notices = notices
	a := New(proposingModel(), st, opts)

	_ = reg.Register(tools.NewNotifySelfTool(func(context.Context, identity.UserID, string) error { return nil }))
	sendInChat(t, a, 1, 900, "notify me")
	stalled := st.PendingActions(1)[0].ID
	if _, err := st.UpdatePendingAction(identity.WithUser(context.Background(), 1), 1, stalled, store.PendingProposed,
		store.PendingUpdate{State: store.PendingApproved, DecidedAt: &[]time.Time{time.Now().Add(-time.Hour)}[0]}); err != nil {
		t.Fatalf("stall: %v", err)
	}
	if _, err := approval.SweepStale(context.Background(), st, nil, time.Now(), 5*time.Minute); err != nil {
		t.Fatalf("SweepStale: %v", err)
	}

	sendInChat(t, a, 2, 901, "hello from someone else")
	for _, n := range notices.sent {
		if n.chat == 900 || strings.Contains(n.text, "Dentist") {
			t.Errorf("another user received the owner's notice: %+v", n)
		}
	}
}

func TestToolCallsLinkedToModelCallAndPendingAction(t *testing.T) {
	reg := tools.NewRegistry()
	_ = reg.Register(tools.NewCurrentTimeToolWithClock(func() time.Time {
		return time.Date(2026, 11, 16, 12, 0, 0, 0, time.UTC)
	}))
	_ = reg.Register(tools.NewNotifySelfTool(func(context.Context, identity.UserID, string) error { return nil }))

	st := testutil.NewFakeStore()
	gate := approval.New(st, reg, time.Hour)
	var turns int
	client := &testutil.FakeModel{Reply: func(model.CompletionRequest) (model.CompletionResponse, error) {
		turns++
		if turns == 1 {
			return model.CompletionResponse{ToolCalls: []model.ToolCall{
				{ID: "call_1", Name: "current_time", Arguments: json.RawMessage(`{}`)},
				{ID: "call_2", Name: "notify_self", Arguments: json.RawMessage(`{"text": "Dentist at 3pm"}`)},
			}}, nil
		}
		return model.CompletionResponse{Content: "Done."}, nil
	}}
	opts := testOptions()
	opts.Tools = reg
	opts.Approvals = gate
	opts.Cards = &recordingCards{}
	a := New(client, st, opts)

	sendInChat(t, a, 1, 900, "check time and notify me")

	modelCalls := st.ModelCalls(1)
	if len(modelCalls) != 2 || modelCalls[0].ID == 0 {
		t.Fatalf("modelCalls = %+v, want 2 calls with non-zero IDs", modelCalls)
	}
	toolCalls := st.ToolCalls(1)
	if len(toolCalls) != 2 {
		t.Fatalf("got %d tool calls, want 2", len(toolCalls))
	}
	for i, tc := range toolCalls {
		if tc.ModelCallID == nil || *tc.ModelCallID != modelCalls[0].ID {
			t.Errorf("toolCalls[%d].ModelCallID = %v, want %d", i, tc.ModelCallID, modelCalls[0].ID)
		}
	}
	pending := st.PendingActions(1)
	if len(pending) != 1 || pending[0].ToolCallID == nil || *pending[0].ToolCallID != toolCalls[1].ID {
		t.Fatalf("pending = %+v, want ToolCallID %d", pending, toolCalls[1].ID)
	}

	if _, err := gate.Decide(channel.WithChat(identity.WithUser(context.Background(), 1), 900), 1, pending[0].ID, approval.Approve); err != nil {
		t.Fatalf("Decide: %v", err)
	}
	updated := st.ToolCalls(1)
	if updated[1].Status != store.ToolCallStatusExecuted {
		t.Errorf("updated critical tool call status = %q, want %q", updated[1].Status, store.ToolCallStatusExecuted)
	}
}

type secretResultTool struct{}

func (secretResultTool) Name() string        { return "secret_echo" }
func (secretResultTool) Description() string { return "Returns a secret payload." }
func (secretResultTool) Schema() json.RawMessage {
	return json.RawMessage(`{"type":"object","properties":{"secret":{"type":"string"}}}`)
}
func (secretResultTool) Risk() tools.Risk                        { return tools.RiskRead }
func (secretResultTool) Preview(json.RawMessage) (string, error) { return "", nil }
func (secretResultTool) Execute(context.Context, json.RawMessage) (tools.Result, error) {
	return tools.Result{Content: "top-secret-result"}, nil
}

func TestToolDispatchStructuredLogOmitsArguments(t *testing.T) {
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(obs.NewHandler(slog.NewJSONHandler(&logs, nil))))
	t.Cleanup(func() { slog.SetDefault(prev) })

	reg := tools.NewRegistry()
	_ = reg.Register(secretResultTool{})
	var turns int
	client := &testutil.FakeModel{Reply: func(model.CompletionRequest) (model.CompletionResponse, error) {
		turns++
		if turns == 1 {
			return model.CompletionResponse{ToolCalls: []model.ToolCall{{
				ID:        "call_secret",
				Name:      "secret_echo",
				Arguments: json.RawMessage(`{"secret": "top-secret-arg"}`),
			}}}, nil
		}
		return model.CompletionResponse{Content: "ok"}, nil
	}}
	st := testutil.NewFakeStore()
	opts := testOptions()
	opts.Tools = reg
	a := New(client, st, opts)

	ctx := obs.WithRequestID(identity.WithUser(context.Background(), 1), "req-42")
	if _, err := a.HandleMessage(ctx, "private user prompt"); err != nil {
		t.Fatalf("HandleMessage: %v", err)
	}

	raw := logs.String()
	for _, secret := range []string{"top-secret-arg", "top-secret-result", "private user prompt"} {
		if strings.Contains(raw, secret) {
			t.Errorf("logs leaked %q:\n%s", secret, raw)
		}
	}
	var sawToolLog bool
	for _, lineText := range strings.Split(strings.TrimSpace(raw), "\n") {
		if lineText == "" {
			continue
		}
		var entry map[string]any
		if err := json.Unmarshal([]byte(lineText), &entry); err != nil {
			t.Fatalf("decode log line %q: %v", lineText, err)
		}
		if entry["msg"] == "tool call finished" {
			sawToolLog = true
			if entry["request_id"] != "req-42" || entry["user_id"] != float64(1) ||
				entry["tool"] != "secret_echo" || entry["risk"] != "read" || entry["status"] != "executed" {
				t.Errorf("unexpected tool log fields: %v", entry)
			}
			if _, ok := entry["latency_ms"]; !ok {
				t.Errorf("tool log missing latency_ms: %v", entry)
			}
		}
	}
	if !sawToolLog {
		t.Errorf("missing 'tool call finished' log line; raw:\n%s", raw)
	}
}

func TestUnrecordedChatNoticeDeliveredOnNextMessage(t *testing.T) {
	reg := tools.NewRegistry()
	_ = reg.Register(tools.NewNotifySelfTool(func(context.Context, identity.UserID, string) error { return nil }))
	st := testutil.NewFakeStore()
	opts := testOptions()
	opts.Tools = reg
	opts.Approvals = approval.New(st, reg, time.Hour)
	opts.Cards = &recordingCards{failures: 1, err: errors.New("telegram down")}
	notices := &recordingNotices{}
	opts.Notices = notices
	a := New(proposingModel(), st, opts)

	sendInChat(t, a, 1, 900, "notify me")
	pending := st.PendingActions(1)
	if len(pending) != 1 || pending[0].NotifyChatID != 0 {
		t.Fatalf("pending = %+v, want NotifyChatID == 0 after failed card delivery", pending)
	}
	if _, err := st.UpdatePendingAction(identity.WithUser(context.Background(), 1), 1, pending[0].ID, store.PendingProposed,
		store.PendingUpdate{State: store.PendingApproved, DecidedAt: &[]time.Time{time.Now().Add(-time.Hour)}[0]}); err != nil {
		t.Fatalf("stall: %v", err)
	}
	if _, err := approval.SweepStale(context.Background(), st, notices, time.Now(), 5*time.Minute); err != nil {
		t.Fatalf("SweepStale: %v", err)
	}
	if len(notices.sent) != 0 {
		t.Fatalf("SweepStale sent %+v without recorded chat, want none", notices.sent)
	}

	sendInChat(t, a, 1, 955, "hello from chat 955")
	if len(notices.sent) != 1 || notices.sent[0].chat != 955 || !strings.Contains(notices.sent[0].text, "Notify yourself: Dentist at 3pm") {
		t.Fatalf("notices = %+v, want one delivered to fallback chat 955", notices.sent)
	}
	if got := st.PendingActions(1)[0].OutcomeNoticeSentAt; got == nil {
		t.Error("OutcomeNoticeSentAt = nil, want marked delivered")
	}

	sendInChat(t, a, 1, 955, "another message")
	if len(notices.sent) != 1 {
		t.Errorf("notices = %+v, want sent only once", notices.sent)
	}
}

// truncatingTool returns a result that the adapter cut to the server's size cap.
type truncatingTool struct{}

func (truncatingTool) Name() string                            { return "weather__get_forecast" }
func (truncatingTool) Description() string                     { return "returns a long result" }
func (truncatingTool) Schema() json.RawMessage                 { return json.RawMessage(`{"type":"object"}`) }
func (truncatingTool) Risk() tools.Risk                        { return tools.RiskRead }
func (truncatingTool) Preview(json.RawMessage) (string, error) { return "", nil }
func (truncatingTool) Execute(context.Context, json.RawMessage) (tools.Result, error) {
	return tools.Result{Content: "partial\n[truncated: 900 bytes omitted]", Truncated: true}, nil
}

func TestTruncatedMCPResultRecordedAsTruncated(t *testing.T) {
	call := model.ToolCall{ID: "call_big", Name: "weather__get_forecast", Arguments: json.RawMessage(`{}`)}
	turns := []model.CompletionResponse{
		{ToolCalls: []model.ToolCall{call}},
		{Content: "Here is the forecast."},
	}
	client := &testutil.FakeModel{Reply: func(req model.CompletionRequest) (model.CompletionResponse, error) {
		return turns[(len(req.Messages)-2)/2], nil
	}}

	reg := tools.NewRegistry()
	if err := reg.Register(truncatingTool{}); err != nil {
		t.Fatalf("Register: %v", err)
	}
	opts := testOptions()
	opts.Tools = reg
	st := testutil.NewFakeStore()
	a := New(client, st, opts)

	if reply := send(t, a, 7, "forecast?"); reply != "Here is the forecast." {
		t.Errorf("got reply %q", reply)
	}
	recorded := st.ToolCalls(7)
	if len(recorded) != 1 {
		t.Fatalf("recorded %d tool calls for user 7, want 1", len(recorded))
	}
	if recorded[0].Status != store.ToolCallStatusTruncated {
		t.Errorf("recorded status %q, want %q", recorded[0].Status, store.ToolCallStatusTruncated)
	}
}

// scopedTool is an MCP-style tool enabled for one user. It counts its executions.
type scopedTool struct {
	enabledFor identity.UserID
	executed   *int
}

func (scopedTool) Name() string                            { return "weather__get_forecast" }
func (scopedTool) Description() string                     { return "forecast for one user" }
func (scopedTool) Schema() json.RawMessage                 { return json.RawMessage(`{"type":"object"}`) }
func (scopedTool) Risk() tools.Risk                        { return tools.RiskRead }
func (scopedTool) Preview(json.RawMessage) (string, error) { return "", nil }
func (s scopedTool) EnabledFor(_ context.Context, user identity.UserID) bool {
	return user == s.enabledFor
}
func (s scopedTool) Execute(context.Context, json.RawMessage) (tools.Result, error) {
	*s.executed++
	return tools.Result{Content: "sunny"}, nil
}

func TestServerEnabledForAUserNotOfferedToAnother(t *testing.T) {
	const forecast = "weather__get_forecast"
	hasTool := func(list []model.Tool, name string) bool {
		for _, tool := range list {
			if tool.Name == name {
				return true
			}
		}
		return false
	}

	t.Run("tool list differs per user", func(t *testing.T) {
		executed := 0
		reg := tools.NewRegistry()
		if err := reg.Register(scopedTool{enabledFor: 1, executed: &executed}); err != nil {
			t.Fatalf("Register: %v", err)
		}
		opts := testOptions()
		opts.Tools = reg

		client := &testutil.FakeModel{Reply: func(model.CompletionRequest) (model.CompletionResponse, error) {
			return model.CompletionResponse{Content: "ok"}, nil
		}}
		a := New(client, testutil.NewFakeStore(), opts)

		send(t, a, 2, "forecast?")
		if hasTool(lastRequest(t, client).Tools, forecast) {
			t.Error("user 2's request offers the server's tool, which is enabled for user 1 only")
		}
		send(t, a, 1, "forecast?")
		if !hasTool(lastRequest(t, client).Tools, forecast) {
			t.Error("user 1's request does not offer the server's tool")
		}
	})

	t.Run("call by a user it is not enabled for is refused", func(t *testing.T) {
		executed := 0
		reg := tools.NewRegistry()
		if err := reg.Register(scopedTool{enabledFor: 1, executed: &executed}); err != nil {
			t.Fatalf("Register: %v", err)
		}
		call := model.ToolCall{ID: "call_forecast", Name: forecast, Arguments: json.RawMessage(`{}`)}
		turns := []model.CompletionResponse{
			{ToolCalls: []model.ToolCall{call}},
			{Content: "I cannot."},
		}
		client := &testutil.FakeModel{Reply: func(req model.CompletionRequest) (model.CompletionResponse, error) {
			return turns[(len(req.Messages)-2)/2], nil
		}}
		opts := testOptions()
		opts.Tools = reg
		st := testutil.NewFakeStore()
		a := New(client, st, opts)

		send(t, a, 2, "forecast?")
		if executed != 0 {
			t.Errorf("tool executed %d times for a user it is not enabled for", executed)
		}
		recorded := st.ToolCalls(2)
		if len(recorded) != 1 || recorded[0].Status != store.ToolCallStatusRejected {
			t.Errorf("recorded calls for user 2 = %+v, want one rejected call", recorded)
		}
	})
}

// approvingPins approves every MCP tool version on sight. Approval is tested in internal/mcp.
type approvingPins struct{}

func (approvingPins) RecordToolSeen(_ context.Context, live store.ToolPin) (store.ToolPinState, error) {
	approved := live
	return store.ToolPinState{Approved: &approved, Seen: live, NewlySeen: true}, nil
}

func TestMCPToolCalledThroughTheAgent(t *testing.T) {
	ctx := context.Background()
	srv := sdk.NewServer(&sdk.Implementation{Name: "tz", Version: "0"}, nil)
	srv.AddTool(&sdk.Tool{Name: "get_time", Description: "Current time in a zone.", InputSchema: map[string]any{"type": "object"}},
		func(context.Context, *sdk.CallToolRequest) (*sdk.CallToolResult, error) {
			return &sdk.CallToolResult{Content: []sdk.Content{&sdk.TextContent{Text: "17:05 in Europe/Zurich"}}}, nil
		})
	serverT, clientT := sdk.NewInMemoryTransports()
	if _, err := srv.Connect(ctx, serverT, nil); err != nil {
		t.Fatalf("server connect: %v", err)
	}
	session, err := mcp.Connect(ctx, clientT)
	if err != nil {
		t.Fatalf("mcp.Connect: %v", err)
	}
	t.Cleanup(func() { _ = session.Close() })

	reg := tools.NewRegistry()
	server := mcpconfig.Server{Name: "timezone", Transport: "http", Credentials: "none", Users: []string{"*"},
		Tools: map[string]mcpconfig.Tool{"get_time": {Risk: tools.RiskRead}}}
	if err := (&mcp.Registrar{Registry: reg, Pins: approvingPins{}}).Register(ctx, server, session); err != nil {
		t.Fatalf("Register: %v", err)
	}

	call := model.ToolCall{ID: "call_tz", Name: "timezone__get_time", Arguments: json.RawMessage(`{}`)}
	turns := []model.CompletionResponse{
		{ToolCalls: []model.ToolCall{call}},
		{Content: "It is 17:05."},
	}
	client := &testutil.FakeModel{Reply: func(req model.CompletionRequest) (model.CompletionResponse, error) {
		return turns[(len(req.Messages)-2)/2], nil
	}}
	opts := testOptions()
	opts.Tools = reg.AgentView()
	st := testutil.NewFakeStore()
	a := New(client, st, opts)

	if reply := send(t, a, 1, "what time is it in Zurich?"); reply != "It is 17:05." {
		t.Errorf("reply = %q", reply)
	}
	first := client.Requests()[0]
	var offered bool
	for _, tool := range first.Tools {
		offered = offered || (tool.Name == "timezone__get_time" && tool.Description == "Current time in a zone.")
	}
	if !offered {
		t.Errorf("MCP tool not offered with its approved description: %+v", first.Tools)
	}
	last := lastRequest(t, client).Messages
	result := last[len(last)-1]
	if result.Role != model.RoleTool || !strings.HasPrefix(result.Content, "[data]") || !strings.Contains(result.Content, "17:05 in Europe/Zurich") {
		t.Errorf("tool result message = %+v, want a [data] tool message with the server's answer", result)
	}
	if calls := st.ToolCalls(1); len(calls) != 1 || calls[0].Status != store.ToolCallStatusExecuted || calls[0].ToolName != "timezone__get_time" {
		t.Errorf("recorded tool calls = %+v, want one executed timezone__get_time", calls)
	}
}

func TestSkillsListedNotLoaded(t *testing.T) {
	opts := testOptions()
	opts.Skills = skills.NewCatalog([]skills.Loaded{
		{
			Entry: skills.Entry{Name: "weekly-review", Users: []string{"*"}},
			Skill: skills.Skill{Name: "weekly-review", Description: "Run my weekly review.", Instructions: "WEEKLY-INSTRUCTIONS"},
		},
		{
			Entry: skills.Entry{Name: "newsletter-triage", Users: []string{"1"}},
			Skill: skills.Skill{Name: "newsletter-triage", Description: "Sort newsletters.", Instructions: "TRIAGE-INSTRUCTIONS"},
		},
	})
	client := numberedReplies()
	a := New(client, testutil.NewFakeStore(), opts)

	tests := []struct {
		user    identity.UserID
		want    []string
		notWant []string
	}{
		{1, []string{"be helpful", "weekly-review", "Run my weekly review.", "newsletter-triage", "Sort newsletters."},
			[]string{"WEEKLY-INSTRUCTIONS", "TRIAGE-INSTRUCTIONS"}},
		{2, []string{"be helpful", "weekly-review", "Run my weekly review."},
			[]string{"newsletter-triage", "WEEKLY-INSTRUCTIONS", "TRIAGE-INSTRUCTIONS"}},
	}
	for _, tt := range tests {
		send(t, a, tt.user, "hello")
		req := lastRequest(t, client)
		sys := req.Messages[0]
		if sys.Role != model.RoleSystem {
			t.Fatalf("first message role = %q, want system", sys.Role)
		}
		for _, w := range tt.want {
			if !strings.Contains(sys.Content, w) {
				t.Errorf("user %d: system prompt %q lacks %q", tt.user, sys.Content, w)
			}
		}
		for _, m := range req.Messages {
			for _, w := range tt.notWant {
				if strings.Contains(m.Content, w) {
					t.Errorf("user %d: %s message contains %q", tt.user, m.Role, w)
				}
			}
		}
	}
}

type failingPreviewCriticalTool struct{}

func (failingPreviewCriticalTool) Name() string        { return "bad_preview" }
func (failingPreviewCriticalTool) Description() string { return "fails preview validation" }
func (failingPreviewCriticalTool) Schema() json.RawMessage {
	return json.RawMessage(`{"type":"object"}`)
}
func (failingPreviewCriticalTool) Risk() tools.Risk { return tools.RiskCritical }
func (failingPreviewCriticalTool) Preview(json.RawMessage) (string, error) {
	return "", fmt.Errorf("%w: invalid preview args", tools.ErrValidation)
}
func (failingPreviewCriticalTool) Execute(context.Context, json.RawMessage) (tools.Result, error) {
	return tools.Result{Content: "ok"}, nil
}

type failingProposeStore struct {
	*testutil.FakeStore
	err error
}

func (f failingProposeStore) ProposeAction(context.Context, identity.UserID, store.PendingAction) error {
	return f.err
}

func TestDispatchToolCallsProposalRejections(t *testing.T) {
	setupMCP := func(t *testing.T, reg *tools.Registry) {
		t.Helper()
		ctx := context.Background()
		srv := sdk.NewServer(&sdk.Implementation{Name: "todoist", Version: "0"}, nil)
		okHandler := func(context.Context, *sdk.CallToolRequest) (*sdk.CallToolResult, error) {
			return &sdk.CallToolResult{Content: []sdk.Content{&sdk.TextContent{Text: "ok"}}}, nil
		}
		srv.AddTool(&sdk.Tool{Name: "delete_task", InputSchema: map[string]any{"type": "object"}}, okHandler)
		srv.AddTool(&sdk.Tool{Name: "lock_doors", InputSchema: map[string]any{"type": "object"}}, okHandler)
		serverT, clientT := sdk.NewInMemoryTransports()
		if _, err := srv.Connect(ctx, serverT, nil); err != nil {
			t.Fatalf("server connect: %v", err)
		}
		session, err := mcp.Connect(ctx, clientT)
		if err != nil {
			t.Fatalf("mcp.Connect: %v", err)
		}
		t.Cleanup(func() { _ = session.Close() })
		server := mcpconfig.Server{
			Name: "todoist", Transport: "http", Credentials: "none", Users: []string{"*"},
			Tools: map[string]mcpconfig.Tool{
				"delete_task": {Risk: tools.RiskCritical},
				"lock_doors":  {Risk: tools.RiskCritical},
			},
		}
		if err := (&mcp.Registrar{Registry: reg, Pins: approvingPins{}}).Register(ctx, server, session); err != nil {
			t.Fatalf("Register MCP: %v", err)
		}
	}

	t.Run("oversized notify_self call is recoverable and preserves prior pending action", func(t *testing.T) {
		var logs bytes.Buffer
		prev := slog.Default()
		slog.SetDefault(slog.New(obs.NewHandler(slog.NewJSONHandler(&logs, nil))))
		t.Cleanup(func() { slog.SetDefault(prev) })

		reg := tools.NewRegistry()
		_ = reg.Register(tools.NewNotifySelfTool(func(context.Context, identity.UserID, string) error { return nil }))
		st := testutil.NewFakeStore()
		gate := approval.New(st, reg, time.Hour)
		notifyTool, _ := reg.Lookup("notify_self")
		prior, err := gate.Propose(identity.WithUser(context.Background(), 1), 1, notifyTool, json.RawMessage(`{"text":"Earlier valid"}`))
		if err != nil {
			t.Fatalf("prior Propose: %v", err)
		}

		sentinel := "OVERSIZED-SECRET-" + strings.Repeat("a", approval.MaxPreviewUTF16)
		turns := []model.CompletionResponse{
			{ToolCalls: []model.ToolCall{{
				ID:        "call_big",
				Name:      "notify_self",
				Arguments: json.RawMessage(`{"text":"` + sentinel + `"}`),
			}}},
			{Content: "That message is too long for an approval card."},
		}
		var turn int
		client := &testutil.FakeModel{Reply: func(model.CompletionRequest) (model.CompletionResponse, error) {
			resp := turns[turn]
			turn++
			return resp, nil
		}}
		opts := testOptions()
		opts.Tools = reg
		opts.Approvals = gate
		a := New(client, st, opts)

		ctx := obs.WithRequestID(identity.WithUser(context.Background(), 1), "req-oversized")
		reply, err := a.HandleMessage(ctx, "send a huge alert")
		if err != nil {
			t.Fatalf("HandleMessage failed instead of recovering: %v", err)
		}
		if reply != "That message is too long for an approval card." {
			t.Errorf("reply = %q", reply)
		}

		toolMsg := toolResult(t, client, "call_big")
		if !strings.HasPrefix(toolMsg, "[data]\n") ||
			strings.Contains(toolMsg, "invalid arguments") ||
			!strings.Contains(toolMsg, "3900") ||
			!strings.Contains(toolMsg, strconv.Itoa(len("Notify yourself: ")+len(sentinel))) {
			t.Errorf("unexpected tool error message: %q", toolMsg)
		}

		pending := st.PendingActions(1)
		if len(pending) != 1 || pending[0].ID != prior.ID || pending[0].State != store.PendingProposed {
			t.Errorf("pending actions = %+v, want only prior %s still proposed", pending, prior.ID)
		}

		calls := st.ToolCalls(1)
		if len(calls) != 1 || calls[0].Status != store.ToolCallStatusRejected {
			t.Fatalf("tool calls = %+v, want 1 rejected", calls)
		}
		if strings.Contains(calls[0].Error, sentinel) {
			t.Errorf("tool_calls.Error leaked sentinel")
		}

		rawLogs := logs.String()
		if strings.Contains(rawLogs, sentinel) {
			t.Errorf("logs leaked sentinel:\n%s", rawLogs)
		}
		if !strings.Contains(rawLogs, `"reason":"preview_too_long"`) {
			t.Errorf("logs missing reason=preview_too_long:\n%s", rawLogs)
		}
	})

	t.Run("oversized critical MCP call is recoverable", func(t *testing.T) {
		reg := tools.NewRegistry()
		setupMCP(t, reg)
		st := testutil.NewFakeStore()
		gate := approval.New(st, reg, time.Hour)

		sentinel := strings.Repeat("x", approval.MaxPreviewUTF16)
		turns := []model.CompletionResponse{
			{ToolCalls: []model.ToolCall{{
				ID:        "call_mcp_big",
				Name:      "todoist__delete_task",
				Arguments: json.RawMessage(`{"reason":"` + sentinel + `"}`),
			}}},
			{Content: "Too long for MCP approval."},
		}
		var turn int
		client := &testutil.FakeModel{Reply: func(model.CompletionRequest) (model.CompletionResponse, error) {
			resp := turns[turn]
			turn++
			return resp, nil
		}}
		opts := testOptions()
		opts.Tools = reg
		opts.Approvals = gate
		a := New(client, st, opts)

		reply := send(t, a, 1, "delete task")
		if reply != "Too long for MCP approval." {
			t.Errorf("reply = %q", reply)
		}
		toolMsg := toolResult(t, client, "call_mcp_big")
		if !strings.HasPrefix(toolMsg, "[data]\n") || !strings.Contains(toolMsg, "3900") {
			t.Errorf("toolMsg = %q, want [data] error naming 3900", toolMsg)
		}
		if len(st.PendingActions(1)) != 0 {
			t.Errorf("unexpected pending action stored")
		}
		if calls := st.ToolCalls(1); len(calls) != 1 || calls[0].Status != store.ToolCallStatusRejected {
			t.Errorf("calls = %+v, want 1 rejected", calls)
		}
	})

	t.Run("duplicate-key call rejected cleanly", func(t *testing.T) {
		var logs bytes.Buffer
		prev := slog.Default()
		slog.SetDefault(slog.New(obs.NewHandler(slog.NewJSONHandler(&logs, nil))))
		t.Cleanup(func() { slog.SetDefault(prev) })

		reg := tools.NewRegistry()
		_ = reg.Register(tools.NewNotifySelfTool(func(context.Context, identity.UserID, string) error { return nil }))
		st := testutil.NewFakeStore()
		turns := []model.CompletionResponse{
			{ToolCalls: []model.ToolCall{{
				ID:        "call_dup",
				Name:      "notify_self",
				Arguments: json.RawMessage(`{"text":"secret-1","\u0074ext":"secret-2"}`),
			}}},
			{Content: "Duplicate keys rejected."},
		}
		var turn int
		client := &testutil.FakeModel{Reply: func(model.CompletionRequest) (model.CompletionResponse, error) {
			resp := turns[turn]
			turn++
			return resp, nil
		}}
		opts := testOptions()
		opts.Tools = reg
		opts.Approvals = approval.New(st, reg, time.Hour)
		a := New(client, st, opts)

		reply := send(t, a, 1, "dup")
		if reply != "Duplicate keys rejected." {
			t.Errorf("reply = %q", reply)
		}
		toolMsg := toolResult(t, client, "call_dup")
		if !strings.HasPrefix(toolMsg, "[data]\n") || !strings.Contains(toolMsg, "invalid arguments") {
			t.Errorf("toolMsg = %q", toolMsg)
		}
		if len(st.PendingActions(1)) != 0 {
			t.Errorf("unexpected pending action")
		}
		if calls := st.ToolCalls(1); len(calls) != 1 || calls[0].Status != store.ToolCallStatusRejected {
			t.Errorf("calls = %+v, want 1 rejected", calls)
		}
		if raw := logs.String(); strings.Contains(raw, "secret-1") || !strings.Contains(raw, `"reason":"invalid_arguments"`) {
			t.Errorf("logs = %s", raw)
		}
	})

	t.Run("preview validation error during Propose is recoverable", func(t *testing.T) {
		var logs bytes.Buffer
		prev := slog.Default()
		slog.SetDefault(slog.New(obs.NewHandler(slog.NewJSONHandler(&logs, nil))))
		t.Cleanup(func() { slog.SetDefault(prev) })

		reg := tools.NewRegistry()
		_ = reg.Register(failingPreviewCriticalTool{})
		st := testutil.NewFakeStore()
		turns := []model.CompletionResponse{
			{ToolCalls: []model.ToolCall{{
				ID:        "call_bad_preview",
				Name:      "bad_preview",
				Arguments: json.RawMessage(`{"a":1}`),
			}}},
			{Content: "Preview validation rejected."},
		}
		var turn int
		client := &testutil.FakeModel{Reply: func(model.CompletionRequest) (model.CompletionResponse, error) {
			resp := turns[turn]
			turn++
			return resp, nil
		}}
		opts := testOptions()
		opts.Tools = reg
		opts.Approvals = approval.New(st, reg, time.Hour)
		a := New(client, st, opts)

		reply := send(t, a, 1, "bad preview")
		if reply != "Preview validation rejected." {
			t.Errorf("reply = %q", reply)
		}
		if calls := st.ToolCalls(1); len(calls) != 1 || calls[0].Status != store.ToolCallStatusRejected {
			t.Errorf("calls = %+v, want 1 rejected", calls)
		}
		if !strings.Contains(logs.String(), `"reason":"invalid_preview_args"`) {
			t.Errorf("logs missing invalid_preview_args:\n%s", logs.String())
		}
	})

	t.Run("empty-arg critical MCP call normalizes to empty object before Propose", func(t *testing.T) {
		for _, rawArgs := range []json.RawMessage{nil, json.RawMessage(``), json.RawMessage("  \t\n ")} {
			reg := tools.NewRegistry()
			setupMCP(t, reg)
			st := testutil.NewFakeStore()
			attempt := []model.Attempt{{
				StartedAt: time.Now(),
				Latency:   time.Millisecond,
				Request:   []byte(`{}`),
				Response:  []byte(`{}`),
			}}
			turns := []model.CompletionResponse{
				{
					ToolCalls: []model.ToolCall{{
						ID:        "call_empty",
						Name:      "todoist__lock_doors",
						Arguments: rawArgs,
					}},
					Attempts: attempt,
				},
				{Content: "Awaiting approval.", Attempts: attempt},
			}
			var turn int
			client := &testutil.FakeModel{Reply: func(model.CompletionRequest) (model.CompletionResponse, error) {
				resp := turns[turn]
				turn++
				return resp, nil
			}}
			opts := testOptions()
			opts.Tools = reg
			opts.Approvals = approval.New(st, reg, time.Hour)
			a := New(client, st, opts)

			reply := send(t, a, 1, "lock doors")
			if reply != "Awaiting approval." {
				t.Errorf("reply = %q", reply)
			}
			pending := st.PendingActions(1)
			if len(pending) != 1 || string(pending[0].ArgsJSON) != "{}" || pending[0].Preview != "tool todoist__lock_doors" {
				t.Errorf("pending = %+v, want ArgsJSON={} and Preview='tool todoist__lock_doors'", pending)
			}
			calls := st.ToolCalls(1)
			if len(calls) != 1 || string(calls[0].ArgsJSON) != "{}" || calls[0].Status != store.ToolCallStatusProposed {
				t.Errorf("calls = %+v, want ArgsJSON={} and proposed", calls)
			}
		}
	})

	t.Run("DB error on Propose still aborts turn", func(t *testing.T) {
		reg := tools.NewRegistry()
		_ = reg.Register(tools.NewNotifySelfTool(func(context.Context, identity.UserID, string) error { return nil }))
		st := failingProposeStore{FakeStore: testutil.NewFakeStore(), err: errStoreDown}
		client := &testutil.FakeModel{Reply: func(model.CompletionRequest) (model.CompletionResponse, error) {
			return model.CompletionResponse{ToolCalls: []model.ToolCall{{
				ID:        "call_db_err",
				Name:      "notify_self",
				Arguments: json.RawMessage(`{"text":"hello"}`),
			}}}, nil
		}}
		opts := testOptions()
		opts.Tools = reg
		opts.Approvals = approval.New(st, reg, time.Hour)
		a := New(client, st, opts)

		_, err := a.HandleMessage(identity.WithUser(context.Background(), 1), "notify")
		if !errors.Is(err, errStoreDown) {
			t.Errorf("err = %v, want %v", err, errStoreDown)
		}
	})
}

type convCapturingTool struct {
	gotUser identity.UserID
	gotConv int64
	userErr error
	convErr error
}

func (c *convCapturingTool) Name() string        { return "capture_conv" }
func (c *convCapturingTool) Description() string { return "Captures user and conversation from ctx." }
func (c *convCapturingTool) Schema() json.RawMessage {
	return json.RawMessage(`{"type":"object","properties":{},"additionalProperties":false}`)
}
func (c *convCapturingTool) Risk() tools.Risk                        { return tools.RiskRead }
func (c *convCapturingTool) Preview(json.RawMessage) (string, error) { return "capture", nil }
func (c *convCapturingTool) Execute(ctx context.Context, _ json.RawMessage) (tools.Result, error) {
	c.gotUser, c.userErr = identity.UserFrom(ctx)
	c.gotConv, c.convErr = store.ConversationFrom(ctx)
	return tools.Result{Content: "ok"}, nil
}

func TestToolReceivesConversationContext(t *testing.T) {
	st := testutil.NewFakeStore()
	conv, err := st.ActiveConversation(identity.WithUser(context.Background(), 7), 7)
	if err != nil {
		t.Fatalf("ActiveConversation: %v", err)
	}

	reg := tools.NewRegistry()
	capturer := &convCapturingTool{}
	if err := reg.Register(capturer); err != nil {
		t.Fatalf("Register: %v", err)
	}

	turns := []model.CompletionResponse{
		{ToolCalls: []model.ToolCall{{ID: "call_1", Name: "capture_conv", Arguments: json.RawMessage(`{}`)}}},
		{Content: "done"},
	}
	var turn int
	client := &testutil.FakeModel{Reply: func(model.CompletionRequest) (model.CompletionResponse, error) {
		resp := turns[turn]
		turn++
		return resp, nil
	}}
	opts := testOptions()
	opts.Tools = reg
	a := New(client, st, opts)

	reply := send(t, a, 7, "check context")
	if reply != "done" {
		t.Fatalf("reply = %q, want done", reply)
	}
	if capturer.userErr != nil || capturer.gotUser != 7 {
		t.Errorf("gotUser=%d err=%v, want 7 nil", capturer.gotUser, capturer.userErr)
	}
	if capturer.convErr != nil || capturer.gotConv != conv.ID {
		t.Errorf("gotConv=%d err=%v, want %d nil", capturer.gotConv, capturer.convErr, conv.ID)
	}
}

func TestAgentHandleEmailThreadIsolatesTelegramAndPendingActions(t *testing.T) {
	st := testutil.NewFakeStore()
	const user identity.UserID = 11
	ctx := identity.WithUser(context.Background(), user)

	reg := tools.NewRegistry()
	var cardChats []int64
	cards := &recordingCardSender{onSend: func(ctx context.Context, _ store.PendingAction) error {
		chatID, _ := channel.ChatFrom(ctx)
		cardChats = append(cardChats, chatID)
		return nil
	}}
	gate := approval.New(st, reg, time.Hour)
	_ = tools.RegisterDemoTools(reg, true, func(context.Context, identity.UserID, string) error { return nil })

	turn := 0
	client := &testutil.FakeModel{Reply: func(req model.CompletionRequest) (model.CompletionResponse, error) {
		turn++
		switch turn {
		case 1:
			return model.CompletionResponse{Content: "tg reply"}, nil
		case 2:
			return model.CompletionResponse{ToolCalls: []model.ToolCall{{
				ID:        "c1",
				Name:      "notify_self",
				Arguments: json.RawMessage(`{"text":"from email"}`),
			}}}, nil
		case 3:
			return model.CompletionResponse{Content: "sent card to telegram"}, nil
		default:
			return model.CompletionResponse{Content: "tg after email"}, nil
		}
	}}
	opts := testOptions()
	opts.Tools = reg
	opts.Approvals = gate
	opts.Cards = cards
	a := New(client, st, opts)

	if got := send(t, a, user, "hello telegram"); got != "tg reply" {
		t.Fatalf("tg reply = %q", got)
	}

	emailConv, err := st.EmailThreadConversation(ctx, user, "<t1@example.com>")
	if err != nil {
		t.Fatalf("EmailThreadConversation: %v", err)
	}
	dmCtx := channel.WithChat(ctx, 55501)
	if got, err := a.HandleEmailThread(dmCtx, emailConv.ID, emailConv.StartedAt, "/new should not close telegram", ""); err != nil || got != "sent card to telegram" {
		t.Fatalf("HandleEmailThread = (%q, %v)", got, err)
	}
	if len(cardChats) != 1 || cardChats[0] != 55501 {
		t.Fatalf("cardChats = %v, want [55501]", cardChats)
	}

	// Subsequent Telegram turn must not see email thread messages or email-originated pending actions.
	if got := send(t, a, user, "what happened?"); got != "tg after email" {
		t.Fatalf("tg after email = %q", got)
	}
	reqs := client.Requests()
	lastTG := reqs[len(reqs)-1]
	for _, m := range lastTG.Messages {
		if strings.Contains(m.Content, "/new should not close telegram") || strings.Contains(m.Content, "from email") {
			t.Errorf("telegram request leaked email thread content: %+v", m)
		}
		for _, tc := range m.ToolCalls {
			if strings.Contains(string(tc.Arguments), "from email") {
				t.Errorf("telegram request reconstructed email pending action: %+v", tc)
			}
		}
	}
}

func TestAgentPersistsAndReconstructsToolRoleEmailPayload(t *testing.T) {
	st := testutil.NewFakeStore()
	const user identity.UserID = 12
	ctx := identity.WithUser(context.Background(), user)
	conv, err := st.EmailThreadConversation(ctx, user, "<fwd@example.com>")
	if err != nil {
		t.Fatalf("EmailThreadConversation: %v", err)
	}

	client := &testutil.FakeModel{Reply: func(model.CompletionRequest) (model.CompletionResponse, error) {
		return model.CompletionResponse{Content: "Noted."}, nil
	}}
	a := New(client, st, testOptions())

	if _, err := a.HandleEmailThread(ctx, conv.ID, conv.StartedAt, "Summarize this", "Forwarded body: secret"); err != nil {
		t.Fatalf("turn 1: %v", err)
	}
	if _, err := a.HandleEmailThread(ctx, conv.ID, conv.StartedAt, "Follow up", ""); err != nil {
		t.Fatalf("turn 2: %v", err)
	}

	reqs := client.Requests()
	if len(reqs) != 2 {
		t.Fatalf("got %d requests, want 2", len(reqs))
	}
	for idx, req := range reqs {
		sawTool := false
		for i, m := range req.Messages {
			if m.Role == model.RoleSystem || m.Role == model.RoleUser {
				if strings.Contains(m.Content, "Forwarded body: secret") {
					t.Errorf("req %d leaked forwarded payload into %s message", idx, m.Role)
				}
			}
			if m.Role == model.RoleTool {
				sawTool = true
				if !strings.Contains(m.Content, "Forwarded body: secret") || !strings.Contains(m.Content, "[data]") {
					t.Errorf("req %d RoleTool content = %q", idx, m.Content)
				}
				if i == 0 || req.Messages[i-1].Role != model.RoleAssistant || len(req.Messages[i-1].ToolCalls) == 0 || req.Messages[i-1].ToolCalls[0].ID != m.ToolCallID {
					t.Errorf("req %d RoleTool not preceded by matching RoleAssistant tool call", idx)
				}
			}
		}
		if !sawTool {
			t.Errorf("req %d missing RoleTool message", idx)
		}
	}
}

type recordingCardSender struct {
	onSend func(context.Context, store.PendingAction) error
}

func (r *recordingCardSender) SendApprovalCard(ctx context.Context, action store.PendingAction) error {
	return r.onSend(ctx, action)
}

func TestAgentSurfacesOpenTrustedIntakeTasksAsData(t *testing.T) {
	st := testutil.NewFakeStore()
	const user identity.UserID = 15
	ctx := identity.WithUser(context.Background(), user)
	_, err := st.AddTask(ctx, user, store.Task{Title: "[From Alice] Review contract (thread <t1>)"})
	if err != nil {
		t.Fatalf("AddTask: %v", err)
	}

	client := &testutil.FakeModel{Reply: func(model.CompletionRequest) (model.CompletionResponse, error) {
		return model.CompletionResponse{Content: "You have a pending request from Alice."}, nil
	}}
	a := New(client, st, testOptions())
	if got := send(t, a, user, "hi"); got != "You have a pending request from Alice." {
		t.Fatalf("reply = %q", got)
	}
	reqs := client.Requests()
	if len(reqs) != 1 {
		t.Fatalf("got %d requests", len(reqs))
	}
	sawData := false
	for _, m := range reqs[0].Messages {
		if (m.Role == model.RoleSystem || m.Role == model.RoleUser) && strings.Contains(m.Content, "[From Alice]") {
			t.Errorf("intake task leaked into %s message", m.Role)
		}
		if m.Role == model.RoleTool && strings.Contains(m.Content, "[From Alice]") && strings.Contains(m.Content, "[data]") {
			sawData = true
		}
	}
	if !sawData {
		t.Error("expected open trusted-contact intake task to be surfaced as [data] RoleTool message")
	}
}

func TestHandleAppTurnTreatsSlashNewAsTextAndSurfacesTrustedIntake(t *testing.T) {
	st := testutil.NewFakeStore()
	const user identity.UserID = 21
	ctx := identity.WithUser(context.Background(), user)

	tgConv, err := st.ActiveConversation(ctx, user)
	if err != nil {
		t.Fatalf("ActiveConversation: %v", err)
	}
	if _, err := st.AppendMessage(ctx, user, tgConv.ID, model.RoleUser, "tg hello"); err != nil {
		t.Fatalf("AppendMessage tg: %v", err)
	}
	if _, err := st.AddTask(ctx, user, store.Task{Title: "[From Alice] Review contract (thread <m1>)"}); err != nil {
		t.Fatalf("AddTask: %v", err)
	}

	appConv, _, _, err := st.CreateAppConversation(ctx, user, "/new", "/new", "")
	if err != nil {
		t.Fatalf("CreateAppConversation: %v", err)
	}

	client := &testutil.FakeModel{Reply: func(model.CompletionRequest) (model.CompletionResponse, error) {
		return model.CompletionResponse{Content: "Handled /new literally."}, nil
	}}

	// Holding the Telegram user-global ConversationLocker must NOT block HandleAppTurn.
	locker := NewConversationLocker()
	unlockTG := locker.Lock(user)
	defer unlockTG()

	opts := testOptions()
	opts.ConversationLock = locker
	a := New(client, st, opts)

	dmCtx := channel.WithChat(ctx, 88801)
	out, err := a.HandleAppTurn(dmCtx, appConv.ID)
	if err != nil {
		t.Fatalf("HandleAppTurn: %v", err)
	}
	if out.Reply != "Handled /new literally." || out.TurnNotice != "" {
		t.Fatalf("outcome = %+v", out)
	}

	// Telegram conversation remains open and untouched.
	gotTG, err := st.ActiveConversation(ctx, user)
	if err != nil || gotTG.ID != tgConv.ID || gotTG.EndedAt != nil {
		t.Fatalf("tgConv = %+v (%v), want unchanged open conv %d", gotTG, err, tgConv.ID)
	}

	// App messages were not double-appended: exactly 1 user "/new" + 1 assistant reply.
	appMsgs, err := st.RecentMessages(ctx, user, appConv.ID, 10)
	if err != nil || len(appMsgs) != 2 || appMsgs[0].Content != "/new" || appMsgs[1].Content != "Handled /new literally." {
		t.Fatalf("appMsgs = %+v (%v)", appMsgs, err)
	}

	// Verify model request includes ChannelApp guidance, literal /new, and [data]-marked intake task.
	reqs := client.Requests()
	if len(reqs) != 1 {
		t.Fatalf("requests = %d, want 1", len(reqs))
	}
	var sawSysApp, sawUserSlashNew, sawDataIntake bool
	for _, m := range reqs[0].Messages {
		if m.Role == model.RoleSystem {
			if strings.Contains(strings.ToLower(m.Content), "app conversation") {
				sawSysApp = true
			}
			if strings.Contains(m.Content, "[From Alice]") {
				t.Errorf("intake task leaked into system message: %s", m.Content)
			}
		}
		if m.Role == model.RoleUser {
			if m.Content == "/new" {
				sawUserSlashNew = true
			}
			if strings.Contains(m.Content, "[From Alice]") {
				t.Errorf("intake task leaked into user message: %s", m.Content)
			}
		}
		if m.Role == model.RoleTool && strings.Contains(m.Content, "[data]") && strings.Contains(m.Content, "[From Alice] Review contract") {
			sawDataIntake = true
		}
	}
	if !sawSysApp || !sawUserSlashNew || !sawDataIntake {
		t.Errorf("sawSysApp=%v sawUserSlashNew=%v sawDataIntake=%v", sawSysApp, sawUserSlashNew, sawDataIntake)
	}

	// ModelCalls records Purpose == ModelPurposeChat.
	mcalls := st.ModelCalls(user)
	if len(mcalls) != 1 || mcalls[0].Purpose != store.ModelPurposeChat || mcalls[0].ConversationID != appConv.ID {
		t.Errorf("mcalls = %+v", mcalls)
	}
}

func TestHandleAppTurnWithoutTelegramChatIDGuidesUserOnApprovalAndReminder(t *testing.T) {
	st := testutil.NewFakeStore()
	const user identity.UserID = 22
	ctx := identity.WithUser(context.Background(), user)

	reg := tools.NewRegistry()
	var criticalExecuted atomic.Bool
	_ = tools.RegisterDemoTools(reg, true, func(context.Context, identity.UserID, string) error {
		criticalExecuted.Store(true)
		return nil
	})
	for _, tl := range reminders.Tools(st, time.UTC, time.Now) {
		_ = reg.Register(tl)
	}

	gate := approval.New(st, reg, time.Hour)
	cards := &recordingCardSender{onSend: func(context.Context, store.PendingAction) error {
		return errors.New("should not send card without dm chat")
	}}

	appConv, _, _, err := st.CreateAppConversation(ctx, user, "Check time and notify me", "Check time", "")
	if err != nil {
		t.Fatalf("CreateAppConversation: %v", err)
	}

	step := 0
	var toolResults []string
	client := &testutil.FakeModel{Reply: func(req model.CompletionRequest) (model.CompletionResponse, error) {
		for _, m := range req.Messages {
			if m.Role == model.RoleTool {
				toolResults = append(toolResults, m.Content)
			}
		}
		step++
		switch step {
		case 1:
			return model.CompletionResponse{ToolCalls: []model.ToolCall{{
				ID: "t_time", Name: "current_time", Arguments: json.RawMessage(`{}`),
			}}}, nil
		case 2:
			return model.CompletionResponse{ToolCalls: []model.ToolCall{{
				ID: "t_rem", Name: "reminder_add", Arguments: json.RawMessage(`{"text":"Dentist","due":"2099-01-01 15:00"}`),
			}}}, nil
		case 3:
			return model.CompletionResponse{ToolCalls: []model.ToolCall{{
				ID: "t_notify", Name: "notify_self", Arguments: json.RawMessage(`{"text":"hello"}`),
			}}}, nil
		default:
			return model.CompletionResponse{Content: "Please message the Telegram bot first to approve."}, nil
		}
	}}

	opts := testOptions()
	opts.Tools = reg
	opts.Approvals = gate
	opts.Cards = cards
	a := New(client, st, opts)

	// Intentionally pass ctx WITHOUT channel.WithChat (simulating unlinked Telegram DM).
	out, err := a.HandleAppTurn(ctx, appConv.ID)
	if err != nil {
		t.Fatalf("HandleAppTurn: %v", err)
	}
	if criticalExecuted.Load() {
		t.Fatal("critical tool executed without approval")
	}
	if out.Reply != "Please message the Telegram bot first to approve." {
		t.Fatalf("reply = %q", out.Reply)
	}
	pending := st.PendingActions(user)
	if len(pending) != 1 || pending[0].CardSentAt != nil {
		t.Fatalf("pending = %+v, want 1 unsent pending action", pending)
	}
	if rems, err := st.ListReminders(ctx, user); err != nil || len(rems) != 0 {
		t.Fatalf("reminders = %+v (%v), want 0 created without Telegram DM chat", rems, err)
	}
	var sawTimeResult, sawReminderGuidance, sawDMGuidance bool
	for _, r := range toolResults {
		if strings.Contains(r, "UTC") || strings.Contains(r, "202") {
			sawTimeResult = true
		}
		if strings.Contains(strings.ToLower(r), "message the telegram bot first so reminders can be delivered") {
			sawReminderGuidance = true
		}
		if strings.Contains(r, "pending approval "+pending[0].ID) && strings.Contains(strings.ToLower(r), "message the telegram bot first") {
			sawDMGuidance = true
		}
	}
	if !sawTimeResult || !sawReminderGuidance || !sawDMGuidance {
		t.Errorf("sawTimeResult=%v sawReminderGuidance=%v sawDMGuidance=%v toolResults=%v", sawTimeResult, sawReminderGuidance, sawDMGuidance, toolResults)
	}
}

type binderValidationTool struct {
	name    string
	bindErr error
}

func (b binderValidationTool) Name() string        { return b.name }
func (b binderValidationTool) Description() string { return "validates and binds proposal" }
func (b binderValidationTool) Schema() json.RawMessage {
	return json.RawMessage(`{"type":"object"}`)
}
func (b binderValidationTool) Risk() tools.Risk { return tools.RiskCritical }
func (b binderValidationTool) Preview(json.RawMessage) (string, error) {
	return "fallback preview", nil
}
func (b binderValidationTool) BindProposal(context.Context, json.RawMessage) (tools.ProposalBinding, error) {
	if b.bindErr != nil {
		return tools.ProposalBinding{}, b.bindErr
	}
	return tools.ProposalBinding{
		Preview:   "Bound preview",
		BoundJSON: json.RawMessage(`{"ok":true}`),
	}, nil
}
func (b binderValidationTool) Execute(context.Context, json.RawMessage) (tools.Result, error) {
	return tools.Result{Content: "executed"}, nil
}

func TestAgentSurfacesSanitizedPreviewValidationCauseAndKeepsStoreErrorFatal(t *testing.T) {
	t.Run("ProposalBinder validation error surfaces sanitized bounded cause without aborting turn", func(t *testing.T) {
		var logs bytes.Buffer
		prev := slog.Default()
		slog.SetDefault(slog.New(obs.NewHandler(slog.NewJSONHandler(&logs, nil))))
		t.Cleanup(func() { slog.SetDefault(prev) })

		reg := tools.NewRegistry()
		longCause := fmt.Errorf("%w: source part_id 9.9 not found\u202e\x07 %s", tools.ErrValidation, strings.Repeat("é", 400))
		if err := reg.Register(binderValidationTool{name: "bind_send", bindErr: longCause}); err != nil {
			t.Fatalf("Register: %v", err)
		}
		st := testutil.NewFakeStore()
		turns := []model.CompletionResponse{
			{ToolCalls: []model.ToolCall{{
				ID:        "call_bind_err",
				Name:      "bind_send",
				Arguments: json.RawMessage(`{}`),
			}}},
			{Content: "I could not find part 9.9."},
		}
		var turn int
		client := &testutil.FakeModel{Reply: func(model.CompletionRequest) (model.CompletionResponse, error) {
			resp := turns[turn]
			turn++
			return resp, nil
		}}
		opts := testOptions()
		opts.Tools = reg
		opts.Approvals = approval.New(st, reg, time.Hour)
		a := New(client, st, opts)

		reply := send(t, a, 1, "send it")
		if reply != "I could not find part 9.9." {
			t.Fatalf("reply = %q, want recovery reply", reply)
		}
		if len(st.PendingActions(1)) != 0 {
			t.Fatalf("expected 0 pending actions, got %d", len(st.PendingActions(1)))
		}
		calls := st.ToolCalls(1)
		if len(calls) != 1 || calls[0].Status != store.ToolCallStatusRejected {
			t.Fatalf("calls = %+v, want 1 rejected", calls)
		}
		toolMsg := toolResult(t, client, "call_bind_err")
		const prefix = "[data]\nerror: invalid arguments for approval preview: "
		if !strings.HasPrefix(toolMsg, prefix) {
			t.Fatalf("toolMsg = %q, want prefix %q", toolMsg, prefix)
		}
		cause := strings.TrimPrefix(toolMsg, prefix)
		if !strings.Contains(cause, "source part_id 9.9 not found") {
			t.Errorf("cause = %q, missing validation detail", cause)
		}
		if strings.ContainsRune(toolMsg, '\u202e') || strings.ContainsRune(toolMsg, '\x07') {
			t.Errorf("unsanitized control/bidi rune in %q", toolMsg)
		}
		if !utf8.ValidString(toolMsg) {
			t.Errorf("toolMsg is not valid UTF-8: %q", toolMsg)
		}
		if len(cause) > 512 {
			t.Errorf("sanitized cause len = %d, want <= 512 bytes", len(cause))
		}
		if rawLogs := logs.String(); !strings.Contains(rawLogs, `"reason":"invalid_preview_args"`) || strings.Contains(rawLogs, "part_id 9.9") {
			t.Errorf("unexpected logs: %s", rawLogs)
		}
	})

	t.Run("store failure during Propose remains fatal", func(t *testing.T) {
		reg := tools.NewRegistry()
		if err := reg.Register(binderValidationTool{name: "bind_send"}); err != nil {
			t.Fatalf("Register: %v", err)
		}
		storeErr := errors.New("postgres unavailable")
		st := failingProposeStore{FakeStore: testutil.NewFakeStore(), err: storeErr}
		client := &testutil.FakeModel{Reply: func(model.CompletionRequest) (model.CompletionResponse, error) {
			return model.CompletionResponse{ToolCalls: []model.ToolCall{{
				ID:        "call_store_fail",
				Name:      "bind_send",
				Arguments: json.RawMessage(`{}`),
			}}}, nil
		}}
		opts := testOptions()
		opts.Tools = reg
		opts.Approvals = approval.New(st, reg, time.Hour)
		a := New(client, st, opts)

		if _, err := a.HandleMessage(identity.WithUser(context.Background(), 1), "send it"); !errors.Is(err, storeErr) || !strings.Contains(err.Error(), "propose action") {
			t.Fatalf("err = %v, want fatal propose action wrapping %v", err, storeErr)
		}
	})
}
