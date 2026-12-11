package mailindex

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/epierre/nestor/internal/credentials"
	"github.com/epierre/nestor/internal/identity"
	"github.com/epierre/nestor/internal/mail"
	"github.com/epierre/nestor/internal/mailindex/extract"
	"github.com/epierre/nestor/internal/store"
	"github.com/epierre/nestor/internal/testutil"
)

type fakeSyncFolder struct {
	uidvalidity   uint32
	highestModSeq uint64
	condstore     bool
	msgs          map[uint32]mail.SyncMessage
}

type fakeSyncProvider struct {
	folders       map[string]*fakeSyncFolder
	fetchedUIDs   []uint32
	failOnUID     uint32
	flagSyncCalls int
}

func (f *fakeSyncProvider) ListSyncFolders(context.Context, mail.IMAPConfig) ([]mail.SyncFolderInfo, error) {
	var out []mail.SyncFolderInfo
	for name := range f.folders {
		out = append(out, mail.SyncFolderInfo{Name: name})
	}
	slices.SortFunc(out, func(a, b mail.SyncFolderInfo) int { return strings.Compare(a.Name, b.Name) })
	return out, nil
}

func (f *fakeSyncProvider) ExamineFolder(_ context.Context, _ mail.IMAPConfig, folder string) (mail.SyncFolderState, error) {
	fd, ok := f.folders[folder]
	if !ok {
		return mail.SyncFolderState{}, errors.New("folder not found")
	}
	uids := make([]uint32, 0, len(fd.msgs))
	for u := range fd.msgs {
		uids = append(uids, u)
	}
	slices.Sort(uids)
	return mail.SyncFolderState{
		UIDValidity:   fd.uidvalidity,
		HighestModSeq: fd.highestModSeq,
		CondStore:     fd.condstore,
		AllUIDs:       uids,
	}, nil
}

func (f *fakeSyncProvider) FetchMessageBatch(
	_ context.Context,
	_ mail.IMAPConfig,
	folder string,
	uids []uint32,
	_ bool,
	_ int64,
	_ func(mimeType, filename string, sizeBytes int64) bool,
) ([]mail.SyncMessage, error) {
	fd := f.folders[folder]
	var out []mail.SyncMessage
	for _, u := range uids {
		if f.failOnUID != 0 && u == f.failOnUID {
			return nil, errors.New("simulated imap disconnect")
		}
		f.fetchedUIDs = append(f.fetchedUIDs, u)
		if m, ok := fd.msgs[u]; ok {
			out = append(out, m)
		}
	}
	return out, nil
}

func (f *fakeSyncProvider) FetchAttachmentPart(_ context.Context, _ mail.IMAPConfig, folder string, uid uint32, partID string, _ int64) ([]byte, bool, error) {
	fd := f.folders[folder]
	m, ok := fd.msgs[uid]
	if !ok {
		return nil, false, mail.ErrMessageNotFound
	}
	for _, a := range m.Attachments {
		if a.PartID == partID {
			return a.Raw, a.TooLarge, nil
		}
	}
	return nil, false, mail.ErrMessageNotFound
}

func (f *fakeSyncProvider) FetchFlagsSince(_ context.Context, _ mail.IMAPConfig, folder string, maxUID uint32, _ uint64, _ bool) ([]mail.SyncFlagUpdate, uint64, error) {
	f.flagSyncCalls++
	fd := f.folders[folder]
	var out []mail.SyncFlagUpdate
	for u, m := range fd.msgs {
		if u <= maxUID {
			out = append(out, mail.SyncFlagUpdate{UID: u, Flags: m.Flags, ModSeq: m.ModSeq})
		}
	}
	return out, fd.highestModSeq, nil
}

type fakePDFExtractor struct {
	available bool
	text      string
	truncated bool
}

func (p *fakePDFExtractor) ExtractPDF(context.Context, []byte) extract.PDFExtractResult {
	if !p.available {
		return extract.PDFExtractResult{Status: store.AttachmentStatusPending}
	}
	if p.text == "" {
		return extract.PDFExtractResult{Status: store.AttachmentStatusEmpty}
	}
	return extract.PDFExtractResult{Status: store.AttachmentStatusOK, Text: p.text, Truncated: p.truncated}
}

