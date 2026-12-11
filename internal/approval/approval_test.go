package approval

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/epierre/nestor/internal/channel"
	"github.com/epierre/nestor/internal/identity"
	"github.com/epierre/nestor/internal/model"
	"github.com/epierre/nestor/internal/obs"
	"github.com/epierre/nestor/internal/store"
	"github.com/epierre/nestor/internal/testutil"
	"github.com/epierre/nestor/internal/tools"
)

var actionID = regexp.MustCompile(`^[0-9a-f]{32}$`)

const testTTL = 24 * time.Hour

var (
	testArgs = json.RawMessage(`{"text": "Dentist at 3pm"}`)
	testUser = identity.UserID(1)
	other    = identity.UserID(2)
)

// harness wires a Gate to a fake store and a registry holding notify_self, which counts its sends.
type harness struct {
	st    *testutil.FakeStore
	gate  *Gate
	tool  tools.Tool
	now   time.Time
	sends int
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	h := &harness{st: testutil.NewFakeStore(), now: time.Date(2026, 11, 14, 9, 0, 0, 0, time.UTC)}
	reg := tools.NewRegistry()
	sender := func(context.Context, identity.UserID, string) error {
		h.sends++
		return nil
	}
	if err := reg.Register(tools.NewNotifySelfTool(sender)); err != nil {
		t.Fatalf("Register: %v", err)
	}
	tool, err := reg.Lookup("notify_self")
	if err != nil {
		t.Fatalf("Lookup: %v", err)
	}
	h.tool = tool
	h.gate = New(h.st, reg, testTTL)
	h.gate.now = func() time.Time { return h.now }
	return h
}

func (h *harness) propose(t *testing.T, user identity.UserID) store.PendingAction {
	t.Helper()
	action, err := h.gate.Propose(identity.WithUser(context.Background(), user), user, h.tool, testArgs)
	if err != nil {
		t.Fatalf("Propose: %v", err)
	}
	return action
}

func (h *harness) decide(user identity.UserID, id string, decision Decision) (store.PendingAction, error) {
	return h.gate.Decide(identity.WithUser(context.Background(), user), user, id, decision)
}

func (h *harness) stored(t *testing.T, user identity.UserID, id string) store.PendingAction {
	t.Helper()
	for _, a := range h.st.PendingActions(user) {
		if a.ID == id {
			return a
		}
	}
	t.Fatalf("no stored action %s for user %d", id, user)
	return store.PendingAction{}
}

func TestProposeStoresPendingAction(t *testing.T) {
	h := newHarness(t)
	action := h.propose(t, testUser)

	stored := h.stored(t, testUser, action.ID)
	if !actionID.MatchString(stored.ID) {
		t.Errorf("ID %q is not 32 lowercase hex digits", stored.ID)
	}
	if stored.UserID != testUser || stored.ToolName != "notify_self" {
		t.Errorf("owner or tool: got user %d tool %q", stored.UserID, stored.ToolName)
	}
	if string(stored.ArgsJSON) != string(testArgs) {
		t.Errorf("args: got %s, want %s", stored.ArgsJSON, testArgs)
	}
	preview, err := h.tool.Preview(testArgs)
	if err != nil {
		t.Fatalf("Preview: %v", err)
	}
	if stored.Preview != preview {
		t.Errorf("preview: got %q, want %q", stored.Preview, preview)
	}
	if stored.State != store.PendingProposed {
		t.Errorf("state: got %q, want proposed", stored.State)
	}
	if stored.ArgsHash != ArgsHash(testUser, "notify_self", testArgs) {
		t.Error("args hash does not match ArgsHash(user, tool, args)")
	}
	if stored.ExpiresAt.Sub(stored.CreatedAt) != testTTL {
		t.Errorf("expiry: got %v after creation, want %v", stored.ExpiresAt.Sub(stored.CreatedAt), testTTL)
	}
}

func TestArgsHashBindsUserToolAndArgs(t *testing.T) {
	base := ArgsHash(testUser, "notify_self", testArgs)

	tests := []struct {
		name string
		hash string
	}{
		{"other user", ArgsHash(2, "notify_self", testArgs)},
		{"other tool", ArgsHash(testUser, "other_tool", testArgs)},
		{"other args", ArgsHash(testUser, "notify_self", json.RawMessage(`{"text": "Dentist at 4pm"}`))},
		{"reformatted args", ArgsHash(testUser, "notify_self", json.RawMessage(`{"text":"Dentist at 3pm"}`))},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.hash == base {
				t.Errorf("hash unchanged when %s", tt.name)
			}
		})
	}
	if ArgsHash(testUser, "notify_self", testArgs) != base {
		t.Error("hash is not stable for identical input")
	}
}

func TestProposeRefusesNonCritical(t *testing.T) {
	h := newHarness(t)
	ctx := identity.WithUser(context.Background(), testUser)

	_, err := h.gate.Propose(ctx, testUser, tools.NewCurrentTimeTool(), json.RawMessage(`{}`))
	if !errors.Is(err, ErrNotCritical) {
		t.Errorf("err = %v, want ErrNotCritical", err)
	}
	if n := len(h.st.PendingActions(testUser)); n != 0 {
		t.Errorf("stored %d pending actions, want 0", n)
	}
}

func TestProposeIDsNotSequential(t *testing.T) {
	h := newHarness(t)
	first := h.propose(t, testUser)
	second := h.propose(t, testUser)

	if first.ID == second.ID {
		t.Fatal("two proposals share an ID")
	}
	a, _ := new(big.Int).SetString(first.ID, 16)
	b, _ := new(big.Int).SetString(second.ID, 16)
	if new(big.Int).Sub(b, a).CmpAbs(big.NewInt(1)) == 0 {
		t.Errorf("IDs %s and %s are adjacent", first.ID, second.ID)
	}
}

func TestApproveExecutesOnce(t *testing.T) {
	h := newHarness(t)
	action := h.propose(t, testUser)

	t.Run("approve executes once", func(t *testing.T) {
		got, err := h.decide(testUser, action.ID, Approve)
		if err != nil {
			t.Fatalf("Decide: %v", err)
		}
		if got.State != store.PendingExecuted {
			t.Errorf("state: got %q, want executed", got.State)
		}
		if h.sends != 1 {
			t.Errorf("tool ran %d times, want 1", h.sends)
		}
		if stored := h.stored(t, testUser, action.ID); stored.State != store.PendingExecuted || stored.ExecutedAt == nil {
			t.Errorf("stored state %q executed_at %v, want executed with a time", stored.State, stored.ExecutedAt)
		}
	})

	t.Run("double tap executes once", func(t *testing.T) {
		_, err := h.decide(testUser, action.ID, Approve)
		if !errors.Is(err, ErrNoPendingAction) {
			t.Errorf("second tap: err = %v, want ErrNoPendingAction", err)
		}
		if h.sends != 1 {
			t.Errorf("tool ran %d times after double tap, want 1", h.sends)
		}
	})
}

func TestExpiredNotExecuted(t *testing.T) {
	h := newHarness(t)
	action := h.propose(t, testUser)
	h.now = h.now.Add(testTTL + time.Second)

	_, err := h.decide(testUser, action.ID, Approve)
	if !errors.Is(err, ErrExpired) {
		t.Errorf("err = %v, want ErrExpired", err)
	}
	if h.sends != 0 {
		t.Errorf("tool ran %d times after expiry, want 0", h.sends)
	}
	if state := h.stored(t, testUser, action.ID).State; state != store.PendingExpired {
		t.Errorf("state: got %q, want expired", state)
	}
}

func TestTamperedArgsRefused(t *testing.T) {
	h := newHarness(t)
	action := h.propose(t, testUser)
	h.st.TamperPendingAction(action.ID, json.RawMessage(`{"text": "Pay everyone"}`))

	_, err := h.decide(testUser, action.ID, Approve)
	if !errors.Is(err, ErrIntegrity) {
		t.Errorf("err = %v, want ErrIntegrity", err)
	}
	if h.sends != 0 {
		t.Errorf("tool ran %d times on tampered args, want 0", h.sends)
	}
	stored := h.stored(t, testUser, action.ID)
	if stored.State != store.PendingFailed || stored.Error == "" {
		t.Errorf("stored state %q error %q, want failed with a message", stored.State, stored.Error)
	}
}

