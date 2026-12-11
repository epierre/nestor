// Package approval holds critical tool calls until the user they belong to approves them.
package approval

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf16"

	"github.com/epierre/nestor/internal/channel"
	"github.com/epierre/nestor/internal/identity"
	"github.com/epierre/nestor/internal/model"
	"github.com/epierre/nestor/internal/obs"
	"github.com/epierre/nestor/internal/store"
	"github.com/epierre/nestor/internal/tools"
)

// MaxPreviewUTF16 bounds the final escaped preview stored on a pending action so that approval
// cards and all follow-up outcome notices fit within Telegram's 4096 UTF-16 code unit limit.
const MaxPreviewUTF16 = 3900

var (
	// ErrNotCritical is returned when Propose is given a tool that does not need approval.
	ErrNotCritical = errors.New("tool is not critical")
	// ErrPreviewTooLong is returned when a critical tool's escaped preview exceeds MaxPreviewUTF16.
	ErrPreviewTooLong = errors.New("approval preview exceeds maximum length")
	// ErrNoPendingAction is returned by Decide when the action is unknown, belongs to another
	// user, or is no longer pending. The three are not told apart.
	ErrNoPendingAction = errors.New("this action is no longer pending")
	// ErrExpired is returned when the user decides after the action's approval window closed.
	ErrExpired = errors.New("this action has expired")
	// ErrIntegrity is returned when a pending action's arguments no longer match the hash taken
	// at proposal. The action is marked failed and nothing runs.
	ErrIntegrity = errors.New("pending action arguments changed after proposal")
	// ErrOutcomeUnknown is the error of an approved action that was never recorded as executed.
	// Such an action may or may not have run, so it is failed and never retried.
	ErrOutcomeUnknown = errors.New(store.OutcomeUnknownError)
)

// PreviewTooLongError reports a preview length cap rejection with its measured and maximum UTF-16
// code unit counts, without echoing any preview or argument text.
type PreviewTooLongError struct {
	Measured int
	Max      int
}

func (e *PreviewTooLongError) Error() string {
	return fmt.Sprintf("approval preview is %d UTF-16 units (max %d)", e.Measured, e.Max)
}

func (e *PreviewTooLongError) Unwrap() error {
	return ErrPreviewTooLong
}

// Notifier sends a message to a chat. The Telegram channel implements it.
type Notifier interface {
	Notify(ctx context.Context, chatID int64, text string) error
}

// Outcome notes are system messages in the user's open conversation, so the model reads each
// outcome on its next turn. They name the action and its outcome only: never its arguments or its
// result, which are untrusted content.
const (
	noteRejected  = "Pending action %s was rejected by the user. It did not run."
	noteExecuted  = "Pending action %s was approved and ran."
	noteExpired   = "Pending action %s expired before the user decided. It did not run."
	noteIntegrity = "Pending action %s did not run: its stored details no longer matched the proposal."
	noteFailed    = "Pending action %s was approved but failed while running."
	noteUnknown   = "Pending action %s may or may not have run. Its outcome is unknown, and it will not be retried."
)

// OutcomeNoticeText is the chat message for an action whose outcome is unknown. It names the
// preview the owner was shown, and nothing else.
func OutcomeNoticeText(preview string) string {
	return "Outcome unknown, not run again: " + preview + "\nIt may or may not have run. Nothing will be retried."
}

// Decision is the user's answer to a pending action.
type Decision string

// Values of Decision.
const (
	Approve Decision = "approve"
	Reject  Decision = "reject"
)

// ToolLookup finds the registered tool that a pending action runs. The raw registry implements
// it. The agent's view does not, since it refuses to execute critical tools.
type ToolLookup interface {
	Lookup(name string) (tools.Tool, error)
}

// Gate stores proposed actions and carries out the user's decisions on them.
type Gate struct {
	store store.Store
	tools ToolLookup
	ttl   time.Duration
	now   func() time.Time
}

// New returns a Gate that stores actions in st, runs them through reg, and expires them ttl after
// proposal.
func New(st store.Store, reg ToolLookup, ttl time.Duration) *Gate {
	return &Gate{store: st, tools: reg, ttl: ttl, now: time.Now}
}