func setupSyncUser(t *testing.T, base *testutil.FakeStore, sealer *credentials.Sealer, user identity.UserID, account, host string) {
	t.Helper()
	base.AddIdentity("telegram", itoaUser(user), user)
	ctx := identity.WithUser(context.Background(), user)
	if _, err := base.UpsertMailAccount(ctx, user, store.MailAccount{
		Account:      account,
		Role:         store.MailRolePersonal,
		Address:      account + "@example.com",
		IMAPHost:     host,
		IMAPPort:     993,
		IMAPUsername: host + "-user",
	}); err != nil {
		t.Fatal(err)
	}
	ct, nonce, err := sealer.Seal(user, mail.IMAPCredentialKey(account), []byte("imap-pw"))
	if err != nil {
		t.Fatal(err)
	}
	if err := base.SetCredential(ctx, user, mail.IMAPCredentialKey(account), ct, nonce); err != nil {
		t.Fatal(err)
	}
}

func itoaUser(u identity.UserID) string {
	return string(rune('0' + u))
}

func TestSyncWorkerResumableBackfillAndUIDValidityReset(t *testing.T) {
	base := testutil.NewFakeStore()
	idxStore := testutil.NewFakeMailIndexStore(base)
	sealer, err := credentials.NewSealer(bytes.Repeat([]byte{3}, credentials.KeySize))
	if err != nil {
		t.Fatal(err)
	}
	setupSyncUser(t, base, sealer, 1, "primary", "imap.user1")

	now := time.Date(2026, 5, 1, 10, 0, 0, 0, time.UTC)
	prov := &fakeSyncProvider{
		folders: map[string]*fakeSyncFolder{
			"INBOX": {
				uidvalidity: 100,
				msgs: map[uint32]mail.SyncMessage{
					1: {UID: 1, UIDValidity: 100, Date: now, Subject: "Msg 1", Body: "First"},
					2: {UID: 2, UIDValidity: 100, Date: now, Subject: "Msg 2", Body: "Second"},
					3: {UID: 3, UIDValidity: 100, Date: now, Subject: "Msg 3", Body: "Third"},
				},
			},
		},
		failOnUID: 3, // Fail during batch 2 after batch 1 (UID 1..2) commits.
	}

	w := &Worker{
		Store:     idxStore,
		Sealer:    sealer,
		Provider:  prov,
		BatchSize: 2,
	}

	// First run: batch 1 (UID 1, 2) commits; batch 2 (UID 3) disconnects.
	if err := w.SyncOnce(context.Background()); err != nil {
		t.Fatalf("SyncOnce 1: %v", err)
	}
	ctx1 := identity.WithUser(context.Background(), 1)
	cur, err := idxStore.GetSyncState(ctx1, 1, "primary", "INBOX")
	if err != nil || cur.LastUID != 2 {
		t.Fatalf("cursor after batch 1 = (%+v, %v), want LastUID=2", cur, err)
	}

	// Second run: disconnect cleared; resumes from UID 3 without re-fetching UIDs 1..2.
	prov.failOnUID = 0
	prov.fetchedUIDs = nil
	if err := w.SyncOnce(context.Background()); err != nil {
		t.Fatalf("SyncOnce 2: %v", err)
	}
	if !slices.Equal(prov.fetchedUIDs, []uint32{3}) {
		t.Errorf("resumed fetchedUIDs = %v, want [3]", prov.fetchedUIDs)
	}
	cur, _ = idxStore.GetSyncState(ctx1, 1, "primary", "INBOX")
	if cur.LastUID != 3 {
		t.Errorf("cursor after resume = %d, want 3", cur.LastUID)
	}

	// UIDVALIDITY change clears old messages and re-indexes cleanly without orphans.
	prov.folders["INBOX"] = &fakeSyncFolder{
		uidvalidity: 200,
		msgs: map[uint32]mail.SyncMessage{
			1: {UID: 1, UIDValidity: 200, Date: now, Subject: "Fresh UIDValidity 200", Body: "Clean slate"},
		},
	}
	if err := w.SyncOnce(context.Background()); err != nil {
		t.Fatalf("SyncOnce 3 (UIDVALIDITY reset): %v", err)
	}
	hits, err := base.SearchIndexedMail(ctx1, 1, store.MailSearchFilter{Account: "primary"})
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 1 || hits[0].Subject != "Fresh UIDValidity 200" {
		t.Errorf("hits after UIDVALIDITY reset = %+v, want only Fresh UIDValidity 200", hits)
	}
}