func TestOtherUsersActionBehavesLikeUnknown(t *testing.T) {
	h := newHarness(t)
	action := h.propose(t, testUser)

	t.Run("other user's approval", func(t *testing.T) {
		_, err := h.decide(other, action.ID, Approve)
		if !errors.Is(err, ErrNoPendingAction) {
			t.Errorf("err = %v, want ErrNoPendingAction", err)
		}
		if state := h.stored(t, testUser, action.ID).State; state != store.PendingProposed {
			t.Errorf("owner's action state %q, want proposed", state)
		}
	})

	t.Run("stranger callback with unknown ID", func(t *testing.T) {
		_, err := h.decide(other, "00000000000000000000000000000000", Approve)
		if !errors.Is(err, ErrNoPendingAction) {
			t.Errorf("err = %v, want ErrNoPendingAction", err)
		}
	})

	if h.sends != 0 {
		t.Errorf("tool ran %d times for a stranger, want 0", h.sends)
	}
}

func TestRejectNeverExecutes(t *testing.T) {
	h := newHarness(t)
	action := h.propose(t, testUser)

	got, err := h.decide(testUser, action.ID, Reject)
	if err != nil {
		t.Fatalf("Decide: %v", err)
	}
	if got.State != store.PendingRejected {
		t.Errorf("state: got %q, want rejected", got.State)
	}
	if h.sends != 0 {
		t.Errorf("tool ran %d times after rejection, want 0", h.sends)
	}
	if _, err := h.decide(testUser, action.ID, Approve); !errors.Is(err, ErrNoPendingAction) {
		t.Errorf("approve after reject: err = %v, want ErrNoPendingAction", err)
	}
}

// approveButStall records an approval without running it, as a crash after the claim would leave it.
func (h *harness) approveButStall(t *testing.T, user identity.UserID, id string) {
	t.Helper()
	claimed := h.gate.instant()
	ok, err := h.st.UpdatePendingAction(identity.WithUser(context.Background(), user), user, id,
		store.PendingProposed, store.PendingUpdate{State: store.PendingApproved, DecidedAt: &claimed})
	if err != nil || !ok {
		t.Fatalf("stall approval: ok=%v err=%v", ok, err)
	}
}

func TestStaleApprovedFailedAsUnknown(t *testing.T) {
	h := newHarness(t)
	action := h.propose(t, testUser)
	h.approveButStall(t, testUser, action.ID)

	n, err := SweepStale(context.Background(), h.st, nil, h.now.Add(10*time.Minute), 5*time.Minute)
	if err != nil {
		t.Fatalf("SweepStale: %v", err)
	}
	if n != 1 {
		t.Errorf("swept %d actions, want 1", n)
	}
	stored := h.stored(t, testUser, action.ID)
	if stored.State != store.PendingFailed || stored.Error != ErrOutcomeUnknown.Error() {
		t.Errorf("state %q error %q, want failed with the outcome-unknown error", stored.State, stored.Error)
	}
}

func TestFreshApprovedLeftAlone(t *testing.T) {
	h := newHarness(t)
	action := h.propose(t, testUser)
	h.approveButStall(t, testUser, action.ID)

	n, err := SweepStale(context.Background(), h.st, nil, h.now.Add(time.Minute), 5*time.Minute)
	if err != nil {
		t.Fatalf("SweepStale: %v", err)
	}
	if n != 0 {
		t.Errorf("swept %d actions, want 0", n)
	}
	if state := h.stored(t, testUser, action.ID).State; state != store.PendingApproved {
		t.Errorf("state %q, want approved", state)
	}
}

func TestStaleApprovedNeverReExecuted(t *testing.T) {
	h := newHarness(t)
	action := h.propose(t, testUser)
	h.approveButStall(t, testUser, action.ID)
	if _, err := SweepStale(context.Background(), h.st, nil, h.now.Add(10*time.Minute), 5*time.Minute); err != nil {
		t.Fatalf("SweepStale: %v", err)
	}

	if _, err := h.decide(testUser, action.ID, Approve); !errors.Is(err, ErrNoPendingAction) {
		t.Errorf("approve after sweep: err = %v, want ErrNoPendingAction", err)
	}
	if h.sends != 0 {
		t.Errorf("tool ran %d times, want 0", h.sends)
	}
}

// systemNotes returns the system messages in the user's open conversation, which is where the
// model reads outcomes from.
func (h *harness) systemNotes(t *testing.T, user identity.UserID) []string {
	t.Helper()
	ctx := identity.WithUser(context.Background(), user)
	conv, err := h.st.ActiveConversation(ctx, user)
	if err != nil {
		t.Fatalf("ActiveConversation: %v", err)
	}
	msgs, err := h.st.RecentMessages(ctx, user, conv.ID, 100)
	if err != nil {
		t.Fatalf("RecentMessages: %v", err)
	}
	var notes []string
	for _, m := range msgs {
		if m.Role == model.RoleSystem {
			notes = append(notes, m.Content)
		}
	}
	return notes
}

func TestOutcomeRecordedInConversation(t *testing.T) {
	tests := []struct {
		name     string
		run      func(t *testing.T, h *harness, id string)
		contains string
	}{
		{"rejected", func(t *testing.T, h *harness, id string) {
			if _, err := h.decide(testUser, id, Reject); err != nil {
				t.Fatalf("Decide: %v", err)
			}
		}, "was rejected"},
		{"executed", func(t *testing.T, h *harness, id string) {
			if _, err := h.decide(testUser, id, Approve); err != nil {
				t.Fatalf("Decide: %v", err)
			}
		}, "was approved and ran"},
		{"expired", func(t *testing.T, h *harness, id string) {
			h.now = h.now.Add(testTTL + time.Second)
			if _, err := h.decide(testUser, id, Approve); !errors.Is(err, ErrExpired) {
				t.Fatalf("Decide: %v, want ErrExpired", err)
			}
		}, "expired"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newHarness(t)
			action := h.propose(t, testUser)
			tt.run(t, h, action.ID)

			notes := h.systemNotes(t, testUser)
			if len(notes) != 1 {
				t.Fatalf("got %d system notes %q, want 1", len(notes), notes)
			}
			if !strings.Contains(notes[0], action.ID) || !strings.Contains(notes[0], tt.contains) {
				t.Errorf("note %q, want the action ID and %q", notes[0], tt.contains)
			}
			if strings.Contains(notes[0], "Dentist") {
				t.Errorf("note %q carries arguments; it must name only the action and outcome", notes[0])
			}
		})
	}
}

func TestNewProposalSupersedesEarlierOfSameTool(t *testing.T) {
	h := newHarness(t)
	first := h.propose(t, testUser)
	second := h.propose(t, testUser)

	if state := h.stored(t, testUser, first.ID).State; state != store.PendingSuperseded {
		t.Errorf("earlier action state %q, want superseded", state)
	}
	if got := h.stored(t, testUser, first.ID).SupersededBy; got != second.ID {
		t.Errorf("superseded_by %q, want %s", got, second.ID)
	}
	if state := h.stored(t, testUser, second.ID).State; state != store.PendingProposed {
		t.Errorf("replacement state %q, want proposed", state)
	}

	if _, err := h.decide(testUser, first.ID, Approve); !errors.Is(err, ErrNoPendingAction) {
		t.Errorf("approving superseded action: err = %v, want ErrNoPendingAction", err)
	}
	if h.sends != 0 {
		t.Errorf("tool ran %d times, want 0 (replacement needs its own approval)", h.sends)
	}
}

func TestSupersedeLeavesOtherUsersActionsAlone(t *testing.T) {
	h := newHarness(t)
	theirs := h.propose(t, other)
	h.propose(t, testUser)

	if state := h.stored(t, other, theirs.ID).State; state != store.PendingProposed {
		t.Errorf("other user's action state %q, want proposed", state)
	}
}

