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

func TestAppConversationCreateIdempotencyTitlePrecedenceAndDeltaMessages(t *testing.T) {
	st, _, a, b, ctxA, ctxB := twoScoped(t)

	longFirst := "  " + strings.Repeat("é", 75) + "\nsecond line  "
	summary1, msg1, created1, err := st.CreateAppConversation(ctxA, a, longFirst, store.FallbackConversationTitle(longFirst), "client-key-1")
	if err != nil {
		t.Fatalf("CreateAppConversation 1: %v", err)
	}
	if !created1 {
		t.Fatal("created1 = false, want true")
	}
	if summary1.Channel != store.ChannelApp || summary1.EndedAt != nil {
		t.Errorf("summary1 = %+v, want channel='app' and EndedAt=nil", summary1)
	}
	if summary1.TitleSource != store.TitleSourceFallback || utf8.RuneCountInString(summary1.Title) != store.MaxAppFallbackTitleRunes {
		t.Errorf("summary1 title = (%q, %q), want fallback truncated to %d runes", summary1.Title, summary1.TitleSource, store.MaxAppFallbackTitleRunes)
	}
	if summary1.MessageCount != 1 || msg1.Role != model.RoleUser || msg1.Content != longFirst {
		t.Errorf("msg1=%+v summary1.MessageCount=%d", msg1, summary1.MessageCount)
	}

	// Idempotent replay with same (user_id, client_create_key) returns existing row without duplicate.
	summaryReplay, msgReplay, createdReplay, err := st.CreateAppConversation(ctxA, a, "different text ignored", "ignored", "client-key-1")
	if err != nil {
		t.Fatalf("CreateAppConversation replay: %v", err)
	}
	if createdReplay || summaryReplay.ID != summary1.ID || msgReplay.ID != msg1.ID {
		t.Fatalf("replay = (%+v, %+v, created=%v), want conv=%d msg=%d created=false", summaryReplay, msgReplay, createdReplay, summary1.ID, msg1.ID)
	}

	// Same client_create_key for user B creates an independent conversation.
	summaryB, _, createdB, err := st.CreateAppConversation(ctxB, b, "Bob secret prompt", "Bob secret prompt", "client-key-1")
	if err != nil || !createdB || summaryB.ID == summary1.ID {
		t.Fatalf("CreateAppConversation user B = (%+v, created=%v, err=%v)", summaryB, createdB, err)
	}

	// Empty client_create_key creates distinct conversations without colliding.
	c2, _, created2, err := st.CreateAppConversation(ctxA, a, "Second app chat", "Second app chat", "")
	if err != nil || !created2 || c2.ID == summary1.ID {
		t.Fatalf("CreateAppConversation empty key = (%+v, created=%v, err=%v)", c2, created2, err)
	}

	// ConditionalAutoTitle updates fallback -> auto, then skips if already auto or manual.
	updated, err := st.ConditionalAutoTitle(ctxA, a, summary1.ID, "  \"Clean Auto Title\" \n ")
	if err != nil || !updated {
		t.Fatalf("ConditionalAutoTitle 1 = (%v, %v), want (true, nil)", updated, err)
	}
	afterAuto, err := st.GetConversationSummary(ctxA, a, summary1.ID)
	if err != nil || afterAuto.Title != "Clean Auto Title" || afterAuto.TitleSource != store.TitleSourceAuto {
		t.Fatalf("afterAuto = (%+v, %v)", afterAuto, err)
	}
	updated2, err := st.ConditionalAutoTitle(ctxA, a, summary1.ID, "Should Not Overwrite Auto")
	if err != nil || updated2 {
		t.Fatalf("ConditionalAutoTitle 2 = (%v, %v), want (false, nil)", updated2, err)
	}

	// Manual rename on c2 prevents subsequent ConditionalAutoTitle from overwriting it.
	if _, err := st.RenameConversation(ctxA, a, c2.ID, "My Manual Title"); err != nil {
		t.Fatalf("RenameConversation c2: %v", err)
	}
	updatedManual, err := st.ConditionalAutoTitle(ctxA, a, c2.ID, "Late Auto Title")
	if err != nil || updatedManual {
		t.Fatalf("ConditionalAutoTitle after manual = (%v, %v), want (false, nil)", updatedManual, err)
	}
	gotC2, err := st.GetConversationSummary(ctxA, a, c2.ID)
	if err != nil || gotC2.Title != "My Manual Title" || gotC2.TitleSource != store.TitleSourceManual {
		t.Fatalf("gotC2 = (%+v, %v)", gotC2, err)
	}

	// Out-of-band last_turn_error persistence & clearing.
	if err := st.SetConversationTurnError(ctxA, a, summary1.ID, "model failed"); err != nil {
		t.Fatalf("SetConversationTurnError: %v", err)
	}
	withErr, err := st.GetConversationSummary(ctxA, a, summary1.ID)
	if err != nil || withErr.LastTurnError != "model failed" {
		t.Fatalf("withErr = (%+v, %v)", withErr, err)
	}
	if err := st.SetConversationTurnError(ctxA, a, summary1.ID, ""); err != nil {
		t.Fatalf("SetConversationTurnError clear: %v", err)
	}

	// Forward delta polling via ListConversationMessagesAfter.
	m2, err := st.AppendMessage(ctxA, a, summary1.ID, model.RoleAssistant, "Reply 1")
	if err != nil {
		t.Fatalf("AppendMessage m2: %v", err)
	}
	m3, err := st.AppendMessage(ctxA, a, summary1.ID, model.RoleUser, "Follow-up")
	if err != nil {
		t.Fatalf("AppendMessage m3: %v", err)
	}
	m4, err := st.AppendMessage(ctxA, a, summary1.ID, model.RoleAssistant, "Reply 2")
	if err != nil {
		t.Fatalf("AppendMessage m4: %v", err)
	}
	delta1, err := st.ListConversationMessagesAfter(ctxA, a, summary1.ID, msg1.ID, 2)
	if err != nil || !delta1.HasMore || len(delta1.Messages) != 2 || delta1.Messages[0].ID != m2.ID || delta1.Messages[1].ID != m3.ID {
		t.Fatalf("delta1 = (%+v, %v), want [m2, m3] HasMore=true", delta1, err)
	}
	delta2, err := st.ListConversationMessagesAfter(ctxA, a, summary1.ID, m3.ID, 2)
	if err != nil || delta2.HasMore || len(delta2.Messages) != 1 || delta2.Messages[0].ID != m4.ID {
		t.Fatalf("delta2 = (%+v, %v), want [m4] HasMore=false", delta2, err)
	}
	deltaEmpty, err := st.ListConversationMessagesAfter(ctxA, a, summary1.ID, m4.ID, 10)
	if err != nil || deltaEmpty.HasMore || len(deltaEmpty.Messages) != 0 {
		t.Fatalf("deltaEmpty = (%+v, %v), want empty", deltaEmpty, err)
	}
}

