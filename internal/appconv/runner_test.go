package appconv_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/epierre/nestor/internal/agent"
	"github.com/epierre/nestor/internal/appconv"
	"github.com/epierre/nestor/internal/channel"
	"github.com/epierre/nestor/internal/identity"
	"github.com/epierre/nestor/internal/model"
	"github.com/epierre/nestor/internal/obs"
	"github.com/epierre/nestor/internal/store"
	"github.com/epierre/nestor/internal/testutil"
)

type stubAppAgent struct {
	fn func(ctx context.Context, conversationID int64) (agent.AppTurnOutcome, error)
}

func (s *stubAppAgent) HandleAppTurn(ctx context.Context, conversationID int64) (agent.AppTurnOutcome, error) {
	return s.fn(ctx, conversationID)
}

func TestAppRunnerDetachedTurnSurvivesCallerCancelAndDrainsOnShutdown(t *testing.T) {
	st := testutil.NewFakeStore()
	const user identity.UserID = 1
	ctx := identity.WithUser(context.Background(), user)

	started := make(chan int64, 1)
	release := make(chan struct{})
	var finished atomic.Bool

	ag := &stubAppAgent{fn: func(turnCtx context.Context, convID int64) (agent.AppTurnOutcome, error) {
		chatID, ok := channel.ChatFrom(turnCtx)
		if !ok || chatID != 555 {
			t.Errorf("DM chat in turnCtx = (%d, %v), want (555, true)", chatID, ok)
		}
		started <- convID
		<-release
		if _, err := st.AppendMessage(turnCtx, user, convID, model.RoleAssistant, "Detached reply"); err != nil {
			return agent.AppTurnOutcome{}, err
		}
		finished.Store(true)
		return agent.AppTurnOutcome{Reply: "Detached reply"}, nil
	}}

	var logBuf bytes.Buffer
	logger := slog.New(obs.NewHandler(slog.NewJSONHandler(&logBuf, nil)))

	runner := appconv.NewRunner(appconv.Options{
		Agent: ag,
		Store: st,
		DMContext: func(c context.Context, _ identity.UserID) (context.Context, error) {
			return channel.WithChat(c, 555), nil
		},
		Logger: logger,
	})

	callerCtx, cancelCaller := context.WithCancel(ctx)
	summary, msg, created, err := runner.RunNewConversation(
		callerCtx,
		user,
		"origin-req-1",
		func() (store.ConversationSummary, store.Message, bool, error) {
			return st.CreateAppConversation(callerCtx, user, "secret-prompt-text", "secret-prompt-text", "ck-1")
		},
		"secret-prompt-text",
	)
	if err != nil || !created || msg.Content != "secret-prompt-text" {
		t.Fatalf("RunNewConversation = (%+v, %+v, created=%v, err=%v)", summary, msg, created, err)
	}

	// Cancel caller HTTP context immediately after 202 acceptance.
	cancelCaller()

	convID := <-started
	if convID != summary.ID {
		t.Fatalf("started convID = %d, want %d", convID, summary.ID)
	}
	if !runner.IsTurnActive(user, summary.ID) {
		t.Error("expected IsTurnActive = true while turn is running")
	}

	// Start Shutdown and verify it waits for the in-flight detached turn to finish.
	shutdownDone := make(chan error, 1)
	go func() {
		drainCtx, cancelDrain := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancelDrain()
		shutdownDone <- runner.Shutdown(drainCtx)
	}()

	time.Sleep(30 * time.Millisecond)
	if finished.Load() {
		t.Fatal("turn finished before release")
	}
	close(release)

	if err := <-shutdownDone; err != nil {
		t.Fatalf("Shutdown err = %v", err)
	}
	if !finished.Load() {
		t.Fatal("Shutdown returned before turn finished")
	}
	if runner.IsTurnActive(user, summary.ID) {
		t.Error("expected IsTurnActive = false after turn finished")
	}

	msgs, err := st.RecentMessages(ctx, user, summary.ID, 10)
	if err != nil || len(msgs) != 2 || msgs[1].Content != "Detached reply" {
		t.Fatalf("persisted messages = %+v (%v)", msgs, err)
	}

	rawLogs := logBuf.String()
	if strings.Contains(rawLogs, "secret-prompt-text") || strings.Contains(rawLogs, "Detached reply") {
		t.Errorf("logs leaked message content:\n%s", rawLogs)
	}
	if !strings.Contains(rawLogs, `"origin_request_id":"origin-req-1"`) || !strings.Contains(rawLogs, `"turn_id":`) {
		t.Errorf("logs missing correlation fields:\n%s", rawLogs)
	}
}

