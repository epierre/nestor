package postgres

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/epierre/nestor/internal/identity"
	"github.com/epierre/nestor/internal/model"
	"github.com/epierre/nestor/internal/store"
	"github.com/epierre/nestor/internal/testutil"
)

// A Store without a pool panics on any query, so an error here proves none was attempted. Every
// method on store.Store other than ListActiveUsers (which reads only the identity directory) must
// appear in this table and reject unscoped or mismatched contexts on both Store implementations.
func TestUnscopedCallReturnsError(t *testing.T) {
	const user identity.UserID = 1
	now := time.Now()
	stores := []struct {
		name string
		st   store.Store
	}{
		{"postgres", New(nil)},
		{"fake", testutil.NewFakeStore()},
	}

	methodsFor := func(st store.Store) []struct {
		name string
		call func(ctx context.Context) error
	} {
		return []struct {
			name string
			call func(ctx context.Context) error
		}{
			{"ActiveConversation", func(ctx context.Context) error {
				_, err := st.ActiveConversation(ctx, user)
				return err
			}},
			{"CloseConversation", func(ctx context.Context) error {
				return st.CloseConversation(ctx, user)
			}},
			{"AppendMessage", func(ctx context.Context) error {
				_, err := st.AppendMessage(ctx, user, 1, model.RoleUser, "hello")
				return err
			}},
			{"RecentMessages", func(ctx context.Context) error {
				_, err := st.RecentMessages(ctx, user, 1, 10)
				return err
			}},
			{"RecordModelCall", func(ctx context.Context) error {
				_, err := st.RecordModelCall(ctx, user, store.ModelCall{})
				return err
			}},
			{"RecordToolCall", func(ctx context.Context) error {
				_, err := st.RecordToolCall(ctx, user, store.ToolCall{})
				return err
			}},
			{"LinkActionToolCall", func(ctx context.Context) error {
				return st.LinkActionToolCall(ctx, user, "abc", 1)
			}},
			{"CompleteToolCall", func(ctx context.Context) error {
				return st.CompleteToolCall(ctx, user, 1, store.ToolCallStatusExecuted, nil, "", time.Millisecond)
			}},
			{"ProposeAction", func(ctx context.Context) error {
				return st.ProposeAction(ctx, user, store.PendingAction{})
			}},
			{"GetPendingAction", func(ctx context.Context) error {
				_, err := st.GetPendingAction(ctx, user, "abc")
				return err
			}},
			{"UpdatePendingAction", func(ctx context.Context) error {
				_, err := st.UpdatePendingAction(ctx, user, "abc", store.PendingProposed, store.PendingUpdate{})
				return err
			}},
			{"FailStaleApprovals", func(ctx context.Context) error {
				_, err := st.FailStaleApprovals(ctx, user, now)
				return err
			}},
			{"UnnotifiedOutcomes", func(ctx context.Context) error {
				_, err := st.UnnotifiedOutcomes(ctx, user)
				return err
			}},
			{"MarkOutcomeNoticed", func(ctx context.Context) error {
				return st.MarkOutcomeNoticed(ctx, user, "abc", now)
			}},
			{"SupersedePending", func(ctx context.Context) error {
				_, err := st.SupersedePending(ctx, user, "notify_self", "abc", "def")
				return err
			}},
			{"ProposedActions", func(ctx context.Context) error {
				_, err := st.ProposedActions(ctx, user, now)
				return err
			}},
			{"MarkCardSent", func(ctx context.Context) error {
				return st.MarkCardSent(ctx, user, "abc", 100, now)
			}},
			{"UnsentCards", func(ctx context.Context) error {
				_, err := st.UnsentCards(ctx, user, now)
				return err
			}},
			{"AddTask", func(ctx context.Context) error {
				_, err := st.AddTask(ctx, user, store.Task{Title: "Renew passport"})
				return err
			}},
			{"ListTasks", func(ctx context.Context) error {
				_, err := st.ListTasks(ctx, user, false)
				return err
			}},
			{"GetTask", func(ctx context.Context) error {
				_, err := st.GetTask(ctx, user, 1)
				return err
			}},
			{"CompleteTask", func(ctx context.Context) error {
				return st.CompleteTask(ctx, user, 1, now)
			}},
			{"DeleteTask", func(ctx context.Context) error {
				return st.DeleteTask(ctx, user, 1)
			}},
			{"AddReminder", func(ctx context.Context) error {
				_, err := st.AddReminder(ctx, user, store.Reminder{Text: "Call", DueAt: now})
				return err
			}},
			{"GetReminder", func(ctx context.Context) error {
				_, err := st.GetReminder(ctx, user, 1)
				return err
			}},
			{"ListReminders", func(ctx context.Context) error {
				_, err := st.ListReminders(ctx, user)
				return err
			}},
			{"DueReminders", func(ctx context.Context) error {
				_, err := st.DueReminders(ctx, user, now)
				return err
			}},
			{"CancelReminder", func(ctx context.Context) error {
				return st.CancelReminder(ctx, user, 1, now)
			}},
			{"MarkReminderDelivered", func(ctx context.Context) error {
				_, err := st.MarkReminderDelivered(ctx, user, 1, now)
				return err
			}},
			{"SetCredential", func(ctx context.Context) error {
				return st.SetCredential(ctx, user, "todoist_token", []byte("ct"), []byte("nonce"))
			}},
			{"GetCredential", func(ctx context.Context) error {
				_, err := st.GetCredential(ctx, user, "todoist_token")
				return err
			}},
			{"ExternalIdentity", func(ctx context.Context) error {
				_, err := st.ExternalIdentity(ctx, user, "telegram")
				return err
			}},
			{"CreatePerson", func(ctx context.Context) error {
				_, err := st.CreatePerson(ctx, user, store.Person{DisplayName: "Marc"})
				return err
			}},
			{"UpdatePerson", func(ctx context.Context) error {
				_, err := st.UpdatePerson(ctx, user, 1, store.PersonUpdate{})
				return err
			}},
			{"GetPerson", func(ctx context.Context) error {
				_, err := st.GetPerson(ctx, user, 1)
				return err
			}},
			{"GetPersonByGoogleResource", func(ctx context.Context) error {
				_, err := st.GetPersonByGoogleResource(ctx, user, "people/c1")
				return err
			}},
			{"SearchPeople", func(ctx context.Context) error {
				_, err := st.SearchPeople(ctx, user, store.PersonFilter{})
				return err
			}},
			{"ListPersonTags", func(ctx context.Context) error {
				_, err := st.ListPersonTags(ctx, user)
				return err
			}},
			{"UpdatePersonTags", func(ctx context.Context) error {
				_, err := st.UpdatePersonTags(ctx, user, 1, []string{"friend"}, nil)
				return err
			}},
			{"AddPersonNote", func(ctx context.Context) error {
				_, err := st.AddPersonNote(ctx, user, 1, "Met in Lyon")
				return err
			}},
			{"DeletePersonNote", func(ctx context.Context) error {
				_, err := st.DeletePersonNote(ctx, user, 1)
				return err
			}},
			{"DeletePerson", func(ctx context.Context) error {
				return st.DeletePerson(ctx, user, 1)
			}},
			{"UpsertMailAccount", func(ctx context.Context) error {
				_, err := st.UpsertMailAccount(ctx, user, store.MailAccount{Account: "primary"})
				return err
			}},
			{"GetMailAccount", func(ctx context.Context) error {
				_, err := st.GetMailAccount(ctx, user, "primary")
				return err
			}},
			{"ListMailAccounts", func(ctx context.Context) error {
				_, err := st.ListMailAccounts(ctx, user)
				return err
			}},
			{"DeleteMailAccount", func(ctx context.Context) error {
				return st.DeleteMailAccount(ctx, user, "primary")
			}},
			{"CountMailSendsSince", func(ctx context.Context) error {
				_, err := st.CountMailSendsSince(ctx, user, "primary", now)
				return err
			}},
			{"RecordMailSend", func(ctx context.Context) error {
				return st.RecordMailSend(ctx, user, "primary", now)
			}},
			{"SearchIndexedMail", func(ctx context.Context) error {
				_, err := st.SearchIndexedMail(ctx, user, store.MailSearchFilter{Queries: []store.MailSearchQuery{{Lang: "en", Query: "invoice"}}})
				return err
			}},
			{"EmailThreadConversation", func(ctx context.Context) error {
				_, err := st.EmailThreadConversation(ctx, user, "<thread@example.com>")
				return err
			}},
			{"ClaimNextEmailInboxEvent", func(ctx context.Context) error {
				_, _, err := st.ClaimNextEmailInboxEvent(ctx, user, now, now)
				return err
			}},
			{"MarkEmailInboxEventSending", func(ctx context.Context) error {
				return st.MarkEmailInboxEventSending(ctx, user, 1, now)
			}},
			{"RequeueEmailInboxEvent", func(ctx context.Context) error {
				return st.RequeueEmailInboxEvent(ctx, user, 1, now, "dns_tempfail")
			}},
			{"CompleteEmailInboxEvent", func(ctx context.Context) error {
				return st.CompleteEmailInboxEvent(ctx, user, 1, store.InboxEventStatusProcessed, "", now)
			}},
			{"GetIndexedEmailWithAttachments", func(ctx context.Context) error {
				_, err := st.GetIndexedEmailWithAttachments(ctx, user, 1)
				return err
			}},
			{"UpsertTrustedContact", func(ctx context.Context) error {
				_, err := st.UpsertTrustedContact(ctx, user, store.TrustedEmailContact{Email: "c@example.com"})
				return err
			}},
			{"GetTrustedContact", func(ctx context.Context) error {
				_, err := st.GetTrustedContact(ctx, user, "c@example.com")
				return err
			}},
			{"ListTrustedContacts", func(ctx context.Context) error {
				_, err := st.ListTrustedContacts(ctx, user)
				return err
			}},
			{"DeleteTrustedContact", func(ctx context.Context) error {
				return st.DeleteTrustedContact(ctx, user, "c@example.com")
			}},
			{"TrustedEmailThreadConversation", func(ctx context.Context) error {
				_, err := st.TrustedEmailThreadConversation(ctx, user, "c@example.com", "<t1@example.com>")
				return err
			}},
			{"CountTrustedContactSendsSince", func(ctx context.Context) error {
				_, err := st.CountTrustedContactSendsSince(ctx, user, "c@example.com", now)
				return err
			}},
			{"CountTrustedThreadReplies", func(ctx context.Context) error {
				_, err := st.CountTrustedThreadReplies(ctx, user, "c@example.com", "<t1@example.com>")
				return err
			}},
			{"RecordTrustedContactSend", func(ctx context.Context) error {
				return st.RecordTrustedContactSend(ctx, user, "c@example.com", "<t1@example.com>", now)
			}},
			{"ListOpenTrustedIntakeTasks", func(ctx context.Context) error {
				_, err := st.ListOpenTrustedIntakeTasks(ctx, user, 5)
				return err
			}},
			{"UpsertBriefingSchedule", func(ctx context.Context) error {
				_, err := st.UpsertBriefingSchedule(ctx, user, store.BriefingSchedule{Kind: store.BriefingKindMorning, TimeOfDay: "08:00"})
				return err
			}},
			{"GetBriefingSchedule", func(ctx context.Context) error {
				_, err := st.GetBriefingSchedule(ctx, user, store.BriefingKindMorning)
				return err
			}},
			{"ListBriefingSchedules", func(ctx context.Context) error {
				_, err := st.ListBriefingSchedules(ctx, user)
				return err
			}},
			{"EnqueueScheduledBriefingRun", func(ctx context.Context) error {
				_, _, err := st.EnqueueScheduledBriefingRun(ctx, user, nil, store.BriefingKindMorning, nil)
				return err
			}},
			{"EnqueueManualBriefingRun", func(ctx context.Context) error {
				_, err := st.EnqueueManualBriefingRun(ctx, user, store.BriefingKindMorning)
				return err
			}},
			{"ClaimNextBriefingRun", func(ctx context.Context) error {
				_, _, err := st.ClaimNextBriefingRun(ctx, user, now, now)
				return err
			}},
			{"MarkBriefingRunGenerated", func(ctx context.Context) error {
				return st.MarkBriefingRunGenerated(ctx, user, 1, store.BriefingRun{RenderedText: "hi"})
			}},
			{"MarkBriefingRunDelivered", func(ctx context.Context) error {
				return st.MarkBriefingRunDelivered(ctx, user, 1, nil, now)
			}},
			{"RequeueBriefingRun", func(ctx context.Context) error {
				return st.RequeueBriefingRun(ctx, user, 1, store.BriefingStatusRetrying, now, "model", "timeout")
			}},
			{"FailBriefingRun", func(ctx context.Context) error {
				return st.FailBriefingRun(ctx, user, 1, "model", "permanent")
			}},
			{"CancelPendingBriefingRetries", func(ctx context.Context) error {
				_, err := st.CancelPendingBriefingRetries(ctx, user, store.BriefingKindMorning)
				return err
			}},
			{"ListUnnotifiedFailedBriefingRuns", func(ctx context.Context) error {
				_, err := st.ListUnnotifiedFailedBriefingRuns(ctx, user, now)
				return err
			}},
			{"MarkBriefingFailureNoticed", func(ctx context.Context) error {
				return st.MarkBriefingFailureNoticed(ctx, user, 1, now)
			}},
			{"LatestBriefingRun", func(ctx context.Context) error {
				_, err := st.LatestBriefingRun(ctx, user, store.BriefingKindMorning)
				return err
			}},
			{"GetBriefingMailCursor", func(ctx context.Context) error {
				_, err := st.GetBriefingMailCursor(ctx, user, "primary")
				return err
			}},
			{"ListBriefingMailCursors", func(ctx context.Context) error {
				_, err := st.ListBriefingMailCursors(ctx, user)
				return err
			}},
			{"UpsertBriefingMailCursor", func(ctx context.Context) error {
				_, err := st.UpsertBriefingMailCursor(ctx, user, store.BriefingMailCursor{Account: "primary", LastScheduledAt: now})
				return err
			}},
			{"GetIndexedEmailsByUIDs", func(ctx context.Context) error {
				_, err := st.GetIndexedEmailsByUIDs(ctx, user, "primary", "INBOX", 1, []uint32{1})
				return err
			}},
			{"GetIndexedAttachment", func(ctx context.Context) error {
				_, err := st.GetIndexedAttachment(ctx, user, "primary", "INBOX", 1, 1, "1.2")
				return err
			}},
			{"GetIndexedMessageAttachmentMeta", func(ctx context.Context) error {
				_, err := st.GetIndexedMessageAttachmentMeta(ctx, user, "primary", "INBOX", 1, 1)
				return err
			}},
			{"ListConversations", func(ctx context.Context) error {
				_, err := st.ListConversations(ctx, user, store.ConversationListFilter{})
				return err
			}},
			{"GetConversationSummary", func(ctx context.Context) error {
				_, err := st.GetConversationSummary(ctx, user, 1)
				return err
			}},
			{"ListConversationMessages", func(ctx context.Context) error {
				_, err := st.ListConversationMessages(ctx, user, 1, 0, 10)
				return err
			}},
			{"CreateAppConversation", func(ctx context.Context) error {
				_, _, _, err := st.CreateAppConversation(ctx, user, "hello", "hello", "key-1")
				return err
			}},
			{"RenameConversation", func(ctx context.Context) error {
				_, err := st.RenameConversation(ctx, user, 1, "New title")
				return err
			}},
			{"ConditionalAutoTitle", func(ctx context.Context) error {
				_, err := st.ConditionalAutoTitle(ctx, user, 1, "Auto title")
				return err
			}},
			{"SetConversationTurnError", func(ctx context.Context) error {
				return st.SetConversationTurnError(ctx, user, 1, "turn error")
			}},
			{"ListConversationMessagesAfter", func(ctx context.Context) error {
				_, err := st.ListConversationMessagesAfter(ctx, user, 1, 0, 10)
				return err
			}},
		}
	}

	covered := map[string]bool{"ListActiveUsers": true}
	for _, m := range methodsFor(New(nil)) {
		covered[m.name] = true
	}
	iface := reflect.TypeFor[store.Store]()
	for i := range iface.NumMethod() {
		name := iface.Method(i).Name
		if !covered[name] {
			t.Errorf("store.Store method %s is missing from TestUnscopedCallReturnsError", name)
		}
	}

	contexts := []struct {
		name string
		ctx  context.Context
		want error
	}{
		{"no user", context.Background(), identity.ErrNoUser},
		{"another user", identity.WithUser(context.Background(), 2), store.ErrUserMismatch},
	}
	for _, impl := range stores {
		for _, m := range methodsFor(impl.st) {
			for _, c := range contexts {
				t.Run(impl.name+"/"+m.name+"/"+c.name, func(t *testing.T) {
					if err := m.call(c.ctx); !errors.Is(err, c.want) {
						t.Errorf("got error %v, want %v", err, c.want)
					}
				})
			}
		}
	}
}

