//go:build integration

package postgres

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/epierre/nestor/internal/identity"
	"github.com/epierre/nestor/internal/store"
)

func TestMailIndexStoreTwoUserIsolationAndSearch(t *testing.T) {
	st, pool, a, b, ctxA, ctxB := twoScoped(t)
	idx := NewMailIndexStore(pool)

	// Provision active identities so mail_indexer_active_users lists both users.
	if _, err := pool.Exec(context.Background(),
		`INSERT INTO user_identities (platform, external_id, user_id) VALUES ('telegram', '1001', $1), ('telegram', '1002', $2)`,
		int64(a), int64(b),
	); err != nil {
		t.Fatalf("insert user_identities: %v", err)
	}

	// Configure mail accounts for both users under identical slug "primary".
	for _, tc := range []struct {
		ctx  context.Context
		user identity.UserID
		addr string
	}{
		{ctxA, a, "alice@example.com"},
		{ctxB, b, "bob@example.com"},
	} {
		if _, err := st.UpsertMailAccount(tc.ctx, tc.user, store.MailAccount{
			Account:      "primary",
			Role:         store.MailRolePersonal,
			Address:      tc.addr,
			IMAPHost:     "imap.migadu.com",
			IMAPPort:     993,
			IMAPUsername: tc.addr,
		}); err != nil {
			t.Fatalf("UpsertMailAccount %s: %v", tc.addr, err)
		}
		if err := st.SetCredential(tc.ctx, tc.user, "mail_imap_primary", []byte("ct-imap"), []byte("n-imap")); err != nil {
			t.Fatalf("SetCredential imap %s: %v", tc.addr, err)
		}
		if err := st.SetCredential(tc.ctx, tc.user, "mail_smtp_primary", []byte("ct-smtp"), []byte("n-smtp")); err != nil {
			t.Fatalf("SetCredential smtp %s: %v", tc.addr, err)
		}
	}

	now := time.Now().UTC().Truncate(time.Second)

	// Index French, English, and German messages + attachments for User A.
	batchA := []store.IndexedEmailInput{
		{
			Account:      "primary",
			Folder:       "INBOX",
			UIDValidity:  100,
			UID:          1,
			MessageID:    "<fr1@example.com>",
			From:         "EDF <facturation@edf.fr>",
			To:           []string{"alice@example.com"},
			Subject:      "Facture d'électricité janvier",
			SentAt:       now.Add(-48 * time.Hour),
			Flags:        []string{"\\Seen", "utility", "tax-2026"},
			BodyText:     "Bonjour Alice, votre relevé d'électricité pour janvier est prêt.",
			DetectedLang: "french",
		},
		{
			Account:      "primary",
			Folder:       "INBOX",
			UIDValidity:  100,
			UID:          2,
			MessageID:    "<de1@example.com>",
			From:         "Stadtwerke <billing@stadtwerke.de>",
			To:           []string{"alice@example.com"},
			Subject:      "Ihre Jahresabrechnung",
			SentAt:       now.Add(-24 * time.Hour),
			Flags:        []string{"tax-2026"},
			BodyText:     "Anbei finden Sie die Dokumente für den Zeitraum 2025.",
			DetectedLang: "german",
			Attachments: []store.IndexedAttachmentInput{
				{
					PartID:           "1.2",
					Filename:         "Stromrechnung_2025.pdf",
					MIMEType:         "application/pdf",
					SizeBytes:        42000,
					ExtractionStatus: store.AttachmentStatusOK,
					ExtractedText:    "Zählerstand und Verbrauch für Stromtarif 2025.",
					DetectedLang:     "german",
				},
			},
		},
		{
			Account:      "primary",
			Folder:       "Archive",
			UIDValidity:  200,
			UID:          5,
			MessageID:    "<en1@example.com>",
			From:         "PowerCo <support@power.example>",
			To:           []string{"alice@example.com"},
			Subject:      "Annual summary",
			SentAt:       now.Add(-12 * time.Hour),
			Flags:        []string{"\\Seen"},
			BodyText:     "Please review the attached electricity invoice.",
			DetectedLang: "english",
			Attachments: []store.IndexedAttachmentInput{
				{
					PartID:           "1.2",
					Filename:         "summary.docx",
					MIMEType:         "application/vnd.openxmlformats-officedocument.wordprocessingml.document",
					SizeBytes:        12000,
					ExtractionStatus: store.AttachmentStatusOK,
					ExtractedText:    "Total electricity invoice amount: 240 EUR.",
					DetectedLang:     "english",
				},
			},
		},
	}

	if err := idx.UpsertIndexedBatch(ctxA, a, store.EmailSyncState{
		Account:       "primary",
		Folder:        "INBOX",
		UIDValidity:   100,
		LastUID:       2,
		HighestModSeq: 50,
	}, batchA[:2]); err != nil {
		t.Fatalf("UpsertIndexedBatch A INBOX: %v", err)
	}
	if err := idx.UpsertIndexedBatch(ctxA, a, store.EmailSyncState{
		Account:       "primary",
		Folder:        "Archive",
		UIDValidity:   200,
		LastUID:       5,
		HighestModSeq: 10,
	}, batchA[2:]); err != nil {
		t.Fatalf("UpsertIndexedBatch A Archive: %v", err)
	}

	// Index a secret message for User B using matching keywords.
	if err := idx.UpsertIndexedBatch(ctxB, b, store.EmailSyncState{
		Account:       "primary",
		Folder:        "INBOX",
		UIDValidity:   100,
		LastUID:       1,
		HighestModSeq: 9,
	}, []store.IndexedEmailInput{{
		Account:      "primary",
		Folder:       "INBOX",
		UIDValidity:  100,
		UID:          1,
		MessageID:    "<bob-secret@example.com>",
		From:         "Secret <bob-only@example.com>",
		To:           []string{"bob@example.com"},
		Subject:      "Secret Stromrechnung électricité invoice for Bob",
		SentAt:       now,
		Flags:        []string{"tax-2026"},
		BodyText:     "Top secret Bob electricity invoice.",
		DetectedLang: "english",
	}}); err != nil {
		t.Fatalf("UpsertIndexedBatch B: %v", err)
	}

	// 1. Multilingual FR (unaccent) + EN + DE (pg_trgm compound) search for User A.
	hitsA, err := st.SearchIndexedMail(ctxA, a, store.MailSearchFilter{
		Queries: []store.MailSearchQuery{
			{Lang: "french", Query: "electricite"},
			{Lang: "english", Query: "electricity"},
			{Lang: "german", Query: "rechnung"},
		},
	})
	if err != nil {
		t.Fatalf("SearchIndexedMail A multilingual: %v", err)
	}
	if len(hitsA) != 3 {
		t.Fatalf("SearchIndexedMail A got %d hits, want 3: %+v", len(hitsA), hitsA)
	}
	for _, h := range hitsA {
		if strings.Contains(h.Subject, "Bob") || strings.Contains(h.BodySnippet, "Bob") {
			t.Fatalf("User A search leaked User B data: %+v", h)
		}
	}

	// Verify attachment attribution on German PDF ("Stromrechnung_2025.pdf" matched "rechnung" via pg_trgm).
	var foundDE bool
	for _, h := range hitsA {
		if h.MessageID == "<de1@example.com>" {
			foundDE = true
			if len(h.Attachments) != 1 || !h.Attachments[0].Matched || h.Attachments[0].Filename != "Stromrechnung_2025.pdf" {
				t.Errorf("DE attachment attribution = %+v", h.Attachments)
			}
		}
	}
	if !foundDE {
		t.Error("expected <de1@example.com> via pg_trgm German compound match on Stromrechnung_2025.pdf")
	}

	// 2. Filter by custom IMAP keyword label "tax-2026" and has_attachment=true.
	hasAtt := true
	labeledHits, err := st.SearchIndexedMail(ctxA, a, store.MailSearchFilter{
		Labels:        []string{"tax-2026"},
		HasAttachment: &hasAtt,
	})
	if err != nil {
		t.Fatalf("SearchIndexedMail A label+attachment: %v", err)
	}
	if len(labeledHits) != 1 || labeledHits[0].MessageID != "<de1@example.com>" {
		t.Errorf("labeledHits = %+v, want only <de1@example.com>", labeledHits)
	}

	// 3. UIDVALIDITY reset on User A's INBOX clears only A's INBOX without touching A's Archive or User B.
	if err := idx.ResetFolderIndex(ctxA, a, "primary", "INBOX", 101); err != nil {
		t.Fatalf("ResetFolderIndex: %v", err)
	}
	afterResetA, err := st.SearchIndexedMail(ctxA, a, store.MailSearchFilter{
		Queries: []store.MailSearchQuery{{Lang: "english", Query: "electricity"}},
	})
	if err != nil {
		t.Fatalf("SearchIndexedMail A after reset: %v", err)
	}
	if len(afterResetA) != 1 || afterResetA[0].Folder != "Archive" {
		t.Errorf("afterResetA = %+v, want only Archive message", afterResetA)
	}
	afterResetB, err := st.SearchIndexedMail(ctxB, b, store.MailSearchFilter{
		Queries: []store.MailSearchQuery{{Lang: "english", Query: "Bob"}},
	})
	if err != nil || len(afterResetB) != 1 {
		t.Errorf("afterResetB = (%+v, %v), want User B intact", afterResetB, err)
	}

	// 4. DeleteMailAccount for A cascades A's email_sync_state/email_messages/email_attachments while keeping B intact.
	if err := st.DeleteMailAccount(ctxA, a, "primary"); err != nil {
		t.Fatalf("DeleteMailAccount A: %v", err)
	}
	if _, err := idx.GetSyncState(ctxA, a, "primary", "Archive"); !errors.Is(err, store.ErrSyncStateNotFound) {
		t.Errorf("GetSyncState A Archive after delete = %v, want ErrSyncStateNotFound", err)
	}
	if lenAfterDel, err := st.SearchIndexedMail(ctxA, a, store.MailSearchFilter{Account: "primary"}); err != nil || len(lenAfterDel) != 0 {
		t.Errorf("SearchIndexedMail A after DeleteMailAccount = (%+v, %v), want empty", lenAfterDel, err)
	}
	if gotB, err := idx.GetSyncState(ctxB, b, "primary", "INBOX"); err != nil || gotB.LastUID != 1 {
		t.Errorf("GetSyncState B INBOX after A delete = (%+v, %v)", gotB, err)
	}
}