// Propose stores a pending action for user, running tool with args once approved. The args must
// already have passed tools.Validate.
func (g *Gate) Propose(ctx context.Context, user identity.UserID, tool tools.Tool, args json.RawMessage) (store.PendingAction, error) {
	if tool.Risk() != tools.RiskCritical {
		return store.PendingAction{}, ErrNotCritical
	}
	if len(bytes.TrimSpace(args)) == 0 {
		args = json.RawMessage("{}")
	}
	var (
		rawPreview string
		boundJSON  json.RawMessage
		err        error
	)
	if binder, ok := tool.(tools.ProposalBinder); ok {
		binding, bindErr := binder.BindProposal(ctx, args)
		if bindErr != nil {
			return store.PendingAction{}, fmt.Errorf("bind proposal %s: %w", tool.Name(), bindErr)
		}
		rawPreview = binding.Preview
		if len(bytes.TrimSpace(binding.BoundJSON)) > 0 {
			boundJSON = binding.BoundJSON
		}
	} else {
		rawPreview, err = previewFor(ctx, tool, args)
		if err != nil {
			return store.PendingAction{}, fmt.Errorf("preview %s: %w", tool.Name(), err)
		}
	}
	preview := escapePreview(rawPreview)
	if n := utf16Len(preview); n > MaxPreviewUTF16 {
		slog.WarnContext(ctx, "approval proposal rejected",
			"tool", tool.Name(), "reason", "preview_too_long",
			"preview_utf16_len", n, "preview_utf16_limit", MaxPreviewUTF16)
		return store.PendingAction{}, &PreviewTooLongError{Measured: n, Max: MaxPreviewUTF16}
	}
	id, err := newID()
	if err != nil {
		return store.PendingAction{}, err
	}
	created := g.instant()
	var convIDPtr *int64
	if convID, err := store.ConversationFrom(ctx); err == nil {
		convIDPtr = &convID
	}
	action := store.PendingAction{
		ID:             id,
		ConversationID: convIDPtr,
		ToolName:       tool.Name(),
		ArgsJSON:       args,
		BoundJSON:      boundJSON,
		ArgsHash:       ArgsHashWithBound(user, tool.Name(), args, boundJSON),
		Preview:        preview,
		State:          store.PendingProposed,
		CreatedAt:      created,
		ExpiresAt:      created.Add(g.ttl),
	}
	if err := g.store.ProposeAction(ctx, user, action); err != nil {
		return store.PendingAction{}, fmt.Errorf("store pending action: %w", err)
	}
	keepIDs := recordInTurn(ctx, id)
	// Proposals from earlier turns for the same tool are superseded by the new one, while siblings
	// proposed in the same turn stay approvable. If this fails, earlier actions stay approvable too,
	// and each still needs its own approval.
	if _, err := g.store.SupersedePending(ctx, user, tool.Name(), id, keepIDs...); err != nil {
		slog.ErrorContext(ctx, "earlier pending actions not superseded", "action_id", id, "error", err)
	}
	action.UserID = user
	return action, nil
}

// escapePreview visibly escapes control, line/paragraph separator, and invisible format characters
// (keeping intentional '\n' and U+200D ZWJ for joined emoji) to prevent visual spoofing on cards.
func escapePreview(s string) string {
	var b strings.Builder
	for _, r := range s {
		if !isDisallowedPreviewRune(r) {
			b.WriteRune(r)
			continue
		}
		if r <= 0xFFFF {
			fmt.Fprintf(&b, "\\u%04x", r)
			continue
		}
		r1, r2 := utf16.EncodeRune(r)
		fmt.Fprintf(&b, "\\u%04x\\u%04x", r1, r2)
	}
	return b.String()
}

func isDisallowedPreviewRune(r rune) bool {
	if unicode.Is(unicode.Cc, r) {
		return r != '\n'
	}
	if unicode.Is(unicode.Zl, r) || unicode.Is(unicode.Zp, r) {
		return true
	}
	if unicode.Is(unicode.Cf, r) {
		return r != '\u200D'
	}
	return false
}

