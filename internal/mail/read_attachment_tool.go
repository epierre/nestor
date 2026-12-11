package mail

import (
	"container/list"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/epierre/nestor/internal/credentials"
	"github.com/epierre/nestor/internal/identity"
	"github.com/epierre/nestor/internal/store"
	"github.com/epierre/nestor/internal/tools"
)

const (
	defaultAttachmentPageBytes  = 28672 // 28 KiB text chunk, leaving room for page metadata <= 32 KiB
	maxConcurrentAttachmentJobs = 2

	defaultAttachmentCacheEntries = 16
	defaultAttachmentCacheBytes   = 4 << 20
	defaultAttachmentCacheTTL     = 10 * time.Minute
)

// ExtractedAttachment is the normalized result of extracting sanitized plain text from an
// unindexed or pending IMAP attachment payload.
type ExtractedAttachment struct {
	Status    string
	Text      string
	Truncated bool
}

// AttachmentExtractor extracts sanitized plain text from raw attachment bytes on fallback reads.
type AttachmentExtractor interface {
	ExtractAttachment(ctx context.Context, mimeType, filename string, raw []byte) ExtractedAttachment
}

// AttachmentExtractorFunc adapts a plain function to AttachmentExtractor.
type AttachmentExtractorFunc func(ctx context.Context, mimeType, filename string, raw []byte) ExtractedAttachment

// ExtractAttachment implements AttachmentExtractor.
func (f AttachmentExtractorFunc) ExtractAttachment(ctx context.Context, mimeType, filename string, raw []byte) ExtractedAttachment {
	return f(ctx, mimeType, filename, raw)
}

