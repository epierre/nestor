// Package testutil provides in-memory fakes of the package boundary interfaces.
package testutil

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/epierre/nestor/internal/channel"
	"github.com/epierre/nestor/internal/identity"
	"github.com/epierre/nestor/internal/model"
	"github.com/epierre/nestor/internal/store"
)

var (
	_ channel.Channel   = (*FakeChannel)(nil)
	_ model.ModelClient = (*FakeModel)(nil)
	_ store.Store       = (*FakeStore)(nil)
)

var (
	errBadTitle = errors.New("title must be 1 to 200 characters")
	errBadDay   = errors.New("due day must be a real YYYY-MM-DD date")
)

// FakeChannel delivers Inbound as messages from User, then returns from Run.
type FakeChannel struct {
	User    identity.UserID
	ChatID  int64
	Inbound []string

	mu   sync.Mutex
	sent []string
}

// Run hands each inbound message to h and sends the reply, stopping at the first error.
func (c *FakeChannel) Run(ctx context.Context, h channel.Handler) error {
	ctx = identity.WithUser(ctx, c.User)
	for _, text := range c.Inbound {
		reply, err := h.HandleMessage(ctx, text)
		if err != nil {
			return err
		}
		if err := c.Send(ctx, c.ChatID, reply); err != nil {
			return err
		}
	}
	return nil
}

// Send records text.
func (c *FakeChannel) Send(_ context.Context, _ int64, text string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.sent = append(c.sent, text)
	return nil
}

// Sent returns the messages sent so far.
func (c *FakeChannel) Sent() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.sent)
}

// FakeModel answers each request with Reply, or an empty response if Reply is nil.
type FakeModel struct {
	Reply func(model.CompletionRequest) (model.CompletionResponse, error)

	mu       sync.Mutex
	requests []model.CompletionRequest
}

// Complete records req and returns what Reply produces for it. Like a real client it reports the
// attempt it made, unless Reply scripts its own Attempts.
func (m *FakeModel) Complete(_ context.Context, req model.CompletionRequest) (model.CompletionResponse, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.requests = append(m.requests, req)
	var resp model.CompletionResponse
	var err error
	if m.Reply != nil {
		resp, err = m.Reply(req)
	}
	if len(resp.Attempts) == 0 {
		attempt, encodeErr := fakeAttempt(req, resp, err)
		if encodeErr != nil {
			return model.CompletionResponse{}, encodeErr
		}
		resp.Attempts = []model.Attempt{attempt}
	}
	return resp, err
}

func fakeAttempt(req model.CompletionRequest, resp model.CompletionResponse, callErr error) (model.Attempt, error) {
	request, err := json.Marshal(req)
	if err != nil {
		return model.Attempt{}, err
	}
	attempt := model.Attempt{
		StartedAt: time.Now(),
		Latency:   time.Millisecond,
		Request:   request,
		Err:       callErr,
	}
	if callErr == nil {
		if attempt.Response, err = json.Marshal(resp); err != nil {
			return model.Attempt{}, err
		}
	}
	return attempt, nil
}

// Requests returns the requests received so far.
func (m *FakeModel) Requests() []model.CompletionRequest {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Clone(m.requests)
}

// FakeStore keeps data in memory and enforces the same user scoping as a real store. Sharing one
// FakeStore between two agents stands in for a process restart.
type FakeStore struct {
	mu                    sync.Mutex
	nextID                int64
	conversations         []store.Conversation
	messages              []store.Message
	modelCalls            []store.ModelCall
	toolCalls             []store.ToolCall
	actions               []store.PendingAction
	tasks                 []store.Task
	reminders             []store.Reminder
	people                []store.Person
	personTags            map[int64]map[string]struct{}
	personNotes           []store.PersonNote
	mailAccounts          map[mailAccountKey]store.MailAccount
	mailSendLog           []mailSendEntry
	indexedMail           []fakeIndexedEmail
	emailSyncStates       map[syncStateKey]store.EmailSyncState
	emailInboxEvents      []store.EmailInboxEvent
	trustedContacts       map[trustedContactKey]store.TrustedEmailContact
	trustedContactSendLog []trustedSendEntry
	briefingSchedules     map[briefingScheduleKey]store.BriefingSchedule
	briefingRuns          []store.BriefingRun
	briefingMailCursors   map[mailAccountKey]store.BriefingMailCursor
	nextAttID             int64
	credentials           map[credentialKey]store.Credential
	identities            map[identityKey]identity.UserID
	knownUsers            map[identity.UserID]bool
	disabledUsers         map[identity.UserID]bool
}