type mailIndexStoreSurface interface {
	ListActiveUsers(ctx context.Context) ([]identity.UserID, error)
	ListIMAPAccountsForUser(ctx context.Context, user identity.UserID) ([]store.IndexedMailAccount, error)
	GetSyncState(ctx context.Context, user identity.UserID, account, folder string) (store.EmailSyncState, error)
	ResetFolderIndex(ctx context.Context, user identity.UserID, account, folder string, newUIDValidity uint32) error
	UpsertIndexedBatch(ctx context.Context, user identity.UserID, state store.EmailSyncState, msgs []store.IndexedEmailInput) error
	UpdateMessageFlags(ctx context.Context, user identity.UserID, account, folder string, uidvalidity, uid uint32, flags []string) error
	UpdateFolderModSeq(ctx context.Context, user identity.UserID, account, folder string, uidvalidity uint32, highestModSeq uint64) error
	PruneDeletedUIDs(ctx context.Context, user identity.UserID, account, folder string, uidvalidity uint32, liveUIDs []uint32) error
	ListPendingAttachments(ctx context.Context, user identity.UserID, limit int) ([]store.PendingAttachment, error)
	UpdateAttachmentExtraction(ctx context.Context, user identity.UserID, attachmentID int64, upd store.AttachmentExtractionUpdate) error
}