func TestMailIndexerRoleLeastPrivilege(t *testing.T) {
	ctx := context.Background()
	st, pool, a, _, ctxA, _ := twoScoped(t)

	if _, err := pool.Exec(ctx, `INSERT INTO user_identities (platform, external_id, user_id) VALUES ('telegram', '2001', $1)`, int64(a)); err != nil {
		t.Fatalf("insert identity: %v", err)
	}
	if _, err := st.UpsertMailAccount(ctxA, a, store.MailAccount{
		Account:      "primary",
		Role:         store.MailRolePersonal,
		Address:      "alice@example.com",
		IMAPHost:     "imap.migadu.com",
		IMAPPort:     993,
		IMAPUsername: "alice+imap@example.com",
		SMTPHost:     "smtp.migadu.com",
		SMTPPort:     465,
		SMTPTLS:      store.SMTPTLSImplicit,
		SMTPUsername: "alice@example.com",
	}); err != nil {
		t.Fatalf("UpsertMailAccount: %v", err)
	}
	if err := st.SetCredential(ctxA, a, "mail_imap_primary", []byte("ct-imap"), []byte("n-imap")); err != nil {
		t.Fatalf("SetCredential imap: %v", err)
	}
	if err := st.SetCredential(ctxA, a, "mail_smtp_primary", []byte("ct-smtp"), []byte("n-smtp")); err != nil {
		t.Fatalf("SetCredential smtp: %v", err)
	}
	if err := st.SetCredential(ctxA, a, "google_oauth", []byte("ct-oauth"), []byte("n-oauth")); err != nil {
		t.Fatalf("SetCredential google_oauth: %v", err)
	}

	// Provision a per-test login role inheriting mail_indexer_role so concurrent tests never collide.
	roleName := fmt.Sprintf("mail_indexer_test_%d", rand.Uint32())
	const rolePassword = "test-indexer-pw-least-priv"
	var dbName string
	if err := pool.QueryRow(ctx, `SELECT current_database()`).Scan(&dbName); err != nil {
		t.Fatalf("current_database: %v", err)
	}
	if _, err := pool.Exec(ctx, fmt.Sprintf(
		`CREATE ROLE %s LOGIN INHERIT NOSUPERUSER NOCREATEDB NOCREATEROLE PASSWORD '%s'`, roleName, rolePassword,
	)); err != nil {
		t.Fatalf("CREATE ROLE: %v", err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), fmt.Sprintf(`REVOKE ALL ON DATABASE %s FROM %s`, dbName, roleName))
		_, _ = pool.Exec(context.Background(), fmt.Sprintf(`REVOKE USAGE ON SCHEMA public FROM %s`, roleName))
		_, _ = pool.Exec(context.Background(), fmt.Sprintf(`DROP ROLE IF EXISTS %s`, roleName))
	})
	for _, stmt := range []string{
		fmt.Sprintf(`GRANT CONNECT ON DATABASE %s TO %s`, dbName, roleName),
		fmt.Sprintf(`GRANT USAGE ON SCHEMA public TO %s`, roleName),
		fmt.Sprintf(`GRANT mail_indexer_role TO %s`, roleName),
	} {
		if _, err := pool.Exec(ctx, stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}

	cfg := pool.Config().Copy()
	cfg.ConnConfig.User = roleName
	cfg.ConnConfig.Password = rolePassword
	rolePool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatalf("connect as indexer role: %v", err)
	}
	defer rolePool.Close()

	idx := NewMailIndexStore(rolePool)

	// Allowed: read active users, IMAP accounts, and ONLY mail_imap_* credentials.
	users, err := idx.ListActiveUsers(ctx)
	if err != nil || !slices.Contains(users, a) {
		t.Fatalf("ListActiveUsers = (%v, %v), want %d included", users, err, a)
	}
	accts, err := idx.ListIMAPAccountsForUser(ctxA, a)
	if err != nil || len(accts) != 1 || accts[0].CredentialKey != "mail_imap_primary" {
		t.Fatalf("ListIMAPAccountsForUser = (%+v, %v)", accts, err)
	}

	// Verify mail_indexer_imap_credentials never exposes mail_smtp_* or google_oauth.
	rows, err := rolePool.Query(ctx, `SELECT key FROM mail_indexer_imap_credentials`)
	if err != nil {
		t.Fatalf("query mail_indexer_imap_credentials: %v", err)
	}
	var keys []string
	for rows.Next() {
		var k string
		if err := rows.Scan(&k); err != nil {
			t.Fatal(err)
		}
		keys = append(keys, k)
	}
	rows.Close()
	if !slices.Equal(keys, []string{"mail_imap_primary"}) {
		t.Errorf("mail_indexer_imap_credentials keys = %v, want [mail_imap_primary]", keys)
	}

	// Allowed: write email_sync_state, email_messages, email_attachments.
	if err := idx.UpsertIndexedBatch(ctxA, a, store.EmailSyncState{
		Account:     "primary",
		Folder:      "INBOX",
		UIDValidity: 10,
		LastUID:     1,
	}, []store.IndexedEmailInput{{
		Account:      "primary",
		Folder:       "INBOX",
		UIDValidity:  10,
		UID:          1,
		Subject:      "Allowed write",
		SentAt:       time.Now().UTC(),
		BodyText:     "Hello",
		DetectedLang: "english",
		Attachments: []store.IndexedAttachmentInput{{
			PartID:           "1.2",
			Filename:         "doc.pdf",
			MIMEType:         "application/pdf",
			SizeBytes:        100,
			ExtractionStatus: store.AttachmentStatusPending,
		}},
	}}); err != nil {
		t.Fatalf("indexer role UpsertIndexedBatch failed: %v", err)
	}

	pending, err := idx.ListPendingAttachments(ctxA, a, 10)
	if err != nil || len(pending) != 1 {
		t.Fatalf("ListPendingAttachments = (%+v, %v)", pending, err)
	}
	if err := idx.UpdateAttachmentExtraction(ctxA, a, pending[0].ID, store.AttachmentExtractionUpdate{
		Status:        store.AttachmentStatusOK,
		Text:          "Extracted PDF text",
		DetectedLang:  "english",
		ContentSHA256: "abc123",
		TextTruncated: true,
	}); err != nil {
		t.Fatalf("UpdateAttachmentExtraction: %v", err)
	}
	var gotSHA string
	var gotTrunc bool
	if err := pool.QueryRow(ctx, `SELECT content_sha256, text_truncated FROM email_attachments WHERE id = $1`, pending[0].ID).Scan(&gotSHA, &gotTrunc); err != nil {
		t.Fatalf("query updated attachment columns: %v", err)
	}
	if gotSHA != "abc123" || !gotTrunc {
		t.Errorf("updated attachment = (%q, %v), want (abc123, true)", gotSHA, gotTrunc)
	}

	// Denied: direct access to sensitive base tables must fail with SQLSTATE 42501 (insufficient_privilege).
	deniedTables := []string{
		"user_credentials", "users", "user_identities", "mail_accounts", "mail_send_log",
		"conversations", "messages", "model_calls", "pending_actions", "tool_calls", "tasks", "reminders", "people",
		"briefing_schedules", "briefing_runs", "briefing_mail_cursors",
		"web_credentials", "http_sessions",
	}
	for _, tbl := range deniedTables {
		_, err := rolePool.Exec(ctx, fmt.Sprintf(`SELECT 1 FROM %s LIMIT 1`, tbl))
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || pgErr.Code != "42501" {
			t.Errorf("SELECT from %s as indexer role got err=%v, want SQLSTATE 42501", tbl, err)
		}
	}
	for _, stmt := range []string{
		`INSERT INTO web_credentials (user_id, login_name, password_hash) VALUES (1, 'evil', '$argon2id$v=19$m=32768,t=2,p=1$c2FsdHNhbHRzYWx0$a2V5a2V5a2V5a2V5a2V5a2V5a2V5a2V5a2V5a2V5a2U')`,
		`DELETE FROM http_sessions`,
		`INSERT INTO conversations (user_id, channel, title, title_source) VALUES (1, 'app', 'evil', 'manual')`,
		`UPDATE conversations SET title = 'hacked'`,
		`SELECT bound_json FROM pending_actions LIMIT 1`,
	} {
		_, err := rolePool.Exec(ctx, stmt)
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || pgErr.Code != "42501" {
			t.Errorf("%q as indexer role got err=%v, want SQLSTATE 42501", stmt, err)
		}
	}
}