func TestRenameConversationTwoUserIsolationAndTrustedEmailExclusion(t *testing.T) {
	st, pool, a, b, ctxA, ctxB := twoScoped(t)
	idx := NewMailIndexStore(pool)

	if _, err := st.UpsertMailAccount(ctxA, a, store.MailAccount{
		Account: "primary", Role: store.MailRoleAssistant, Address: "nestor@example.com",
		IMAPHost: "imap.example.com", IMAPPort: 993, IMAPUsername: "nestor@example.com",
	}); err != nil {
		t.Fatalf("UpsertMailAccount: %v", err)
	}

	tgA, err := st.ActiveConversation(ctxA, a)
	if err != nil {
		t.Fatalf("ActiveConversation A: %v", err)
	}
	emailA, err := st.EmailThreadConversation(ctxA, a, "<rename-tax@example.com>")
	if err != nil {
		t.Fatalf("EmailThreadConversation A: %v", err)
	}
	if err := idx.UpsertIndexedBatch(ctxA, a, store.EmailSyncState{
		Account: "primary", Folder: "INBOX", UIDValidity: 1, LastUID: 1,
	}, []store.IndexedEmailInput{{
		Account: "primary", Folder: "INBOX", UIDValidity: 1, UID: 1,
		MessageID: "<rename-tax@example.com>", Subject: "Original Subject",
		SentAt: time.Now().UTC(), BodyText: "Body", DetectedLang: "english",
	}}); err != nil {
		t.Fatalf("UpsertIndexedBatch: %v", err)
	}
	appA, _, _, err := st.CreateAppConversation(ctxA, a, "Initial app", "Initial app", "")
	if err != nil {
		t.Fatalf("CreateAppConversation A: %v", err)
	}
	trustedA, err := st.TrustedEmailThreadConversation(ctxA, a, "friend@example.com", "<trusted-rename@example.com>")
	if err != nil {
		t.Fatalf("TrustedEmailThreadConversation A: %v", err)
	}
	tgB, err := st.ActiveConversation(ctxB, b)
	if err != nil {
		t.Fatalf("ActiveConversation B: %v", err)
	}

	// Rename across telegram, email (overrides indexed subject), and app.
	sumTG, err := st.RenameConversation(ctxA, a, tgA.ID, "  Telegram\t Planning \n ")
	if err != nil || sumTG.Title != "Telegram Planning" || sumTG.TitleSource != store.TitleSourceManual {
		t.Fatalf("RenameConversation telegram = (%+v, %v)", sumTG, err)
	}
	sumEmail, err := st.RenameConversation(ctxA, a, emailA.ID, "Tax Review 2026")
	if err != nil || sumEmail.Title != "Tax Review 2026" || sumEmail.TitleSource != store.TitleSourceManual {
		t.Fatalf("RenameConversation email = (%+v, %v)", sumEmail, err)
	}
	sumApp, err := st.RenameConversation(ctxA, a, appA.ID, "App Renamed")
	if err != nil || sumApp.Title != "App Renamed" || sumApp.TitleSource != store.TitleSourceManual {
		t.Fatalf("RenameConversation app = (%+v, %v)", sumApp, err)
	}

	// ListConversations reflects custom title on email and telegram too.
	listA, err := st.ListConversations(ctxA, a, store.ConversationListFilter{})
	if err != nil {
		t.Fatalf("ListConversations A: %v", err)
	}
	titles := make(map[int64]string)
	for _, c := range listA.Conversations {
		titles[c.ID] = c.Title
	}
	if titles[tgA.ID] != "Telegram Planning" || titles[emailA.ID] != "Tax Review 2026" || titles[appA.ID] != "App Renamed" {
		t.Errorf("listed titles = %+v", titles)
	}

	// Blank or >120 rune titles are rejected with ErrInvalidConversationTitle.
	if _, err := st.RenameConversation(ctxA, a, appA.ID, "   \t\n  "); !errors.Is(err, store.ErrInvalidConversationTitle) {
		t.Errorf("blank rename err = %v, want ErrInvalidConversationTitle", err)
	}
	if _, err := st.RenameConversation(ctxA, a, appA.ID, strings.Repeat("a", 121)); !errors.Is(err, store.ErrInvalidConversationTitle) {
		t.Errorf("oversized rename err = %v, want ErrInvalidConversationTitle", err)
	}

	// Missing, other-user, and trusted_email return indistinguishable ErrConversationNotFound (even when title is blank).
	for _, tc := range []struct {
		name string
		id   int64
	}{
		{"missing", 999999},
		{"other user", tgB.ID},
		{"trusted_email", trustedA.ID},
	} {
		if _, err := st.RenameConversation(ctxA, a, tc.id, "Valid Title"); !errors.Is(err, store.ErrConversationNotFound) {
			t.Errorf("RenameConversation(%s) err = %v, want ErrConversationNotFound", tc.name, err)
		}
		if _, err := st.RenameConversation(ctxA, a, tc.id, "   "); !errors.Is(err, store.ErrConversationNotFound) {
			t.Errorf("RenameConversation(%s, blank) err = %v, want ErrConversationNotFound", tc.name, err)
		}
		if _, err := st.ListConversationMessagesAfter(ctxA, a, tc.id, 0, 50); !errors.Is(err, store.ErrConversationNotFound) {
			t.Errorf("ListConversationMessagesAfter(%s) err = %v, want ErrConversationNotFound", tc.name, err)
		}
	}
}
