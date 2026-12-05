//go:build integration

package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/epierre/nestor/internal/identity"
	"github.com/epierre/nestor/internal/model"
	"github.com/epierre/nestor/internal/store"
)

func TestEmailThreadConversationsIsolatedFromTelegram(t *testing.T) {
	st, _, a, b, ctxA, ctxB := twoScoped(t)

	tgA, err := st.ActiveConversation(ctxA, a)
	if err != nil {
		t.Fatalf("ActiveConversation A: %v", err)
	}
	if tgA.Channel != store.ChannelTelegram || tgA.ThreadKey != "" {
		t.Fatalf("tgA = %+v, want telegram with empty thread key", tgA)
	}

	t1A, err := st.EmailThreadConversation(ctxA, a, "<thread-1@example.com>")
	if err != nil {
		t.Fatalf("EmailThreadConversation A t1: %v", err)
	}
	t2A, err := st.EmailThreadConversation(ctxA, a, "<thread-2@example.com>")
	if err != nil {
		t.Fatalf("EmailThreadConversation A t2: %v", err)
	}
	t1B, err := st.EmailThreadConversation(ctxB, b, "<thread-1@example.com>")
	if err != nil {
		t.Fatalf("EmailThreadConversation B t1: %v", err)
	}
	if t1A.ID == tgA.ID || t1A.ID == t2A.ID || t1A.ID == t1B.ID {
		t.Fatalf("expected distinct conversation IDs, got tgA=%d t1A=%d t2A=%d t1B=%d", tgA.ID, t1A.ID, t2A.ID, t1B.ID)
	}

	// Same thread key returns same conversation.
	t1A2, err := st.EmailThreadConversation(ctxA, a, "<thread-1@example.com>")
	if err != nil || t1A2.ID != t1A.ID {
		t.Fatalf("repeat EmailThreadConversation = %+v (%v), want ID %d", t1A2, err, t1A.ID)
	}

	// /new (CloseConversation) closes only Telegram, leaving email threads intact.
	if err := st.CloseConversation(ctxA, a); err != nil {
		t.Fatalf("CloseConversation A: %v", err)
	}
	tgA2, err := st.ActiveConversation(ctxA, a)
	if err != nil {
		t.Fatalf("ActiveConversation A after close: %v", err)
	}
	if tgA2.ID == tgA.ID {
		t.Fatal("expected new Telegram conversation after CloseConversation")
	}
	t1AAfter, err := st.EmailThreadConversation(ctxA, a, "<thread-1@example.com>")
	if err != nil || t1AAfter.ID != t1A.ID {
		t.Fatalf("email thread changed after CloseConversation: got %d, want %d", t1AAfter.ID, t1A.ID)
	}

	// Messages in t1A stay isolated from tgA2 and t1B.
	if _, err := st.AppendMessage(ctxA, a, t1A.ID, model.RoleUser, "secret thread msg"); err != nil {
		t.Fatalf("AppendMessage t1A: %v", err)
	}
	if msgs, err := st.RecentMessages(ctxA, a, tgA2.ID, 10); err != nil || len(msgs) != 0 {
		t.Fatalf("tgA2 leaked messages: %+v (%v)", msgs, err)
	}
	if msgs, err := st.RecentMessages(ctxB, b, t1B.ID, 10); err != nil || len(msgs) != 0 {
		t.Fatalf("t1B leaked messages: %+v (%v)", msgs, err)
	}

	// PendingAction conversation scoping: SupersedePending in t1A does not supersede tgA2 proposals.
	now := time.Now().UTC().Truncate(time.Microsecond)
	if err := st.ProposeAction(ctxA, a, store.PendingAction{
		ID:             "act-tg",
		ConversationID: &tgA2.ID,
		ToolName:       "mail_send",
		ArgsJSON:       json.RawMessage(`{}`),
		ArgsHash:       "h1",
		Preview:        "p1",
		State:          store.PendingProposed,
		CreatedAt:      now,
		ExpiresAt:      now.Add(time.Hour),
	}); err != nil {
		t.Fatalf("ProposeAction act-tg: %v", err)
	}
	if err := st.ProposeAction(ctxA, a, store.PendingAction{
		ID:             "act-em",
		ConversationID: &t1A.ID,
		ToolName:       "mail_send",
		ArgsJSON:       json.RawMessage(`{}`),
		ArgsHash:       "h2",
		Preview:        "p2",
		State:          store.PendingProposed,
		CreatedAt:      now,
		ExpiresAt:      now.Add(time.Hour),
	}); err != nil {
		t.Fatalf("ProposeAction act-em: %v", err)
	}
	if _, err := st.SupersedePending(store.WithConversation(ctxA, t1A.ID), a, "mail_send", "act-em"); err != nil {
		t.Fatalf("SupersedePending: %v", err)
	}
	gotTG, err := st.GetPendingAction(ctxA, a, "act-tg")
	if err != nil || gotTG.State != store.PendingProposed {
		t.Fatalf("act-tg state = %q (%v), want proposed", gotTG.State, err)
	}
}

