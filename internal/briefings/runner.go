package briefings

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/epierre/nestor/internal/channel/telegram"
	"github.com/epierre/nestor/internal/identity"
	"github.com/epierre/nestor/internal/model"
	"github.com/epierre/nestor/internal/prompt"
	"github.com/epierre/nestor/internal/store"
	"github.com/epierre/nestor/internal/tools"
)

const (
	briefingMaxTokens       = 1500
	defaultSynthesisTimeout = 60 * time.Second
	failureAlertTTL         = 24 * time.Hour
)

var retryBackoffs = []time.Duration{
	1 * time.Minute,
	5 * time.Minute,
	15 * time.Minute,
}

// UserNotifier sends a plain-text message to an internal user on Telegram.
// telegram.Channel implements it.
type UserNotifier interface {
	NotifyUser(ctx context.Context, user identity.UserID, text string) error
}

// UserLocker acquires a per-user lock around active Telegram conversation commits.
// *agent.ConversationLocker implements it.
type UserLocker interface {
	Lock(user identity.UserID) func()
}

// CollectorFunc gathers deterministic briefing data for a single run.
type CollectorFunc func(ctx context.Context, user identity.UserID, conversationID int64, run store.BriefingRun, now time.Time, loc *time.Location) (CollectedBriefing, error)

// RunnerOptions configures a proactive briefing Runner.
type RunnerOptions struct {
	Store            store.Store
	Model            model.ModelClient
	ModelAlias       string
	SynthesisTimeout time.Duration
	BaseSystemPrompt string
	BriefingPrompts  prompt.BriefingPrompts
	ReadTools        ReadInvoker
	Notifier         UserNotifier
	Locker           UserLocker
	DefaultLocation  *time.Location
	Now              func() time.Time

	// Optional overrides for collectors (defaulting to CollectMorning for morning).
	MorningCollector   CollectorFunc
	AfternoonCollector CollectorFunc
}

// Runner executes individual proactive briefing runs through deterministic collection,
// zero-tool single-shot synthesis, active Telegram commit, delivery, retries, and failure alerts.
type Runner struct {
	store            store.Store
	model            model.ModelClient
	modelAlias       string
	synthesisTimeout time.Duration
	baseSystemPrompt string
	prompts          prompt.BriefingPrompts
	readTools        ReadInvoker
	notifier         UserNotifier
	locker           UserLocker
	defaultLoc       *time.Location
	nowFn            func() time.Time

	morningCollector   CollectorFunc
	afternoonCollector CollectorFunc

	mu             sync.Mutex
	pendingCursors map[int64][]store.BriefingMailCursor
}