func TestSameTurnProposalsStayProposed(t *testing.T) {
	h := newHarness(t)
	turn1 := WithTurn(identity.WithUser(context.Background(), testUser))
	first, err := h.gate.Propose(turn1, testUser, h.tool, json.RawMessage(`{"text": "First"}`))
	if err != nil {
		t.Fatalf("first Propose: %v", err)
	}
	second, err := h.gate.Propose(turn1, testUser, h.tool, json.RawMessage(`{"text": "Second"}`))
	if err != nil {
		t.Fatalf("second Propose: %v", err)
	}

	if got := h.stored(t, testUser, first.ID).State; got != store.PendingProposed {
		t.Errorf("first same-turn state %q, want proposed", got)
	}
	if got := h.stored(t, testUser, second.ID).State; got != store.PendingProposed {
		t.Errorf("second same-turn state %q, want proposed", got)
	}

	// A replacement in a later turn supersedes both earlier proposals.
	turn2 := WithTurn(identity.WithUser(context.Background(), testUser))
	third, err := h.gate.Propose(turn2, testUser, h.tool, json.RawMessage(`{"text": "Replacement"}`))
	if err != nil {
		t.Fatalf("third Propose: %v", err)
	}
	for _, id := range []string{first.ID, second.ID} {
		got := h.stored(t, testUser, id)
		if got.State != store.PendingSuperseded || got.SupersededBy != third.ID {
			t.Errorf("action %s state %q superseded_by %q, want superseded by %s", id, got.State, got.SupersededBy, third.ID)
		}
		if _, err := h.decide(testUser, id, Approve); !errors.Is(err, ErrNoPendingAction) {
			t.Errorf("approving superseded %s: err = %v, want ErrNoPendingAction", id, err)
		}
	}
	if got := h.stored(t, testUser, third.ID).State; got != store.PendingProposed {
		t.Errorf("third state %q, want proposed", got)
	}
}

func TestUnsentCardsAreRetriedUntilMarked(t *testing.T) {
	h := newHarness(t)
	action := h.propose(t, testUser)
	ctx := identity.WithUser(context.Background(), testUser)

	unsent, err := h.st.UnsentCards(ctx, testUser, h.now)
	if err != nil {
		t.Fatalf("UnsentCards: %v", err)
	}
	if len(unsent) != 1 || unsent[0].ID != action.ID {
		t.Fatalf("unsent %+v, want the new action", unsent)
	}
	if err := h.st.MarkCardSent(ctx, testUser, action.ID, 0, h.now); err != nil {
		t.Fatalf("MarkCardSent: %v", err)
	}
	unsent, _ = h.st.UnsentCards(ctx, testUser, h.now)
	if len(unsent) != 0 {
		t.Errorf("unsent after marking %+v, want none", unsent)
	}
}

func TestExpiredActionsGetNoCardRetry(t *testing.T) {
	h := newHarness(t)
	h.propose(t, testUser)
	ctx := identity.WithUser(context.Background(), testUser)

	unsent, err := h.st.UnsentCards(ctx, testUser, h.now.Add(testTTL+time.Second))
	if err != nil {
		t.Fatalf("UnsentCards: %v", err)
	}
	if len(unsent) != 0 {
		t.Errorf("unsent %+v, want none after expiry", unsent)
	}
}

func TestApproveAfterRestartExecutesOnce(t *testing.T) {
	h := newHarness(t)
	action := h.propose(t, testUser)

	// A restart is a new Gate over the same store, as in the agent tests.
	restarted := New(h.st, h.gate.tools, testTTL)
	restarted.now = h.gate.now
	got, err := restarted.Decide(identity.WithUser(context.Background(), testUser), testUser, action.ID, Approve)
	if err != nil {
		t.Fatalf("Decide after restart: %v", err)
	}
	if got.State != store.PendingExecuted || h.sends != 1 {
		t.Errorf("state %q, tool ran %d times; want executed once", got.State, h.sends)
	}
}

func TestExecutedActionKeepsItsAuditTrail(t *testing.T) {
	h := newHarness(t)
	action := h.propose(t, testUser)
	if _, err := h.decide(testUser, action.ID, Approve); err != nil {
		t.Fatalf("Decide: %v", err)
	}

	stored := h.stored(t, testUser, action.ID)
	if stored.UserID != testUser || stored.State != store.PendingExecuted {
		t.Errorf("owner %d state %q, want user %d executed", stored.UserID, stored.State, testUser)
	}
	if stored.CreatedAt.IsZero() || stored.DecidedAt == nil || stored.ExecutedAt == nil {
		t.Errorf("timestamps proposed %v decided %v executed %v, want all set", stored.CreatedAt, stored.DecidedAt, stored.ExecutedAt)
	}
	if len(stored.ResultJSON) == 0 {
		t.Error("result not recorded")
	}
}

// fakeNotifier records the notices sent to chats, and fails them when err is set.
type fakeNotifier struct {
	sent []notice
	err  error
}

type notice struct {
	chat int64
	text string
}

func (f *fakeNotifier) Notify(_ context.Context, chatID int64, text string) error {
	if f.err != nil {
		return f.err
	}
	f.sent = append(f.sent, notice{chat: chatID, text: text})
	return nil
}

// stallWithCard proposes an action, records its card in chat, and leaves it approved without an
// outcome, as a crash after the claim would.
func (h *harness) stallWithCard(t *testing.T, user identity.UserID, chat int64) store.PendingAction {
	t.Helper()
	action := h.propose(t, user)
	ctx := identity.WithUser(context.Background(), user)
	if err := h.st.MarkCardSent(ctx, user, action.ID, chat, h.now); err != nil {
		t.Fatalf("MarkCardSent: %v", err)
	}
	h.approveButStall(t, user, action.ID)
	return action
}

func TestStaleApprovalNoticeSentToCardChat(t *testing.T) {
	h := newHarness(t)
	action := h.stallWithCard(t, testUser, 900)
	notifier := &fakeNotifier{}

	if _, err := SweepStale(context.Background(), h.st, notifier, h.now.Add(10*time.Minute), 5*time.Minute); err != nil {
		t.Fatalf("SweepStale: %v", err)
	}

	if len(notifier.sent) != 1 || notifier.sent[0].chat != 900 {
		t.Fatalf("notices %+v, want one to the card chat 900", notifier.sent)
	}
	text := notifier.sent[0].text
	if !strings.Contains(text, "Notify yourself: Dentist at 3pm") || !strings.Contains(text, "Outcome unknown") {
		t.Errorf("notice %q, want the preview and that the outcome is unknown", text)
	}
	if notes := h.systemNotes(t, testUser); len(notes) != 1 || !strings.Contains(notes[0], action.ID) {
		t.Errorf("conversation notes %q, want one note naming the action", notes)
	}
	if got := h.stored(t, testUser, action.ID); got.OutcomeNoticeSentAt == nil {
		t.Error("notice delivered but not marked as sent")
	}
}

func TestNoChatRecordedGetsNoteOnly(t *testing.T) {
	h := newHarness(t)
	action := h.propose(t, testUser)
	h.approveButStall(t, testUser, action.ID)
	notifier := &fakeNotifier{}

	if _, err := SweepStale(context.Background(), h.st, notifier, h.now.Add(10*time.Minute), 5*time.Minute); err != nil {
		t.Fatalf("SweepStale: %v", err)
	}

	if len(notifier.sent) != 0 {
		t.Errorf("sent %+v with no chat recorded, want nothing", notifier.sent)
	}
	if notes := h.systemNotes(t, testUser); len(notes) != 1 {
		t.Errorf("conversation notes %q, want the note", notes)
	}
}

func TestFailedNoticeStaysUnnotified(t *testing.T) {
	h := newHarness(t)
	action := h.stallWithCard(t, testUser, 900)
	notifier := &fakeNotifier{err: errors.New("telegram down")}

	if _, err := SweepStale(context.Background(), h.st, notifier, h.now.Add(10*time.Minute), 5*time.Minute); err != nil {
		t.Fatalf("SweepStale: %v", err)
	}

	if got := h.stored(t, testUser, action.ID); got.State != store.PendingFailed || got.OutcomeNoticeSentAt != nil {
		t.Errorf("state %q noticed %v, want failed and not noticed", got.State, got.OutcomeNoticeSentAt)
	}
	ctx := identity.WithUser(context.Background(), testUser)
	if waiting, _ := h.st.UnnotifiedOutcomes(ctx, testUser); len(waiting) != 1 {
		t.Errorf("unnotified outcomes %+v, want the failed notice kept for the next message", waiting)
	}
}