func TestAppRunnerRejectsConcurrentTurnOnSameConversationWithBusyError(t *testing.T) {
	st := testutil.NewFakeStore()
	const user identity.UserID = 1
	ctx := identity.WithUser(context.Background(), user)

	summary, _, _, err := st.CreateAppConversation(ctx, user, "First", "First", "")
	if err != nil {
		t.Fatalf("CreateAppConversation: %v", err)
	}

	started := make(chan struct{})
	release := make(chan struct{})
	ag := &stubAppAgent{fn: func(turnCtx context.Context, convID int64) (agent.AppTurnOutcome, error) {
		close(started)
		<-release
		_, _ = st.AppendMessage(turnCtx, user, convID, model.RoleAssistant, "Done 1")
		return agent.AppTurnOutcome{Reply: "Done 1"}, nil
	}}

	runner := appconv.NewRunner(appconv.Options{Agent: ag, Store: st})
	defer func() { _ = runner.Shutdown(context.Background()) }()

	_, _, err = runner.RunExistingConversationTurn(ctx, user, summary.ID, "req-1", func() (store.ConversationSummary, store.Message, error) {
		m, err := st.AppendMessage(ctx, user, summary.ID, model.RoleUser, "Turn 1")
		if err != nil {
			return store.ConversationSummary{}, store.Message{}, err
		}
		s, err := st.GetConversationSummary(ctx, user, summary.ID)
		return s, m, err
	})
	if err != nil {
		t.Fatalf("first RunExistingConversationTurn: %v", err)
	}
	<-started

	var appendCalled atomic.Bool
	_, _, err = runner.RunExistingConversationTurn(ctx, user, summary.ID, "req-2", func() (store.ConversationSummary, store.Message, error) {
		appendCalled.Store(true)
		return store.ConversationSummary{}, store.Message{}, nil
	})
	if !errors.Is(err, store.ErrTurnInProgress) {
		t.Fatalf("concurrent turn err = %v, want ErrTurnInProgress", err)
	}
	if appendCalled.Load() {
		t.Fatal("appendFn was called despite active turn")
	}

	close(release)
	if err := runner.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}

	// Per-user max (2) and global max (4) capacity bounds return ErrTurnCapacityExceeded.
	rCap := appconv.NewRunner(appconv.Options{
		Agent: &stubAppAgent{fn: func(ctx context.Context, _ int64) (agent.AppTurnOutcome, error) {
			<-ctx.Done()
			return agent.AppTurnOutcome{}, ctx.Err()
		}},
		Store:            st,
		MaxPerUserTurns:  2,
		MaxGlobalWorkers: 3,
	})
	for i := range 2 {
		if _, _, _, err := rCap.RunNewConversation(ctx, user, "cap", func() (store.ConversationSummary, store.Message, bool, error) {
			return st.CreateAppConversation(ctx, user, "Msg", "Msg", "")
		}, "Msg"); err != nil {
			t.Fatalf("user 1 conv %d: %v", i, err)
		}
	}
	if _, _, _, err := rCap.RunNewConversation(ctx, user, "cap-3", func() (store.ConversationSummary, store.Message, bool, error) {
		return st.CreateAppConversation(ctx, user, "Msg 3", "Msg 3", "")
	}, "Msg 3"); !errors.Is(err, store.ErrTurnCapacityExceeded) {
		t.Fatalf("3rd per-user turn err = %v, want ErrTurnCapacityExceeded", err)
	}
	ctx2 := identity.WithUser(context.Background(), 2)
	if _, _, _, err := rCap.RunNewConversation(ctx2, 2, "cap-u2-1", func() (store.ConversationSummary, store.Message, bool, error) {
		return st.CreateAppConversation(ctx2, 2, "U2", "U2", "")
	}, "U2"); err != nil {
		t.Fatalf("user 2 conv 1: %v", err)
	}
	if _, _, _, err := rCap.RunNewConversation(ctx2, 2, "cap-u2-2", func() (store.ConversationSummary, store.Message, bool, error) {
		return st.CreateAppConversation(ctx2, 2, "U2-2", "U2-2", "")
	}, "U2-2"); !errors.Is(err, store.ErrTurnCapacityExceeded) {
		t.Fatalf("4th global turn err = %v, want ErrTurnCapacityExceeded", err)
	}
	drainCtx, cancelDrain := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancelDrain()
	_ = rCap.Shutdown(drainCtx)
}