func acquireAttachmentSlot(ctx context.Context, sem chan struct{}) error {
	if sem == nil {
		return nil
	}
	select {
	case sem <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func releaseAttachmentSlot(sem chan struct{}) {
	if sem != nil {
		<-sem
	}
}

type attachmentCacheKey struct {
	user        identity.UserID
	account     string
	folder      string
	uidvalidity uint32
	uid         uint32
	partID      string
}

type attachmentCacheEntry struct {
	key           attachmentCacheKey
	filename      string
	mimeType      string
	sizeBytes     int64
	text          string
	textTruncated bool
	expiresAt     time.Time
}

type attachmentCache struct {
	mu         sync.Mutex
	maxEntries int
	maxBytes   int
	ttl        time.Duration
	now        func() time.Time
	order      *list.List
	byKey      map[attachmentCacheKey]*list.Element
	totalBytes int
}

func newAttachmentCache(now func() time.Time) *attachmentCache {
	if now == nil {
		now = time.Now
	}
	return &attachmentCache{
		maxEntries: defaultAttachmentCacheEntries,
		maxBytes:   defaultAttachmentCacheBytes,
		ttl:        defaultAttachmentCacheTTL,
		now:        now,
		order:      list.New(),
		byKey:      make(map[attachmentCacheKey]*list.Element),
	}
}

func (c *attachmentCache) get(user identity.UserID, account, folder string, uidvalidity, uid uint32, partID string) (attachmentCacheEntry, bool) {
	if c == nil || user == 0 {
		return attachmentCacheEntry{}, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.purgeExpiredLocked(c.now())

	if uidvalidity != 0 {
		elem, ok := c.byKey[attachmentCacheKey{
			user:        user,
			account:     account,
			folder:      folder,
			uidvalidity: uidvalidity,
			uid:         uid,
			partID:      partID,
		}]
		if !ok {
			return attachmentCacheEntry{}, false
		}
		c.order.MoveToFront(elem)
		return elem.Value.(attachmentCacheEntry), true
	}

	var matched *list.Element
	for elem := c.order.Front(); elem != nil; elem = elem.Next() {
		entry := elem.Value.(attachmentCacheEntry)
		if entry.key.user == user && entry.key.account == account && entry.key.folder == folder &&
			entry.key.uid == uid && entry.key.partID == partID {
			if matched != nil {
				// Ambiguous across UIDVALIDITY resets: force explicit IMAP validation.
				return attachmentCacheEntry{}, false
			}
			matched = elem
		}
	}
	if matched == nil {
		return attachmentCacheEntry{}, false
	}
	c.order.MoveToFront(matched)
	return matched.Value.(attachmentCacheEntry), true
}

func (c *attachmentCache) put(
	user identity.UserID,
	account, folder string,
	uidvalidity, uid uint32,
	partID, filename, mimeType string,
	sizeBytes int64,
	text string,
	textTruncated bool,
) {
	if c == nil || user == 0 || uidvalidity == 0 || len(text) > c.maxBytes {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	c.purgeExpiredLocked(now)

	key := attachmentCacheKey{
		user:        user,
		account:     account,
		folder:      folder,
		uidvalidity: uidvalidity,
		uid:         uid,
		partID:      partID,
	}
	if prev, ok := c.byKey[key]; ok {
		c.removeElemLocked(prev)
	}
	entry := attachmentCacheEntry{
		key:           key,
		filename:      filename,
		mimeType:      mimeType,
		sizeBytes:     sizeBytes,
		text:          text,
		textTruncated: textTruncated,
		expiresAt:     now.Add(c.ttl),
	}
	elem := c.order.PushFront(entry)
	c.byKey[key] = elem
	c.totalBytes += len(text)

	for c.order.Len() > c.maxEntries || c.totalBytes > c.maxBytes {
		tail := c.order.Back()
		if tail == nil {
			break
		}
		c.removeElemLocked(tail)
	}
}

func (c *attachmentCache) purgeExpiredLocked(now time.Time) {
	for elem := c.order.Back(); elem != nil; {
		prev := elem.Prev()
		entry := elem.Value.(attachmentCacheEntry)
		if !now.Before(entry.expiresAt) {
			c.removeElemLocked(elem)
		}
		elem = prev
	}
}

func (c *attachmentCache) removeElemLocked(elem *list.Element) {
	entry := c.order.Remove(elem).(attachmentCacheEntry)
	delete(c.byKey, entry.key)
	c.totalBytes -= len(entry.text)
	if c.totalBytes < 0 {
		c.totalBytes = 0
	}
}

type readAttachmentArgs struct {
	Account     string `json:"account"`
	Folder      string `json:"folder"`
	UIDValidity uint32 `json:"uidvalidity"`
	UID         uint32 `json:"uid"`
	PartID      string `json:"part_id"`
	Offset      int    `json:"offset"`
	MaxBytes    int    `json:"max_bytes"`
}

type readAttachmentTool struct {
	st        Store
	sealer    *credentials.Sealer
	provider  Provider
	extractor AttachmentExtractor
	cache     *attachmentCache
	sem       chan struct{}
}

func (t *readAttachmentTool) Name() string { return "mail_read_attachment" }

func (t *readAttachmentTool) Description() string {
	return "Reads extracted UTF-8 plain text of one email attachment (PDF, text, Office XML/ODT, ICS, nested EML) in <=28 KiB paginated chunks using indexed PostgreSQL text first and read-only IMAP fallback. Prefer targeted mail_search queries first instead of paging entire long documents unless full reading is required."
}

func (t *readAttachmentTool) Schema() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"properties": {
			"account": {"type": "string", "minLength": 1, "maxLength": 32},
			"folder": {"type": "string", "minLength": 1, "maxLength": 200},
			"uidvalidity": {"type": "integer", "minimum": 1},
			"uid": {"type": "integer", "minimum": 1},
			"part_id": {"type": "string", "minLength": 1, "maxLength": 128},
			"offset": {"type": "integer", "minimum": 0},
			"max_bytes": {"type": "integer", "minimum": 1, "maximum": 28672}
		},
		"required": ["uid", "part_id"],
		"additionalProperties": false
	}`)
}

func (t *readAttachmentTool) Risk() tools.Risk { return tools.RiskRead }

func (t *readAttachmentTool) Preview(json.RawMessage) (string, error) {
	return "Read email attachment text", nil
}

func (t *readAttachmentTool) EnabledFor(ctx context.Context, user identity.UserID) bool {
	return userHasIMAPCredential(ctx, t.st, t.sealer, user)
}

func (t *readAttachmentTool) Execute(ctx context.Context, args json.RawMessage) (tools.Result, error) {
	user, err := identity.UserFrom(ctx)
	if err != nil {
		return tools.Result{}, err
	}
	var a readAttachmentArgs
	if err := decodeArgs(args, &a); err != nil {
		return tools.Result{}, err
	}
	if a.UID == 0 {
		return tools.Result{}, fmt.Errorf("%w: uid must be >= 1", tools.ErrValidation)
	}
	partID := strings.TrimSpace(a.PartID)
	if _, err := parsePartPath(partID); err != nil {
		return tools.Result{}, err
	}
	if a.Offset < 0 {
		return tools.Result{}, fmt.Errorf("%w: offset must be >= 0", tools.ErrValidation)
	}
	maxBytes := a.MaxBytes
	if maxBytes == 0 {
		maxBytes = defaultAttachmentPageBytes
	} else if maxBytes < 0 || maxBytes > defaultAttachmentPageBytes {
		return tools.Result{}, fmt.Errorf("%w: max_bytes must be between 1 and %d", tools.ErrValidation, defaultAttachmentPageBytes)
	}
	folder, err := normalizeFolder(a.Folder)
	if err != nil {
		return tools.Result{}, err
	}
	acct, err := resolveAccount(ctx, t.st, user, a.Account)
	if err != nil {
		return tools.Result{}, err
	}

	// 1. Fast path: indexed attachment table in PostgreSQL.
	rec, err := t.st.GetIndexedAttachment(ctx, user, acct.Account, folder, a.UIDValidity, a.UID, partID)
	if err != nil && !errors.Is(err, store.ErrIndexedEmailNotFound) {
		return tools.Result{}, err
	}
	if err == nil {
		switch rec.ExtractionStatus {
		case store.AttachmentStatusOK:
			return formatAttachmentPage(acct.Account, folder, rec.UIDValidity, rec.UID, rec.PartID, rec.Filename, rec.MIMEType, rec.SizeBytes, "indexed", rec.ExtractedText, rec.TextTruncated, a.Offset, maxBytes), nil
		case store.AttachmentStatusEmpty, store.AttachmentStatusUnsupported, store.AttachmentStatusTooLarge:
			return formatTerminalAttachmentNotice(acct.Account, folder, rec.UIDValidity, rec.UID, rec.PartID, rec.Filename, rec.MIMEType, rec.SizeBytes, rec.ExtractionStatus), nil
		}
		// pending or failed falls through to cache + read-only IMAP fallback.
	}

	// 2. User-scoped bounded LRU+TTL cache.
	if entry, ok := t.cache.get(user, acct.Account, folder, a.UIDValidity, a.UID, partID); ok {
		return formatAttachmentPage(acct.Account, folder, entry.key.uidvalidity, entry.key.uid, entry.key.partID, entry.filename, entry.mimeType, entry.sizeBytes, "imap_cache", entry.text, entry.textTruncated, a.Offset, maxBytes), nil
	}

	// 3. Live read-only IMAP fallback via EXAMINE + BODY.PEEK.
	imapCfg, err := OpenIMAPConfig(ctx, t.st, t.sealer, user, acct)
	if err != nil {
		return tools.Result{}, err
	}
	if err := acquireAttachmentSlot(ctx, t.sem); err != nil {
		return tools.Result{}, err
	}
	defer releaseAttachmentSlot(t.sem)

	fetched, err := t.provider.FetchAttachment(ctx, imapCfg, FetchAttachmentRequest{
		Folder:              folder,
		ExpectedUIDValidity: a.UIDValidity,
		UID:                 a.UID,
		PartID:              partID,
		MaxBytes:            maxAttachmentFetchBytes,
	})
	if err != nil {
		return tools.Result{}, err
	}
	sizeBytes := fetched.SizeBytes
	if sizeBytes <= 0 {
		sizeBytes = int64(len(fetched.Raw))
	}
	if fetched.TooLarge {
		fetched.Raw = nil
		return formatTerminalAttachmentNotice(acct.Account, folder, fetched.UIDValidity, fetched.UID, fetched.PartID, fetched.Filename, fetched.MIMEType, sizeBytes, store.AttachmentStatusTooLarge), nil
	}
	if t.extractor == nil {
		fetched.Raw = nil
		return formatUnavailableAttachmentNotice(acct.Account, folder, fetched.UIDValidity, fetched.UID, fetched.PartID, fetched.Filename, fetched.MIMEType, sizeBytes, "attachment text extractor is not configured"), nil
	}

	extracted := t.extractor.ExtractAttachment(ctx, fetched.MIMEType, fetched.Filename, fetched.Raw)
	fetched.Raw = nil

	switch extracted.Status {
	case store.AttachmentStatusOK:
		cleaned := SanitizeText(strings.ToValidUTF8(extracted.Text, "\uFFFD"))
		t.cache.put(user, acct.Account, folder, fetched.UIDValidity, fetched.UID, fetched.PartID, fetched.Filename, fetched.MIMEType, sizeBytes, cleaned, extracted.Truncated)
		return formatAttachmentPage(acct.Account, folder, fetched.UIDValidity, fetched.UID, fetched.PartID, fetched.Filename, fetched.MIMEType, sizeBytes, "imap_live", cleaned, extracted.Truncated, a.Offset, maxBytes), nil
	case store.AttachmentStatusEmpty, store.AttachmentStatusUnsupported, store.AttachmentStatusTooLarge:
		return formatTerminalAttachmentNotice(acct.Account, folder, fetched.UIDValidity, fetched.UID, fetched.PartID, fetched.Filename, fetched.MIMEType, sizeBytes, extracted.Status), nil
	case store.AttachmentStatusPending:
		return formatUnavailableAttachmentNotice(acct.Account, folder, fetched.UIDValidity, fetched.UID, fetched.PartID, fetched.Filename, fetched.MIMEType, sizeBytes, "PDF text extraction via sandboxd is currently unavailable"), nil
	default:
		return formatUnavailableAttachmentNotice(acct.Account, folder, fetched.UIDValidity, fetched.UID, fetched.PartID, fetched.Filename, fetched.MIMEType, sizeBytes, "attachment text extraction failed or exceeded sandbox limits"), nil
	}
}

func formatAttachmentPage(
	account, folder string,
	uidvalidity, uid uint32,
	partID, filename, mimeType string,
	sizeBytes int64,
	source, text string,
	textTruncated bool,
	offset, maxBytes int,
) tools.Result {
	total := len(text)
	start := offset
	if start < 0 {
		start = 0
	}
	if start > total {
		start = total
	}
	for start < total && !utf8.RuneStart(text[start]) {
		start++
	}

	buildHeader := func(end int) string {
		hasMore := end < total
		return fmt.Sprintf(
			"account: %s\nfolder: %s\nuidvalidity: %d\nuid: %d\npart_id: %s\nfilename: %s\nmime_type: %s\nsize_bytes: %d\nsource: %s\noffset: %d\nend_offset: %d\nnext_offset: %d\ntotal_bytes: %d\nhas_more: %t\nindex_text_truncated: %t\n\n",
			SanitizeText(account),
			SanitizeText(folder),
			uidvalidity,
			uid,
			SanitizeText(partID),
			SanitizeText(filename),
			SanitizeText(mimeType),
			sizeBytes,
			source,
			start,
			end,
			end,
			total,
			hasMore,
			textTruncated,
		)
	}

	probeHdr := buildHeader(total)
	availBudget := MaxOutputBytes - len(probeHdr)
	if availBudget < 0 {
		availBudget = 0
	}
	chunkLimit := min(maxBytes, availBudget)

	end := start + chunkLimit
	if end > total {
		end = total
	}
	for end > start && end < total && !utf8.RuneStart(text[end]) {
		end--
	}
	if end == start && start < total {
		_, runeWidth := utf8.DecodeRuneInString(text[start:])
		if len(buildHeader(start+runeWidth))+runeWidth <= MaxOutputBytes {
			end = start + runeWidth
		}
	}

	hdr := buildHeader(end)
	for len(hdr)+(end-start) > MaxOutputBytes && end > start {
		end--
		for end > start && !utf8.RuneStart(text[end]) {
			end--
		}
		hdr = buildHeader(end)
	}

	out := hdr + text[start:end]
	if len(out) > MaxOutputBytes {
		out, _ = TruncateOutput(out, MaxOutputBytes)
	}
	return tools.Result{
		Content:   out,
		Truncated: textTruncated && end == total,
	}
}

func isPDFMIMETypeOrFilename(mimeType, filename string) bool {
	return strings.EqualFold(strings.TrimSpace(mimeType), "application/pdf") ||
		strings.EqualFold(path.Ext(strings.TrimSpace(filename)), ".pdf")
}

func formatTerminalAttachmentNotice(account, folder string, uidvalidity, uid uint32, partID, filename, mimeType string, sizeBytes int64, status string) tools.Result {
	var reason string
	switch status {
	case store.AttachmentStatusEmpty:
		if isPDFMIMETypeOrFilename(mimeType, filename) {
			reason = "PDF has no extractable text layer (likely scanned/image-only); visual OCR is not supported"
		} else {
			reason = "attachment contains no extractable plain text"
		}
	case store.AttachmentStatusUnsupported:
		reason = fmt.Sprintf("format %q is unsupported for text extraction (image vision and raw binary inspection are not supported)", SanitizeText(mimeType))
	case store.AttachmentStatusTooLarge:
		reason = "attachment exceeds the 25 MiB decoded extraction limit"
	default:
		reason = fmt.Sprintf("attachment text unavailable (status=%s)", SanitizeText(status))
	}
	content := fmt.Sprintf(
		"account: %s\nfolder: %s\nuidvalidity: %d\nuid: %d\npart_id: %s\nfilename: %s\nmime_type: %s\nsize_bytes: %d\nstatus: %s\n\n%s",
		SanitizeText(account), SanitizeText(folder), uidvalidity, uid, SanitizeText(partID),
		SanitizeText(filename), SanitizeText(mimeType), sizeBytes, SanitizeText(status), reason,
	)
	out, _ := TruncateOutput(content, MaxOutputBytes)
	return tools.Result{Content: out}
}

func formatUnavailableAttachmentNotice(account, folder string, uidvalidity, uid uint32, partID, filename, mimeType string, sizeBytes int64, msg string) tools.Result {
	content := fmt.Sprintf(
		"account: %s\nfolder: %s\nuidvalidity: %d\nuid: %d\npart_id: %s\nfilename: %s\nmime_type: %s\nsize_bytes: %d\nstatus: unavailable\n\n%s",
		SanitizeText(account), SanitizeText(folder), uidvalidity, uid, SanitizeText(partID),
		SanitizeText(filename), SanitizeText(mimeType), sizeBytes, msg,
	)
	out, _ := TruncateOutput(content, MaxOutputBytes)
	return tools.Result{Content: out}
}
