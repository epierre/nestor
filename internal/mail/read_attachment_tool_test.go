package mail_test

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapserver/imapmemserver"
	"github.com/epierre/nestor/internal/identity"
	"github.com/epierre/nestor/internal/mail"
	"github.com/epierre/nestor/internal/store"
	"github.com/epierre/nestor/internal/testutil"
	"github.com/epierre/nestor/internal/tools"
)

func parseAttachmentPage(t *testing.T, content string) (meta map[string]string, chunk string) {
	t.Helper()
	hdr, body, ok := strings.Cut(content, "\n\n")
	if !ok {
		t.Fatalf("unexpected attachment page format without blank separator:\n%s", content)
	}
	meta = make(map[string]string)
	for _, line := range strings.Split(hdr, "\n") {
		k, v, has := strings.Cut(line, ":")
		if has {
			meta[strings.TrimSpace(k)] = strings.TrimSpace(v)
		}
	}
	return meta, body
}

type errGetIndexedAttachmentStore struct {
	*testutil.FakeStore
	err error
}

func (s *errGetIndexedAttachmentStore) GetIndexedAttachment(context.Context, identity.UserID, string, string, uint32, uint32, string) (store.IndexedAttachmentRecord, error) {
	return store.IndexedAttachmentRecord{}, s.err
}