func TestAppRunnerPersistsModelFailureAndLoopLimitOutOfBandWithoutPollutingHistory(t *testing.T) {
	st := testutil.NewFakeStore()
	const user identity.UserID = 1
	ctx := identity.WithUser(context.Background(), user)

	// 1. Model failure -> noticeModelFailure persisted out-of-band in last_turn_error, NOT in messages.
	var mode atomic.Int32
	fm := &testutil.FakeModel{Reply: func(model.CompletionRequest) (model.CompletionResponse, error) {
		if mode.Load() == 0 {
			return model.CompletionResponse{}, errors.New("upstream 503")
		}
		return model.CompletionResponse{
			ToolCalls: []model.ToolCall{{ID: "c1", Name: "unknown_tool", Arguments: json.RawMessage(`{}`)}},
		}, nil
	}}
	ag := agent.New(fm, st, agent.Options{
		Model:         "cheap",
		SystemPrompt:  "be helpful",
		HistoryLimit:  20,
		MaxIterations: 1,
	})
	runner := appconv.NewRunner(appconv.Options{Agent: ag, Store: st})

	s1, _, _, err := runner.RunNewConversation(ctx, user, "r1", func() (store.ConversationSummary, store.Message, bool, error) {
		return st.CreateAppConversation(ctx, user, "Fail model", "Fail model", "")
	}, "Fail model")
	if err != nil {
		t.Fatalf("RunNewConversation 1: %v", err)
	}

	// Wait for turn 1 to finish via Shutdown.
	_ = runner.Shutdown(context.Background())

	got1, err := st.GetConversationSummary(ctx, user, s1.ID)
	if err != nil {
		t.Fatalf("GetConversationSummary 1: %v", err)
	}
	if got1.LastTurnError == "" {
		t.Fatal("got1.LastTurnError is empty, want model failure notice")
	}
	msgs1, _ := st.RecentMessages(ctx, user, s1.ID, 10)
	if len(msgs1) != 1 || msgs1[0].Role != model.RoleUser {
		t.Fatalf("msgs1 = %+v, want only user message (no assistant error text)", msgs1)
	}

	// 2. Loop limit -> noticeLoopLimit persisted out-of-band without polluting messages.
	mode.Store(1)
	runner2 := appconv.NewRunner(appconv.Options{Agent: ag, Store: st})
	s2, _, _, err := runner2.RunNewConversation(ctx, user, "r2", func() (store.ConversationSummary, store.Message, bool, error) {
		return st.CreateAppConversation(ctx, user, "Loop limit", "Loop limit", "")
	}, "Loop limit")
	if err != nil {
		t.Fatalf("RunNewConversation 2: %v", err)
	}
	_ = runner2.Shutdown(context.Background())

	got2, err := st.GetConversationSummary(ctx, user, s2.ID)
	if err != nil {
		t.Fatalf("GetConversationSummary 2: %v", err)
	}
	if got2.LastTurnError == "" || got2.LastTurnError == got1.LastTurnError {
		t.Fatalf("got2.LastTurnError = %q (got1=%q), want distinct loop limit notice", got2.LastTurnError, got1.LastTurnError)
	}
	msgs2, _ := st.RecentMessages(ctx, user, s2.ID, 10)
	if len(msgs2) != 1 || msgs2[0].Role != model.RoleUser {
		t.Fatalf("msgs2 = %+v, want only user message (no assistant error text)", msgs2)
	}
}