type identityKey struct {
	platform   string
	externalID string
}

// NewFakeStore returns an empty FakeStore.
func NewFakeStore() *FakeStore {
	return &FakeStore{}
}

func (s *FakeStore) id() int64 {
	s.nextID++
	return s.nextID
}

func (s *FakeStore) open(user identity.UserID) *store.Conversation {
	for i := range s.conversations {
		c := &s.conversations[i]
		if c.UserID == user && (c.Channel == "" || c.Channel == store.ChannelTelegram) && c.EndedAt == nil {
			return c
		}
	}
	return nil
}

func (s *FakeStore) owns(user identity.UserID, conversationID int64) bool {
	return slices.ContainsFunc(s.conversations, func(c store.Conversation) bool {
		return c.ID == conversationID && c.UserID == user
	})
}

// touchUser records user as known unless explicitly disabled. The caller holds s.mu.
func (s *FakeStore) touchUser(user identity.UserID) {
	if s.knownUsers == nil {
		s.knownUsers = make(map[identity.UserID]bool)
	}
	s.knownUsers[user] = true
}

// AddIdentity makes the platform identity resolve to user.
func (s *FakeStore) AddIdentity(platform, externalID string, user identity.UserID) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.identities == nil {
		s.identities = make(map[identityKey]identity.UserID)
	}
	s.identities[identityKey{platform, externalID}] = user
	s.touchUser(user)
	delete(s.disabledUsers, user)
}

// DisableIdentity stops the platform identity from resolving, and disables its user when no enabled
// identity remains for them.
func (s *FakeStore) DisableIdentity(platform, externalID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	user, ok := s.identities[identityKey{platform, externalID}]
	delete(s.identities, identityKey{platform, externalID})
	if !ok {
		return
	}
	for _, remaining := range s.identities {
		if remaining == user {
			return
		}
	}
	if s.disabledUsers == nil {
		s.disabledUsers = make(map[identity.UserID]bool)
	}
	s.disabledUsers[user] = true
}

// ListActiveUsers implements store.Store.
func (s *FakeStore) ListActiveUsers(_ context.Context) ([]identity.UserID, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var active []identity.UserID
	for user := range s.knownUsers {
		if !s.disabledUsers[user] {
			active = append(active, user)
		}
	}
	slices.Sort(active)
	return active, nil
}

// ResolveIdentity returns the user of an enabled platform identity.
func (s *FakeStore) ResolveIdentity(_ context.Context, platform, externalID string) (identity.UserID, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	user, ok := s.identities[identityKey{platform, externalID}]
	if !ok {
		return 0, store.ErrIdentityNotFound
	}
	return user, nil
}

