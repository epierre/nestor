//go:build integration

package postgres

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/epierre/nestor/internal/model"
	"github.com/epierre/nestor/internal/store"
)

func TestConversationsReadTwoUserIsolationAndTrustedEmailExclusion(t *testing.T) {
	st, pool, a, b, ctxA, ctxB := twoScoped(t)
	idx := NewMailIndexStore(pool)

	if _, err := st.UpsertMailAccount(ctxA, a, store.MailAccount{
		Account: "primary", Role: store.MailRoleAssistant, Address: "nestor-a@example.com",
		IMAPHost: "imap.example.com", IMAPPort: 993, IMAPUsername: "nestor-a@example.com",
	}); err != nil {
		t.Fatalf("UpsertMailAccount A: %v", err)
	}

	// User A: closed telegram conversation, open telegram conversation, owner email conversation, trusted_email conversation.
	tgClosed, err := st.ActiveConversation(ctxA, a)
	if err != nil {
		t.Fatalf("ActiveConversation A1: %v", err)
	}
	if _, err := st.AppendMessage(ctxA, a, tgClosed.ID, model.RoleUser, "Old question"); err != nil {
		t.Fatalf("AppendMessage tgClosed: %v", err)
	}
	if err := st.CloseConversation(ctxA, a); err != nil {
		t.Fatalf("CloseConversation A: %v", err)
	}

	tgOpen, err := st.ActiveConversation(ctxA, a)
	if err != nil {
		t.Fatalf("ActiveConversation A2: %v", err)
	}
	if _, err := st.AppendMessage(ctxA, a, tgOpen.ID, model.RoleUser, "Hello open chat"); err != nil {
		t.Fatalf("AppendMessage tgOpen: %v", err)
	}

	emailConv, err := st.EmailThreadConversation(ctxA, a, "<tax-thread@example.com>")
	if err != nil {
		t.Fatalf("EmailThreadConversation A: %v", err)
	}
	if _, err := st.AppendMessage(ctxA, a, emailConv.ID, model.RoleUser, "Handle taxes"); err != nil {
		t.Fatalf("AppendMessage emailConv: %v", err)
	}
	if err := idx.UpsertIndexedBatch(ctxA, a, store.EmailSyncState{
		Account: "primary", Folder: "INBOX", UIDValidity: 1, LastUID: 1,
	}, []store.IndexedEmailInput{{
		Account: "primary", Folder: "INBOX", UIDValidity: 1, UID: 1,
		MessageID: "<tax-thread@example.com>", Subject: "Tax\t  documents\n",
		SentAt: time.Date(2026, 12, 8, 9, 0, 0, 0, time.UTC), BodyText: "Attached tax forms",
		DetectedLang: "english",
	}}); err != nil {
		t.Fatalf("UpsertIndexedBatch A: %v", err)
	}

	trustedConv, err := st.TrustedEmailThreadConversation(ctxA, a, "trusted@example.com", "<trusted@example.com>")
	if err != nil {
		t.Fatalf("TrustedEmailThreadConversation A: %v", err)
	}
	if _, err := st.AppendMessage(ctxA, a, trustedConv.ID, model.RoleUser, "Receptionist secret"); err != nil {
		t.Fatalf("AppendMessage trustedConv: %v", err)
	}

	// User B: open telegram conversation.
	tgB, err := st.ActiveConversation(ctxB, b)
	if err != nil {
		t.Fatalf("ActiveConversation B: %v", err)
	}
	if _, err := st.AppendMessage(ctxB, b, tgB.ID, model.RoleUser, "User B secret"); err != nil {
		t.Fatalf("AppendMessage tgB: %v", err)
	}

	pageA, err := st.ListConversations(ctxA, a, store.ConversationListFilter{})
	if err != nil {
		t.Fatalf("ListConversations A: %v", err)
	}
	if len(pageA.Conversations) != 3 {
		t.Fatalf("ListConversations A count = %d, want 3: %+v", len(pageA.Conversations), pageA.Conversations)
	}
	var gotEmailTitle string
	for _, c := range pageA.Conversations {
		if c.ID == trustedConv.ID || c.ID == tgB.ID {
			t.Fatalf("ListConversations A leaked forbidden conversation %+v", c)
		}
		if strings.Contains(c.Preview, "User B secret") || strings.Contains(c.Preview, "Receptionist secret") {
			t.Fatalf("ListConversations A leaked preview: %+v", c)
		}
		if c.ID == emailConv.ID {
			gotEmailTitle = c.Title
		}
	}
	if gotEmailTitle != "Tax documents" {
		t.Errorf("email conversation title = %q, want %q", gotEmailTitle, "Tax documents")
	}

	// Missing, other-user, and trusted_email IDs all return store.ErrConversationNotFound indistinguishably.
	for _, tc := range []struct {
		name string
		id   int64
	}{
		{"missing", 99999999},
		{"other user", tgB.ID},
		{"trusted_email", trustedConv.ID},
	} {
		if _, err := st.GetConversationSummary(ctxA, a, tc.id); !errors.Is(err, store.ErrConversationNotFound) {
			t.Errorf("GetConversationSummary(%s) err = %v, want ErrConversationNotFound", tc.name, err)
		}
		if _, err := st.ListConversationMessages(ctxA, a, tc.id, 0, 50); !errors.Is(err, store.ErrConversationNotFound) {
			t.Errorf("ListConversationMessages(%s) err = %v, want ErrConversationNotFound", tc.name, err)
		}
	}

	// User A can fetch own telegram and email summaries.
	sumEmail, err := st.GetConversationSummary(ctxA, a, emailConv.ID)
	if err != nil || sumEmail.Title != "Tax documents" || sumEmail.Channel != store.ChannelEmail || sumEmail.MessageCount != 1 {
		t.Fatalf("GetConversationSummary(email) = (%+v, %v)", sumEmail, err)
	}
}

