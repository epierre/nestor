package mailindex

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/epierre/nestor/internal/credentials"
	"github.com/epierre/nestor/internal/identity"
	"github.com/epierre/nestor/internal/mail"
	"github.com/epierre/nestor/internal/mailindex/extract"
	"github.com/epierre/nestor/internal/mailtext"
	"github.com/epierre/nestor/internal/store"
)

const (
	defaultBatchSize           = 50
	defaultFlagRefreshInterval = 15 * time.Minute
	pendingRetryBatch          = 20

	// MaxRawMessageBytes caps raw RFC 5322 bytes persisted ephemerally for DKIM verification.
	MaxRawMessageBytes = 25 << 20
	// InitialIntakeFreshnessWindow limits intake event enqueueing during a folder's very first
	// backfill so onboarding an existing mailbox never triggers replies to old emails.
	InitialIntakeFreshnessWindow = 10 * time.Minute
)

// Store is the user-scoped persistence interface required by Worker.
type Store interface {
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

type flagRefreshKey struct {
	user    identity.UserID
	account string
	folder  string
}

// Worker incrementally syncs IMAP mailboxes for active users into PostgreSQL and extracts text
// attachments safely without modifying \Seen.
type Worker struct {
	Store               Store
	Sealer              *credentials.Sealer
	Provider            mail.SyncProvider
	PDF                 extract.PDFExtractor
	BatchSize           int
	FlagRefreshInterval time.Duration
	Now                 func() time.Time
	Log                 *slog.Logger
	// TLSConfig is set in tests with self-signed mock IMAP servers; nil uses system CAs.
	TLSConfig *tls.Config

	mu              sync.Mutex
	lastFlagRefresh map[flagRefreshKey]time.Time
	folderLocks     map[flagRefreshKey]*sync.Mutex
}

func (w *Worker) lockFolder(user identity.UserID, account, folder string) func() {
	key := flagRefreshKey{user: user, account: account, folder: folder}
	w.mu.Lock()
	if w.folderLocks == nil {
		w.folderLocks = make(map[flagRefreshKey]*sync.Mutex)
	}
	l, ok := w.folderLocks[key]
	if !ok {
		l = &sync.Mutex{}
		w.folderLocks[key] = l
	}
	w.mu.Unlock()
	l.Lock()
	return l.Unlock
}

func (w *Worker) batchSize() int {
	if w.BatchSize > 0 {
		return w.BatchSize
	}
	return defaultBatchSize
}

func (w *Worker) flagInterval() time.Duration {
	if w.FlagRefreshInterval > 0 {
		return w.FlagRefreshInterval
	}
	return defaultFlagRefreshInterval
}

func (w *Worker) now() time.Time {
	if w.Now != nil {
		return w.Now()
	}
	return time.Now()
}

func (w *Worker) log() *slog.Logger {
	if w.Log != nil {
		return w.Log
	}
	return slog.Default()
}

// SyncOnce runs one full pass across all active users, accounts, folders, and pending PDFs.
func (w *Worker) SyncOnce(ctx context.Context) error {
	if w.Sealer == nil {
		return errors.New("CREDENTIALS_KEY is not configured")
	}
	users, err := w.Store.ListActiveUsers(ctx)
	if err != nil {
		return fmt.Errorf("list active users: %w", err)
	}
	for _, user := range users {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		userCtx := identity.WithUser(ctx, user)
		if err := w.syncUser(userCtx, user); err != nil {
			w.log().Warn("user mail sync error", "user_id", user, "error", err)
		}
	}
	return nil
}

func (w *Worker) syncUser(ctx context.Context, user identity.UserID) error {
	accounts, err := w.Store.ListIMAPAccountsForUser(ctx, user)
	if err != nil {
		return err
	}
	cfgs := make(map[string]mail.IMAPConfig, len(accounts))
	for _, acct := range accounts {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if acct.IMAPHost == "" || acct.IMAPPort <= 0 || acct.IMAPUsername == "" {
			continue
		}
		plain, err := w.Sealer.Open(user, acct.CredentialKey, acct.Ciphertext, acct.Nonce)
		if err != nil || len(plain) == 0 {
			w.log().Warn("skipping account with undecryptable imap credential", "user_id", user, "account", acct.Account)
			continue
		}
		cfg := mail.IMAPConfig{
			Host:       acct.IMAPHost,
			Port:       acct.IMAPPort,
			Username:   acct.IMAPUsername,
			Secret:     string(plain),
			AuthMethod: mail.AuthPlain,
			TLSConfig:  w.TLSConfig,
		}
		cfgs[acct.Account] = cfg
		if err := w.syncAccount(ctx, user, acct.Account, acct.Role, cfg); err != nil {
			w.log().Warn("account mail sync failed", "user_id", user, "account", acct.Account, "error", err)
		}
	}
	if err := w.retryPendingAttachments(ctx, user, cfgs); err != nil {
		w.log().Warn("pending pdf retry failed", "user_id", user, "error", err)
	}
	return nil
}

func (w *Worker) syncAccount(ctx context.Context, user identity.UserID, account, role string, cfg mail.IMAPConfig) error {
	folders, err := w.Provider.ListSyncFolders(ctx, cfg)
	if err != nil {
		return fmt.Errorf("list folders: %w", err)
	}
	for _, f := range folders {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err := w.SyncFolder(ctx, user, account, role, f.Name, cfg); err != nil {
			w.log().Warn("folder sync failed", "user_id", user, "account", account, "folder", f.Name, "error", err)
		}
	}
	return nil
}

// SyncFolder incrementally syncs a single IMAP folder for (user, account), serialized by a
// per-folder mutex so IDLE wakeups and fallback polls never race.
func (w *Worker) SyncFolder(ctx context.Context, user identity.UserID, account, role, folder string, cfg mail.IMAPConfig) error {
	unlock := w.lockFolder(user, account, folder)
	defer unlock()

	folderState, err := w.Provider.ExamineFolder(ctx, cfg, folder)
	if err != nil {
		return fmt.Errorf("examine: %w", err)
	}

	cur, err := w.Store.GetSyncState(ctx, user, account, folder)
	hasCursor := true
	if errors.Is(err, store.ErrSyncStateNotFound) {
		hasCursor = false
		cur = store.EmailSyncState{
			UserID:      user,
			Account:     account,
			Folder:      folder,
			UIDValidity: folderState.UIDValidity,
		}
	} else if err != nil {
		return err
	}

	if hasCursor && cur.UIDValidity != folderState.UIDValidity {
		w.log().Info("imap uidvalidity changed; resetting folder index",
			"user_id", user, "account", account, "folder", folder,
			"old_uidvalidity", cur.UIDValidity, "new_uidvalidity", folderState.UIDValidity)
		if err := w.Store.ResetFolderIndex(ctx, user, account, folder, folderState.UIDValidity); err != nil {
			return err
		}
		cur.UIDValidity = folderState.UIDValidity
		cur.LastUID = 0
		cur.HighestModSeq = 0
	}

	if hasCursor && cur.LastUID > 0 {
		if err := w.Store.PruneDeletedUIDs(ctx, user, account, folder, folderState.UIDValidity, folderState.AllUIDs); err != nil {
			return err
		}
	}

	prevLastUID := cur.LastUID
	var newUIDs []uint32
	for _, uid := range folderState.AllUIDs {
		if uid > prevLastUID {
			newUIDs = append(newUIDs, uid)
		}
	}

	// Establish initial cursor even on an empty folder so subsequent arrivals know hasCursor=true.
	if !hasCursor && len(newUIDs) == 0 {
		initState := store.EmailSyncState{
			UserID:        user,
			Account:       account,
			Folder:        folder,
			UIDValidity:   folderState.UIDValidity,
			LastUID:       0,
			HighestModSeq: folderState.HighestModSeq,
		}
		if err := w.Store.UpsertIndexedBatch(ctx, user, initState, nil); err != nil {
			return err
		}
		return nil
	}

	isAssistantInbox := strings.EqualFold(role, store.MailRoleAssistant) && strings.EqualFold(folder, "INBOX")
	rawFetcher, hasRawFetcher := w.Provider.(mail.RawMessageFetcher)

	bs := w.batchSize()
	for i := 0; i < len(newUIDs); i += bs {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		end := min(i+bs, len(newUIDs))
		chunk := newUIDs[i:end]
		fetched, err := w.Provider.FetchMessageBatch(
			ctx, cfg, folder, chunk, folderState.CondStore, extract.MaxAttachmentBytes,
			func(mimeType, filename string, sizeBytes int64) bool {
				ok, _ := extract.ShouldFetch(mimeType, filename, sizeBytes)
				return ok
			},
		)
		if err != nil {
			return fmt.Errorf("fetch batch: %w", err)
		}

		var rawByUID map[uint32]mail.RawMessageResult
		enqueueUID := make(map[uint32]bool, len(fetched))
		if isAssistantInbox && len(fetched) > 0 {
			var wantRawUIDs []uint32
			now := w.now()
			for _, m := range fetched {
				if !hasCursor {
					if m.Date.IsZero() || now.Sub(m.Date) > InitialIntakeFreshnessWindow {
						continue
					}
				}
				enqueueUID[m.UID] = true
				wantRawUIDs = append(wantRawUIDs, m.UID)
			}
			if len(wantRawUIDs) > 0 && hasRawFetcher {
				rawByUID, err = rawFetcher.FetchRawMessages(ctx, cfg, folder, wantRawUIDs, MaxRawMessageBytes)
				if err != nil {
					return fmt.Errorf("fetch raw messages: %w", err)
				}
			}
		}

		inputs := make([]store.IndexedEmailInput, 0, len(fetched))
		maxUID := cur.LastUID
		maxModSeq := cur.HighestModSeq
		for _, m := range fetched {
			if m.UID > maxUID {
				maxUID = m.UID
			}
			if m.ModSeq > maxModSeq {
				maxModSeq = m.ModSeq
			}
			in := w.buildIndexedEmail(ctx, account, folder, folderState.UIDValidity, m)
			if enqueueUID[m.UID] {
				rawRes := rawByUID[m.UID]
				in.InboxEvent = &store.InboxEventInput{
					RFCMessageID: m.MessageID,
					RawMessage:   rawRes.Raw,
					RawTooLarge:  rawRes.TooLarge,
				}
			}
			inputs = append(inputs, in)
		}
		if len(fetched) == 0 && len(chunk) > 0 {
			maxUID = max(maxUID, chunk[len(chunk)-1])
		}
		if folderState.HighestModSeq > maxModSeq {
			maxModSeq = folderState.HighestModSeq
		}
		nextState := store.EmailSyncState{
			UserID:        user,
			Account:       account,
			Folder:        folder,
			UIDValidity:   folderState.UIDValidity,
			LastUID:       maxUID,
			HighestModSeq: maxModSeq,
		}
		if err := w.Store.UpsertIndexedBatch(ctx, user, nextState, inputs); err != nil {
			return err
		}
		cur = nextState
	}

	// Sync flag and custom FairEmail keyword changes on previously indexed UIDs.
	if prevLastUID > 0 {
		if err := w.syncFolderFlags(ctx, user, account, folder, cfg, folderState, cur, prevLastUID); err != nil {
			return err
		}
	}
	return nil
}

func (w *Worker) syncFolderFlags(
	ctx context.Context,
	user identity.UserID,
	account, folder string,
	cfg mail.IMAPConfig,
	folderState mail.SyncFolderState,
	cur store.EmailSyncState,
	prevLastUID uint32,
) error {
	now := w.now()
	key := flagRefreshKey{user: user, account: account, folder: folder}
	dueRefresh := w.isFlagRefreshDue(key, now)

	useCondStore := folderState.CondStore && cur.HighestModSeq > 0
	if useCondStore && folderState.HighestModSeq <= cur.HighestModSeq && !dueRefresh {
		return nil
	}

	var sinceModSeq uint64
	if useCondStore && !dueRefresh {
		sinceModSeq = cur.HighestModSeq
	}
	updates, highest, err := w.Provider.FetchFlagsSince(ctx, cfg, folder, prevLastUID, sinceModSeq, useCondStore && !dueRefresh)
	if err != nil {
		return fmt.Errorf("fetch flags: %w", err)
	}
	for _, u := range updates {
		if err := w.Store.UpdateMessageFlags(ctx, user, account, folder, folderState.UIDValidity, u.UID, u.Flags); err != nil {
			return err
		}
	}
	if highest > cur.HighestModSeq {
		if err := w.Store.UpdateFolderModSeq(ctx, user, account, folder, folderState.UIDValidity, highest); err != nil {
			return err
		}
	}
	if !useCondStore || dueRefresh {
		w.markFlagRefreshed(key, now)
	}
	return nil
}

func (w *Worker) isFlagRefreshDue(key flagRefreshKey, now time.Time) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	last, ok := w.lastFlagRefresh[key]
	if !ok {
		return true
	}
	return now.Sub(last) >= w.flagInterval()
}