// storedTitleTool is critical. Its generic preview names only the arguments, and its context
// preview names the stored title the arguments refer to.
type storedTitleTool struct{}

func (storedTitleTool) Name() string            { return "stored_title" }
func (storedTitleTool) Description() string     { return "Deletes a titled thing." }
func (storedTitleTool) Schema() json.RawMessage { return json.RawMessage(`{"type":"object"}`) }
func (storedTitleTool) Risk() tools.Risk        { return tools.RiskCritical }
func (storedTitleTool) Execute(context.Context, json.RawMessage) (tools.Result, error) {
	return tools.Result{Content: "gone"}, nil
}
func (storedTitleTool) Preview(json.RawMessage) (string, error) { return "Delete item 7", nil }
func (storedTitleTool) PreviewFor(ctx context.Context, _ json.RawMessage) (string, error) {
	if _, err := identity.UserFrom(ctx); err != nil {
		return "", err
	}
	return "Delete: Renew passport", nil
}

func TestProposalPreviewUsesStoredData(t *testing.T) {
	h := newHarness(t)
	ctx := identity.WithUser(context.Background(), testUser)
	action, err := h.gate.Propose(ctx, testUser, storedTitleTool{}, json.RawMessage(`{"id": 7}`))
	if err != nil {
		t.Fatalf("Propose: %v", err)
	}
	if action.Preview != "Delete: Renew passport" {
		t.Errorf("preview %q, want the stored title from PreviewFor", action.Preview)
	}
}

// sweepSpyStore records per-user FailStaleApprovals calls and can fail one user's sweep.
type sweepSpyStore struct {
	*testutil.FakeStore
	failUser identity.UserID
	failErr  error
	calls    []identity.UserID
}

func (s *sweepSpyStore) FailStaleApprovals(ctx context.Context, user identity.UserID, cutoff time.Time) ([]store.FailedApproval, error) {
	if err := store.RequireUser(ctx, user); err != nil {
		return nil, err
	}
	s.calls = append(s.calls, user)
	if user == s.failUser && s.failErr != nil {
		return nil, s.failErr
	}
	return s.FakeStore.FailStaleApprovals(ctx, user, cutoff)
}

func TestSweepScopesQueriesPerActiveUser(t *testing.T) {
	t.Run("scopes each user separately", func(t *testing.T) {
		h := newHarness(t)
		h.stallWithCard(t, testUser, 900)
		h.stallWithCard(t, other, 901)
		spy := &sweepSpyStore{FakeStore: h.st}
		notifier := &fakeNotifier{}

		n, err := SweepStale(context.Background(), spy, notifier, h.now.Add(10*time.Minute), 5*time.Minute)
		if err != nil {
			t.Fatalf("SweepStale: %v", err)
		}
		if n != 2 {
			t.Errorf("swept %d actions, want 2", n)
		}
		if len(spy.calls) != 2 || spy.calls[0] != testUser || spy.calls[1] != other {
			t.Errorf("FailStaleApprovals calls = %v, want [%d %d]", spy.calls, testUser, other)
		}
		if len(notifier.sent) != 2 || notifier.sent[0].chat != 900 || notifier.sent[1].chat != 901 {
			t.Errorf("notices %+v, want one per active user's chat", notifier.sent)
		}
	})

	t.Run("continues across active users when one user fails", func(t *testing.T) {
		h := newHarness(t)
		h.stallWithCard(t, testUser, 900)
		bAction := h.stallWithCard(t, other, 901)
		boom := errors.New("row lock timeout")
		spy := &sweepSpyStore{FakeStore: h.st, failUser: testUser, failErr: boom}
		notifier := &fakeNotifier{}

		n, err := SweepStale(context.Background(), spy, notifier, h.now.Add(10*time.Minute), 5*time.Minute)
		if !errors.Is(err, boom) {
			t.Fatalf("err = %v, want %v", err, boom)
		}
		if n != 1 {
			t.Errorf("swept %d actions, want 1 for the healthy user", n)
		}
		if got := h.stored(t, other, bAction.ID); got.State != store.PendingFailed {
			t.Errorf("other user's action state %q, want failed", got.State)
		}
		if len(notifier.sent) != 1 || notifier.sent[0].chat != 901 {
			t.Errorf("notices %+v, want other user's notice sent to chat 901", notifier.sent)
		}
	})
}

func TestSweepSkipsDisabledUser(t *testing.T) {
	h := newHarness(t)
	h.st.AddIdentity("telegram", "100", testUser)
	h.st.AddIdentity("telegram", "200", other)
	disabledAction := h.stallWithCard(t, testUser, 900)
	activeAction := h.stallWithCard(t, other, 901)
	h.st.DisableIdentity("telegram", "100")
	notifier := &fakeNotifier{}

	n, err := SweepStale(context.Background(), h.st, notifier, h.now.Add(10*time.Minute), 5*time.Minute)
	if err != nil {
		t.Fatalf("SweepStale: %v", err)
	}
	if n != 1 {
		t.Errorf("swept %d actions, want 1 (only active user)", n)
	}
	if len(notifier.sent) != 1 || notifier.sent[0].chat != 901 {
		t.Errorf("notices %+v, want only active user's chat 901", notifier.sent)
	}
	if got := h.stored(t, testUser, disabledAction.ID); got.State != store.PendingApproved {
		t.Errorf("disabled user's action state %q, want untouched approved", got.State)
	}
	if got := h.stored(t, other, activeAction.ID); got.State != store.PendingFailed {
		t.Errorf("active user's action state %q, want failed", got.State)
	}
}

func TestApproveUpdatesLinkedToolCall(t *testing.T) {
	t.Run("executed updates status, result and latency", func(t *testing.T) {
		h := newHarness(t)
		ctx := identity.WithUser(context.Background(), testUser)
		conv, err := h.st.ActiveConversation(ctx, testUser)
		if err != nil {
			t.Fatalf("ActiveConversation: %v", err)
		}
		tcID, err := h.st.RecordToolCall(ctx, testUser, store.ToolCall{
			ConversationID: conv.ID,
			ToolName:       "notify_self",
			ArgsJSON:       testArgs,
			Risk:           tools.RiskCritical,
			Status:         store.ToolCallStatusProposed,
			StartedAt:      h.now,
		})
		if err != nil {
			t.Fatalf("RecordToolCall: %v", err)
		}
		action := h.propose(t, testUser)
		if err := h.st.LinkActionToolCall(ctx, testUser, action.ID, tcID); err != nil {
			t.Fatalf("LinkActionToolCall: %v", err)
		}

		if _, err := h.decide(testUser, action.ID, Approve); err != nil {
			t.Fatalf("Decide: %v", err)
		}
		calls := h.st.ToolCalls(testUser)
		if len(calls) != 1 {
			t.Fatalf("got %d tool calls, want 1", len(calls))
		}
		if calls[0].Status != store.ToolCallStatusExecuted || len(calls[0].ResultJSON) == 0 || calls[0].Error != "" {
			t.Errorf("tool call = %+v, want status executed with result and empty error", calls[0])
		}
	})

	t.Run("execution failure updates status and error", func(t *testing.T) {
		st := testutil.NewFakeStore()
		reg := tools.NewRegistry()
		boom := errors.New("delivery channel broken")
		if err := reg.Register(tools.NewNotifySelfTool(func(context.Context, identity.UserID, string) error {
			return boom
		})); err != nil {
			t.Fatalf("Register: %v", err)
		}
		tool, _ := reg.Lookup("notify_self")
		gate := New(st, reg, testTTL)
		ctx := identity.WithUser(context.Background(), testUser)
		conv, err := st.ActiveConversation(ctx, testUser)
		if err != nil {
			t.Fatalf("ActiveConversation: %v", err)
		}
		tcID, err := st.RecordToolCall(ctx, testUser, store.ToolCall{
			ConversationID: conv.ID,
			ToolName:       "notify_self",
			ArgsJSON:       testArgs,
			Risk:           tools.RiskCritical,
			Status:         store.ToolCallStatusProposed,
			StartedAt:      time.Now(),
		})
		if err != nil {
			t.Fatalf("RecordToolCall: %v", err)
		}
		action, err := gate.Propose(ctx, testUser, tool, testArgs)
		if err != nil {
			t.Fatalf("Propose: %v", err)
		}
		if err := st.LinkActionToolCall(ctx, testUser, action.ID, tcID); err != nil {
			t.Fatalf("LinkActionToolCall: %v", err)
		}

		if _, err := gate.Decide(ctx, testUser, action.ID, Approve); !errors.Is(err, boom) {
			t.Fatalf("Decide err = %v, want %v", err, boom)
		}
		calls := st.ToolCalls(testUser)
		if len(calls) != 1 {
			t.Fatalf("got %d tool calls, want 1", len(calls))
		}
		if calls[0].Status != store.ToolCallStatusError || !strings.Contains(calls[0].Error, boom.Error()) {
			t.Errorf("tool call = %+v, want status error mentioning %q", calls[0], boom.Error())
		}
	})
}