// NewRunner creates a Runner from opts.
func NewRunner(opts RunnerOptions) *Runner {
	timeout := opts.SynthesisTimeout
	if timeout <= 0 {
		timeout = defaultSynthesisTimeout
	}
	loc := opts.DefaultLocation
	if loc == nil {
		loc = time.UTC
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	r := &Runner{
		store:              opts.Store,
		model:              opts.Model,
		modelAlias:         opts.ModelAlias,
		synthesisTimeout:   timeout,
		baseSystemPrompt:   opts.BaseSystemPrompt,
		prompts:            opts.BriefingPrompts,
		readTools:          opts.ReadTools,
		notifier:           opts.Notifier,
		locker:             opts.Locker,
		defaultLoc:         loc,
		nowFn:              nowFn,
		morningCollector:   opts.MorningCollector,
		afternoonCollector: opts.AfternoonCollector,
		pendingCursors:     make(map[int64][]store.BriefingMailCursor),
	}
	if r.morningCollector == nil {
		r.morningCollector = func(ctx context.Context, user identity.UserID, conversationID int64, _ store.BriefingRun, now time.Time, loc *time.Location) (CollectedBriefing, error) {
			return CollectMorning(ctx, r.store, r.readTools, user, conversationID, now, loc)
		}
	}
	return r
}

func (r *Runner) now() time.Time { return r.nowFn() }

// ExecuteRun drives a single claimed BriefingRun through collection, synthesis (skipped if
// rendered_text is already persisted or collection is empty), Telegram commit+delivery, and
// retry/failure handling.
func (r *Runner) ExecuteRun(ctx context.Context, user identity.UserID, run store.BriefingRun) {
	now := r.now()
	loc := r.resolveUserLocation(ctx, user, run.Kind)

	renderedText := run.RenderedText
	var cursorUpdates []store.BriefingMailCursor

	if renderedText == "" {
		// Stage 1-3: Collect + zero-tool synthesis (or empty fast-path), then persist rendered_text.
		conv, err := r.store.ActiveConversation(ctx, user)
		if err != nil {
			r.handleError(ctx, user, run, &StageError{Stage: "store", Code: "conversation_error", Err: err})
			return
		}

		collected, err := r.collect(ctx, user, conv.ID, run, now, loc)
		if err != nil {
			r.handleError(ctx, user, run, err)
			return
		}
		cursorUpdates = collected.CursorUpdates

		if collected.Empty {
			renderedText = collected.EmptyMessage
		} else {
			text, err := r.synthesize(ctx, user, conv.ID, run.Kind, collected.SnapshotJSON, now, loc)
			if err != nil {
				r.handleError(ctx, user, run, err)
				return
			}
			renderedText = text
		}

		if err := r.store.MarkBriefingRunGenerated(ctx, user, run.ID, store.BriefingRun{
			RenderedText:   renderedText,
			WindowStart:    collected.WindowStart,
			WindowEnd:      collected.WindowEnd,
			ItemsScanned:   collected.ItemsScanned,
			ItemsIncluded:  collected.ItemsIncluded,
			Truncated:      collected.Truncated,
			ConversationID: &conv.ID,
		}); err != nil {
			r.handleError(ctx, user, run, &StageError{Stage: "store", Code: "persist_generated_error", Err: err})
			return
		}
		run.RenderedText = renderedText
		if len(cursorUpdates) > 0 {
			r.savePendingCursors(run.ID, cursorUpdates)
		}
	} else {
		cursorUpdates = r.loadPendingCursors(run.ID)
	}

	// Stage 4: Deliver via Telegram and commit paired messages under per-user conversation lock.
	if err := r.deliver(ctx, user, run, renderedText); err != nil {
		r.handleError(ctx, user, run, err)
		return
	}

	// Advance scheduled afternoon mail cursors ONLY after successful delivery on scheduled/catchup runs.
	if run.AdvancesCursor && len(cursorUpdates) > 0 {
		for _, cur := range cursorUpdates {
			if _, err := r.store.UpsertBriefingMailCursor(ctx, user, cur); err != nil {
				slog.ErrorContext(ctx, "advance briefing mail cursor", "user_id", user, "run_id", run.ID, "account", cur.Account, "err", err)
			}
		}
	}
	r.clearPendingCursors(run.ID)
}

func (r *Runner) resolveUserLocation(ctx context.Context, user identity.UserID, kind string) *time.Location {
	if sched, err := r.store.GetBriefingSchedule(ctx, user, kind); err == nil {
		if loc, err := ResolveLocation(sched.Timezone, r.defaultLoc); err == nil {
			return loc
		}
	}
	return r.defaultLoc
}

func (r *Runner) collect(ctx context.Context, user identity.UserID, conversationID int64, run store.BriefingRun, now time.Time, loc *time.Location) (CollectedBriefing, error) {
	switch run.Kind {
	case store.BriefingKindMorning:
		return r.morningCollector(ctx, user, conversationID, run, now, loc)
	case store.BriefingKindAfternoon:
		if r.afternoonCollector == nil {
			return CollectedBriefing{}, &StageError{
				Stage:     "imap",
				Code:      "collector_unconfigured",
				Permanent: true,
				Hint:      "afternoon email digest collector is not configured",
			}
		}
		return r.afternoonCollector(ctx, user, conversationID, run, now, loc)
	default:
		return CollectedBriefing{}, &StageError{
			Stage:     "collector",
			Code:      "unknown_kind",
			Permanent: true,
			Err:       fmt.Errorf("unknown briefing kind %q", run.Kind),
		}
	}
}

func (r *Runner) synthesize(ctx context.Context, user identity.UserID, conversationID int64, kind, snapshotJSON string, now time.Time, loc *time.Location) (string, error) {
	briefingPrompt := r.prompts.Morning.Text
	userTrigger := "Generate my morning briefing from the collected data."
	if kind == store.BriefingKindAfternoon {
		briefingPrompt = r.prompts.Afternoon.Text
		userTrigger = "Generate my afternoon email digest from the collected data."
	}

	var sys strings.Builder
	sys.WriteString(strings.TrimSpace(r.baseSystemPrompt))
	fmt.Fprintf(&sys, "\n\nCurrent time: %s (%s).", now.In(loc).Format("Monday, 2006-01-02 15:04 MST"), loc.String())
	if trimmed := strings.TrimSpace(briefingPrompt); trimmed != "" {
		sys.WriteString("\n\n")
		sys.WriteString(trimmed)
	}

	const callID = "briefing_data"
	messages := []model.Message{
		{Role: model.RoleSystem, Content: sys.String()},
		{Role: model.RoleUser, Content: userTrigger},
		{
			Role: model.RoleAssistant,
			ToolCalls: []model.ToolCall{{
				ID:        callID,
				Name:      "briefing_collected_data",
				Arguments: json.RawMessage("{}"),
			}},
		},
		{
			Role:       model.RoleTool,
			ToolCallID: callID,
			Content:    tools.MarkData(snapshotJSON),
		},
	}

	resp, callErr := r.model.Complete(ctx, model.CompletionRequest{
		Model:     r.modelAlias,
		Messages:  messages,
		Tools:     nil, // Zero-tool single-shot synthesis enforced in code.
		MaxTokens: briefingMaxTokens,
		Timeout:   r.synthesisTimeout,
	})
	r.recordModelAttempts(ctx, user, conversationID, resp)

	if callErr != nil {
		return "", classifyModelError(callErr)
	}
	content := strings.TrimSpace(resp.Content)
	if content == "" {
		return "", &StageError{
			Stage: "model",
			Code:  "empty_response",
			Hint:  "check LiteLLM proxy and provider health",
			Err:   errors.New("model returned empty briefing content"),
		}
	}
	return content, nil
}

func (r *Runner) recordModelAttempts(ctx context.Context, user identity.UserID, conversationID int64, resp model.CompletionResponse) {
	for i, att := range resp.Attempts {
		call := store.ModelCall{
			ConversationID: conversationID,
			Model:          r.modelAlias,
			Purpose:        store.ModelPurposeBriefing,
			StartedAt:      att.StartedAt,
			Latency:        att.Latency,
			Status:         store.CallStatusOK,
			RequestJSON:    att.Request,
			ResponseJSON:   att.Response,
		}
		if att.Err != nil {
			call.Status = store.CallStatusError
			call.Error = att.Err.Error()
		} else if i == len(resp.Attempts)-1 {
			call.PromptTokens = resp.Usage.PromptTokens
			call.CompletionTokens = resp.Usage.CompletionTokens
			call.CostUSD = resp.Usage.CostUSD
		}
		if _, err := r.store.RecordModelCall(ctx, user, call); err != nil {
			slog.WarnContext(ctx, "record briefing model call", "user_id", user, "err", err)
		}
	}
}

func (r *Runner) deliver(ctx context.Context, user identity.UserID, run store.BriefingRun, renderedText string) error {
	if r.notifier == nil {
		return &StageError{Stage: "telegram", Code: "no_notifier", Permanent: true, Err: errors.New("telegram notifier not configured")}
	}
	if r.locker != nil {
		unlock := r.locker.Lock(user)
		defer unlock()
	}

	conv, err := r.store.ActiveConversation(ctx, user)
	if err != nil {
		return &StageError{Stage: "store", Code: "conversation_error", Err: err}
	}
	if err := r.notifier.NotifyUser(ctx, user, renderedText); err != nil {
		return &StageError{
			Stage:     "telegram",
			Code:      telegramErrorCode(err),
			Permanent: telegram.IsPermanentError(err),
			Hint:      "check Telegram bot reachability",
			Err:       err,
		}
	}

	marker := userMarkerForRun(run)
	if _, err := r.store.AppendMessage(ctx, user, conv.ID, model.RoleUser, marker); err != nil {
		slog.WarnContext(ctx, "append briefing user marker", "user_id", user, "run_id", run.ID, "err", err)
	}
	if _, err := r.store.AppendMessage(ctx, user, conv.ID, model.RoleAssistant, renderedText); err != nil {
		slog.WarnContext(ctx, "append briefing assistant message", "user_id", user, "run_id", run.ID, "err", err)
	}
	if err := r.store.MarkBriefingRunDelivered(ctx, user, run.ID, &conv.ID, r.now()); err != nil {
		slog.WarnContext(ctx, "mark briefing run delivered", "user_id", user, "run_id", run.ID, "err", err)
	}
	return nil
}

func userMarkerForRun(run store.BriefingRun) string {
	switch run.Trigger {
	case store.BriefingTriggerManual:
		return fmt.Sprintf("[Manual %s briefing]", run.Kind)
	case store.BriefingTriggerCatchup:
		return fmt.Sprintf("[Catch-up %s briefing]", run.Kind)
	default:
		return fmt.Sprintf("[Scheduled %s briefing]", run.Kind)
	}
}

func (r *Runner) handleError(ctx context.Context, user identity.UserID, run store.BriefingRun, err error) {
	var se *StageError
	if !errors.As(err, &se) {
		se = &StageError{Stage: "briefing", Code: "internal_error", Err: err}
	}

	slog.WarnContext(ctx, "briefing run attempt failed",
		"user_id", user,
		"run_id", run.ID,
		"kind", run.Kind,
		"trigger", run.Trigger,
		"stage", se.Stage,
		"code", se.Code,
		"permanent", se.Permanent,
		"attempts", run.Attempts,
		"err", err,
	)

	if !se.Permanent && run.Attempts < len(retryBackoffs) {
		nextRetry := r.now().Add(retryBackoffs[run.Attempts])
		nextStatus := store.BriefingStatusRetrying
		if run.RenderedText != "" {
			nextStatus = store.BriefingStatusGenerated
		}
		if reqErr := r.store.RequeueBriefingRun(ctx, user, run.ID, nextStatus, nextRetry, se.Stage, se.Code); reqErr != nil {
			slog.ErrorContext(ctx, "requeue briefing run", "user_id", user, "run_id", run.ID, "err", reqErr)
		}
		return
	}

	// Permanent failure or transient retries exhausted.
	if failErr := r.store.FailBriefingRun(ctx, user, run.ID, se.Stage, se.Code); failErr != nil {
		slog.ErrorContext(ctx, "fail briefing run", "user_id", user, "run_id", run.ID, "err", failErr)
		return
	}
	r.clearPendingCursors(run.ID)

	if se.Stage == "telegram" && se.Permanent {
		slog.ErrorContext(ctx, "permanent telegram delivery failure for briefing; cannot send failure alert",
			"user_id", user, "run_id", run.ID, "kind", run.Kind, "code", se.Code)
		return
	}
	r.NotifyFailedRuns(ctx, user)
}

// NotifyFailedRuns sends at most one plain-text Telegram alert per terminally failed run within
// the 24h TTL and latches failure_notice_sent_at on success.
func (r *Runner) NotifyFailedRuns(ctx context.Context, user identity.UserID) {
	if r.notifier == nil {
		return
	}
	since := r.now().Add(-failureAlertTTL)
	runs, err := r.store.ListUnnotifiedFailedBriefingRuns(ctx, user, since)
	if err != nil {
		slog.WarnContext(ctx, "list unnotified failed briefing runs", "user_id", user, "err", err)
		return
	}
	for _, run := range runs {
		if run.FailureStage == "telegram" && run.ErrorCode == "permanent_4xx" {
			continue
		}
		notice := formatFailureAlert(run)
		if err := r.notifier.NotifyUser(ctx, user, notice); err != nil {
			if telegram.IsPermanentError(err) {
				slog.ErrorContext(ctx, "permanent telegram error sending briefing failure alert",
					"user_id", user, "run_id", run.ID, "err", err)
				_ = r.store.MarkBriefingFailureNoticed(ctx, user, run.ID, r.now())
			} else {
				slog.WarnContext(ctx, "transient telegram error sending briefing failure alert",
					"user_id", user, "run_id", run.ID, "err", err)
			}
			continue
		}
		if err := r.store.MarkBriefingFailureNoticed(ctx, user, run.ID, r.now()); err != nil {
			slog.WarnContext(ctx, "latch briefing failure notice", "user_id", user, "run_id", run.ID, "err", err)
		}
	}
}

func formatFailureAlert(run store.BriefingRun) string {
	stage := run.FailureStage
	if stage == "" {
		stage = "unknown"
	}
	hint := hintForFailure(stage, run.ErrorCode)
	return fmt.Sprintf("Briefing failed (%s, %s) at stage %s (%s). %s",
		run.Kind, run.Trigger, stage, run.ErrorCode, hint)
}

func hintForFailure(stage, code string) string {
	switch {
	case stage == "calendar" && code == "invalid_grant":
		return "Re-run `nestor credentials google-auth` to refresh Google OAuth."
	case stage == "calendar" && code == "mcp_unavailable":
		return "Check Google Calendar MCP server status and tool pins (`nestor mcp status`)."
	case stage == "calendar":
		return "Check Google Calendar MCP connectivity."
	case stage == "imap" && (code == "auth_failed" || code == "invalid_credentials"):
		return "Check your personal IMAP credentials with `nestor mail`."
	case stage == "imap" && code == "no_personal_account":
		return "Configure a personal mail account before enabling the afternoon digest."
	case stage == "imap":
		return "Check personal mail IMAP connectivity."
	case stage == "model":
		return "Check LiteLLM proxy and model provider health."
	case stage == "telegram":
		return "Check Telegram connectivity."
	default:
		return "Check Nestor logs for details."
	}
}

func classifyModelError(err error) *StageError {
	var statusErr *model.StatusError
	if errors.As(err, &statusErr) {
		if statusErr.Code >= http.StatusBadRequest && statusErr.Code < http.StatusInternalServerError && statusErr.Code != http.StatusTooManyRequests {
			return &StageError{
				Stage:     "model",
				Code:      fmt.Sprintf("http_%d", statusErr.Code),
				Permanent: true,
				Hint:      "check LiteLLM model alias and credentials",
				Err:       err,
			}
		}
		return &StageError{
			Stage: "model",
			Code:  fmt.Sprintf("http_%d", statusErr.Code),
			Err:   err,
		}
	}
	return &StageError{
		Stage: "model",
		Code:  "request_error",
		Err:   err,
	}
}

func telegramErrorCode(err error) string {
	if telegram.IsPermanentError(err) {
		return "permanent_4xx"
	}
	return "delivery_error"
}

func (r *Runner) savePendingCursors(runID int64, cursors []store.BriefingMailCursor) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.pendingCursors[runID] = append([]store.BriefingMailCursor(nil), cursors...)
}

func (r *Runner) loadPendingCursors(runID int64) []store.BriefingMailCursor {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]store.BriefingMailCursor(nil), r.pendingCursors[runID]...)
}

func (r *Runner) clearPendingCursors(runID int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.pendingCursors, runID)
}