func (w *Worker) markFlagRefreshed(key flagRefreshKey, now time.Time) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.lastFlagRefresh == nil {
		w.lastFlagRefresh = make(map[flagRefreshKey]time.Time)
	}
	w.lastFlagRefresh[key] = now
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func (w *Worker) buildIndexedEmail(
	ctx context.Context,
	account, folder string,
	uidvalidity uint32,
	m mail.SyncMessage,
) store.IndexedEmailInput {
	bodyText := extract.TruncateUTF8(mailtext.SanitizeText(m.Body), extract.MaxExtractedTextBytes)
	msgLang := DetectLanguage(m.Subject + "\n" + bodyText)

	atts := make([]store.IndexedAttachmentInput, 0, len(m.Attachments))
	for _, part := range m.Attachments {
		attIn := store.IndexedAttachmentInput{
			PartID:    part.PartID,
			Filename:  mailtext.SanitizeText(part.Filename),
			MIMEType:  mailtext.SanitizeText(part.MIMEType),
			SizeBytes: part.SizeBytes,
		}
		fetch, skipStatus := extract.ShouldFetch(part.MIMEType, part.Filename, part.SizeBytes)
		if fetch && !part.TooLarge && (part.Raw != nil || part.SizeBytes == 0) {
			attIn.ContentSHA256 = sha256Hex(part.Raw)
		}
		switch {
		case !fetch:
			attIn.ExtractionStatus = skipStatus
			attIn.DetectedLang = LangSimple
		case part.TooLarge:
			attIn.ExtractionStatus = store.AttachmentStatusTooLarge
			attIn.DetectedLang = LangSimple
		default:
			out := extract.Extract(ctx, part.MIMEType, part.Filename, part.Raw, w.PDF)
			attIn.ExtractionStatus = out.Status
			attIn.ExtractedText = out.Text
			attIn.TextTruncated = out.Truncated
			attIn.DetectedLang = DetectLanguage(part.Filename + "\n" + out.Text)
		}
		atts = append(atts, attIn)
	}

	return store.IndexedEmailInput{
		Account:       account,
		Folder:        folder,
		UIDValidity:   uidvalidity,
		UID:           m.UID,
		MessageID:     mailtext.SanitizeText(m.MessageID),
		InReplyTo:     mailtext.SanitizeText(m.InReplyTo),
		ReferencesIDs: m.References,
		From:          mailtext.SanitizeText(m.From),
		To:            m.To,
		Cc:            m.Cc,
		Subject:       mailtext.SanitizeText(m.Subject),
		SentAt:        m.Date,
		Flags:         m.Flags,
		BodyText:      bodyText,
		DetectedLang:  msgLang,
		Attachments:   atts,
	}
}