func TestSweepAndNoticeStructuredLogs(t *testing.T) {
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(obs.NewHandler(slog.NewJSONHandler(&logs, nil))))
	t.Cleanup(func() { slog.SetDefault(prev) })

	h := newHarness(t)
	h.stallWithCard(t, testUser, 900)
	notifier := &fakeNotifier{}

	if _, err := SweepStale(context.Background(), h.st, notifier, h.now.Add(10*time.Minute), 5*time.Minute); err != nil {
		t.Fatalf("SweepStale: %v", err)
	}

	raw := logs.String()
	if strings.Contains(raw, "Dentist at 3pm") {
		t.Errorf("logs leaked action preview: %s", raw)
	}
	var (
		lines     int
		requestID string
		sawNotice bool
	)
	for _, lineText := range strings.Split(strings.TrimSpace(raw), "\n") {
		if lineText == "" {
			continue
		}
		lines++
		var entry map[string]any
		if err := json.Unmarshal([]byte(lineText), &entry); err != nil {
			t.Fatalf("decode log line %q: %v", lineText, err)
		}
		rid, _ := entry["request_id"].(string)
		if rid == "" {
			t.Errorf("log line missing request_id: %s", lineText)
		}
		if requestID == "" {
			requestID = rid
		} else if rid != requestID {
			t.Errorf("log line request_id = %q, want shared %q", rid, requestID)
		}
		if uid, _ := entry["user_id"].(float64); uid != float64(testUser) {
			t.Errorf("log line user_id = %v, want %v: %s", entry["user_id"], float64(testUser), lineText)
		}
		if entry["msg"] == "outcome notice sent" {
			sawNotice = true
		}
	}
	if lines == 0 || !sawNotice {
		t.Errorf("sawNotice=%v lines=%d, want outcome notice sent log; raw logs:\n%s", sawNotice, lines, raw)
	}
}

type fixedPreviewTool struct {
	name    string
	preview string
}

func (f fixedPreviewTool) Name() string            { return f.name }
func (f fixedPreviewTool) Description() string     { return "critical test tool" }
func (f fixedPreviewTool) Schema() json.RawMessage { return json.RawMessage(`{"type":"object"}`) }
func (f fixedPreviewTool) Risk() tools.Risk        { return tools.RiskCritical }
func (f fixedPreviewTool) Preview(json.RawMessage) (string, error) {
	return f.preview, nil
}
func (f fixedPreviewTool) Execute(context.Context, json.RawMessage) (tools.Result, error) {
	return tools.Result{Content: "ok"}, nil
}

func TestProposeEscapesBidiAndControlChars(t *testing.T) {
	h := newHarness(t)
	ctx := identity.WithUser(context.Background(), testUser)
	// U+202E (RLO), \r, \t, NUL, U+2028, U+2029, U+200B (ZWSP), U+E0041 (tag char non-BMP),
	// intentional \n, and family emoji containing U+200D (ZWJ).
	rawPreview := "line1\n" +
		"\u202e" + "spoof" +
		"\r\t\x00" +
		"\u2028\u2029\u200b" +
		string(rune(0xE0041)) +
		"\n👨‍👩‍👧‍👦"

	tool := fixedPreviewTool{name: "custom_crit", preview: rawPreview}
	action, err := h.gate.Propose(ctx, testUser, tool, json.RawMessage(`{}`))
	if err != nil {
		t.Fatalf("Propose: %v", err)
	}

	want := "line1\n" +
		`\u202espoof` +
		`\u000d\u0009\u0000` +
		`\u2028\u2029\u200b` +
		`\udb40\udc41` +
		"\n👨‍👩‍👧‍👦"
	if action.Preview != want {
		t.Errorf("action.Preview = %q, want %q", action.Preview, want)
	}
	if stored := h.stored(t, testUser, action.ID); stored.Preview != want {
		t.Errorf("stored.Preview = %q, want %q", stored.Preview, want)
	}
}

func TestProposePreviewLengthCap(t *testing.T) {
	if MaxPreviewUTF16 != 3900 {
		t.Fatalf("MaxPreviewUTF16 = %d, want 3900", MaxPreviewUTF16)
	}

	t.Run("exact 3900 ASCII UTF-16 units passes", func(t *testing.T) {
		h := newHarness(t)
		ctx := identity.WithUser(context.Background(), testUser)
		tool := fixedPreviewTool{name: "crit", preview: strings.Repeat("a", MaxPreviewUTF16)}
		if _, err := h.gate.Propose(ctx, testUser, tool, json.RawMessage(`{}`)); err != nil {
			t.Fatalf("Propose at 3900 ASCII units failed: %v", err)
		}
		if got := len(h.st.PendingActions(testUser)); got != 1 {
			t.Errorf("stored %d actions, want 1", got)
		}
	})

	t.Run("exact 3900 surrogate-pair emoji UTF-16 units passes", func(t *testing.T) {
		h := newHarness(t)
		ctx := identity.WithUser(context.Background(), testUser)
		emoji := "\U0001F600" // 2 UTF-16 units
		tool := fixedPreviewTool{name: "crit", preview: strings.Repeat(emoji, MaxPreviewUTF16/2)}
		if _, err := h.gate.Propose(ctx, testUser, tool, json.RawMessage(`{}`)); err != nil {
			t.Fatalf("Propose at 3900 emoji UTF-16 units failed: %v", err)
		}
		if got := len(h.st.PendingActions(testUser)); got != 1 {
			t.Errorf("stored %d actions, want 1", got)
		}
	})

	t.Run("3901 units rejected without storing or superseding prior action", func(t *testing.T) {
		h := newHarness(t)
		ctx := identity.WithUser(context.Background(), testUser)
		priorTool := fixedPreviewTool{name: "crit", preview: "short valid preview"}
		prior, err := h.gate.Propose(ctx, testUser, priorTool, json.RawMessage(`{"step":1}`))
		if err != nil {
			t.Fatalf("prior Propose: %v", err)
		}

		oversizedTool := fixedPreviewTool{name: "crit", preview: strings.Repeat("a", MaxPreviewUTF16+1)}
		_, err = h.gate.Propose(ctx, testUser, oversizedTool, json.RawMessage(`{"step":2}`))
		if !errors.Is(err, ErrPreviewTooLong) {
			t.Fatalf("err = %v, want ErrPreviewTooLong", err)
		}
		var tooLong *PreviewTooLongError
		if !errors.As(err, &tooLong) {
			t.Fatalf("err type = %T, want *PreviewTooLongError", err)
		}
		if tooLong.Measured != MaxPreviewUTF16+1 || tooLong.Max != MaxPreviewUTF16 {
			t.Errorf("tooLong = %+v, want Measured=%d Max=%d", tooLong, MaxPreviewUTF16+1, MaxPreviewUTF16)
		}

		actions := h.st.PendingActions(testUser)
		if len(actions) != 1 {
			t.Fatalf("stored %d actions, want 1 (oversized must not be stored)", len(actions))
		}
		if actions[0].ID != prior.ID || actions[0].State != store.PendingProposed {
			t.Errorf("prior action = %+v, want unchanged proposed action %s", actions[0], prior.ID)
		}
	})

	t.Run("escape expansion counted before length cap", func(t *testing.T) {
		h := newHarness(t)
		ctx := identity.WithUser(context.Background(), testUser)
		// Raw length is 3896 UTF-16 units, but \u202e expands from 1 unit to 6 ("\u202e") -> 3901 units.
		tool := fixedPreviewTool{name: "crit", preview: strings.Repeat("a", 3895) + "\u202e"}
		_, err := h.gate.Propose(ctx, testUser, tool, json.RawMessage(`{}`))
		if !errors.Is(err, ErrPreviewTooLong) {
			t.Fatalf("err = %v, want ErrPreviewTooLong", err)
		}
		var tooLong *PreviewTooLongError
		if !errors.As(err, &tooLong) || tooLong.Measured != 3901 || tooLong.Max != 3900 {
			t.Errorf("tooLong = %+v, want Measured=3901 Max=3900", tooLong)
		}
		if got := len(h.st.PendingActions(testUser)); got != 0 {
			t.Errorf("stored %d actions, want 0", got)
		}
	})

	t.Run("empty and whitespace args normalized to empty object", func(t *testing.T) {
		for _, rawArgs := range []json.RawMessage{nil, json.RawMessage(``), json.RawMessage("  \t\n ")} {
			h := newHarness(t)
			ctx := identity.WithUser(context.Background(), testUser)
			tool := fixedPreviewTool{name: "crit", preview: "ok"}
			action, err := h.gate.Propose(ctx, testUser, tool, rawArgs)
			if err != nil {
				t.Fatalf("Propose(%q): %v", rawArgs, err)
			}
			stored := h.stored(t, testUser, action.ID)
			if string(stored.ArgsJSON) != "{}" {
				t.Errorf("stored.ArgsJSON = %q, want {}", stored.ArgsJSON)
			}
			if wantHash := ArgsHash(testUser, "crit", json.RawMessage("{}")); stored.ArgsHash != wantHash {
				t.Errorf("stored.ArgsHash = %q, want %q", stored.ArgsHash, wantHash)
			}
		}
	})
}