func TestAppAutoTitleRefinesFallbackNeverOverwritesManualAndRecordsTitlePurpose(t *testing.T) {
	st := testutil.NewFakeStore()
	const user identity.UserID = 1
	ctx := identity.WithUser(context.Background(), user)

	ag := &stubAppAgent{fn: func(turnCtx context.Context, convID int64) (agent.AppTurnOutcome, error) {
		return agent.AppTurnOutcome{Reply: "ok"}, nil
	}}

	// C1: user manually renames before slow TITLE_MODEL finishes -> manual title preserved.
	c1Started := make(chan struct{})
	c1Release := make(chan struct{})
	var mu sync.Mutex
	failTitle := false

	fm := &testutil.FakeModel{Reply: func(req model.CompletionRequest) (model.CompletionResponse, error) {
		if len(req.Tools) != 0 || req.MaxTokens != 40 {
			t.Errorf("title model req tools=%d max_tokens=%d, want 0 and 40", len(req.Tools), req.MaxTokens)
		}
		mu.Lock()
		shouldFail := failTitle
		mu.Unlock()
		if shouldFail {
			return model.CompletionResponse{}, errors.New("503 service unavailable")
		}
		if strings.Contains(req.Messages[1].Content, "First C1 prompt") {
			close(c1Started)
			<-c1Release
			return model.CompletionResponse{
				Content: `"Late Auto Title"`,
				Usage:   model.Usage{PromptTokens: 10, CompletionTokens: 4},
			}, nil
		}
		return model.CompletionResponse{
			Content: "Refined C3 Title",
			Usage:   model.Usage{PromptTokens: 12, CompletionTokens: 3},
		}, nil
	}}

	runner := appconv.NewRunner(appconv.Options{
		Agent:      ag,
		Store:      st,
		Model:      fm,
		TitleModel: "cheap",
	})

	c1, _, _, err := runner.RunNewConversation(ctx, user, "req-c1", func() (store.ConversationSummary, store.Message, bool, error) {
		return st.CreateAppConversation(ctx, user, "First C1 prompt", "First C1 prompt", "")
	}, "First C1 prompt")
	if err != nil {
		t.Fatalf("Create C1: %v", err)
	}
	<-c1Started
	if _, err := st.RenameConversation(ctx, user, c1.ID, "My Q4 Goals"); err != nil {
		t.Fatalf("RenameConversation C1: %v", err)
	}
	close(c1Release)

	// C2: TITLE_MODEL returns 503 -> keeps fallback title and records error attempt with purpose='title'.
	mu.Lock()
	failTitle = true
	mu.Unlock()
	c2, _, _, err := runner.RunNewConversation(ctx, user, "req-c2", func() (store.ConversationSummary, store.Message, bool, error) {
		return st.CreateAppConversation(ctx, user, "Fallback stays intact", "Fallback stays intact", "")
	}, "Fallback stays intact")
	if err != nil {
		t.Fatalf("Create C2: %v", err)
	}

	// Wait for C1 and C2 before starting C3 with failTitle = false.
	// Use a dedicated runner for C3 after draining runner.
	if err := runner.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown runner 1: %v", err)
	}

	mu.Lock()
	failTitle = false
	mu.Unlock()
	runner2 := appconv.NewRunner(appconv.Options{
		Agent:      ag,
		Store:      st,
		Model:      fm,
		TitleModel: "cheap",
	})
	c3, _, _, err := runner2.RunNewConversation(ctx, user, "req-c3", func() (store.ConversationSummary, store.Message, bool, error) {
		return st.CreateAppConversation(ctx, user, "Refine me please", "Refine me please", "")
	}, "Refine me please")
	if err != nil {
		t.Fatalf("Create C3: %v", err)
	}
	if err := runner2.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown runner 2: %v", err)
	}

	got1, _ := st.GetConversationSummary(ctx, user, c1.ID)
	if got1.Title != "My Q4 Goals" || got1.TitleSource != store.TitleSourceManual {
		t.Errorf("C1 = (%q, %q), want manual 'My Q4 Goals'", got1.Title, got1.TitleSource)
	}
	got2, _ := st.GetConversationSummary(ctx, user, c2.ID)
	if got2.Title != "Fallback stays intact" || got2.TitleSource != store.TitleSourceFallback {
		t.Errorf("C2 = (%q, %q), want fallback", got2.Title, got2.TitleSource)
	}
	got3, _ := st.GetConversationSummary(ctx, user, c3.ID)
	if got3.Title != "Refined C3 Title" || got3.TitleSource != store.TitleSourceAuto {
		t.Errorf("C3 = (%q, %q), want auto 'Refined C3 Title'", got3.Title, got3.TitleSource)
	}

	calls := st.ModelCalls(user)
	var titleOK, titleErr int
	for _, mc := range calls {
		if mc.Purpose == store.ModelPurposeTitle {
			if mc.Status == store.CallStatusOK {
				titleOK++
			} else if mc.Status == store.CallStatusError {
				titleErr++
			}
		}
	}
	if titleOK != 2 || titleErr != 1 {
		t.Errorf("title model calls ok=%d err=%d, want 2 and 1; all=%+v", titleOK, titleErr, calls)
	}
}