func TestListConversationsActivityOrderSubjectAndKeysetPagination(t *testing.T) {
	ctx := context.Background()
	st, pool, a, _, ctxA, _ := twoScoped(t)
	idx := NewMailIndexStore(pool)

	if _, err := st.UpsertMailAccount(ctxA, a, store.MailAccount{
		Account: "primary", Role: store.MailRoleAssistant, Address: "nestor@example.com",
		IMAPHost: "imap.example.com", IMAPPort: 993, IMAPUsername: "nestor@example.com",
	}); err != nil {
		t.Fatalf("UpsertMailAccount: %v", err)
	}

	base := time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)

	// 1. Closed telegram with activity at base+20m.
	closedTG, err := st.ActiveConversation(ctxA, a)
	if err != nil {
		t.Fatalf("ActiveConversation 1: %v", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE conversations SET started_at = $2, ended_at = $3 WHERE id = $1`, closedTG.ID, base, base.Add(25*time.Minute)); err != nil {
		t.Fatalf("update closedTG: %v", err)
	}
	msgClosed, err := st.AppendMessage(ctxA, a, closedTG.ID, model.RoleUser, "Closed chat message")
	if err != nil {
		t.Fatalf("AppendMessage closedTG: %v", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE messages SET created_at = $2 WHERE id = $1`, msgClosed.ID, base.Add(20*time.Minute)); err != nil {
		t.Fatalf("update msgClosed time: %v", err)
	}

	// 2. Older open telegram started at base-1h that just received a newest message at base+40m (long multibyte preview).
	openOldTG, err := st.ActiveConversation(ctxA, a)
	if err != nil {
		t.Fatalf("ActiveConversation 2: %v", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE conversations SET started_at = $2 WHERE id = $1`, openOldTG.ID, base.Add(-time.Hour)); err != nil {
		t.Fatalf("update openOldTG: %v", err)
	}
	longUTF8 := strings.Repeat("é", 200)
	msgNewest, err := st.AppendMessage(ctxA, a, openOldTG.ID, model.RoleAssistant, "  "+longUTF8+"  ")
	if err != nil {
		t.Fatalf("AppendMessage openOldTG: %v", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE messages SET created_at = $2 WHERE id = $1`, msgNewest.ID, base.Add(40*time.Minute)); err != nil {
		t.Fatalf("update msgNewest time: %v", err)
	}

	// 3. Email conversation matched via in_reply_to with tool-only preview fallback at base+30m.
	emailConv, err := st.EmailThreadConversation(ctxA, a, "<root-thread@example.com>")
	if err != nil {
		t.Fatalf("EmailThreadConversation: %v", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE conversations SET started_at = $2 WHERE id = $1`, emailConv.ID, base.Add(5*time.Minute)); err != nil {
		t.Fatalf("update emailConv: %v", err)
	}
	if err := idx.UpsertIndexedBatch(ctxA, a, store.EmailSyncState{
		Account: "primary", Folder: "INBOX", UIDValidity: 2, LastUID: 1,
	}, []store.IndexedEmailInput{{
		Account: "primary", Folder: "INBOX", UIDValidity: 2, UID: 1,
		MessageID: "<reply@example.com>", InReplyTo: "<root-thread@example.com>",
		Subject: "Re: Quarterly Budget", SentAt: base.Add(30 * time.Minute),
		BodyText: "Numbers", DetectedLang: "english",
	}}); err != nil {
		t.Fatalf("UpsertIndexedBatch: %v", err)
	}
	msgEmailTool, err := st.AppendMessage(ctxA, a, emailConv.ID, model.RoleTool, "[data]\nFrom: alice@example.com\n\nPlease review Q4.")
	if err != nil {
		t.Fatalf("AppendMessage email tool: %v", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE messages SET created_at = $2 WHERE id = $1`, msgEmailTool.ID, base.Add(30*time.Minute)); err != nil {
		t.Fatalf("update msgEmailTool time: %v", err)
	}

	// 4. Zero-message conversation started at base+10m (activity_at = started_at).
	if err := st.CloseConversation(ctxA, a); err != nil {
		t.Fatalf("CloseConversation 2: %v", err)
	}
	zeroTG, err := st.ActiveConversation(ctxA, a)
	if err != nil {
		t.Fatalf("ActiveConversation 3: %v", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE conversations SET started_at = $2 WHERE id = $1`, zeroTG.ID, base.Add(10*time.Minute)); err != nil {
		t.Fatalf("update zeroTG: %v", err)
	}

	// Expected order: openOldTG (base+40m), emailConv (base+30m), closedTG (base+20m), zeroTG (base+10m).
	page1, err := st.ListConversations(ctxA, a, store.ConversationListFilter{Limit: 2})
	if err != nil {
		t.Fatalf("ListConversations page1: %v", err)
	}
	if len(page1.Conversations) != 2 || page1.NextCursor == nil {
		t.Fatalf("page1 = (%d items, cursor=%v), want 2 items and non-nil cursor", len(page1.Conversations), page1.NextCursor)
	}
	if page1.Conversations[0].ID != openOldTG.ID || page1.Conversations[1].ID != emailConv.ID {
		t.Fatalf("page1 IDs = [%d, %d], want [%d, %d]", page1.Conversations[0].ID, page1.Conversations[1].ID, openOldTG.ID, emailConv.ID)
	}
	if gotRunes := utf8.RuneCountInString(page1.Conversations[0].Preview); gotRunes != 160 || !utf8.ValidString(page1.Conversations[0].Preview) {
		t.Errorf("preview rune count = %d valid=%v, want 160 valid UTF-8", gotRunes, utf8.ValidString(page1.Conversations[0].Preview))
	}
	if page1.Conversations[1].Title != "Re: Quarterly Budget" || strings.HasPrefix(page1.Conversations[1].Preview, "[data]") {
		t.Errorf("email summary = %+v, want subject 'Re: Quarterly Budget' and [data] stripped preview", page1.Conversations[1])
	}

	page2, err := st.ListConversations(ctxA, a, store.ConversationListFilter{Limit: 2, Cursor: page1.NextCursor})
	if err != nil {
		t.Fatalf("ListConversations page2: %v", err)
	}
	if len(page2.Conversations) != 2 || page2.NextCursor != nil {
		t.Fatalf("page2 = (%d items, cursor=%v), want 2 items and nil cursor", len(page2.Conversations), page2.NextCursor)
	}
	if page2.Conversations[0].ID != closedTG.ID || page2.Conversations[1].ID != zeroTG.ID {
		t.Fatalf("page2 IDs = [%d, %d], want [%d, %d]", page2.Conversations[0].ID, page2.Conversations[1].ID, closedTG.ID, zeroTG.ID)
	}
	if page2.Conversations[1].MessageCount != 0 || page2.Conversations[1].LastMessageAt != nil || page2.Conversations[1].Preview != "" {
		t.Errorf("zero-message conversation = %+v", page2.Conversations[1])
	}
}

func TestListConversationMessagesRolesDataStrippingAndPagination(t *testing.T) {
	st, _, a, _, ctxA, _ := twoScoped(t)

	emailConv, err := st.EmailThreadConversation(ctxA, a, "<invoice@example.com>")
	if err != nil {
		t.Fatalf("EmailThreadConversation: %v", err)
	}

	m1, err := st.AppendMessage(ctxA, a, emailConv.ID, model.RoleUser, "[Owner forwarded an email without additional commentary. Inspect the untrusted email data below.]")
	if err != nil {
		t.Fatalf("AppendMessage m1: %v", err)
	}
	m2, err := st.AppendMessage(ctxA, a, emailConv.ID, model.RoleTool, "[data]\nSubject: Invoice\nBody:\nPlease review")
	if err != nil {
		t.Fatalf("AppendMessage m2: %v", err)
	}
	m3, err := st.AppendMessage(ctxA, a, emailConv.ID, model.RoleAssistant, "I checked the invoice.")
	if err != nil {
		t.Fatalf("AppendMessage m3: %v", err)
	}
	m4, err := st.AppendMessage(ctxA, a, emailConv.ID, model.RoleSystem, "Pending action abc was approved and ran.")
	if err != nil {
		t.Fatalf("AppendMessage m4: %v", err)
	}

	summary, err := st.GetConversationSummary(ctxA, a, emailConv.ID)
	if err != nil || summary.MessageCount != 4 {
		t.Fatalf("summary = (%+v, %v), want MessageCount == 4", summary, err)
	}

	// Page 1 (newest 2 messages, chronological ASC: m3, m4).
	p1, err := st.ListConversationMessages(ctxA, a, emailConv.ID, 0, 2)
	if err != nil {
		t.Fatalf("ListConversationMessages p1: %v", err)
	}
	if len(p1.Messages) != 2 || !p1.HasMore || p1.NextBeforeID != m3.ID {
		t.Fatalf("p1 = (%+v), want 2 msgs, HasMore=true, NextBeforeID=%d", p1, m3.ID)
	}
	if p1.Messages[0].ID != m3.ID || p1.Messages[0].Kind != store.MessageKindMessage ||
		p1.Messages[1].ID != m4.ID || p1.Messages[1].Kind != store.MessageKindApprovalStatus {
		t.Fatalf("p1 messages = %+v", p1.Messages)
	}

	// Page 2 (older 2 messages before m3: m1, m2).
	p2, err := st.ListConversationMessages(ctxA, a, emailConv.ID, p1.NextBeforeID, 2)
	if err != nil {
		t.Fatalf("ListConversationMessages p2: %v", err)
	}
	if len(p2.Messages) != 2 || p2.HasMore || p2.NextBeforeID != 0 {
		t.Fatalf("p2 = (%+v), want 2 msgs, HasMore=false, NextBeforeID=0", p2)
	}
	if p2.Messages[0].ID != m1.ID || p2.Messages[0].Role != model.RoleUser || p2.Messages[0].Kind != store.MessageKindSyntheticTrigger {
		t.Errorf("m1 = %+v, want synthetic_trigger", p2.Messages[0])
	}
	if p2.Messages[1].ID != m2.ID || p2.Messages[1].Role != model.RoleTool || p2.Messages[1].Kind != store.MessageKindEmailData ||
		p2.Messages[1].Content != "Subject: Invoice\nBody:\nPlease review" {
		t.Errorf("m2 = %+v, want email_data with [data]\\n stripped", p2.Messages[1])
	}

	// Telegram briefing synthetic triggers and 0-message conversation.
	tgConv, err := st.ActiveConversation(ctxA, a)
	if err != nil {
		t.Fatalf("ActiveConversation: %v", err)
	}
	emptyPage, err := st.ListConversationMessages(ctxA, a, tgConv.ID, 0, 50)
	if err != nil || len(emptyPage.Messages) != 0 || emptyPage.HasMore || emptyPage.NextBeforeID != 0 {
		t.Fatalf("emptyPage = (%+v, %v)", emptyPage, err)
	}
	if _, err := st.AppendMessage(ctxA, a, tgConv.ID, model.RoleUser, "[Scheduled morning briefing]"); err != nil {
		t.Fatalf("AppendMessage briefing: %v", err)
	}
	if _, err := st.AppendMessage(ctxA, a, tgConv.ID, model.RoleUser, "Normal user message"); err != nil {
		t.Fatalf("AppendMessage user: %v", err)
	}
	tgPage, err := st.ListConversationMessages(ctxA, a, tgConv.ID, 0, 50)
	if err != nil || len(tgPage.Messages) != 2 {
		t.Fatalf("tgPage = (%+v, %v)", tgPage, err)
	}
	if tgPage.Messages[0].Kind != store.MessageKindSyntheticTrigger || tgPage.Messages[1].Kind != store.MessageKindMessage {
		t.Errorf("tgPage kinds = [%s, %s]", tgPage.Messages[0].Kind, tgPage.Messages[1].Kind)
	}
}