func TestGetIndexedAttachmentUserIsolationAndTruncation(t *testing.T) {
	st, pool, a, b, ctxA, ctxB := twoScoped(t)
	idx := NewMailIndexStore(pool)

	for _, tc := range []struct {
		ctx  context.Context
		user identity.UserID
		addr string
	}{
		{ctxA, a, "alice@example.com"},
		{ctxB, b, "bob@example.com"},
	} {
		if _, err := st.UpsertMailAccount(tc.ctx, tc.user, store.MailAccount{
			Account:      "primary",
			Role:         store.MailRolePersonal,
			Address:      tc.addr,
			IMAPHost:     "imap.migadu.com",
			IMAPPort:     993,
			IMAPUsername: tc.addr,
		}); err != nil {
			t.Fatalf("UpsertMailAccount: %v", err)
		}
	}

	// Build >256 KiB UTF-8 text ending in multi-byte runes near the boundary.
	longText := strings.Repeat("é", (256*1024)/2+200)
	now := time.Now().UTC().Truncate(time.Second)

	if err := idx.UpsertIndexedBatch(ctxA, a, store.EmailSyncState{
		Account: "primary", Folder: "INBOX", UIDValidity: 500, LastUID: 10,
	}, []store.IndexedEmailInput{{
		Account:      "primary",
		Folder:       "INBOX",
		UIDValidity:  500,
		UID:          10,
		MessageID:    "<alice-10@example.com>",
		Subject:      "Alice invoice",
		SentAt:       now,
		BodyText:     "See attached.",
		DetectedLang: "french",
		Attachments: []store.IndexedAttachmentInput{
			{
				PartID:           "1.2",
				Filename:         "alice.txt",
				MIMEType:         "text/plain",
				SizeBytes:        int64(len(longText)),
				ContentSHA256:    "sha256-alice-12",
				ExtractionStatus: store.AttachmentStatusOK,
				ExtractedText:    longText,
				DetectedLang:     "french",
			},
			{
				PartID:           "1.3",
				Filename:         "pending.pdf",
				MIMEType:         "application/pdf",
				SizeBytes:        2048,
				ContentSHA256:    "sha256-alice-13",
				ExtractionStatus: store.AttachmentStatusPending,
			},
		},
	}}); err != nil {
		t.Fatalf("UpsertIndexedBatch A: %v", err)
	}

	if err := idx.UpsertIndexedBatch(ctxB, b, store.EmailSyncState{
		Account: "primary", Folder: "INBOX", UIDValidity: 500, LastUID: 10,
	}, []store.IndexedEmailInput{{
		Account:      "primary",
		Folder:       "INBOX",
		UIDValidity:  500,
		UID:          10,
		MessageID:    "<bob-10@example.com>",
		Subject:      "Bob secret",
		SentAt:       now,
		BodyText:     "Secret body.",
		DetectedLang: "english",
		Attachments: []store.IndexedAttachmentInput{{
			PartID:           "1.2",
			Filename:         "bob.txt",
			MIMEType:         "text/plain",
			SizeBytes:        50,
			ContentSHA256:    "sha256-bob-12",
			ExtractionStatus: store.AttachmentStatusOK,
			ExtractedText:    "BOB CONFIDENTIAL",
			DetectedLang:     "english",
		}},
	}}); err != nil {
		t.Fatalf("UpsertIndexedBatch B: %v", err)
	}

	// Exact uidvalidity lookup for User A.
	rec, err := st.GetIndexedAttachment(ctxA, a, "primary", "INBOX", 500, 10, "1.2")
	if err != nil {
		t.Fatalf("GetIndexedAttachment A exact: %v", err)
	}
	if rec.UIDValidity != 500 || rec.MessageID != "<alice-10@example.com>" || rec.ContentSHA256 != "sha256-alice-12" {
		t.Errorf("rec metadata = %+v", rec)
	}
	if !rec.TextTruncated || len(rec.ExtractedText) > maxIndexedTextBytes || !utf8.ValidString(rec.ExtractedText) {
		t.Errorf("rec truncation/UTF-8 invalid: truncated=%v len=%d valid=%v",
			rec.TextTruncated, len(rec.ExtractedText), utf8.ValidString(rec.ExtractedText))
	}
	if strings.Contains(rec.ExtractedText, "BOB") {
		t.Fatal("user A saw user B attachment text")
	}

	// uidvalidity == 0 resolves latest matching row for user A only.
	recZero, err := st.GetIndexedAttachment(ctxA, a, "primary", "INBOX", 0, 10, "1.2")
	if err != nil || recZero.UIDValidity != 500 || recZero.Filename != "alice.txt" {
		t.Errorf("GetIndexedAttachment A uidvalidity=0 = (%+v, %v)", recZero, err)
	}

	// User B sees only B's row; missing part or wrong uidvalidity returns ErrIndexedEmailNotFound.
	recB, err := st.GetIndexedAttachment(ctxB, b, "primary", "INBOX", 500, 10, "1.2")
	if err != nil || recB.ExtractedText != "BOB CONFIDENTIAL" {
		t.Errorf("GetIndexedAttachment B = (%+v, %v)", recB, err)
	}
	if _, err := st.GetIndexedAttachment(ctxB, b, "primary", "INBOX", 500, 10, "1.3"); !errors.Is(err, store.ErrIndexedEmailNotFound) {
		t.Errorf("user B reading A's part 1.3 err = %v, want ErrIndexedEmailNotFound", err)
	}
	if _, err := st.GetIndexedAttachment(ctxA, a, "primary", "INBOX", 999, 10, "1.2"); !errors.Is(err, store.ErrIndexedEmailNotFound) {
		t.Errorf("mismatched uidvalidity err = %v, want ErrIndexedEmailNotFound", err)
	}

	// UpdateAttachmentExtraction preserves existing SHA if empty, updates text_truncated when updated.
	pending, err := idx.ListPendingAttachments(ctxA, a, 10)
	if err != nil || len(pending) != 1 {
		t.Fatalf("ListPendingAttachments A = (%+v, %v)", pending, err)
	}
	if err := idx.UpdateAttachmentExtraction(ctxA, a, pending[0].ID, store.AttachmentExtractionUpdate{
		Status:        store.AttachmentStatusOK,
		Text:          "PDF content",
		DetectedLang:  "english",
		ContentSHA256: "",
		TextTruncated: true,
	}); err != nil {
		t.Fatalf("UpdateAttachmentExtraction: %v", err)
	}
	rec13, err := st.GetIndexedAttachment(ctxA, a, "primary", "INBOX", 500, 10, "1.3")
	if err != nil || rec13.ContentSHA256 != "sha256-alice-13" || !rec13.TextTruncated || rec13.ExtractedText != "PDF content" {
		t.Errorf("rec13 after update = (%+v, %v)", rec13, err)
	}

	// GetIndexedMessageAttachmentMeta returns UIDValidity, RFCMessageID, Subject, and attachment metadata without text blobs.
	metaA, err := st.GetIndexedMessageAttachmentMeta(ctxA, a, "primary", "INBOX", 0, 10)
	if err != nil {
		t.Fatalf("GetIndexedMessageAttachmentMeta A: %v", err)
	}
	if metaA.UIDValidity != 500 || metaA.RFCMessageID != "<alice-10@example.com>" || metaA.Subject != "Alice invoice" || len(metaA.Attachments) != 2 {
		t.Errorf("metaA = %+v", metaA)
	}
	if metaA.Attachments[0].PartID != "1.2" || metaA.Attachments[0].ContentSHA256 != "sha256-alice-12" || !metaA.Attachments[0].TextTruncated {
		t.Errorf("metaA.Attachments[0] = %+v", metaA.Attachments[0])
	}
	if _, err := st.GetIndexedMessageAttachmentMeta(ctxB, b, "primary", "INBOX", 500, 999); !errors.Is(err, store.ErrIndexedEmailNotFound) {
		t.Errorf("missing UID meta err = %v, want ErrIndexedEmailNotFound", err)
	}

	// SearchIndexedMail populates UIDValidity.
	hitsA, err := st.SearchIndexedMail(ctxA, a, store.MailSearchFilter{Account: "primary"})
	if err != nil || len(hitsA) != 1 || hitsA[0].UIDValidity != 500 {
		t.Errorf("SearchIndexedMail UIDValidity = (%+v, %v), want UIDValidity=500", hitsA, err)
	}
}