func utf16Len(s string) int {
	n := 0
	for _, r := range s {
		n += utf16.RuneLen(r)
	}
	return n
}

type turnKey struct{}

type turnProposals struct {
	mu  sync.Mutex
	ids []string
}

// WithTurn scopes proposals made during one conversational turn so that multiple critical calls of
// the same tool in that turn remain proposed alongside each other, while still superseding open
// proposals from earlier turns.
func WithTurn(ctx context.Context) context.Context {
	return context.WithValue(ctx, turnKey{}, &turnProposals{})
}

func recordInTurn(ctx context.Context, id string) []string {
	t, ok := ctx.Value(turnKey{}).(*turnProposals)
	if !ok || t == nil {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.ids = append(t.ids, id)
	out := make([]string, len(t.ids))
	copy(out, t.ids)
	return out
}

// previewFor returns the card text for a proposal. A tool that needs stored data for its preview gets
// the user's context, so that it reads only that user's data.
func previewFor(ctx context.Context, tool tools.Tool, args json.RawMessage) (string, error) {
	if cp, ok := tool.(tools.ContextPreviewer); ok {
		return cp.PreviewFor(ctx, args)
	}
	return tool.Preview(args)
}

// Decide applies decision to the user's pending action synchronously. Approval runs the tool at most
// once, with the user in context, and only if the action is unexpired and its arguments and bound
// metadata still match the hash taken at proposal.
func (g *Gate) Decide(ctx context.Context, user identity.UserID, actionID string, decision Decision) (store.PendingAction, error) {
	action, needsExec, err := g.BeginDecision(ctx, user, actionID, decision)
	if err != nil || !needsExec {
		return action, err
	}
	return g.CompleteApproved(ctx, user, action)
}

// BeginDecision validates and records the user's decision synchronously. When decision is Approve
// and verification succeeds, it atomically transitions the action from proposed to approved and
// returns needsExecution=true so the caller may run CompleteApproved asynchronously without losing
// single-execution guarantees.
func (g *Gate) BeginDecision(ctx context.Context, user identity.UserID, actionID string, decision Decision) (store.PendingAction, bool, error) {
	if decision != Approve && decision != Reject {
		return store.PendingAction{}, false, fmt.Errorf("unknown decision %q", decision)
	}
	action, err := g.store.GetPendingAction(ctx, user, actionID)
	if errors.Is(err, store.ErrActionNotFound) {
		return store.PendingAction{}, false, ErrNoPendingAction
	}
	if err != nil {
		return store.PendingAction{}, false, fmt.Errorf("load pending action: %w", err)
	}
	if action.State != store.PendingProposed {
		return store.PendingAction{}, false, ErrNoPendingAction
	}
	now := g.instant()

	if decision == Reject {
		rejected, err := g.move(ctx, user, action.ID, store.PendingProposed, store.PendingUpdate{
			State:     store.PendingRejected,
			DecidedAt: &now,
		})
		if err != nil {
			return store.PendingAction{}, false, err
		}
		g.note(ctx, user, rejected.ConversationID, fmt.Sprintf(noteRejected, rejected.ID))
		return rejected, false, nil
	}

	if !now.Before(action.ExpiresAt) {
		expired, err := g.move(ctx, user, action.ID, store.PendingProposed, store.PendingUpdate{
			State:     store.PendingExpired,
			DecidedAt: &now,
		})
		if err != nil {
			return store.PendingAction{}, false, err
		}
		g.note(ctx, user, expired.ConversationID, fmt.Sprintf(noteExpired, expired.ID))
		return expired, false, ErrExpired
	}

	if ArgsHashWithBound(user, action.ToolName, action.ArgsJSON, action.BoundJSON) != action.ArgsHash {
		failed, err := g.move(ctx, user, action.ID, store.PendingProposed, store.PendingUpdate{
			State:     store.PendingFailed,
			DecidedAt: &now,
			Error:     ErrIntegrity.Error(),
		})
		if err != nil {
			return store.PendingAction{}, false, err
		}
		g.note(ctx, user, failed.ConversationID, fmt.Sprintf(noteIntegrity, failed.ID))
		return failed, false, ErrIntegrity
	}

	// Claiming the action is the step that makes approval happen once: a second approval finds it
	// already approved and stops here.
	claimed, err := g.move(ctx, user, action.ID, store.PendingProposed, store.PendingUpdate{
		State:     store.PendingApproved,
		DecidedAt: &now,
	})
	if err != nil {
		return store.PendingAction{}, false, err
	}
	return claimed, true, nil
}

// CompleteApproved executes an action previously claimed via BeginDecision and records its outcome.
func (g *Gate) CompleteApproved(ctx context.Context, user identity.UserID, action store.PendingAction) (store.PendingAction, error) {
	return g.run(ctx, user, action)
}

type approvedCriticalExecutionKey struct{}

// WithApprovedCriticalExecution returns a copy of ctx marked as running an owner-approved
// critical tool. Only Gate.run sets this during approved execution.
func WithApprovedCriticalExecution(ctx context.Context) context.Context {
	return context.WithValue(ctx, approvedCriticalExecutionKey{}, true)
}

// WithoutApprovedCriticalExecution returns a copy of ctx with any approved-critical-execution
// marker cleared, used as defense-in-depth before executing non-critical tools.
func WithoutApprovedCriticalExecution(ctx context.Context) context.Context {
	return context.WithValue(ctx, approvedCriticalExecutionKey{}, false)
}

// IsApprovedCriticalExecution reports whether ctx is running an owner-approved critical tool.
func IsApprovedCriticalExecution(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	v, _ := ctx.Value(approvedCriticalExecutionKey{}).(bool)
	return v
}

// run executes an approved action and records the outcome.
func (g *Gate) run(ctx context.Context, user identity.UserID, action store.PendingAction) (store.PendingAction, error) {
	userCtx := WithApprovedCriticalExecution(identity.WithUser(ctx, user))
	start := time.Now()
	tool, err := g.tools.Lookup(action.ToolName)
	if err != nil {
		return g.fail(userCtx, user, action, time.Since(start), "lookup", fmt.Errorf("look up %s: %w", action.ToolName, err))
	}
	var res tools.Result
	if be, ok := tool.(tools.BoundExecutor); ok {
		res, err = be.ExecuteBound(userCtx, action.ArgsJSON, action.BoundJSON)
	} else {
		res, err = tool.Execute(userCtx, action.ArgsJSON)
	}
	latency := time.Since(start)
	if err != nil {
		return g.fail(userCtx, user, action, latency, "execute", fmt.Errorf("execute %s: %w", action.ToolName, err))
	}
	resultJSON, err := json.Marshal(res.Content)
	if err != nil {
		return g.fail(userCtx, user, action, latency, "encode_result", fmt.Errorf("encode result of %s: %w", action.ToolName, err))
	}
	done := g.instant()
	executed, err := g.move(userCtx, user, action.ID, store.PendingApproved, store.PendingUpdate{
		State:      store.PendingExecuted,
		ExecutedAt: &done,
		ResultJSON: resultJSON,
	})
	if err != nil {
		return store.PendingAction{}, err
	}
	status := store.ToolCallStatusExecuted
	if res.Truncated {
		status = store.ToolCallStatusTruncated
	}
	g.completeToolCall(userCtx, user, action.ToolCallID, status, resultJSON, "", latency)
	slog.InfoContext(userCtx, "critical tool executed",
		"action_id", executed.ID, "tool", action.ToolName, "latency_ms", latency.Milliseconds())
	g.note(userCtx, user, executed.ConversationID, fmt.Sprintf(noteExecuted, executed.ID))
	return executed, nil
}

// fail marks an approved action failed and returns the cause as the error.
func (g *Gate) fail(ctx context.Context, user identity.UserID, action store.PendingAction, latency time.Duration, stage string, cause error) (store.PendingAction, error) {
	done := g.instant()
	failed, err := g.move(ctx, user, action.ID, store.PendingApproved, store.PendingUpdate{
		State:      store.PendingFailed,
		ExecutedAt: &done,
		Error:      cause.Error(),
	})
	if err != nil {
		return store.PendingAction{}, err
	}
	g.completeToolCall(ctx, user, action.ToolCallID, store.ToolCallStatusError, nil, cause.Error(), latency)
	slog.WarnContext(ctx, "critical tool failed",
		"action_id", failed.ID, "tool", action.ToolName, "latency_ms", latency.Milliseconds(),
		"reason", classifyFailure(stage, cause))
	g.note(ctx, user, failed.ConversationID, fmt.Sprintf(noteFailed, failed.ID))
	return failed, cause
}

// FailureReasoner is implemented by tool errors that expose a bounded, static failure code for
// structured logs and user-facing failure notices without leaking raw untrusted error text.
type FailureReasoner interface {
	FailureReason() string
}

var allowedFailureReasons = map[string]string{
	"source_uidvalidity_mismatch": "source mailbox changed since proposal",
	"source_not_found":            "source message or attachment no longer exists",
	"source_integrity_mismatch":   "source attachment changed since proposal",
	"attachment_cap_exceeded":     "attachment size or count limit exceeded",
	"target_smtp_rejected":        "SMTP server rejected message",
	"source_imap_error":           "could not fetch source attachment from IMAP",
}

// FailureUserReason returns a static user-safe explanation when cause implements FailureReasoner
// with an allowlisted failure code, or empty string otherwise.
func FailureUserReason(cause error) string {
	var r FailureReasoner
	if errors.As(cause, &r) {
		if msg, ok := allowedFailureReasons[r.FailureReason()]; ok {
			return msg
		}
	}
	return ""
}

// classifyFailure maps a critical tool failure to a content-free reason for structured logs so
// untrusted tool error text is never emitted to application logs.
func classifyFailure(stage string, cause error) string {
	switch stage {
	case "lookup":
		if errors.Is(cause, tools.ErrNotFound) {
			return "tool_not_found"
		}
		return "lookup_error"
	case "encode_result":
		return "encode_error"
	default:
		var r FailureReasoner
		if errors.As(cause, &r) {
			if _, ok := allowedFailureReasons[r.FailureReason()]; ok {
				return r.FailureReason()
			}
		}
		switch {
		case errors.Is(cause, context.DeadlineExceeded):
			return "timeout"
		case errors.Is(cause, context.Canceled):
			return "canceled"
		case errors.Is(cause, tools.ErrValidation):
			return "validation_error"
		default:
			return "execution_error"
		}
	}
}

func (g *Gate) completeToolCall(ctx context.Context, user identity.UserID, toolCallID *int64, status string, resultJSON json.RawMessage, errText string, latency time.Duration) {
	if toolCallID == nil {
		return
	}
	if err := g.store.CompleteToolCall(ctx, user, *toolCallID, status, resultJSON, errText, latency); err != nil {
		slog.ErrorContext(ctx, "linked tool call not updated", "tool_call_id", *toolCallID, "error", err)
	}
}

// note records an outcome in the action's originating conversation (or the user's open Telegram
// conversation when ConversationID is nil).
func (g *Gate) note(ctx context.Context, user identity.UserID, convID *int64, text string) {
	recordNote(ctx, g.store, user, convID, text)
}

// recordNote appends an outcome to convID (or the user's open Telegram conversation when nil), so
// the model reads it on its next turn. The decision is already final, so a failure to record it is
// logged rather than returned.
func recordNote(ctx context.Context, st store.Store, user identity.UserID, convID *int64, text string) {
	if convID != nil {
		if _, err := st.AppendMessage(ctx, user, *convID, model.RoleSystem, text); err != nil {
			slog.ErrorContext(ctx, "outcome not recorded in conversation", "error", err)
		}
		return
	}
	conv, err := st.ActiveConversation(ctx, user)
	if err == nil {
		_, err = st.AppendMessage(ctx, user, conv.ID, model.RoleSystem, text)
	}
	if err != nil {
		slog.ErrorContext(ctx, "outcome not recorded in conversation", "error", err)
	}
}

// move changes an action's state from from to update.State and returns the stored action. It
// returns ErrNoPendingAction when the action is no longer in from.
func (g *Gate) move(ctx context.Context, user identity.UserID, id, from string, update store.PendingUpdate) (store.PendingAction, error) {
	ok, err := g.store.UpdatePendingAction(ctx, user, id, from, update)
	if err != nil {
		return store.PendingAction{}, fmt.Errorf("update pending action: %w", err)
	}
	if !ok {
		return store.PendingAction{}, ErrNoPendingAction
	}
	action, err := g.store.GetPendingAction(ctx, user, id)
	if err != nil {
		return store.PendingAction{}, fmt.Errorf("reload pending action: %w", err)
	}
	return action, nil
}

// instant returns the current time at the precision the database keeps, so stored times compare
// equal to the returned ones.
func (g *Gate) instant() time.Time {
	return g.now().UTC().Truncate(time.Microsecond)
}

// SweepStale fails every action approved more than staleAfter before now for each active user, and
// returns how many it failed. For each one, the owner's conversation records that the outcome is
// unknown, and the owner is told in the card's chat through out. A nil out sends no notices. A
// failed action is never executed again.
func SweepStale(ctx context.Context, st store.Store, out Notifier, now time.Time, staleAfter time.Duration) (int64, error) {
	ctx = obs.WithRequestID(ctx, obs.NewRequestID())
	users, err := st.ListActiveUsers(ctx)
	if err != nil {
		return 0, fmt.Errorf("list active users for approval sweep: %w", err)
	}
	cutoff := now.Add(-staleAfter)
	var (
		total    int64
		sweepErr error
	)
	for _, user := range users {
		owner := identity.WithUser(ctx, user)
		failed, err := st.FailStaleApprovals(owner, user, cutoff)
		if err != nil {
			slog.ErrorContext(owner, "user approval sweep failed", "error", err)
			sweepErr = errors.Join(sweepErr, fmt.Errorf("sweep user %d stale approvals: %w", user, err))
			continue
		}
		for _, f := range failed {
			slog.WarnContext(owner, "stale approval failed as outcome unknown", "action_id", f.ID)
			recordNote(owner, st, f.UserID, f.ConversationID, fmt.Sprintf(noteUnknown, f.ID))
			SendOutcomeNotice(owner, st, out, store.PendingAction{
				ID: f.ID, UserID: f.UserID, Preview: f.Preview, NotifyChatID: f.ChatID,
			})
		}
		total += int64(len(failed))
	}
	return total, sweepErr
}

// SendOutcomeNotice tells the owner of an action whose outcome is unknown, in the chat its card
// went to. The notice is marked delivered only once it was sent. A failure is logged, and the
// notice stays pending so that it is sent again on the owner's next message.
func SendOutcomeNotice(ctx context.Context, st store.Store, out Notifier, action store.PendingAction) {
	if out == nil {
		return
	}
	if action.NotifyChatID == 0 {
		slog.WarnContext(ctx, "outcome notice has no chat; conversation note only", "action_id", action.ID)
		return
	}
	if err := out.Notify(ctx, action.NotifyChatID, OutcomeNoticeText(action.Preview)); err != nil {
		slog.WarnContext(ctx, "outcome notice not sent; retried on next message", "action_id", action.ID, "error", err)
		return
	}
	if err := st.MarkOutcomeNoticed(ctx, action.UserID, action.ID, time.Now()); err != nil {
		slog.ErrorContext(ctx, "outcome notice delivered but not recorded", "action_id", action.ID, "error", err)
		return
	}
	slog.InfoContext(ctx, "outcome notice sent", "action_id", action.ID)
}

// CardSender delivers an approval card to the chat carried in ctx.
type CardSender interface {
	SendApprovalCard(ctx context.Context, action store.PendingAction) error
}

// RetryUnsentCards retries delivery of any proposed, unexpired approval cards whose CardSentAt is
// still nil (for example when Telegram was unreachable during an email turn). dmCtx resolves each
// user's Telegram DM chat into ctx.
func RetryUnsentCards(
	ctx context.Context,
	st store.Store,
	cards CardSender,
	dmCtx func(context.Context, identity.UserID) (context.Context, error),
	now time.Time,
) error {
	if cards == nil || dmCtx == nil {
		return nil
	}
	users, err := st.ListActiveUsers(ctx)
	if err != nil {
		return fmt.Errorf("list active users for unsent cards: %w", err)
	}
	var retryErr error
	for _, user := range users {
		owner := identity.WithUser(ctx, user)
		unsent, err := st.UnsentCards(owner, user, now)
		if err != nil {
			retryErr = errors.Join(retryErr, fmt.Errorf("list unsent cards for user %d: %w", user, err))
			continue
		}
		if len(unsent) == 0 {
			continue
		}
		cardCtx, err := dmCtx(owner, user)
		if err != nil {
			slog.WarnContext(owner, "cannot resolve dm chat for unsent cards", "error", err)
			continue
		}
		chatID, _ := channel.ChatFrom(cardCtx)
		for _, action := range unsent {
			if err := cards.SendApprovalCard(cardCtx, action); err != nil {
				slog.WarnContext(owner, "retry approval card failed", "action_id", action.ID, "error", err)
				continue
			}
			if err := st.MarkCardSent(owner, user, action.ID, chatID, now); err != nil {
				slog.WarnContext(owner, "retry approval card delivery not recorded", "action_id", action.ID, "error", err)
			}
		}
	}
	return retryErr
}

// RunCardRetries periodically calls RetryUnsentCards until ctx is canceled.
func RunCardRetries(
	ctx context.Context,
	st store.Store,
	cards CardSender,
	dmCtx func(context.Context, identity.UserID) (context.Context, error),
	every time.Duration,
) {
	if cards == nil || dmCtx == nil || every <= 0 {
		return
	}
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	for {
		tickCtx := obs.WithRequestID(ctx, obs.NewRequestID())
		if err := RetryUnsentCards(tickCtx, st, cards, dmCtx, time.Now()); err != nil && ctx.Err() == nil {
			slog.WarnContext(tickCtx, "retry unsent approval cards failed", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// RunSweeps runs SweepStale now and then every interval until ctx is done. A failed sweep is logged
// and tried again at the next interval.
func RunSweeps(ctx context.Context, st store.Store, out Notifier, staleAfter, every time.Duration) {
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	for {
		n, err := SweepStale(ctx, st, out, time.Now(), staleAfter)
		if n > 0 {
			slog.WarnContext(ctx, "stale approvals failed as outcome unknown", "count", n)
		}
		if err != nil && ctx.Err() == nil {
			slog.ErrorContext(ctx, "approval sweep failed", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// ArgsHash returns the hex SHA-256 that binds an action to its user, tool name and exact argument
// bytes. Each variable part is length-prefixed, so no two inputs share a hash by splitting
// differently.
func ArgsHash(user identity.UserID, tool string, args json.RawMessage) string {
	h := sha256.New()
	fmt.Fprintf(h, "%d\x00%d\x00%s\x00", user, len(tool), tool)
	h.Write(args)
	return hex.EncodeToString(h.Sum(nil))
}

// ArgsHashWithBound extends ArgsHash to cover optional BoundJSON metadata while preserving exact
// 3-tuple ArgsHash compatibility when bound is empty or nil.
func ArgsHashWithBound(user identity.UserID, tool string, args, bound json.RawMessage) string {
	if len(bound) == 0 {
		return ArgsHash(user, tool, args)
	}
	h := sha256.New()
	fmt.Fprintf(h, "bound\x00%d\x00%d\x00%s\x00%d\x00", user, len(tool), tool, len(args))
	h.Write(args)
	fmt.Fprintf(h, "\x00%d\x00", len(bound))
	h.Write(bound)
	return hex.EncodeToString(h.Sum(nil))
}

// newID returns 128 random bits in hex. Random rather than sequential, so IDs cannot be guessed.
func newID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("random action ID: %w", err)
	}
	return hex.EncodeToString(b[:]), nil
}