func TestMailReadAttachmentIndexedPaginationAndUTF8Boundaries(t *testing.T) {
	st := testutil.NewFakeStore()
	sealer := testSealer(t)
	prov := &testutil.FakeMailProvider{}
	var extractorCalls atomic.Int32
	ext := mail.AttachmentExtractorFunc(func(_ context.Context, _, _ string, _ []byte) mail.ExtractedAttachment {
		extractorCalls.Add(1)
		return mail.ExtractedAttachment{Status: store.AttachmentStatusOK, Text: "should not be called"}
	})

	const alice = identity.UserID(1)
	const bob = identity.UserID(2)
	seedAccount(t, st, alice, store.MailAccount{
		Account: "primary", Role: store.MailRolePersonal, Address: "alice@example.com",
		IMAPHost: "imap.example.com", IMAPPort: 993, IMAPUsername: "alice@example.com",
	})
	seedCredential(t, st, sealer, alice, mail.IMAPCredentialKey("primary"), "pw")

	reg := tools.NewRegistry()
	for _, tl := range mail.Tools(st, sealer, prov, time.UTC, time.Now, mail.WithAttachmentExtractor(ext)) {
		if err := reg.Register(tl); err != nil {
			t.Fatalf("Register %s: %v", tl.Name(), err)
		}
	}
	tl, err := reg.Lookup("mail_read_attachment")
	if err != nil {
		t.Fatalf("Lookup mail_read_attachment: %v", err)
	}
	if tl.Risk() != tools.RiskRead {
		t.Fatalf("Risk = %s, want read", tl.Risk())
	}
	if !tools.Enabled(identity.WithUser(context.Background(), alice), tl, alice) {
		t.Fatal("mail_read_attachment must be enabled for Alice")
	}
	if tools.Enabled(identity.WithUser(context.Background(), bob), tl, bob) {
		t.Fatal("mail_read_attachment must be disabled for unconfigured Bob")
	}

	// Build a ~70 KiB UTF-8 string containing 2-, 3-, and 4-byte runes ("café € 😀 ").
	pattern := "Facture électricité €2026 😀 Prüfung — "
	var fullBuf strings.Builder
	for fullBuf.Len() < 70*1024 {
		fullBuf.WriteString(pattern)
	}
	fullText := fullBuf.String()

	st.SeedIndexedMail(alice, store.IndexedEmailInput{
		Account:     "primary",
		Folder:      "INBOX",
		UIDValidity: 4242,
		UID:         11,
		From:        "billing@example.com",
		Subject:     "Large Invoice",
		SentAt:      time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC),
		BodyText:    "See attached.",
		Attachments: []store.IndexedAttachmentInput{
			{
				PartID:           "1.2",
				Filename:         "facture_70k.pdf",
				MIMEType:         "application/pdf",
				SizeBytes:        120000,
				ExtractionStatus: store.AttachmentStatusOK,
				ExtractedText:    fullText,
				TextTruncated:    false,
			},
			{
				PartID:           "1.3",
				Filename:         "capped_256k.txt",
				MIMEType:         "text/plain",
				SizeBytes:        400000,
				ExtractionStatus: store.AttachmentStatusOK,
				ExtractedText:    fullText,
				TextTruncated:    true,
			},
		},
	})

	ctx := identity.WithUser(context.Background(), alice)

	// Paginate full 70 KiB non-truncated indexed attachment across all pages.
	var reassembled strings.Builder
	offset := 0
	pages := 0
	for {
		rawArgs, _ := json.Marshal(map[string]any{
			"account": "primary", "folder": "INBOX", "uidvalidity": 4242, "uid": 11, "part_id": "1.2", "offset": offset,
		})
		if err := reg.Validate("mail_read_attachment", rawArgs); err != nil {
			t.Fatalf("Validate page %d: %v", pages, err)
		}
		res, err := tl.Execute(ctx, rawArgs)
		if err != nil {
			t.Fatalf("Execute page %d (offset=%d): %v", pages, offset, err)
		}
		if len(res.Content) > mail.MaxOutputBytes {
			t.Fatalf("page %d exceeded 32 KiB: len=%d", pages, len(res.Content))
		}
		if !utf8.ValidString(res.Content) {
			t.Fatalf("page %d produced invalid UTF-8", pages)
		}
		if res.Truncated {
			t.Fatalf("page %d set Result.Truncated=true when index text_truncated=false", pages)
		}
		meta, chunk := parseAttachmentPage(t, res.Content)
		reassembled.WriteString(chunk)
		pages++

		if meta["total_bytes"] != strconv.Itoa(len(fullText)) {
			t.Fatalf("page %d total_bytes = %q, want %d", pages, meta["total_bytes"], len(fullText))
		}
		hasMore := meta["has_more"] == "true"
		nextOffset, err := strconv.Atoi(meta["next_offset"])
		if err != nil {
			t.Fatalf("page %d invalid next_offset %q: %v", pages, meta["next_offset"], err)
		}
		if !hasMore {
			break
		}
		if nextOffset <= offset {
			t.Fatalf("page %d did not advance: offset=%d next_offset=%d", pages, offset, nextOffset)
		}
		offset = nextOffset
		if pages > 20 {
			t.Fatal("pagination loop exceeded 20 pages")
		}
	}
	if reassembled.String() != fullText {
		t.Fatalf("reassembled len=%d, want len=%d", reassembled.Len(), len(fullText))
	}
	if pages < 3 {
		t.Fatalf("expected >= 3 pages for 70 KiB with <=28 KiB/page, got %d", pages)
	}
	if len(prov.FetchAttachmentCalls()) != 0 || extractorCalls.Load() != 0 {
		t.Fatalf("indexed path triggered IMAP (%d) or extractor (%d)", len(prov.FetchAttachmentCalls()), extractorCalls.Load())
	}

	// Mid-rune offset snaps forward cleanly onto a UTF-8 rune boundary without cutting a character.
	smileyIdx := strings.Index(fullText, "😀")
	if smileyIdx < 0 {
		t.Fatal("missing 😀 in test string")
	}
	snapArgs, _ := json.Marshal(map[string]any{
		"account": "primary", "uid": 11, "part_id": "1.2", "offset": smileyIdx + 1, "max_bytes": 64,
	})
	snapRes, err := tl.Execute(ctx, snapArgs)
	if err != nil {
		t.Fatalf("Execute mid-rune offset: %v", err)
	}
	snapMeta, snapChunk := parseAttachmentPage(t, snapRes.Content)
	if !utf8.ValidString(snapChunk) {
		t.Fatalf("mid-rune offset produced invalid UTF-8: %q", snapChunk)
	}
	wantStart := smileyIdx + utf8.RuneLen('😀')
	if snapMeta["offset"] != strconv.Itoa(wantStart) {
		t.Errorf("mid-rune offset snapped to %q, want %d", snapMeta["offset"], wantStart)
	}

	// Row with text_truncated=true sets Result.Truncated ONLY on the final page (end_offset == total_bytes).
	firstTruncRes, err := tl.Execute(ctx, json.RawMessage(`{"account":"primary","uid":11,"part_id":"1.3","offset":0,"max_bytes":20000}`))
	if err != nil {
		t.Fatalf("truncated row first page: %v", err)
	}
	if firstTruncRes.Truncated {
		t.Error("Result.Truncated should be false on non-final page of 256 KiB-truncated row")
	}
	lastOffset := len(fullText) - 1024
	lastTruncArgs, _ := json.Marshal(map[string]any{
		"account": "primary", "uid": 11, "part_id": "1.3", "offset": lastOffset, "max_bytes": 28672,
	})
	lastTruncRes, err := tl.Execute(ctx, lastTruncArgs)
	if err != nil {
		t.Fatalf("truncated row final page: %v", err)
	}
	if !lastTruncRes.Truncated {
		t.Error("Result.Truncated should be true on final page of index-truncated row")
	}

	// Non-ErrIndexedEmailNotFound database error propagates directly without hitting IMAP.
	dbDownErr := errors.New("postgres connection refused")
	errReg := tools.NewRegistry()
	for _, tool := range mail.Tools(&errGetIndexedAttachmentStore{FakeStore: st, err: dbDownErr}, sealer, prov, time.UTC, time.Now) {
		_ = errReg.Register(tool)
	}
	errTl, _ := errReg.Lookup("mail_read_attachment")
	if _, err := errTl.Execute(ctx, json.RawMessage(`{"account":"primary","uid":11,"part_id":"1.2"}`)); !errors.Is(err, dbDownErr) {
		t.Fatalf("expected DB error to propagate, got %v", err)
	}
	if len(prov.FetchAttachmentCalls()) != 0 {
		t.Fatal("IMAP called despite DB error")
	}
}