func TestProposeRejectionStructuredLogs(t *testing.T) {
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(obs.NewHandler(slog.NewJSONHandler(&logs, nil))))
	t.Cleanup(func() { slog.SetDefault(prev) })

	h := newHarness(t)
	ctx := obs.WithRequestID(identity.WithUser(context.Background(), testUser), "req-cap-1")
	secretPreview := "SUPER-SECRET-PREVIEW-" + strings.Repeat("x", MaxPreviewUTF16)
	tool := fixedPreviewTool{name: "crit_tool", preview: secretPreview}

	_, err := h.gate.Propose(ctx, testUser, tool, json.RawMessage(`{"secret":"SUPER-SECRET-ARG"}`))
	if !errors.Is(err, ErrPreviewTooLong) {
		t.Fatalf("err = %v, want ErrPreviewTooLong", err)
	}

	raw := logs.String()
	for _, secret := range []string{"SUPER-SECRET-PREVIEW", "SUPER-SECRET-ARG"} {
		if strings.Contains(raw, secret) {
			t.Errorf("logs leaked %q:\n%s", secret, raw)
		}
	}

	var sawReject bool
	for _, lineText := range strings.Split(strings.TrimSpace(raw), "\n") {
		if lineText == "" {
			continue
		}
		var entry map[string]any
		if err := json.Unmarshal([]byte(lineText), &entry); err != nil {
			t.Fatalf("decode log line %q: %v", lineText, err)
		}
		if entry["reason"] == "preview_too_long" {
			sawReject = true
			if entry["request_id"] != "req-cap-1" || entry["user_id"] != float64(testUser) ||
				entry["tool"] != "crit_tool" ||
				entry["preview_utf16_len"] != float64(len("SUPER-SECRET-PREVIEW-")+MaxPreviewUTF16) ||
				entry["preview_utf16_limit"] != float64(MaxPreviewUTF16) {
				t.Errorf("unexpected rejection log entry: %v", entry)
			}
		}
	}
	if !sawReject {
		t.Errorf("missing preview_too_long structured log; raw:\n%s", raw)
	}
}

type failingCritTool struct {
	name string
	err  error
}

func (f failingCritTool) Name() string            { return f.name }
func (f failingCritTool) Description() string     { return "critical failing tool" }
func (f failingCritTool) Schema() json.RawMessage { return json.RawMessage(`{"type":"object"}`) }
func (f failingCritTool) Risk() tools.Risk        { return tools.RiskCritical }
func (f failingCritTool) Preview(json.RawMessage) (string, error) {
	return "Run " + f.name, nil
}
func (f failingCritTool) Execute(context.Context, json.RawMessage) (tools.Result, error) {
	return tools.Result{}, f.err
}