// ExternalIdentity implements store.Store. The fake has no disabled identities.
func (s *FakeStore) ExternalIdentity(ctx context.Context, user identity.UserID, platform string) (string, error) {
	if err := store.RequireUser(ctx, user); err != nil {
		return "", err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var found []string
	for key, u := range s.identities {
		if u == user && key.platform == platform {
			found = append(found, key.externalID)
		}
	}
	if len(found) == 0 {
		return "", store.ErrIdentityNotFound
	}
	slices.Sort(found)
	return found[0], nil
}

// ActiveConversation implements store.Store.
func (s *FakeStore) ActiveConversation(ctx context.Context, user identity.UserID) (store.Conversation, error) {
	if err := store.RequireUser(ctx, user); err != nil {
		return store.Conversation{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.touchUser(user)
	if c := s.open(user); c != nil {
		return *c, nil
	}
	c := store.Conversation{ID: s.id(), UserID: user, Channel: store.ChannelTelegram, StartedAt: time.Now()}
	s.conversations = append(s.conversations, c)
	return c, nil
}

// CloseConversation implements store.Store.
func (s *FakeStore) CloseConversation(ctx context.Context, user identity.UserID) error {
	if err := store.RequireUser(ctx, user); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.touchUser(user)
	if c := s.open(user); c != nil {
		now := time.Now()
		c.EndedAt = &now
	}
	return nil
}

// AppendMessage implements store.Store.
func (s *FakeStore) AppendMessage(ctx context.Context, user identity.UserID, conversationID int64, role model.Role, content string) (store.Message, error) {
	if err := store.RequireUser(ctx, user); err != nil {
		return store.Message{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.owns(user, conversationID) {
		return store.Message{}, store.ErrConversationNotFound
	}
	m := store.Message{
		ID:             s.id(),
		UserID:         user,
		ConversationID: conversationID,
		Role:           role,
		Content:        content,
		CreatedAt:      time.Now(),
	}
	s.messages = append(s.messages, m)
	return m, nil
}

// RecentMessages implements store.Store.
func (s *FakeStore) RecentMessages(ctx context.Context, user identity.UserID, conversationID int64, limit int) ([]store.Message, error) {
	if err := store.RequireUser(ctx, user); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var found []store.Message
	for _, m := range s.messages {
		if m.UserID == user && m.ConversationID == conversationID {
			found = append(found, m)
		}
	}
	return found[max(0, len(found)-limit):], nil
}

// RecordModelCall implements store.Store.
func (s *FakeStore) RecordModelCall(ctx context.Context, user identity.UserID, call store.ModelCall) (int64, error) {
	if err := store.RequireUser(ctx, user); err != nil {
		return 0, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.owns(user, call.ConversationID) {
		return 0, store.ErrConversationNotFound
	}
	if call.Purpose == "" {
		call.Purpose = store.ModelPurposeChat
	}
	call.ID = s.id()
	call.UserID = user
	s.modelCalls = append(s.modelCalls, call)
	return call.ID, nil
}

// ModelCalls returns the calls recorded for user.
func (s *FakeStore) ModelCalls(user identity.UserID) []store.ModelCall {
	s.mu.Lock()
	defer s.mu.Unlock()
	var found []store.ModelCall
	for _, c := range s.modelCalls {
		if c.UserID == user {
			found = append(found, c)
		}
	}
	return found
}

// RecordToolCall implements store.Store.
func (s *FakeStore) RecordToolCall(ctx context.Context, user identity.UserID, call store.ToolCall) (int64, error) {
	if err := store.RequireUser(ctx, user); err != nil {
		return 0, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.owns(user, call.ConversationID) {
		return 0, store.ErrConversationNotFound
	}
	if call.ModelCallID != nil {
		if s.modelCallIndex(user, *call.ModelCallID) < 0 {
			return 0, store.ErrModelCallNotFound
		}
		mcID := *call.ModelCallID
		call.ModelCallID = &mcID
	}
	call.ID = s.id()
	call.UserID = user
	s.toolCalls = append(s.toolCalls, call)
	return call.ID, nil
}

// CompleteToolCall implements store.Store.
func (s *FakeStore) CompleteToolCall(ctx context.Context, user identity.UserID, id int64, status string, resultJSON json.RawMessage, errText string, latency time.Duration) error {
	if err := store.RequireUser(ctx, user); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	i := s.toolCallIndex(user, id)
	if i < 0 {
		return store.ErrToolCallNotFound
	}
	tc := &s.toolCalls[i]
	tc.Status = status
	tc.ResultJSON = slices.Clone(resultJSON)
	tc.Error = errText
	tc.Latency = latency
	return nil
}

// ToolCalls returns the tool calls recorded for user.
func (s *FakeStore) ToolCalls(user identity.UserID) []store.ToolCall {
	s.mu.Lock()
	defer s.mu.Unlock()
	var found []store.ToolCall
	for _, c := range s.toolCalls {
		if c.UserID == user {
			found = append(found, c)
		}
	}
	return found
}

// ProposeAction implements store.Store.
func (s *FakeStore) ProposeAction(ctx context.Context, user identity.UserID, action store.PendingAction) error {
	if err := store.RequireUser(ctx, user); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if action.ToolCallID != nil {
		if s.toolCallIndex(user, *action.ToolCallID) < 0 {
			return store.ErrToolCallNotFound
		}
		tcID := *action.ToolCallID
		action.ToolCallID = &tcID
	}
	s.touchUser(user)
	action.UserID = user
	action.ArgsJSON = slices.Clone(action.ArgsJSON)
	if len(action.BoundJSON) > 0 {
		action.BoundJSON = slices.Clone(action.BoundJSON)
	} else {
		action.BoundJSON = nil
	}
	s.actions = append(s.actions, action)
	return nil
}

func clonePendingAction(a store.PendingAction) store.PendingAction {
	a.ArgsJSON = slices.Clone(a.ArgsJSON)
	if len(a.BoundJSON) > 0 {
		a.BoundJSON = slices.Clone(a.BoundJSON)
	} else {
		a.BoundJSON = nil
	}
	a.ResultJSON = slices.Clone(a.ResultJSON)
	return a
}

// LinkActionToolCall implements store.Store.
func (s *FakeStore) LinkActionToolCall(ctx context.Context, user identity.UserID, actionID string, toolCallID int64) error {
	if err := store.RequireUser(ctx, user); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	i := s.actionIndex(user, actionID)
	if i < 0 {
		return store.ErrActionNotFound
	}
	if s.toolCallIndex(user, toolCallID) < 0 {
		return store.ErrToolCallNotFound
	}
	id := toolCallID
	s.actions[i].ToolCallID = &id
	return nil
}

func (s *FakeStore) modelCallIndex(user identity.UserID, id int64) int {
	for i, c := range s.modelCalls {
		if c.ID == id && c.UserID == user {
			return i
		}
	}
	return -1
}

func (s *FakeStore) toolCallIndex(user identity.UserID, id int64) int {
	for i, c := range s.toolCalls {
		if c.ID == id && c.UserID == user {
			return i
		}
	}
	return -1
}

// PendingActions returns the pending actions proposed for user.
func (s *FakeStore) PendingActions(user identity.UserID) []store.PendingAction {
	s.mu.Lock()
	defer s.mu.Unlock()
	var found []store.PendingAction
	for _, a := range s.actions {
		if a.UserID == user {
			found = append(found, clonePendingAction(a))
		}
	}
	return found
}

// GetPendingAction implements store.Store.
func (s *FakeStore) GetPendingAction(ctx context.Context, user identity.UserID, id string) (store.PendingAction, error) {
	if err := store.RequireUser(ctx, user); err != nil {
		return store.PendingAction{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	i := s.actionIndex(user, id)
	if i < 0 {
		return store.PendingAction{}, store.ErrActionNotFound
	}
	return clonePendingAction(s.actions[i]), nil
}

// UpdatePendingAction implements store.Store.
func (s *FakeStore) UpdatePendingAction(ctx context.Context, user identity.UserID, id, from string, update store.PendingUpdate) (bool, error) {
	if err := store.RequireUser(ctx, user); err != nil {
		return false, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	i := s.actionIndex(user, id)
	if i < 0 || s.actions[i].State != from {
		return false, nil
	}
	a := &s.actions[i]
	a.State = update.State
	if update.DecidedAt != nil {
		a.DecidedAt = update.DecidedAt
	}
	if update.ExecutedAt != nil {
		a.ExecutedAt = update.ExecutedAt
	}
	if update.ResultJSON != nil {
		a.ResultJSON = update.ResultJSON
	}
	if update.Error != "" {
		a.Error = update.Error
	}
	return true, nil
}

// TamperPendingAction replaces a stored action's arguments without touching its hash, as someone
// editing the database directly would.
func (s *FakeStore) TamperPendingAction(id string, args json.RawMessage) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.actions {
		if s.actions[i].ID == id {
			s.actions[i].ArgsJSON = args
		}
	}
}

// TamperPendingActionBound replaces a stored action's bound_json without touching its hash.
func (s *FakeStore) TamperPendingActionBound(id string, bound json.RawMessage) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.actions {
		if s.actions[i].ID == id {
			s.actions[i].BoundJSON = slices.Clone(bound)
		}
	}
}

// SupersedePending implements store.Store.
func (s *FakeStore) SupersedePending(ctx context.Context, user identity.UserID, tool, byID string, keepIDs ...string) (int64, error) {
	if err := store.RequireUser(ctx, user); err != nil {
		return 0, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	convID, convErr := store.ConversationFrom(ctx)
	hasConv := convErr == nil
	var n int64
	for i := range s.actions {
		a := &s.actions[i]
		if hasConv && a.ConversationID != nil && *a.ConversationID != convID {
			continue
		}
		if a.UserID == user && a.ToolName == tool && a.State == store.PendingProposed && a.ID != byID && !slices.Contains(keepIDs, a.ID) {
			a.State = store.PendingSuperseded
			a.SupersededBy = byID
			n++
		}
	}
	return n, nil
}

// ProposedActions implements store.Store.
func (s *FakeStore) ProposedActions(ctx context.Context, user identity.UserID, now time.Time) ([]store.PendingAction, error) {
	if err := store.RequireUser(ctx, user); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var found []store.PendingAction
	for _, a := range s.actions {
		if a.UserID == user && a.State == store.PendingProposed && a.ExpiresAt.After(now) {
			found = append(found, clonePendingAction(a))
		}
	}
	slices.SortStableFunc(found, func(a, b store.PendingAction) int {
		if c := a.CreatedAt.Compare(b.CreatedAt); c != 0 {
			return c
		}
		switch {
		case a.ID < b.ID:
			return -1
		case a.ID > b.ID:
			return 1
		default:
			return 0
		}
	})
	return found, nil
}

// MarkCardSent implements store.Store.
func (s *FakeStore) MarkCardSent(ctx context.Context, user identity.UserID, id string, chatID int64, at time.Time) error {
	if err := store.RequireUser(ctx, user); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	i := s.actionIndex(user, id)
	if i < 0 {
		return store.ErrActionNotFound
	}
	s.actions[i].CardSentAt = &at
	s.actions[i].NotifyChatID = chatID
	return nil
}

// MarkOutcomeNoticed implements store.Store.
func (s *FakeStore) MarkOutcomeNoticed(ctx context.Context, user identity.UserID, id string, at time.Time) error {
	if err := store.RequireUser(ctx, user); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	i := s.actionIndex(user, id)
	if i < 0 {
		return store.ErrActionNotFound
	}
	s.actions[i].OutcomeNoticeSentAt = &at
	return nil
}

// UnnotifiedOutcomes implements store.Store.
func (s *FakeStore) UnnotifiedOutcomes(ctx context.Context, user identity.UserID) ([]store.PendingAction, error) {
	if err := store.RequireUser(ctx, user); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var found []store.PendingAction
	for _, a := range s.actions {
		if a.UserID == user && a.State == store.PendingFailed && a.Error == store.OutcomeUnknownError && a.OutcomeNoticeSentAt == nil {
			found = append(found, clonePendingAction(a))
		}
	}
	return found, nil
}

// UnsentCards implements store.Store.
func (s *FakeStore) UnsentCards(ctx context.Context, user identity.UserID, now time.Time) ([]store.PendingAction, error) {
	if err := store.RequireUser(ctx, user); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var found []store.PendingAction
	for _, a := range s.actions {
		if a.UserID == user && a.State == store.PendingProposed && a.CardSentAt == nil && a.ExpiresAt.After(now) {
			found = append(found, clonePendingAction(a))
		}
	}
	return found, nil
}

// actionIndex returns the position of user's action id, or -1. The caller holds s.mu.
func (s *FakeStore) actionIndex(user identity.UserID, id string) int {
	for i, a := range s.actions {
		if a.ID == id && a.UserID == user {
			return i
		}
	}
	return -1
}

// FailStaleApprovals implements store.Store.
func (s *FakeStore) FailStaleApprovals(ctx context.Context, user identity.UserID, cutoff time.Time) ([]store.FailedApproval, error) {
	if err := store.RequireUser(ctx, user); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var failed []store.FailedApproval
	for i := range s.actions {
		a := &s.actions[i]
		if a.UserID == user && a.State == store.PendingApproved && a.DecidedAt != nil && a.DecidedAt.Before(cutoff) {
			a.State = store.PendingFailed
			a.Error = store.OutcomeUnknownError
			var convID *int64
			if a.ConversationID != nil {
				idCopy := *a.ConversationID
				convID = &idCopy
			}
			failed = append(failed, store.FailedApproval{
				ID:             a.ID,
				UserID:         a.UserID,
				ConversationID: convID,
				Preview:        a.Preview,
				ChatID:         a.NotifyChatID,
			})
		}
	}
	return failed, nil
}

// SetConversationTimes adjusts a conversation's timestamps for deterministic unit tests.
func (s *FakeStore) SetConversationTimes(id int64, startedAt time.Time, endedAt *time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.conversations {
		if s.conversations[i].ID == id {
			s.conversations[i].StartedAt = startedAt
			s.conversations[i].EndedAt = endedAt
		}
	}
}

// SetMessageCreatedAt adjusts a stored message timestamp for deterministic unit tests.
func (s *FakeStore) SetMessageCreatedAt(id int64, createdAt time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.messages {
		if s.messages[i].ID == id {
			s.messages[i].CreatedAt = createdAt
		}
	}
}

func conversationChannel(c store.Conversation) string {
	if c.Channel == "" {
		return store.ChannelTelegram
	}
	return c.Channel
}

func isOwnerReadableChannel(ch string) bool {
	return ch == store.ChannelTelegram || ch == store.ChannelEmail || ch == store.ChannelApp
}

func (s *FakeStore) buildConversationSummaryLocked(c store.Conversation) store.ConversationSummary {
	ch := conversationChannel(c)
	var (
		count      int
		lastAt     *time.Time
		previewUA  *store.Message
		previewAny *store.Message
	)
	for i := range s.messages {
		m := &s.messages[i]
		if m.UserID != c.UserID || m.ConversationID != c.ID {
			continue
		}
		switch m.Role {
		case model.RoleUser, model.RoleAssistant, model.RoleSystem, model.RoleTool:
		default:
			continue
		}
		count++
		t := m.CreatedAt
		if lastAt == nil || t.After(*lastAt) {
			lastAt = &t
		}
		if m.Role == model.RoleUser || m.Role == model.RoleAssistant {
			if previewUA == nil || m.ID > previewUA.ID {
				previewUA = m
			}
		} else if previewAny == nil || m.ID > previewAny.ID {
			previewAny = m
		}
	}

	activityAt := c.StartedAt
	if lastAt != nil {
		activityAt = *lastAt
	}
	var preview string
	if previewUA != nil {
		preview = store.FormatConversationPreview(previewUA.Role, previewUA.Content)
	} else if previewAny != nil {
		preview = store.FormatConversationPreview(previewAny.Role, previewAny.Content)
	}
	title := store.SanitizeConversationTitle(c.Title)
	if title == "" && ch == store.ChannelEmail && c.ThreadKey != "" {
		var best *fakeIndexedEmail
		for i := range s.indexedMail {
			em := &s.indexedMail[i]
			if em.user != c.UserID {
				continue
			}
			matchesMsgID := em.msg.MessageID != "" && em.msg.MessageID == c.ThreadKey
			matchesReply := em.msg.InReplyTo != "" && em.msg.InReplyTo == c.ThreadKey
			if !matchesMsgID && !matchesReply {
				continue
			}
			if best == nil || em.msg.SentAt.Before(best.msg.SentAt) || (em.msg.SentAt.Equal(best.msg.SentAt) && em.id < best.id) {
				best = em
			}
		}
		if best != nil {
			title = store.SanitizeConversationTitle(best.msg.Subject)
		}
	}
	titleSource := c.TitleSource
	if titleSource == "" {
		titleSource = store.TitleSourceNone
	}
	return store.ConversationSummary{
		ID:            c.ID,
		UserID:        c.UserID,
		Channel:       ch,
		Title:         title,
		TitleSource:   titleSource,
		Preview:       preview,
		MessageCount:  count,
		StartedAt:     c.StartedAt,
		EndedAt:       c.EndedAt,
		LastMessageAt: lastAt,
		ActivityAt:    activityAt,
		LastTurnError: c.LastTurnError,
	}
}

// ListConversations implements store.Store.
func (s *FakeStore) ListConversations(ctx context.Context, user identity.UserID, filter store.ConversationListFilter) (store.ConversationListPage, error) {
	if err := store.RequireUser(ctx, user); err != nil {
		return store.ConversationListPage{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	limit := filter.Limit
	if limit <= 0 {
		limit = store.DefaultConversationsLimit
	}
	if limit > store.MaxConversationsLimit {
		limit = store.MaxConversationsLimit
	}

	var all []store.ConversationSummary
	for _, c := range s.conversations {
		ch := conversationChannel(c)
		if c.UserID != user || !isOwnerReadableChannel(ch) {
			continue
		}
		all = append(all, s.buildConversationSummaryLocked(c))
	}
	slices.SortFunc(all, func(a, b store.ConversationSummary) int {
		if c := b.ActivityAt.Compare(a.ActivityAt); c != 0 {
			return c
		}
		return cmp.Compare(b.ID, a.ID)
	})

	filtered := make([]store.ConversationSummary, 0, len(all))
	for _, c := range all {
		if filter.Cursor != nil {
			if c.ActivityAt.After(filter.Cursor.ActivityAt) {
				continue
			}
			if c.ActivityAt.Equal(filter.Cursor.ActivityAt) && c.ID >= filter.Cursor.ID {
				continue
			}
		}
		filtered = append(filtered, c)
	}

	var nextCursor *store.ConversationCursor
	if len(filtered) > limit {
		filtered = filtered[:limit]
		last := filtered[len(filtered)-1]
		nextCursor = &store.ConversationCursor{
			ActivityAt: last.ActivityAt.UTC(),
			ID:         last.ID,
		}
	}
	return store.ConversationListPage{
		Conversations: filtered,
		NextCursor:    nextCursor,
	}, nil
}

// GetConversationSummary implements store.Store.
func (s *FakeStore) GetConversationSummary(ctx context.Context, user identity.UserID, id int64) (store.ConversationSummary, error) {
	if err := store.RequireUser(ctx, user); err != nil {
		return store.ConversationSummary{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, c := range s.conversations {
		if c.ID == id && c.UserID == user && isOwnerReadableChannel(conversationChannel(c)) {
			return s.buildConversationSummaryLocked(c), nil
		}
	}
	return store.ConversationSummary{}, store.ErrConversationNotFound
}

// ListConversationMessages implements store.Store.
func (s *FakeStore) ListConversationMessages(ctx context.Context, user identity.UserID, conversationID int64, beforeID int64, limit int) (store.ConversationMessagePage, error) {
	if err := store.RequireUser(ctx, user); err != nil {
		return store.ConversationMessagePage{}, err
	}
	return s.listConversationMessages(user, conversationID, beforeID, limit, false)
}

// ListConversationMessagesAfter implements store.Store.
func (s *FakeStore) ListConversationMessagesAfter(ctx context.Context, user identity.UserID, conversationID int64, afterID int64, limit int) (store.ConversationMessagePage, error) {
	if err := store.RequireUser(ctx, user); err != nil {
		return store.ConversationMessagePage{}, err
	}
	return s.listConversationMessages(user, conversationID, afterID, limit, true)
}

func (s *FakeStore) listConversationMessages(user identity.UserID, conversationID int64, anchorID int64, limit int, forward bool) (store.ConversationMessagePage, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	var owned bool
	for _, c := range s.conversations {
		if c.ID == conversationID && c.UserID == user && isOwnerReadableChannel(conversationChannel(c)) {
			owned = true
			break
		}
	}
	if !owned {
		return store.ConversationMessagePage{}, store.ErrConversationNotFound
	}

	if limit <= 0 {
		limit = store.DefaultConversationMessagesLimit
	}
	if limit > store.MaxConversationMessagesLimit {
		limit = store.MaxConversationMessagesLimit
	}
	if anchorID < 0 {
		anchorID = 0
	}

	var matching []store.Message
	for _, m := range s.messages {
		if m.UserID != user || m.ConversationID != conversationID {
			continue
		}
		switch m.Role {
		case model.RoleUser, model.RoleAssistant, model.RoleSystem, model.RoleTool:
		default:
			continue
		}
		if forward {
			if m.ID <= anchorID {
				continue
			}
		} else if anchorID > 0 && m.ID >= anchorID {
			continue
		}
		matching = append(matching, m)
	}
	if forward {
		slices.SortFunc(matching, func(a, b store.Message) int {
			return cmp.Compare(a.ID, b.ID)
		})
	} else {
		slices.SortFunc(matching, func(a, b store.Message) int {
			return cmp.Compare(b.ID, a.ID)
		})
	}

	hasMore := false
	if len(matching) > limit {
		hasMore = true
		matching = matching[:limit]
	}
	if !forward {
		slices.Reverse(matching)
	}

	out := make([]store.ConversationMessage, len(matching))
	for i, m := range matching {
		out[i] = store.ClassifyConversationMessage(m)
	}
	var nextBeforeID int64
	if !forward && hasMore && len(out) > 0 {
		nextBeforeID = out[0].ID
	}
	return store.ConversationMessagePage{
		Messages:     out,
		HasMore:      hasMore,
		NextBeforeID: nextBeforeID,
	}, nil
}

// CreateAppConversation implements store.Store.
func (s *FakeStore) CreateAppConversation(ctx context.Context, user identity.UserID, firstMessage, fallbackTitle, clientCreateKey string) (store.ConversationSummary, store.Message, bool, error) {
	if err := store.RequireUser(ctx, user); err != nil {
		return store.ConversationSummary{}, store.Message{}, false, err
	}
	if !utf8.ValidString(firstMessage) || strings.ContainsRune(firstMessage, 0) || strings.TrimSpace(firstMessage) == "" {
		return store.ConversationSummary{}, store.Message{}, false, errors.New("message must be non-empty UTF-8")
	}
	if clientCreateKey != "" && (!utf8.ValidString(clientCreateKey) || strings.ContainsRune(clientCreateKey, 0) || utf8.RuneCountInString(clientCreateKey) > store.MaxClientCreateKeyRunes) {
		return store.ConversationSummary{}, store.Message{}, false, errors.New("invalid client_create_key")
	}
	title := store.FallbackConversationTitle(fallbackTitle)
	if title == "" {
		title = store.FallbackConversationTitle(firstMessage)
	}
	if title == "" {
		return store.ConversationSummary{}, store.Message{}, false, errors.New("message must be non-empty UTF-8")
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	s.touchUser(user)

	if clientCreateKey != "" {
		for _, c := range s.conversations {
			if c.UserID == user && conversationChannel(c) == store.ChannelApp && c.ClientCreateKey == clientCreateKey {
				var firstMsg store.Message
				for _, m := range s.messages {
					if m.UserID == user && m.ConversationID == c.ID && m.Role == model.RoleUser {
						firstMsg = m
						break
					}
				}
				return s.buildConversationSummaryLocked(c), firstMsg, false, nil
			}
		}
	}

	c := store.Conversation{
		ID:              s.id(),
		UserID:          user,
		Channel:         store.ChannelApp,
		Title:           title,
		TitleSource:     store.TitleSourceFallback,
		ClientCreateKey: clientCreateKey,
		StartedAt:       time.Now(),
	}
	s.conversations = append(s.conversations, c)
	m := store.Message{
		ID:             s.id(),
		UserID:         user,
		ConversationID: c.ID,
		Role:           model.RoleUser,
		Content:        firstMessage,
		CreatedAt:      time.Now(),
	}
	s.messages = append(s.messages, m)
	return s.buildConversationSummaryLocked(c), m, true, nil
}

// RenameConversation implements store.Store.
func (s *FakeStore) RenameConversation(ctx context.Context, user identity.UserID, conversationID int64, title string) (store.ConversationSummary, error) {
	if err := store.RequireUser(ctx, user); err != nil {
		return store.ConversationSummary{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.conversations {
		c := &s.conversations[i]
		if c.ID == conversationID && c.UserID == user && isOwnerReadableChannel(conversationChannel(*c)) {
			clean, err := store.ValidateManualTitle(title)
			if err != nil {
				return store.ConversationSummary{}, err
			}
			c.Title = clean
			c.TitleSource = store.TitleSourceManual
			return s.buildConversationSummaryLocked(*c), nil
		}
	}
	return store.ConversationSummary{}, store.ErrConversationNotFound
}

// ConditionalAutoTitle implements store.Store.
func (s *FakeStore) ConditionalAutoTitle(ctx context.Context, user identity.UserID, conversationID int64, title string) (bool, error) {
	if err := store.RequireUser(ctx, user); err != nil {
		return false, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.conversations {
		c := &s.conversations[i]
		if c.ID == conversationID && c.UserID == user && conversationChannel(*c) == store.ChannelApp {
			clean := store.FormatAutoTitle(title)
			if clean == "" || c.TitleSource != store.TitleSourceFallback {
				return false, nil
			}
			c.Title = clean
			c.TitleSource = store.TitleSourceAuto
			return true, nil
		}
	}
	return false, store.ErrConversationNotFound
}

// SetConversationTurnError implements store.Store.
func (s *FakeStore) SetConversationTurnError(ctx context.Context, user identity.UserID, conversationID int64, errText string) error {
	if err := store.RequireUser(ctx, user); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.conversations {
		c := &s.conversations[i]
		if c.ID == conversationID && c.UserID == user && conversationChannel(*c) == store.ChannelApp {
			c.LastTurnError = store.SanitizeConversationTitle(errText)
			return nil
		}
	}
	return store.ErrConversationNotFound
}