func TestMailReadAttachmentShortCircuitsTerminalStatuses(t *testing.T) {
	st := testutil.NewFakeStore()
	sealer := testSealer(t)
	prov := &testutil.FakeMailProvider{}
	var extractorCalls atomic.Int32
	ext := mail.AttachmentExtractorFunc(func(_ context.Context, _, _ string, _ []byte) mail.ExtractedAttachment {
		extractorCalls.Add(1)
		return mail.ExtractedAttachment{Status: store.AttachmentStatusOK, Text: "unexpected"}
	})

	const alice = identity.UserID(1)
	seedAccount(t, st, alice, store.MailAccount{
		Account: "primary", Role: store.MailRolePersonal, Address: "alice@example.com",
		IMAPHost: "imap.example.com", IMAPPort: 993, IMAPUsername: "alice@example.com",
	})
	seedCredential(t, st, sealer, alice, mail.IMAPCredentialKey("primary"), "pw")

	st.SeedIndexedMail(alice, store.IndexedEmailInput{
		Account:     "primary",
		Folder:      "INBOX",
		UIDValidity: 1,
		UID:         50,
		From:        "sender@example.com",
		Subject:     "Terminal attachments",
		SentAt:      time.Date(2026, 3, 2, 10, 0, 0, 0, time.UTC),
		Attachments: []store.IndexedAttachmentInput{
			{PartID: "1.2", Filename: "scan.pdf", MIMEType: "application/pdf", SizeBytes: 2048, ExtractionStatus: store.AttachmentStatusEmpty},
			{PartID: "1.3", Filename: "photo.png", MIMEType: "image/png", SizeBytes: 4096, ExtractionStatus: store.AttachmentStatusUnsupported},
			{PartID: "1.4", Filename: "huge.pdf", MIMEType: "application/pdf", SizeBytes: 30 << 20, ExtractionStatus: store.AttachmentStatusTooLarge},
		},
	})

	reg := tools.NewRegistry()
	for _, tl := range mail.Tools(st, sealer, prov, time.UTC, time.Now, mail.WithAttachmentExtractor(ext)) {
		_ = reg.Register(tl)
	}
	tl, _ := reg.Lookup("mail_read_attachment")
	ctx := identity.WithUser(context.Background(), alice)

	scanRes, err := tl.Execute(ctx, json.RawMessage(`{"account":"primary","uid":50,"part_id":"1.2"}`))
	if err != nil {
		t.Fatalf("empty PDF execute: %v", err)
	}
	if !strings.Contains(strings.ToLower(scanRes.Content), "ocr") {
		t.Errorf("empty PDF response should explain OCR is unsupported: %q", scanRes.Content)
	}

	imgRes, err := tl.Execute(ctx, json.RawMessage(`{"account":"primary","uid":50,"part_id":"1.3"}`))
	if err != nil {
		t.Fatalf("unsupported image execute: %v", err)
	}
	if !strings.Contains(strings.ToLower(imgRes.Content), "vision") && !strings.Contains(strings.ToLower(imgRes.Content), "unsupported") {
		t.Errorf("image response should explain unsupported vision/format: %q", imgRes.Content)
	}

	bigRes, err := tl.Execute(ctx, json.RawMessage(`{"account":"primary","uid":50,"part_id":"1.4"}`))
	if err != nil {
		t.Fatalf("too_large execute: %v", err)
	}
	if !strings.Contains(strings.ToLower(bigRes.Content), "25 mib") {
		t.Errorf("too_large response should mention 25 MiB limit: %q", bigRes.Content)
	}

	if len(prov.FetchAttachmentCalls()) != 0 || extractorCalls.Load() != 0 {
		t.Fatalf("terminal statuses triggered IMAP (%d) or extractor (%d)", len(prov.FetchAttachmentCalls()), extractorCalls.Load())
	}
}