func (w *Worker) retryPendingAttachments(ctx context.Context, user identity.UserID, cfgs map[string]mail.IMAPConfig) error {
	pending, err := w.Store.ListPendingAttachments(ctx, user, pendingRetryBatch)
	if err != nil {
		return err
	}
	for _, p := range pending {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		cfg, ok := cfgs[p.Account]
		if !ok {
			continue
		}
		raw, tooLarge, err := w.Provider.FetchAttachmentPart(ctx, cfg, p.Folder, p.UID, p.PartID, extract.MaxAttachmentBytes)
		if errors.Is(err, mail.ErrMessageNotFound) {
			_ = w.Store.UpdateAttachmentExtraction(ctx, user, p.ID, store.AttachmentExtractionUpdate{
				Status:       store.AttachmentStatusFailed,
				DetectedLang: LangSimple,
			})
			continue
		}
		if err != nil {
			w.log().WarnContext(ctx, "retry fetch pending attachment failed", "user_id", user, "attachment_id", p.ID, "error", err)
			continue
		}
		if tooLarge {
			if err := w.Store.UpdateAttachmentExtraction(ctx, user, p.ID, store.AttachmentExtractionUpdate{
				Status:       store.AttachmentStatusTooLarge,
				DetectedLang: LangSimple,
			}); err != nil {
				return err
			}
			continue
		}
		digest := sha256Hex(raw)
		out := extract.Extract(ctx, p.MIMEType, p.Filename, raw, w.PDF)
		if out.Status == store.AttachmentStatusPending {
			continue
		}
		if err := w.Store.UpdateAttachmentExtraction(ctx, user, p.ID, store.AttachmentExtractionUpdate{
			Status:        out.Status,
			Text:          out.Text,
			DetectedLang:  DetectLanguage(p.Filename + "\n" + out.Text),
			ContentSHA256: digest,
			TextTruncated: out.Truncated,
		}); err != nil {
			return err
		}
	}
	return nil
}