func TestSyncWorkerSandboxdUnavailableMarksPendingAndRetries(t *testing.T) {
	base := testutil.NewFakeStore()
	idxStore := testutil.NewFakeMailIndexStore(base)
	sealer, err := credentials.NewSealer(bytes.Repeat([]byte{4}, credentials.KeySize))
	if err != nil {
		t.Fatal(err)
	}
	setupSyncUser(t, base, sealer, 1, "primary", "imap.user1")

	now := time.Date(2026, 5, 2, 10, 0, 0, 0, time.UTC)
	prov := &fakeSyncProvider{
		folders: map[string]*fakeSyncFolder{
			"INBOX": {
				uidvalidity: 10,
				msgs: map[uint32]mail.SyncMessage{
					1: {
						UID: 1, UIDValidity: 10, Date: now,
						Subject: "Contract PDF",
						Body:    "Please see attachment.",
						Attachments: []mail.SyncAttachmentPart{{
							PartID:    "1.2",
							Filename:  "facture_2025.pdf",
							MIMEType:  "application/pdf",
							SizeBytes: 512,
							Raw:       []byte("%PDF-1.4\nbody"),
						}},
					},
				},
			},
		},
	}
	pdf := &fakePDFExtractor{available: false}
	w := &Worker{Store: idxStore, Sealer: sealer, Provider: prov, PDF: pdf}

	// Cycle 1: sandboxd unavailable -> attachment saved as pending, filename still indexed.
	if err := w.SyncOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	ctx1 := identity.WithUser(context.Background(), 1)
	pending, err := idxStore.ListPendingAttachments(ctx1, 1, 10)
	if err != nil || len(pending) != 1 {
		t.Fatalf("pending = (%+v, %v), want 1 pending", pending, err)
	}
	byName, err := base.SearchIndexedMail(ctx1, 1, store.MailSearchFilter{Filename: "facture_2025"})
	if err != nil || len(byName) != 1 {
		t.Fatalf("filename search while pending = (%+v, %v)", byName, err)
	}

	// Cycle 2: sandboxd recovers -> pending attachment extracted and updated to ok.
	pdf.available = true
	pdf.text = "Jahresabrechnung extracted content"
	if err := w.SyncOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	pending2, _ := idxStore.ListPendingAttachments(ctx1, 1, 10)
	if len(pending2) != 0 {
		t.Errorf("pending after recovery = %+v, want 0", pending2)
	}
	byText, err := base.SearchIndexedMail(ctx1, 1, store.MailSearchFilter{
		Queries: []store.MailSearchQuery{{Lang: "german", Query: "Jahresabrechnung"}},
	})
	if err != nil || len(byText) != 1 || len(byText[0].Attachments) != 1 || !byText[0].Attachments[0].Matched {
		t.Errorf("search after PDF retry = (%+v, %v)", byText, err)
	}
}