func TestMailIndexStoreUnscopedCallReturnsError(t *testing.T) {
	const user identity.UserID = 1
	stores := []struct {
		name string
		st   mailIndexStoreSurface
	}{
		{"postgres", NewMailIndexStore(nil)},
		{"fake", testutil.NewFakeMailIndexStore(nil)},
	}

	methodsFor := func(st mailIndexStoreSurface) []struct {
		name string
		call func(ctx context.Context) error
	} {
		return []struct {
			name string
			call func(ctx context.Context) error
		}{
			{"ListIMAPAccountsForUser", func(ctx context.Context) error {
				_, err := st.ListIMAPAccountsForUser(ctx, user)
				return err
			}},
			{"GetSyncState", func(ctx context.Context) error {
				_, err := st.GetSyncState(ctx, user, "primary", "INBOX")
				return err
			}},
			{"ResetFolderIndex", func(ctx context.Context) error {
				return st.ResetFolderIndex(ctx, user, "primary", "INBOX", 1)
			}},
			{"UpsertIndexedBatch", func(ctx context.Context) error {
				return st.UpsertIndexedBatch(ctx, user, store.EmailSyncState{Account: "primary", Folder: "INBOX"}, nil)
			}},
			{"UpdateMessageFlags", func(ctx context.Context) error {
				return st.UpdateMessageFlags(ctx, user, "primary", "INBOX", 1, 1, nil)
			}},
			{"UpdateFolderModSeq", func(ctx context.Context) error {
				return st.UpdateFolderModSeq(ctx, user, "primary", "INBOX", 1, 10)
			}},
			{"PruneDeletedUIDs", func(ctx context.Context) error {
				return st.PruneDeletedUIDs(ctx, user, "primary", "INBOX", 1, []uint32{1})
			}},
			{"ListPendingAttachments", func(ctx context.Context) error {
				_, err := st.ListPendingAttachments(ctx, user, 10)
				return err
			}},
			{"UpdateAttachmentExtraction", func(ctx context.Context) error {
				return st.UpdateAttachmentExtraction(ctx, user, 1, store.AttachmentExtractionUpdate{
					Status:       store.AttachmentStatusOK,
					Text:         "ok",
					DetectedLang: "english",
				})
			}},
		}
	}

	covered := map[string]bool{"ListActiveUsers": true}
	for _, m := range methodsFor(NewMailIndexStore(nil)) {
		covered[m.name] = true
	}
	iface := reflect.TypeFor[mailIndexStoreSurface]()
	for i := range iface.NumMethod() {
		name := iface.Method(i).Name
		if !covered[name] {
			t.Errorf("mailIndexStoreSurface method %s is missing from TestMailIndexStoreUnscopedCallReturnsError", name)
		}
	}

	contexts := []struct {
		name string
		ctx  context.Context
		want error
	}{
		{"no user", context.Background(), identity.ErrNoUser},
		{"another user", identity.WithUser(context.Background(), 2), store.ErrUserMismatch},
	}
	for _, impl := range stores {
		for _, m := range methodsFor(impl.st) {
			for _, c := range contexts {
				t.Run(impl.name+"/"+m.name+"/"+c.name, func(t *testing.T) {
					if err := m.call(c.ctx); !errors.Is(err, c.want) {
						t.Errorf("got error %v, want %v", err, c.want)
					}
				})
			}
		}
	}
}