func TestMailReadAttachmentLiveFallbackCachesAcrossPagesWithoutSettingSeen(t *testing.T) {
	serverTLS, clientTLS := selfSignedTLS(t)
	mem, port := startMockIMAPServer(t, serverTLS, imap.CapSet{imap.CapIMAP4rev1: {}, imap.CapIMAP4rev2: {}, imap.CapUIDPlus: {}})
	uA := imapmemserver.NewUser("alice@example.com", "pw-a")
	uB := imapmemserver.NewUser("bob@example.com", "pw-b")
	mem.AddUser(uA)
	mem.AddUser(uB)
	_ = uA.Create("INBOX", nil)
	_ = uB.Create("INBOX", nil)

	// Unread message for Alice with a 100 KiB plain text attachment + a PDF attachment.
	att100K := strings.Repeat("Line from unindexed live attachment. ", 2800) // >100 KiB
	rawMsg := "Date: Mon, 30 Nov 2026 10:00:00 +0000\r\n" +
		"From: Billing <billing@example.com>\r\n" +
		"To: Alice <alice@example.com>\r\n" +
		"Subject: Unindexed attachments\r\n" +
		"Message-ID: <unindexed-1@example.com>\r\n" +
		"MIME-Version: 1.0\r\n" +
		"Content-Type: multipart/mixed; boundary=\"mix\"\r\n\r\n" +
		"--mix\r\n" +
		"Content-Type: text/plain; charset=utf-8\r\n\r\n" +
		"Body text.\r\n" +
		"--mix\r\n" +
		"Content-Type: text/plain; charset=utf-8; name=\"report.txt\"\r\n" +
		"Content-Disposition: attachment; filename=\"report.txt\"\r\n\r\n" +
		att100K + "\r\n" +
		"--mix\r\n" +
		"Content-Type: application/pdf; name=\"invoice.pdf\"\r\n" +
		"Content-Disposition: attachment; filename=\"invoice.pdf\"\r\n" +
		"Content-Transfer-Encoding: base64\r\n\r\n" +
		"JVBERi0xLjQK\r\n" +
		"--mix--\r\n"
	uidA := appendMemMessage(t, uA, "INBOX", rawMsg)

	// Seed a completely different attachment for Bob under the EXACT same (account="primary", folder="INBOX", uid=uidA, part_id="2").
	uidB := appendMemMessage(t, uB, "INBOX", strings.ReplaceAll(rawMsg, att100K, "BOB SECRET ATTACHMENT TEXT"))
	if uidB != uidA {
		t.Fatalf("expected matching UIDs in isolated mailboxes: uidA=%d uidB=%d", uidA, uidB)
	}

	st := testutil.NewFakeStore()
	sealer := testSealer(t)
	const alice = identity.UserID(1)
	const bob = identity.UserID(2)

	seedAccount(t, st, alice, store.MailAccount{
		Account: "primary", Role: store.MailRolePersonal, Address: "alice@example.com",
		IMAPHost: "127.0.0.1", IMAPPort: port, IMAPUsername: "alice@example.com",
	})
	seedCredential(t, st, sealer, alice, mail.IMAPCredentialKey("primary"), "pw-a")
	seedAccount(t, st, bob, store.MailAccount{
		Account: "primary", Role: store.MailRolePersonal, Address: "bob@example.com",
		IMAPHost: "127.0.0.1", IMAPPort: port, IMAPUsername: "bob@example.com",
	})
	seedCredential(t, st, sealer, bob, mail.IMAPCredentialKey("primary"), "pw-b")

	// Mark Alice's PDF as pending in the index to verify pending rows still take live fallback.
	st.SeedIndexedMail(alice, store.IndexedEmailInput{
		Account: "primary", Folder: "INBOX", UIDValidity: 1, UID: uidA,
		From: "billing@example.com", Subject: "Unindexed attachments",
		SentAt: time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC),
		Attachments: []store.IndexedAttachmentInput{{
			PartID: "3", Filename: "invoice.pdf", MIMEType: "application/pdf", SizeBytes: 9, ExtractionStatus: store.AttachmentStatusPending,
		}},
	})

	// Intercept IMAP calls via counting wrapper over real IMAPSMTPProvider (using TLSConfig override).
	innerProv := mail.NewIMAPSMTPProvider()
	var imapFetchCount atomic.Int32
	prov := &countingFetchProvider{
		IMAPSMTPProvider: innerProv,
		tls:              clientTLS,
		onFetch: func() {
			imapFetchCount.Add(1)
		},
	}

	var nowMuTime = time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	now := nowMuTime
	var extCalls atomic.Int32
	var pdfStatus = store.AttachmentStatusPending
	ext := mail.AttachmentExtractorFunc(func(_ context.Context, mimeType, _ string, raw []byte) mail.ExtractedAttachment {
		extCalls.Add(1)
		if mimeType == "application/pdf" {
			return mail.ExtractedAttachment{Status: pdfStatus}
		}
		return mail.ExtractedAttachment{Status: store.AttachmentStatusOK, Text: string(raw)}
	})

	reg := tools.NewRegistry()
	for _, tl := range mail.Tools(st, sealer, prov, time.UTC, func() time.Time { return now }, mail.WithAttachmentExtractor(ext)) {
		_ = reg.Register(tl)
	}
	tl, _ := reg.Lookup("mail_read_attachment")
	ctxA := identity.WithUser(context.Background(), alice)
	ctxB := identity.WithUser(context.Background(), bob)

	// 1. Page 1 fetches via EXAMINE+BODY.PEEK once and caches under Alice's key without setting \Seen.
	p1Args, _ := json.Marshal(map[string]any{"account": "primary", "uid": uidA, "part_id": "2", "offset": 0})
	p1Res, err := tl.Execute(ctxA, p1Args)
	if err != nil {
		t.Fatalf("page 1 live fallback: %v", err)
	}
	m1, chunk1 := parseAttachmentPage(t, p1Res.Content)
	if m1["source"] != "imap_live" || m1["has_more"] != "true" || imapFetchCount.Load() != 1 || extCalls.Load() != 1 {
		t.Fatalf("page 1 meta=%v imap=%d ext=%d", m1, imapFetchCount.Load(), extCalls.Load())
	}

	// Verify \Seen remained unset on Alice's mailbox.
	imapCfgA := mail.IMAPConfig{Host: "127.0.0.1", Port: port, Username: "alice@example.com", Secret: "pw-a", TLSConfig: clientTLS}
	unread, err := innerProv.ListMessages(context.Background(), imapCfgA, mail.ListRequest{Folder: "INBOX", UnreadOnly: true, Limit: 10})
	if err != nil || len(unread) != 1 || unread[0].UID != uidA {
		t.Fatalf("message was marked seen during FetchAttachment: unread=%+v err=%v", unread, err)
	}

	// 2. Page 2 hits Alice's cache directly (zero extra IMAP or extractor calls), even without uidvalidity!
	nextOff, err := strconv.Atoi(m1["next_offset"])
	if err != nil {
		t.Fatalf("invalid next_offset %q: %v", m1["next_offset"], err)
	}
	p2Args, _ := json.Marshal(map[string]any{"account": "primary", "uid": uidA, "part_id": "2", "offset": nextOff})
	p2Res, err := tl.Execute(ctxA, p2Args)
	if err != nil {
		t.Fatalf("page 2 cached: %v", err)
	}
	m2, chunk2 := parseAttachmentPage(t, p2Res.Content)
	if m2["source"] != "imap_cache" || imapFetchCount.Load() != 1 || extCalls.Load() != 1 || len(chunk1) == 0 || len(chunk2) == 0 {
		t.Fatalf("page 2 meta=%v imap=%d ext=%d", m2, imapFetchCount.Load(), extCalls.Load())
	}

	// 3. Bob cannot read Alice's cached entry even for identical (account, folder, uid, part_id).
	bobArgs, _ := json.Marshal(map[string]any{"account": "primary", "uid": uidB, "part_id": "2", "offset": 0})
	bobRes, err := tl.Execute(ctxB, bobArgs)
	if err != nil {
		t.Fatalf("Bob execute: %v", err)
	}
	bobMeta, bobChunk := parseAttachmentPage(t, bobRes.Content)
	if bobMeta["source"] != "imap_live" || !strings.Contains(bobChunk, "BOB SECRET ATTACHMENT TEXT") || strings.Contains(bobChunk, "Line from unindexed") {
		t.Fatalf("Bob isolated cache check failed: meta=%v chunk=%q", bobMeta, bobChunk)
	}

	// 4. Requesting body part_id "1" returns ErrAttachmentNotFound (tools.ErrValidation).
	bodyArgs, _ := json.Marshal(map[string]any{"account": "primary", "uid": uidA, "part_id": "1"})
	if _, err := tl.Execute(ctxA, bodyArgs); !errors.Is(err, mail.ErrAttachmentNotFound) || !errors.Is(err, tools.ErrValidation) {
		t.Fatalf("body part_id err = %v, want ErrAttachmentNotFound + ErrValidation", err)
	}

	// 5. Pending PDF diagnostic explains sandboxd unavailability clearly and is NOT cached.
	pdfArgs, _ := json.Marshal(map[string]any{"account": "primary", "uid": uidA, "part_id": "3"})
	pdfRes, err := tl.Execute(ctxA, pdfArgs)
	if err != nil {
		t.Fatalf("pending PDF fallback err: %v", err)
	}
	if !strings.Contains(strings.ToLower(pdfRes.Content), "sandboxd") || !strings.Contains(strings.ToLower(pdfRes.Content), "unavailable") {
		t.Errorf("pending PDF diagnostic unclear: %q", pdfRes.Content)
	}
	prevExt := extCalls.Load()
	if _, err := tl.Execute(ctxA, pdfArgs); err != nil {
		t.Fatalf("second pending PDF fallback err: %v", err)
	}
	if extCalls.Load() != prevExt+1 {
		t.Error("transient pending PDF failure should NOT be cached")
	}

	// 6. Advance clock past 10m TTL -> cache entry expires and re-fetches from IMAP.
	now = now.Add(11 * time.Minute)
	p2ExpiredRes, err := tl.Execute(ctxA, p2Args)
	if err != nil {
		t.Fatalf("post-TTL execute: %v", err)
	}
	mExpired, _ := parseAttachmentPage(t, p2ExpiredRes.Content)
	if mExpired["source"] != "imap_live" {
		t.Errorf("post-TTL source = %q, want imap_live", mExpired["source"])
	}

	// 7. LRU eviction: insert 17 distinct attachments (> max 16 entries) -> oldest entry is evicted.
	uidsLRU := make([]uint32, 0, 17)
	for i := range 17 {
		msg := strings.ReplaceAll(rawMsg, att100K, strings.Repeat(strconv.Itoa(i%10), 256))
		uidsLRU = append(uidsLRU, appendMemMessage(t, uA, "INBOX", msg))
		uArgs, _ := json.Marshal(map[string]any{"account": "primary", "uid": uidsLRU[i], "part_id": "2", "offset": 0})
		res, err := tl.Execute(ctxA, uArgs)
		if err != nil {
			t.Fatalf("LRU seed %d: %v", i, err)
		}
		meta, _ := parseAttachmentPage(t, res.Content)
		if meta["source"] != "imap_live" {
			t.Fatalf("LRU seed %d source = %q, want imap_live", i, meta["source"])
		}
	}
	// Newest entry (16) is still cached, whereas oldest entry (0) was evicted and re-fetches live.
	newestArgs, _ := json.Marshal(map[string]any{"account": "primary", "uid": uidsLRU[16], "part_id": "2", "offset": 0})
	newestRes, err := tl.Execute(ctxA, newestArgs)
	if err != nil {
		t.Fatalf("LRU newest check: %v", err)
	}
	if mNewest, _ := parseAttachmentPage(t, newestRes.Content); mNewest["source"] != "imap_cache" {
		t.Errorf("LRU newest source = %q, want imap_cache", mNewest["source"])
	}
	oldestArgs, _ := json.Marshal(map[string]any{"account": "primary", "uid": uidsLRU[0], "part_id": "2", "offset": 0})
	oldestRes, err := tl.Execute(ctxA, oldestArgs)
	if err != nil {
		t.Fatalf("LRU oldest check: %v", err)
	}
	if mOldest, _ := parseAttachmentPage(t, oldestRes.Content); mOldest["source"] != "imap_live" {
		t.Errorf("LRU oldest source = %q, want imap_live (evicted)", mOldest["source"])
	}
}

type countingFetchProvider struct {
	*mail.IMAPSMTPProvider
	tls     *tls.Config
	onFetch func()
}

func (c *countingFetchProvider) FetchAttachment(ctx context.Context, cfg mail.IMAPConfig, req mail.FetchAttachmentRequest) (mail.FetchedAttachment, error) {
	if c.tls != nil {
		cfg.TLSConfig = c.tls
	}
	if c.onFetch != nil {
		c.onFetch()
	}
	return c.IMAPSMTPProvider.FetchAttachment(ctx, cfg, req)
}