func TestEmailInboxEventsQueueAndLeastPrivilege(t *testing.T) {
	st, pool, a, b, ctxA, ctxB := twoScoped(t)
	idx := NewMailIndexStore(pool)

	for _, tc := range []struct {
		ctx  context.Context
		user identity.UserID
		addr string
	}{
		{ctxA, a, "nestor-a@example.com"},
		{ctxB, b, "nestor-b@example.com"},
	} {
		if _, err := st.UpsertMailAccount(tc.ctx, tc.user, store.MailAccount{
			Account:        "nestor",
			Role:           store.MailRoleAssistant,
			Address:        tc.addr,
			IMAPHost:       "imap.migadu.com",
			IMAPPort:       993,
			IMAPUsername:   tc.addr,
			OwnerAddresses: []string{"owner@example.com"},
		}); err != nil {
			t.Fatalf("UpsertMailAccount: %v", err)
		}
	}

	rawEmail := []byte("From: owner@example.com\r\nMessage-ID: <m1@example.com>\r\n\r\nHello Nestor")
	now := time.Now().UTC().Truncate(time.Microsecond)
	err := idx.UpsertIndexedBatch(ctxA, a, store.EmailSyncState{
		Account: "nestor", Folder: "INBOX", UIDValidity: 1, LastUID: 10,
	}, []store.IndexedEmailInput{{
		Account: "nestor", Folder: "INBOX", UIDValidity: 1, UID: 10,
		MessageID: "<m1@example.com>", From: "owner@example.com",
		Subject: "Test", SentAt: now, BodyText: "Hello Nestor", DetectedLang: "english",
		InboxEvent: &store.InboxEventInput{
			RFCMessageID: "<m1@example.com>",
			RawMessage:   rawEmail,
		},
	}})
	if err != nil {
		t.Fatalf("UpsertIndexedBatch: %v", err)
	}

	// Duplicate UID or Message-ID is idempotent.
	err = idx.UpsertIndexedBatch(ctxA, a, store.EmailSyncState{
		Account: "nestor", Folder: "INBOX", UIDValidity: 2, LastUID: 1,
	}, []store.IndexedEmailInput{{
		Account: "nestor", Folder: "INBOX", UIDValidity: 2, UID: 1,
		MessageID: "<m1@example.com>", From: "owner@example.com",
		Subject: "Test", SentAt: now, BodyText: "Hello Nestor", DetectedLang: "english",
		InboxEvent: &store.InboxEventInput{
			RFCMessageID: "<m1@example.com>",
			RawMessage:   rawEmail,
		},
	}})
	if err != nil {
		t.Fatalf("duplicate Message-ID UpsertIndexedBatch: %v", err)
	}

	// User B sees zero events for User A.
	if _, found, err := st.ClaimNextEmailInboxEvent(ctxB, b, now, now); err != nil || found {
		t.Fatalf("user B claimed user A event: found=%v err=%v", found, err)
	}

	ev, found, err := st.ClaimNextEmailInboxEvent(ctxA, a, now, now)
	if err != nil || !found {
		t.Fatalf("ClaimNextEmailInboxEvent A: found=%v err=%v", found, err)
	}
	if string(ev.RawMessage) != string(rawEmail) || ev.EmailMessageID == nil {
		t.Fatalf("claimed event mismatch: %+v", ev)
	}
	if err := st.CompleteEmailInboxEvent(ctxA, a, ev.ID, store.InboxEventStatusProcessed, "", now); err != nil {
		t.Fatalf("CompleteEmailInboxEvent: %v", err)
	}

	// Raw message is cleared after completion and no more unprocessed events exist.
	if _, found, err := st.ClaimNextEmailInboxEvent(ctxA, a, now, now); err != nil || found {
		t.Fatalf("expected no unprocessed events after complete: found=%v err=%v", found, err)
	}
	var rawLen *int
	if err := pool.QueryRow(context.Background(), `SELECT octet_length(raw_message) FROM email_inbox_events WHERE id = $1`, ev.ID).Scan(&rawLen); err != nil {
		t.Fatalf("check raw_message cleared: %v", err)
	}
	if rawLen != nil {
		t.Fatalf("raw_message not cleared: len=%d", *rawLen)
	}

	// Provision mail_indexer and verify least-privilege on email_inbox_events.
	pw := fmt.Sprintf("idx-pw-%d", rand.Int64())
	if err := ProvisionMailIndexerRole(context.Background(), pool, pw); err != nil {
		t.Fatalf("ProvisionMailIndexerRole: %v", err)
	}
	cfg := pool.Config().Copy()
	cfg.ConnConfig.User = "mail_indexer"
	cfg.ConnConfig.Password = pw
	idxPool, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		t.Fatalf("connect as mail_indexer: %v", err)
	}
	defer idxPool.Close()

	var count int
	if err := idxPool.QueryRow(context.Background(), `SELECT count(*) FROM email_inbox_events`).Scan(&count); err != nil {
		t.Fatalf("mail_indexer SELECT email_inbox_events: %v", err)
	}
	for _, stmt := range []string{
		`UPDATE email_inbox_events SET status = 'processed'`,
		`DELETE FROM email_inbox_events`,
	} {
		_, err := idxPool.Exec(context.Background(), stmt)
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || !strings.EqualFold(pgErr.Code, "42501") {
			t.Errorf("statement %q as mail_indexer: got %v, want SQLSTATE 42501", stmt, err)
		}
	}
}