func TestSyncWorkerCustomKeywordsAndTwoUserIsolation(t *testing.T) {
	base := testutil.NewFakeStore()
	idxStore := testutil.NewFakeMailIndexStore(base)
	sealer, err := credentials.NewSealer(bytes.Repeat([]byte{6}, credentials.KeySize))
	if err != nil {
		t.Fatal(err)
	}
	setupSyncUser(t, base, sealer, 1, "primary", "imap.alice")
	setupSyncUser(t, base, sealer, 2, "primary", "imap.bob")

	now := time.Date(2026, 5, 3, 10, 0, 0, 0, time.UTC)
	prov := &routedFakeSyncProvider{
		byHost: map[string]*fakeSyncProvider{
			"imap.alice": {
				folders: map[string]*fakeSyncFolder{
					"INBOX": {
						uidvalidity:   1,
						highestModSeq: 10,
						condstore:     true,
						msgs: map[uint32]mail.SyncMessage{
							1: {UID: 1, UIDValidity: 1, Date: now, Subject: "Alice tax doc", Flags: []string{`\Seen`}, ModSeq: 10},
							2: {UID: 2, UIDValidity: 1, Date: now, Subject: "Alice deleted soon", Flags: []string{`\Seen`}, ModSeq: 10},
						},
					},
				},
			},
			"imap.bob": {
				folders: map[string]*fakeSyncFolder{
					"INBOX": {
						uidvalidity: 1,
						msgs: map[uint32]mail.SyncMessage{
							1: {UID: 1, UIDValidity: 1, Date: now, Subject: "Bob secret tax doc", Flags: []string{"tax-2026"}},
						},
					},
				},
			},
		},
	}

	curNow := now
	w := &Worker{
		Store:               idxStore,
		Sealer:              sealer,
		Provider:            prov,
		FlagRefreshInterval: time.Hour,
		Now:                 func() time.Time { return curNow },
	}
	if err := w.SyncOnce(context.Background()); err != nil {
		t.Fatal(err)
	}

	// Alice adds custom keyword tax-2026 via FairEmail (modseq advances) and expunges UID 2.
	aliceInbox := prov.byHost["imap.alice"].folders["INBOX"]
	aliceInbox.msgs[1] = mail.SyncMessage{UID: 1, UIDValidity: 1, Date: now, Subject: "Alice tax doc", Flags: []string{`\Seen`, "tax-2026"}, ModSeq: 15}
	aliceInbox.highestModSeq = 15
	delete(aliceInbox.msgs, 2)

	curNow = curNow.Add(5 * time.Minute)
	if err := w.SyncOnce(context.Background()); err != nil {
		t.Fatal(err)
	}

	ctxA := identity.WithUser(context.Background(), 1)
	hitsA, err := base.SearchIndexedMail(ctxA, 1, store.MailSearchFilter{Labels: []string{"tax-2026"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(hitsA) != 1 || hitsA[0].UID != 1 || hitsA[0].Subject != "Alice tax doc" {
		t.Errorf("Alice labeled hits after CONDSTORE+expunge = %+v", hitsA)
	}
	allA, _ := base.SearchIndexedMail(ctxA, 1, store.MailSearchFilter{Account: "primary"})
	if len(allA) != 1 {
		t.Errorf("Alice expunged UID 2 still present: %+v", allA)
	}
}

type routedFakeSyncProvider struct {
	byHost map[string]*fakeSyncProvider
}

func (r *routedFakeSyncProvider) ListSyncFolders(ctx context.Context, cfg mail.IMAPConfig) ([]mail.SyncFolderInfo, error) {
	return r.byHost[cfg.Host].ListSyncFolders(ctx, cfg)
}
func (r *routedFakeSyncProvider) ExamineFolder(ctx context.Context, cfg mail.IMAPConfig, folder string) (mail.SyncFolderState, error) {
	return r.byHost[cfg.Host].ExamineFolder(ctx, cfg, folder)
}
func (r *routedFakeSyncProvider) FetchMessageBatch(ctx context.Context, cfg mail.IMAPConfig, folder string, uids []uint32, condstore bool, maxAttBytes int64, fn func(string, string, int64) bool) ([]mail.SyncMessage, error) {
	return r.byHost[cfg.Host].FetchMessageBatch(ctx, cfg, folder, uids, condstore, maxAttBytes, fn)
}
func (r *routedFakeSyncProvider) FetchAttachmentPart(ctx context.Context, cfg mail.IMAPConfig, folder string, uid uint32, partID string, maxBytes int64) ([]byte, bool, error) {
	return r.byHost[cfg.Host].FetchAttachmentPart(ctx, cfg, folder, uid, partID, maxBytes)
}
func (r *routedFakeSyncProvider) FetchFlagsSince(ctx context.Context, cfg mail.IMAPConfig, folder string, maxUID uint32, sinceModSeq uint64, condstore bool) ([]mail.SyncFlagUpdate, uint64, error) {
	return r.byHost[cfg.Host].FetchFlagsSince(ctx, cfg, folder, maxUID, sinceModSeq, condstore)
}

func TestSyncPopulatesContentSHA256AndTextTruncated(t *testing.T) {
	base := testutil.NewFakeStore()
	idxStore := testutil.NewFakeMailIndexStore(base)
	sealer, err := credentials.NewSealer(bytes.Repeat([]byte{8}, credentials.KeySize))
	if err != nil {
		t.Fatal(err)
	}
	setupSyncUser(t, base, sealer, 1, "primary", "imap.user1")

	now := time.Date(2026, 5, 4, 10, 0, 0, 0, time.UTC)
	txtRaw := []byte(strings.Repeat("x", extract.MaxExtractedTextBytes+512))
	pdfRaw := []byte("%PDF-1.4\n%sample-pdf-bytes\n")

	wantTXTSum := sha256.Sum256(txtRaw)
	wantTXTHex := hex.EncodeToString(wantTXTSum[:])
	wantPDFSum := sha256.Sum256(pdfRaw)
	wantPDFHex := hex.EncodeToString(wantPDFSum[:])

	prov := &fakeSyncProvider{
		folders: map[string]*fakeSyncFolder{
			"INBOX": {
				uidvalidity: 77,
				msgs: map[uint32]mail.SyncMessage{
					1: {
						UID: 1, UIDValidity: 77, Date: now,
						Subject: "Digests and truncation",
						Body:    "Body",
						Attachments: []mail.SyncAttachmentPart{
							{
								PartID:    "1.2",
								Filename:  "huge.txt",
								MIMEType:  "text/plain",
								SizeBytes: int64(len(txtRaw)),
								Raw:       txtRaw,
							},
							{
								PartID:    "1.3",
								Filename:  "report.pdf",
								MIMEType:  "application/pdf",
								SizeBytes: int64(len(pdfRaw)),
								Raw:       pdfRaw,
							},
						},
					},
				},
			},
		},
	}

	pdf := &fakePDFExtractor{available: false}
	w := &Worker{Store: idxStore, Sealer: sealer, Provider: prov, PDF: pdf}

	// Cycle 1: txt indexed truncated + SHA256; PDF pending + SHA256.
	if err := w.SyncOnce(context.Background()); err != nil {
		t.Fatalf("SyncOnce 1: %v", err)
	}
	ctx1 := identity.WithUser(context.Background(), 1)
	txtRec, err := base.GetIndexedAttachment(ctx1, 1, "primary", "INBOX", 77, 1, "1.2")
	if err != nil {
		t.Fatalf("GetIndexedAttachment 1.2: %v", err)
	}
	if txtRec.ContentSHA256 != wantTXTHex || !txtRec.TextTruncated || len(txtRec.ExtractedText) != extract.MaxExtractedTextBytes {
		t.Errorf("txtRec = (sha=%q want=%q, trunc=%v, len=%d)", txtRec.ContentSHA256, wantTXTHex, txtRec.TextTruncated, len(txtRec.ExtractedText))
	}

	// Cycle 2: sandboxd recovers with Truncated=true -> retry updates PDF text_truncated + preserves/records SHA256.
	pdf.available = true
	pdf.text = "Truncated PDF summary"
	pdf.truncated = true
	if err := w.SyncOnce(context.Background()); err != nil {
		t.Fatalf("SyncOnce 2: %v", err)
	}
	pdfRec, err := base.GetIndexedAttachment(ctx1, 1, "primary", "INBOX", 77, 1, "1.3")
	if err != nil {
		t.Fatalf("GetIndexedAttachment 1.3: %v", err)
	}
	if pdfRec.ContentSHA256 != wantPDFHex || !pdfRec.TextTruncated || pdfRec.ExtractionStatus != store.AttachmentStatusOK {
		t.Errorf("pdfRec = (sha=%q want=%q, trunc=%v, status=%q)", pdfRec.ContentSHA256, wantPDFHex, pdfRec.TextTruncated, pdfRec.ExtractionStatus)
	}
}