func TestFailedCriticalToolLogsWithoutToolContent(t *testing.T) {
	tests := []struct {
		name          string
		toolErr       error
		unregister    bool
		secret        string
		wantReason    string
		wantErrSubstr string
	}{
		{
			name:          "generic execution error",
			toolErr:       errors.New("top-secret-result"),
			secret:        "top-secret-result",
			wantReason:    "execution_error",
			wantErrSubstr: "top-secret-result",
		},
		{
			name:          "timeout error",
			toolErr:       fmt.Errorf("top-secret-timeout: %w", context.DeadlineExceeded),
			secret:        "top-secret-timeout",
			wantReason:    "timeout",
			wantErrSubstr: "top-secret-timeout",
		},
		{
			name:          "tool unregistered before approval",
			unregister:    true,
			wantReason:    "tool_not_found",
			wantErrSubstr: tools.ErrNotFound.Error(),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st := testutil.NewFakeStore()
			reg := tools.NewRegistry()
			tool := failingCritTool{name: "crit_fail", err: tt.toolErr}
			if err := reg.Register(tool); err != nil {
				t.Fatalf("Register: %v", err)
			}
			gate := New(st, reg, testTTL)
			ctx := obs.WithRequestID(identity.WithUser(context.Background(), testUser), "req-fail-1")

			conv, err := st.ActiveConversation(ctx, testUser)
			if err != nil {
				t.Fatalf("ActiveConversation: %v", err)
			}
			tcID, err := st.RecordToolCall(ctx, testUser, store.ToolCall{
				ConversationID: conv.ID,
				ToolName:       "crit_fail",
				ArgsJSON:       json.RawMessage(`{}`),
				Risk:           tools.RiskCritical,
				Status:         store.ToolCallStatusProposed,
				StartedAt:      time.Now(),
			})
			if err != nil {
				t.Fatalf("RecordToolCall: %v", err)
			}
			action, err := gate.Propose(ctx, testUser, tool, json.RawMessage(`{}`))
			if err != nil {
				t.Fatalf("Propose: %v", err)
			}
			if err := st.LinkActionToolCall(ctx, testUser, action.ID, tcID); err != nil {
				t.Fatalf("LinkActionToolCall: %v", err)
			}
			if tt.unregister {
				reg.Unregister("crit_fail")
			}

			var logs bytes.Buffer
			prev := slog.Default()
			slog.SetDefault(slog.New(obs.NewHandler(slog.NewJSONHandler(&logs, nil))))
			t.Cleanup(func() { slog.SetDefault(prev) })

			decided, decideErr := gate.Decide(ctx, testUser, action.ID, Approve)
			if decideErr == nil {
				t.Fatal("Decide error = nil, want failure")
			}
			if decided.State != store.PendingFailed {
				t.Errorf("decided state = %q, want %q", decided.State, store.PendingFailed)
			}

			raw := logs.String()
			if tt.secret != "" && strings.Contains(raw, tt.secret) {
				t.Fatalf("logs leaked untrusted error content %q:\n%s", tt.secret, raw)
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
				if entry["request_id"] != "req-fail-1" {
					t.Errorf("request_id = %v, want req-fail-1", entry["request_id"])
				}
				if entry["user_id"] != float64(testUser) {
					t.Errorf("user_id = %v, want %v", entry["user_id"], float64(testUser))
				}
				if entry["action_id"] != action.ID {
					t.Errorf("action_id = %v, want %s", entry["action_id"], action.ID)
				}
				if entry["tool"] != "crit_fail" {
					t.Errorf("tool = %v, want crit_fail", entry["tool"])
				}
				if entry["reason"] != tt.wantReason {
					t.Errorf("reason = %v, want %s", entry["reason"], tt.wantReason)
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

			stored, err := st.GetPendingAction(ctx, testUser, action.ID)
			if err != nil {
				t.Fatalf("GetPendingAction: %v", err)
			}
			if stored.State != store.PendingFailed || !strings.Contains(stored.Error, tt.wantErrSubstr) {
				t.Errorf("stored pending action = %+v, want failed with error containing %q", stored, tt.wantErrSubstr)
			}

			calls := st.ToolCalls(testUser)
			if len(calls) != 1 {
				t.Fatalf("got %d tool calls, want 1", len(calls))
			}
			if calls[0].Status != store.ToolCallStatusError || !strings.Contains(calls[0].Error, tt.wantErrSubstr) {
				t.Errorf("tool call = %+v, want error status with error containing %q", calls[0], tt.wantErrSubstr)
			}
		})
	}
}

func TestEmailTurnCriticalActionRoutesCardToTelegramDM(t *testing.T) {
	st := testutil.NewFakeStore()
	reg := tools.NewRegistry()
	_ = tools.RegisterDemoTools(reg, true, func(context.Context, identity.UserID, string) error { return nil })
	gate := New(st, reg, time.Hour)

	const user identity.UserID = 1
	ctx := identity.WithUser(context.Background(), user)
	emailConv, err := st.EmailThreadConversation(ctx, user, "<card@example.com>")
	if err != nil {
		t.Fatalf("EmailThreadConversation: %v", err)
	}
	emailCtx := store.WithConversation(ctx, emailConv.ID)

	tool, _ := reg.Lookup("notify_self")
	action, err := gate.Propose(emailCtx, user, tool, json.RawMessage(`{"text":"email critical"}`))
	if err != nil {
		t.Fatalf("Propose: %v", err)
	}
	if action.ConversationID == nil || *action.ConversationID != emailConv.ID {
		t.Fatalf("ConversationID = %v, want %d", action.ConversationID, emailConv.ID)
	}

	var delivered []int64
	cards := fakeCardSender(func(ctx context.Context, a store.PendingAction) error {
		chatID, ok := channel.ChatFrom(ctx)
		if !ok {
			return errors.New("no chat")
		}
		delivered = append(delivered, chatID)
		return nil
	})
	dmCtx := func(c context.Context, u identity.UserID) (context.Context, error) {
		return channel.WithChat(c, 98765), nil
	}
	if err := RetryUnsentCards(context.Background(), st, cards, dmCtx, time.Now()); err != nil {
		t.Fatalf("RetryUnsentCards: %v", err)
	}
	if len(delivered) != 1 || delivered[0] != 98765 {
		t.Fatalf("delivered chats = %v, want [98765]", delivered)
	}
	// Second retry sends nothing because MarkCardSent was recorded.
	if err := RetryUnsentCards(context.Background(), st, cards, dmCtx, time.Now()); err != nil {
		t.Fatalf("RetryUnsentCards 2: %v", err)
	}
	if len(delivered) != 1 {
		t.Fatalf("delivered count = %d, want 1", len(delivered))
	}

	// Approving routes outcome note to emailConv, not Telegram active conversation.
	if _, err := gate.Decide(ctx, user, action.ID, Approve); err == nil {
		// notify_self fails without chat in Decide ctx, which is expected; check note landed in emailConv.
	}
	msgs, err := st.RecentMessages(ctx, user, emailConv.ID, 10)
	if err != nil || len(msgs) != 1 || msgs[0].Role != model.RoleSystem {
		t.Fatalf("outcome note in emailConv = %+v (%v)", msgs, err)
	}
}

type fakeCardSender func(context.Context, store.PendingAction) error

func (f fakeCardSender) SendApprovalCard(ctx context.Context, action store.PendingAction) error {
	return f(ctx, action)
}

func TestGateRunSetsApprovedCriticalExecutionContext(t *testing.T) {
	if IsApprovedCriticalExecution(context.Background()) {
		t.Fatal("IsApprovedCriticalExecution(Background) = true, want false")
	}

	st := testutil.NewFakeStore()
	reg := tools.NewRegistry()
	var seenInExecute bool
	if err := reg.Register(tools.NewNotifySelfTool(func(ctx context.Context, _ identity.UserID, _ string) error {
		seenInExecute = IsApprovedCriticalExecution(ctx)
		return nil
	})); err != nil {
		t.Fatalf("Register: %v", err)
	}
	gate := New(st, reg, testTTL)
	ctx := identity.WithUser(context.Background(), testUser)
	tool, err := reg.Lookup("notify_self")
	if err != nil {
		t.Fatalf("Lookup: %v", err)
	}
	action, err := gate.Propose(ctx, testUser, tool, testArgs)
	if err != nil {
		t.Fatalf("Propose: %v", err)
	}
	if _, err := gate.Decide(ctx, testUser, action.ID, Approve); err != nil {
		t.Fatalf("Decide: %v", err)
	}
	if !seenInExecute {
		t.Fatal("IsApprovedCriticalExecution inside approved tool.Execute = false, want true")
	}

	marked := WithApprovedCriticalExecution(context.Background())
	if !IsApprovedCriticalExecution(marked) {
		t.Fatal("IsApprovedCriticalExecution(WithApprovedCriticalExecution) = false, want true")
	}
	stripped := WithoutApprovedCriticalExecution(marked)
	if IsApprovedCriticalExecution(stripped) {
		t.Fatal("IsApprovedCriticalExecution(WithoutApprovedCriticalExecution) = true, want false")
	}
}

func TestSweepStaleRecordsNoteInOriginatingAppConversation(t *testing.T) {
	st := testutil.NewFakeStore()
	const user identity.UserID = 1
	st.AddIdentity("telegram", "1001", user)
	ctx := identity.WithUser(context.Background(), user)

	tgConv, err := st.ActiveConversation(ctx, user)
	if err != nil {
		t.Fatalf("ActiveConversation: %v", err)
	}
	appConv, _, _, err := st.CreateAppConversation(ctx, user, "Delete old task", "Delete old task", "")
	if err != nil {
		t.Fatalf("CreateAppConversation: %v", err)
	}

	now := time.Now().UTC().Truncate(time.Microsecond)
	err = st.ProposeAction(ctx, user, store.PendingAction{
		ID:             "stale-app-act",
		ConversationID: &appConv.ID,
		ToolName:       "notify_self",
		ArgsJSON:       json.RawMessage(`{"text":"hi"}`),
		ArgsHash:       "h",
		Preview:        "Notify hi",
		State:          store.PendingProposed,
		CreatedAt:      now.Add(-time.Hour),
		ExpiresAt:      now.Add(time.Hour),
	})
	if err != nil {
		t.Fatalf("ProposeAction: %v", err)
	}
	decided := now.Add(-10 * time.Minute)
	if ok, err := st.UpdatePendingAction(ctx, user, "stale-app-act", store.PendingProposed, store.PendingUpdate{
		State: store.PendingApproved, DecidedAt: &decided,
	}); err != nil || !ok {
		t.Fatalf("UpdatePendingAction: ok=%v err=%v", ok, err)
	}

	n, err := SweepStale(context.Background(), st, nil, now, 5*time.Minute)
	if err != nil || n != 1 {
		t.Fatalf("SweepStale = (%d, %v), want (1, nil)", n, err)
	}

	appMsgs, err := st.RecentMessages(ctx, user, appConv.ID, 10)
	if err != nil || len(appMsgs) != 2 || appMsgs[1].Role != model.RoleSystem || !strings.Contains(appMsgs[1].Content, "stale-app-act") {
		t.Fatalf("appMsgs = %+v (%v), want RoleSystem outcome-unknown note in appConv", appMsgs, err)
	}
	tgMsgs, err := st.RecentMessages(ctx, user, tgConv.ID, 10)
	if err != nil || len(tgMsgs) != 0 {
		t.Fatalf("tgMsgs = %+v (%v), want empty (note must not go to Telegram)", tgMsgs, err)
	}
}

type boundCriticalTool struct {
	name       string
	preview    string
	boundJSON  json.RawMessage
	onExecute  func(ctx context.Context, args, bound json.RawMessage) (tools.Result, error)
	executeRaw int
}

func (b *boundCriticalTool) Name() string        { return b.name }
func (b *boundCriticalTool) Description() string { return "bound critical tool" }
func (b *boundCriticalTool) Schema() json.RawMessage {
	return json.RawMessage(`{"type":"object"}`)
}
func (b *boundCriticalTool) Risk() tools.Risk { return tools.RiskCritical }
func (b *boundCriticalTool) Preview(json.RawMessage) (string, error) {
	return "fallback preview", nil
}
func (b *boundCriticalTool) BindProposal(_ context.Context, _ json.RawMessage) (tools.ProposalBinding, error) {
	return tools.ProposalBinding{Preview: b.preview, BoundJSON: b.boundJSON}, nil
}
func (b *boundCriticalTool) Execute(_ context.Context, _ json.RawMessage) (tools.Result, error) {
	b.executeRaw++
	return tools.Result{Content: "legacy"}, nil
}
func (b *boundCriticalTool) ExecuteBound(ctx context.Context, args, bound json.RawMessage) (tools.Result, error) {
	return b.onExecute(ctx, args, bound)
}

type codedReasonErr struct {
	code string
	msg  string
}

func (e codedReasonErr) Error() string         { return e.msg }
func (e codedReasonErr) FailureReason() string { return e.code }

func TestProposeAndDecideWithBoundJSONAndLegacyHashCompat(t *testing.T) {
	t.Run("binds bound_json verbatim without mutating args_json and rejects tampering", func(t *testing.T) {
		st := testutil.NewFakeStore()
		reg := tools.NewRegistry()

		var gotArgs, gotBound json.RawMessage
		rawBound := json.RawMessage("{\n  \"sha256\": \"abc\",\n  \"uidvalidity\": 42\n}")
		tool := &boundCriticalTool{
			name:      "bound_mail_send",
			preview:   "Send email with attachment",
			boundJSON: rawBound,
			onExecute: func(_ context.Context, args, bound json.RawMessage) (tools.Result, error) {
				gotArgs = args
				gotBound = bound
				return tools.Result{Content: "sent"}, nil
			},
		}
		if err := reg.Register(tool); err != nil {
			t.Fatalf("Register: %v", err)
		}

		gate := New(st, reg, testTTL)
		ctx := identity.WithUser(context.Background(), testUser)
		modelArgs := json.RawMessage(`{"to":["a@example.com"],"attachments":[{"uid":1,"part_id":"1.2"}]}`)

		action, err := gate.Propose(ctx, testUser, tool, modelArgs)
		if err != nil {
			t.Fatalf("Propose: %v", err)
		}
		if string(action.ArgsJSON) != string(modelArgs) {
			t.Errorf("ArgsJSON mutated = %s, want %s", action.ArgsJSON, modelArgs)
		}
		if string(action.BoundJSON) != string(rawBound) {
			t.Errorf("BoundJSON = %q, want verbatim %q", action.BoundJSON, rawBound)
		}
		wantHash := ArgsHashWithBound(testUser, tool.Name(), modelArgs, rawBound)
		if action.ArgsHash != wantHash || wantHash == ArgsHash(testUser, tool.Name(), modelArgs) {
			t.Errorf("ArgsHash = %q, want %q distinct from 3-tuple hash", action.ArgsHash, wantHash)
		}

		// Tampering BoundJSON causes ErrIntegrity and refuses execution.
		tamperAct, err := gate.Propose(ctx, testUser, tool, modelArgs)
		if err != nil {
			t.Fatalf("Propose 2: %v", err)
		}
		st.TamperPendingActionBound(tamperAct.ID, json.RawMessage(`{"sha256":"tampered"}`))
		if _, err := gate.Decide(ctx, testUser, tamperAct.ID, Approve); !errors.Is(err, ErrIntegrity) {
			t.Fatalf("Decide after bound_json tamper = %v, want ErrIntegrity", err)
		}
		if gotArgs != nil || tool.executeRaw != 0 {
			t.Fatal("tampered bound_json action executed")
		}

		// Valid approval invokes ExecuteBound with exact args and bound_json.
		freshAct, err := gate.Propose(ctx, testUser, tool, modelArgs)
		if err != nil {
			t.Fatalf("Propose 3: %v", err)
		}
		resAct, err := gate.Decide(ctx, testUser, freshAct.ID, Approve)
		if err != nil {
			t.Fatalf("Decide valid: %v", err)
		}
		if resAct.State != store.PendingExecuted || tool.executeRaw != 0 {
			t.Errorf("state=%q executeRaw=%d", resAct.State, tool.executeRaw)
		}
		if string(gotArgs) != string(modelArgs) || string(gotBound) != string(rawBound) {
			t.Errorf("ExecuteBound got (%s, %s), want (%s, %s)", gotArgs, gotBound, modelArgs, rawBound)
		}
	})

	t.Run("legacy 3-tuple pending action with nil BoundJSON stays valid", func(t *testing.T) {
		st := testutil.NewFakeStore()
		reg := tools.NewRegistry()
		var gotBound json.RawMessage
		called := false
		tool := &boundCriticalTool{
			name: "bound_mail_send",
			onExecute: func(_ context.Context, args, bound json.RawMessage) (tools.Result, error) {
				called = true
				gotBound = bound
				return tools.Result{Content: "sent legacy"}, nil
			},
		}
		_ = reg.Register(tool)
		gate := New(st, reg, testTTL)
		ctx := identity.WithUser(context.Background(), testUser)
		legacyArgs := json.RawMessage(`{"to":["a@example.com"],"subject":"Hi","body":"Plain"}`)
		now := time.Now().UTC().Truncate(time.Microsecond)
		legacyAction := store.PendingAction{
			ID:        "legacy-3tuple-id",
			ToolName:  tool.Name(),
			ArgsJSON:  legacyArgs,
			BoundJSON: nil,
			ArgsHash:  ArgsHash(testUser, tool.Name(), legacyArgs),
			Preview:   "Send email",
			State:     store.PendingProposed,
			CreatedAt: now,
			ExpiresAt: now.Add(time.Hour),
		}
		if err := st.ProposeAction(ctx, testUser, legacyAction); err != nil {
			t.Fatalf("ProposeAction legacy: %v", err)
		}
		claimed, needsExec, err := gate.BeginDecision(ctx, testUser, legacyAction.ID, Approve)
		if err != nil || !needsExec {
			t.Fatalf("BeginDecision legacy = (%+v, %v, %v)", claimed, needsExec, err)
		}
		done, err := gate.CompleteApproved(ctx, testUser, claimed)
		if err != nil || done.State != store.PendingExecuted || !called || gotBound != nil {
			t.Fatalf("CompleteApproved legacy = (%+v, %v, called=%v, bound=%v)", done, err, called, gotBound)
		}
	})

	t.Run("classifyFailure and FailureUserReason honor bounded allowlist only", func(t *testing.T) {
		for _, code := range []string{
			"source_uidvalidity_mismatch",
			"source_not_found",
			"source_integrity_mismatch",
			"attachment_cap_exceeded",
			"target_smtp_rejected",
			"source_imap_error",
		} {
			err := codedReasonErr{code: code, msg: "secret detail"}
			if got := classifyFailure("execute", err); got != code {
				t.Errorf("classifyFailure(%q) = %q, want %q", code, got, code)
			}
			if got := FailureUserReason(err); got == "" || strings.Contains(got, "secret") {
				t.Errorf("FailureUserReason(%q) = %q", code, got)
			}
		}
		unknown := codedReasonErr{code: "arbitrary_untrusted_code", msg: "secret detail"}
		if got := classifyFailure("execute", unknown); got != "execution_error" {
			t.Errorf("unknown FailureReasoner got %q, want execution_error", got)
		}
		if got := FailureUserReason(unknown); got != "" {
			t.Errorf("unknown FailureUserReason = %q, want empty", got)
		}
	})
}
