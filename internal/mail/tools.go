package mail

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	gomail "github.com/emersion/go-message/mail"
	"github.com/epierre/nestor/internal/credentials"
	"github.com/epierre/nestor/internal/identity"
	"github.com/epierre/nestor/internal/store"
	"github.com/epierre/nestor/internal/tools"
)

const (
	defaultFolder      = "INBOX"
	defaultListLimit   = 20
	maxListLimit       = 50
	maxFolderNameRunes = 200
)

type accountLockKey struct {
	user    identity.UserID
	account string
}

type sendLocker struct {
	mu    sync.Mutex
	locks map[accountLockKey]*sync.Mutex
}

func (l *sendLocker) lockFor(user identity.UserID, account string) *sync.Mutex {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.locks == nil {
		l.locks = make(map[accountLockKey]*sync.Mutex)
	}
	key := accountLockKey{user: user, account: account}
	m, ok := l.locks[key]
	if !ok {
		m = &sync.Mutex{}
		l.locks[key] = m
	}
	return m
}

// ToolsOption customizes optional dependencies wired into the built-in mail tools.
type ToolsOption func(*toolsOptions)

type toolsOptions struct {
	attachmentExtractor AttachmentExtractor
}

// WithAttachmentExtractor configures the fallback text extractor used by mail_read_attachment
// when an attachment is not yet indexed or extraction is pending/failed.
func WithAttachmentExtractor(ext AttachmentExtractor) ToolsOption {
	return func(o *toolsOptions) {
		o.attachmentExtractor = ext
	}
}

// Tools returns the user-scoped built-in email tools wired to st, sealer, and provider.
func Tools(st Store, sealer *credentials.Sealer, provider Provider, loc *time.Location, now func() time.Time, opts ...ToolsOption) []tools.Tool {
	if loc == nil {
		loc = time.UTC
	}
	if now == nil {
		now = time.Now
	}
	var cfg toolsOptions
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	locker := &sendLocker{}
	cache := newAttachmentCache(now)
	sem := make(chan struct{}, maxConcurrentAttachmentJobs)
	return []tools.Tool{
		&listAccountsTool{st: st, sealer: sealer},
		&listTool{st: st, sealer: sealer, provider: provider, loc: loc},
		&readTool{st: st, sealer: sealer, provider: provider, loc: loc},
		&searchTool{st: st, sealer: sealer, loc: loc},
		&readAttachmentTool{
			st:        st,
			sealer:    sealer,
			provider:  provider,
			extractor: cfg.attachmentExtractor,
			cache:     cache,
			sem:       sem,
		},
		&updateLabelsTool{st: st, sealer: sealer, provider: provider},
		&createDraftTool{st: st, sealer: sealer, provider: provider, now: now, sem: sem},
		&sendTool{st: st, sealer: sealer, provider: provider, now: now, locker: locker, sem: sem},
	}
}

func decodeArgs(args json.RawMessage, v any) error {
	if len(bytes.TrimSpace(args)) == 0 {
		args = json.RawMessage("{}")
	}
	dec := json.NewDecoder(bytes.NewReader(args))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return fmt.Errorf("%w: %v", tools.ErrValidation, err)
	}
	return nil
}

func normalizeFolder(raw string) (string, error) {
	if strings.ContainsAny(raw, "\r\n\x00") {
		return "", fmt.Errorf("%w: folder contains invalid control characters", tools.ErrValidation)
	}
	f := strings.TrimSpace(raw)
	if f == "" {
		return defaultFolder, nil
	}
	if utf8.RuneCountInString(f) > maxFolderNameRunes {
		return "", fmt.Errorf("%w: folder must be at most %d characters", tools.ErrValidation, maxFolderNameRunes)
	}
	return f, nil
}

func formatDisplayAddress(a *gomail.Address) string {
	if a == nil {
		return ""
	}
	name := strings.TrimSpace(SanitizeText(a.Name))
	addr := strings.TrimSpace(SanitizeText(a.Address))
	if name != "" {
		return fmt.Sprintf("%s <%s>", name, addr)
	}
	return addr
}

func formatAddressSlice(addrs []*gomail.Address) string {
	parts := make([]string, 0, len(addrs))
	for _, a := range addrs {
		parts = append(parts, formatDisplayAddress(a))
	}
	return strings.Join(parts, ", ")
}

type listAccountsTool struct {
	st     Store
	sealer *credentials.Sealer
}

func (t *listAccountsTool) Name() string { return "mail_list_accounts" }
func (t *listAccountsTool) Description() string {
	return "Lists the user's configured email accounts (slug, role, address, and read/send capabilities) without exposing credentials."
}
func (t *listAccountsTool) Schema() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"properties": {},
		"additionalProperties": false
	}`)
}
func (t *listAccountsTool) Risk() tools.Risk { return tools.RiskRead }
func (t *listAccountsTool) Preview(json.RawMessage) (string, error) {
	return "List configured mail accounts", nil
}
func (t *listAccountsTool) EnabledFor(ctx context.Context, user identity.UserID) bool {
	return userHasAnyMailCredential(ctx, t.st, t.sealer, user)
}

func (t *listAccountsTool) Execute(ctx context.Context, args json.RawMessage) (tools.Result, error) {
	user, err := identity.UserFrom(ctx)
	if err != nil {
		return tools.Result{}, err
	}
	var empty struct{}
	if err := decodeArgs(args, &empty); err != nil {
		return tools.Result{}, err
	}
	accounts, err := t.st.ListMailAccounts(ctx, user)
	if err != nil {
		return tools.Result{}, err
	}
	if len(accounts) == 0 {
		return tools.Result{Content: "No mail accounts configured."}, nil
	}
	var b strings.Builder
	for i, acct := range accounts {
		if i > 0 {
			b.WriteByte('\n')
		}
		canRead := acct.IMAPHost != "" && acct.IMAPUsername != "" &&
			hasDecryptableCredential(ctx, t.st, t.sealer, user, IMAPCredentialKey(acct.Account))
		canSend := acct.Role == store.MailRolePersonal &&
			acct.SMTPHost != "" && acct.SMTPUsername != "" &&
			hasDecryptableCredential(ctx, t.st, t.sealer, user, SMTPCredentialKey(acct.Account))
		fmt.Fprintf(&b, "- account: %s | role: %s | address: %s",
			SanitizeText(acct.Account), SanitizeText(acct.Role), SanitizeText(acct.Address))
		if name := strings.TrimSpace(SanitizeText(acct.DisplayName)); name != "" {
			fmt.Fprintf(&b, " | display_name: %s", name)
		}
		fmt.Fprintf(&b, " | can_read: %t | can_send: %t", canRead, canSend)
	}
	out, truncated := TruncateOutput(b.String(), MaxOutputBytes)
	return tools.Result{Content: out, Truncated: truncated}, nil
}

type listArgs struct {
	Account    string `json:"account"`
	Folder     string `json:"folder"`
	UnreadOnly bool   `json:"unread_only"`
	Limit      int    `json:"limit"`
}

type listTool struct {
	st       Store
	sealer   *credentials.Sealer
	provider Provider
	loc      *time.Location
}

func (t *listTool) Name() string { return "mail_list" }
func (t *listTool) Description() string {
	return "Lists recent email message summaries in a folder without marking unread messages as read."
}
func (t *listTool) Schema() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"properties": {
			"account": {"type": "string", "minLength": 1, "maxLength": 32},
			"folder": {"type": "string", "minLength": 1, "maxLength": 200},
			"unread_only": {"type": "boolean"},
			"limit": {"type": "integer", "minimum": 1, "maximum": 50}
		},
		"additionalProperties": false
	}`)
}
func (t *listTool) Risk() tools.Risk { return tools.RiskRead }
func (t *listTool) Preview(json.RawMessage) (string, error) {
	return "List email messages", nil
}
func (t *listTool) EnabledFor(ctx context.Context, user identity.UserID) bool {
	return userHasIMAPCredential(ctx, t.st, t.sealer, user)
}

func (t *listTool) Execute(ctx context.Context, args json.RawMessage) (tools.Result, error) {
	user, err := identity.UserFrom(ctx)
	if err != nil {
		return tools.Result{}, err
	}
	var a listArgs
	if err := decodeArgs(args, &a); err != nil {
		return tools.Result{}, err
	}
	folder, err := normalizeFolder(a.Folder)
	if err != nil {
		return tools.Result{}, err
	}
	limit := a.Limit
	if limit <= 0 {
		limit = defaultListLimit
	} else if limit > maxListLimit {
		limit = maxListLimit
	}

	acct, err := resolveAccount(ctx, t.st, user, a.Account)
	if err != nil {
		return tools.Result{}, err
	}
	imapCfg, err := OpenIMAPConfig(ctx, t.st, t.sealer, user, acct)
	if err != nil {
		return tools.Result{}, err
	}
	msgs, err := t.provider.ListMessages(ctx, imapCfg, ListRequest{
		Folder:     folder,
		UnreadOnly: a.UnreadOnly,
		Limit:      limit,
	})
	if err != nil {
		return tools.Result{}, err
	}
	if len(msgs) == 0 {
		return tools.Result{Content: fmt.Sprintf("No messages found in %s (%s).", SanitizeText(folder), SanitizeText(acct.Account))}, nil
	}

	var b strings.Builder
	if msgs[0].UIDValidity > 0 {
		fmt.Fprintf(&b, "Account: %s | Folder: %s | UIDValidity: %d (%d messages)", SanitizeText(acct.Account), SanitizeText(folder), msgs[0].UIDValidity, len(msgs))
	} else {
		fmt.Fprintf(&b, "Account: %s | Folder: %s (%d messages)", SanitizeText(acct.Account), SanitizeText(folder), len(msgs))
	}
	for _, m := range msgs {
		var flags []string
		if m.Unread {
			flags = append(flags, "unread")
		}
		if m.HasAttachments {
			flags = append(flags, "attachments")
		}
		kws := FilterCustomKeywords(m.Keywords)
		dateStr := ""
		if !m.Date.IsZero() {
			dateStr = m.Date.In(t.loc).Format("2006-01-02 15:04 MST")
		}
		fmt.Fprintf(&b, "\n- uid: %d | date: %s | from: %s | subject: %s",
			m.UID, dateStr, SanitizeText(m.From), SanitizeText(m.Subject))
		if len(flags) > 0 {
			fmt.Fprintf(&b, " [%s]", strings.Join(flags, ", "))
		}
		if len(kws) > 0 {
			fmt.Fprintf(&b, " [labels: %s]", SanitizeText(strings.Join(kws, ", ")))
		}
	}
	out, truncated := TruncateOutput(b.String(), MaxOutputBytes)
	return tools.Result{Content: out, Truncated: truncated}, nil
}

type readArgs struct {
	Account string `json:"account"`
	Folder  string `json:"folder"`
	UID     uint32 `json:"uid"`
}

type readTool struct {
	st       Store
	sealer   *credentials.Sealer
	provider Provider
	loc      *time.Location
}

func (t *readTool) Name() string { return "mail_read" }
func (t *readTool) Description() string {
	return "Reads one email's headers, threading IDs, labels, sanitized plain-text body, and attachment metadata without modifying its read status or downloading attachment binaries."
}
func (t *readTool) Schema() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"properties": {
			"account": {"type": "string", "minLength": 1, "maxLength": 32},
			"folder": {"type": "string", "minLength": 1, "maxLength": 200},
			"uid": {"type": "integer", "minimum": 1}
		},
		"required": ["uid"],
		"additionalProperties": false
	}`)
}
func (t *readTool) Risk() tools.Risk { return tools.RiskRead }
func (t *readTool) Preview(json.RawMessage) (string, error) {
	return "Read email message", nil
}
func (t *readTool) EnabledFor(ctx context.Context, user identity.UserID) bool {
	return userHasIMAPCredential(ctx, t.st, t.sealer, user)
}

func (t *readTool) Execute(ctx context.Context, args json.RawMessage) (tools.Result, error) {
	user, err := identity.UserFrom(ctx)
	if err != nil {
		return tools.Result{}, err
	}
	var a readArgs
	if err := decodeArgs(args, &a); err != nil {
		return tools.Result{}, err
	}
	if a.UID == 0 {
		return tools.Result{}, fmt.Errorf("%w: uid must be >= 1", tools.ErrValidation)
	}
	folder, err := normalizeFolder(a.Folder)
	if err != nil {
		return tools.Result{}, err
	}
	acct, err := resolveAccount(ctx, t.st, user, a.Account)
	if err != nil {
		return tools.Result{}, err
	}
	imapCfg, err := OpenIMAPConfig(ctx, t.st, t.sealer, user, acct)
	if err != nil {
		return tools.Result{}, err
	}
	msg, err := t.provider.ReadMessage(ctx, imapCfg, ReadRequest{
		Folder: folder,
		UID:    a.UID,
	})
	if err != nil {
		return tools.Result{}, err
	}

	var b strings.Builder
	fmt.Fprintf(&b, "Account: %s\nFolder: %s\nUID: %d", SanitizeText(acct.Account), SanitizeText(folder), msg.UID)
	if msg.UIDValidity > 0 {
		fmt.Fprintf(&b, "\nUIDValidity: %d", msg.UIDValidity)
	}
	if !msg.Date.IsZero() {
		fmt.Fprintf(&b, "\nDate: %s", msg.Date.In(t.loc).Format("2006-01-02 15:04:05 MST"))
	}
	fmt.Fprintf(&b, "\nFrom: %s", SanitizeText(msg.From))
	if len(msg.To) > 0 {
		fmt.Fprintf(&b, "\nTo: %s", SanitizeText(strings.Join(msg.To, ", ")))
	}
	if len(msg.Cc) > 0 {
		fmt.Fprintf(&b, "\nCc: %s", SanitizeText(strings.Join(msg.Cc, ", ")))
	}
	fmt.Fprintf(&b, "\nSubject: %s", SanitizeText(msg.Subject))
	if msg.MessageID != "" {
		fmt.Fprintf(&b, "\nMessage-ID: %s", SanitizeText(msg.MessageID))
	}
	if msg.InReplyTo != "" {
		fmt.Fprintf(&b, "\nIn-Reply-To: %s", SanitizeText(msg.InReplyTo))
	}
	if len(msg.References) > 0 {
		fmt.Fprintf(&b, "\nReferences: %s", SanitizeText(strings.Join(msg.References, " ")))
	}
	kws := FilterCustomKeywords(msg.Keywords)
	if len(kws) > 0 {
		fmt.Fprintf(&b, "\nLabels: %s", SanitizeText(strings.Join(kws, ", ")))
	}
	if len(msg.Attachments) > 0 {
		b.WriteString("\nAttachments:")
		for _, att := range msg.Attachments {
			fmt.Fprintf(&b, "\n- part_id: %s | filename: %s | mime_type: %s | size_bytes: %d",
				SanitizeText(att.PartID), SanitizeText(att.Filename), SanitizeText(att.MIMEType), att.SizeBytes)
		}
	}
	fmt.Fprintf(&b, "\n\n%s", SanitizeText(msg.Body))

	out, truncated := TruncateOutput(b.String(), MaxOutputBytes)
	return tools.Result{Content: out, Truncated: truncated}, nil
}

type updateLabelsArgs struct {
	Account string   `json:"account"`
	Folder  string   `json:"folder"`
	UID     uint32   `json:"uid"`
	Add     []string `json:"add"`
	Remove  []string `json:"remove"`
}

type updateLabelsTool struct {
	st       Store
	sealer   *credentials.Sealer
	provider Provider
}

func (t *updateLabelsTool) Name() string { return "mail_update_labels" }
func (t *updateLabelsTool) Description() string {
	return "Adds or removes FairEmail-compatible lowercase custom IMAP keyword labels on a message without changing system flags."
}
func (t *updateLabelsTool) Schema() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"properties": {
			"account": {"type": "string", "minLength": 1, "maxLength": 32},
			"folder": {"type": "string", "minLength": 1, "maxLength": 200},
			"uid": {"type": "integer", "minimum": 1},
			"add": {"type": "array", "items": {"type": "string", "minLength": 1, "maxLength": 64}, "maxItems": 20},
			"remove": {"type": "array", "items": {"type": "string", "minLength": 1, "maxLength": 64}, "maxItems": 20}
		},
		"required": ["uid"],
		"additionalProperties": false
	}`)
}
func (t *updateLabelsTool) Risk() tools.Risk { return tools.RiskReversible }
func (t *updateLabelsTool) Preview(json.RawMessage) (string, error) {
	return "Update email labels", nil
}
func (t *updateLabelsTool) EnabledFor(ctx context.Context, user identity.UserID) bool {
	return userHasIMAPCredential(ctx, t.st, t.sealer, user)
}

func (t *updateLabelsTool) Execute(ctx context.Context, args json.RawMessage) (tools.Result, error) {
	user, err := identity.UserFrom(ctx)
	if err != nil {
		return tools.Result{}, err
	}
	var a updateLabelsArgs
	if err := decodeArgs(args, &a); err != nil {
		return tools.Result{}, err
	}
	if a.UID == 0 {
		return tools.Result{}, fmt.Errorf("%w: uid must be >= 1", tools.ErrValidation)
	}
	folder, err := normalizeFolder(a.Folder)
	if err != nil {
		return tools.Result{}, err
	}
	cleanAdd, cleanRemove, err := ValidateLabelUpdates(a.Add, a.Remove)
	if err != nil {
		return tools.Result{}, err
	}

	acct, err := resolveAccount(ctx, t.st, user, a.Account)
	if err != nil {
		return tools.Result{}, err
	}
	imapCfg, err := OpenIMAPConfig(ctx, t.st, t.sealer, user, acct)
	if err != nil {
		return tools.Result{}, err
	}
	updated, err := t.provider.UpdateLabels(ctx, imapCfg, UpdateLabelsRequest{
		Folder: folder,
		UID:    a.UID,
		Add:    cleanAdd,
		Remove: cleanRemove,
	})
	if err != nil {
		return tools.Result{}, err
	}
	kws := FilterCustomKeywords(updated)
	if len(kws) == 0 {
		return tools.Result{Content: fmt.Sprintf("Updated labels on UID %d (%s/%s): none", a.UID, SanitizeText(acct.Account), SanitizeText(folder))}, nil
	}
	return tools.Result{Content: fmt.Sprintf("Updated labels on UID %d (%s/%s): %s", a.UID, SanitizeText(acct.Account), SanitizeText(folder), strings.Join(kws, ", "))}, nil
}

const attachmentRefSchemaJSON = `{
	"type": "array",
	"maxItems": 10,
	"items": {
		"type": "object",
		"properties": {
			"source_account": {"type": "string", "minLength": 1, "maxLength": 32},
			"source_folder": {"type": "string", "minLength": 1, "maxLength": 200},
			"uidvalidity": {"type": "integer", "minimum": 1},
			"uid": {"type": "integer", "minimum": 1},
			"part_id": {"type": "string", "minLength": 1, "maxLength": 128},
			"rename_to": {"type": "string", "minLength": 1, "maxLength": 255}
		},
		"required": ["source_folder", "uid", "part_id"],
		"additionalProperties": false
	}
}`

type attachmentRefArg struct {
	SourceAccount string `json:"source_account"`
	SourceFolder  string `json:"source_folder"`
	UIDValidity   uint32 `json:"uidvalidity"`
	UID           uint32 `json:"uid"`
	PartID        string `json:"part_id"`
	RenameTo      string `json:"rename_to"`
}

type composeArgs struct {
	Account     string             `json:"account"`
	To          []string           `json:"to"`
	Cc          []string           `json:"cc"`
	Subject     string             `json:"subject"`
	Body        string             `json:"body"`
	InReplyTo   string             `json:"in_reply_to"`
	References  []string           `json:"references"`
	Attachments []attachmentRefArg `json:"attachments"`
}

type createDraftTool struct {
	st       Store
	sealer   *credentials.Sealer
	provider Provider
	now      func() time.Time
	sem      chan struct{}
}

func (t *createDraftTool) Name() string { return "mail_create_draft" }
func (t *createDraftTool) Description() string {
	return "Creates a threaded email draft (optionally attaching up to 10 existing MIME parts up to 25 MiB total decoded) in the mailbox's Drafts folder without sending it."
}
func (t *createDraftTool) Schema() json.RawMessage {
	return json.RawMessage(fmt.Sprintf(`{
		"type": "object",
		"properties": {
			"account": {"type": "string", "minLength": 1, "maxLength": 32},
			"to": {"type": "array", "items": {"type": "string", "minLength": 3, "maxLength": 254}, "minItems": 1, "maxItems": 50},
			"cc": {"type": "array", "items": {"type": "string", "minLength": 3, "maxLength": 254}, "maxItems": 50},
			"subject": {"type": "string", "minLength": 1, "maxLength": 255},
			"body": {"type": "string", "minLength": 1},
			"in_reply_to": {"type": "string", "minLength": 5, "maxLength": 255},
			"references": {"type": "array", "items": {"type": "string", "minLength": 5, "maxLength": 255}, "maxItems": 20},
			"attachments": %s
		},
		"required": ["to", "subject", "body"],
		"additionalProperties": false
	}`, attachmentRefSchemaJSON))
}
func (t *createDraftTool) Risk() tools.Risk { return tools.RiskReversible }
func (t *createDraftTool) Preview(json.RawMessage) (string, error) {
	return "Create email draft", nil
}
func (t *createDraftTool) EnabledFor(ctx context.Context, user identity.UserID) bool {
	return userHasIMAPCredential(ctx, t.st, t.sealer, user)
}

func (t *createDraftTool) Execute(ctx context.Context, args json.RawMessage) (tools.Result, error) {
	user, err := identity.UserFrom(ctx)
	if err != nil {
		return tools.Result{}, err
	}
	var a composeArgs
	if err := decodeArgs(args, &a); err != nil {
		return tools.Result{}, err
	}
	if len(a.Attachments) > MaxAttachmentsPerMessage {
		return tools.Result{}, fmt.Errorf("%w: at most %d attachments allowed", tools.ErrValidation, MaxAttachmentsPerMessage)
	}
	acct, err := resolveAccount(ctx, t.st, user, a.Account)
	if err != nil {
		return tools.Result{}, err
	}
	imapCfg, err := OpenIMAPConfig(ctx, t.st, t.sealer, user, acct)
	if err != nil {
		return tools.Result{}, err
	}
	composeIn := ComposeInput{
		FromAddress: acct.Address,
		FromName:    acct.DisplayName,
		To:          a.To,
		Cc:          a.Cc,
		Subject:     a.Subject,
		Body:        a.Body,
		InReplyTo:   a.InReplyTo,
		References:  a.References,
		Date:        t.now().UTC(),
	}
	var attachedNames []string
	if len(a.Attachments) > 0 {
		if _, err := ValidateComposeInput(composeIn); err != nil {
			return tools.Result{}, err
		}
		atts, names, err := fetchDraftAttachments(ctx, t.st, t.sealer, t.provider, t.sem, user, acct.Account, a.Attachments)
		if err != nil {
			return tools.Result{}, err
		}
		composeIn.Attachments = atts
		attachedNames = names
	}
	raw, msgID, _, err := ComposeMessage(composeIn)
	composeIn.Attachments = nil
	if err != nil {
		return tools.Result{}, err
	}
	res, err := t.provider.AppendDraft(ctx, imapCfg, AppendDraftRequest{Raw: raw})
	if err != nil {
		return tools.Result{}, err
	}
	attSuffix := ""
	if len(attachedNames) > 0 {
		attSuffix = fmt.Sprintf(", attachments: %d (%s)", len(attachedNames), strings.Join(attachedNames, ", "))
	}
	if res.UID > 0 {
		return tools.Result{Content: fmt.Sprintf("Saved draft in %s (account: %s, uid: %d, message_id: %s%s)", SanitizeText(res.Folder), SanitizeText(acct.Account), res.UID, SanitizeText(msgID), attSuffix)}, nil
	}
	return tools.Result{Content: fmt.Sprintf("Saved draft in %s (account: %s, message_id: %s%s)", SanitizeText(res.Folder), SanitizeText(acct.Account), SanitizeText(msgID), attSuffix)}, nil
}

type sendFailureError struct {
	reason string
	err    error
}

func (e *sendFailureError) Error() string {
	return e.err.Error()
}

func (e *sendFailureError) Unwrap() error {
	return e.err
}

func (e *sendFailureError) FailureReason() string {
	return e.reason
}

type boundAttachment struct {
	SourceAccount     string `json:"source_account"`
	SourceFolder      string `json:"source_folder"`
	UIDValidity       uint32 `json:"uidvalidity"`
	UID               uint32 `json:"uid"`
	PartID            string `json:"part_id"`
	MessageID         string `json:"message_id,omitempty"`
	OrigFilename      string `json:"orig_filename"`
	MIMEType          string `json:"mime_type"`
	EncodedSizeBytes  int64  `json:"encoded_size_bytes"`
	ContentSHA256     string `json:"content_sha256,omitempty"`
	RenameTo          string `json:"rename_to,omitempty"`
	EffectiveFilename string `json:"effective_filename"`
}

type boundSendPayload struct {
	TargetAccount string            `json:"target_account"`
	Attachments   []boundAttachment `json:"attachments,omitempty"`
}

type sendTool struct {
	st       Store
	sealer   *credentials.Sealer
	provider Provider
	now      func() time.Time
	locker   *sendLocker
	sem      chan struct{}
}

func (t *sendTool) Name() string { return "mail_send" }
func (t *sendTool) Description() string {
	return "Sends a personal email via SMTP (optionally attaching up to 10 existing email MIME parts up to 25 MiB total decoded). Always requires explicit owner approval via Telegram first."
}
func (t *sendTool) Schema() json.RawMessage {
	return json.RawMessage(fmt.Sprintf(`{
		"type": "object",
		"properties": {
			"account": {"type": "string", "minLength": 1, "maxLength": 32},
			"to": {"type": "array", "items": {"type": "string", "minLength": 3, "maxLength": 254}, "minItems": 1, "maxItems": 50},
			"cc": {"type": "array", "items": {"type": "string", "minLength": 3, "maxLength": 254}, "maxItems": 50},
			"subject": {"type": "string", "minLength": 1, "maxLength": 255},
			"body": {"type": "string", "minLength": 1},
			"in_reply_to": {"type": "string", "minLength": 5, "maxLength": 255},
			"references": {"type": "array", "items": {"type": "string", "minLength": 5, "maxLength": 255}, "maxItems": 20},
			"attachments": %s
		},
		"required": ["to", "subject", "body"],
		"additionalProperties": false
	}`, attachmentRefSchemaJSON))
}
func (t *sendTool) Risk() tools.Risk { return tools.RiskCritical }
func (t *sendTool) EnabledFor(ctx context.Context, user identity.UserID) bool {
	return userHasPersonalSMTPCredential(ctx, t.st, t.sealer, user)
}

func (t *sendTool) Preview(args json.RawMessage) (string, error) {
	var a composeArgs
	_ = decodeArgs(args, &a)
	return fmt.Sprintf("Send email to %s: %s", strings.Join(a.To, ", "), SanitizeText(a.Subject)), nil
}

func (t *sendTool) PreviewFor(ctx context.Context, args json.RawMessage) (string, error) {
	b, err := t.BindProposal(ctx, args)
	if err != nil {
		return "", err
	}
	return b.Preview, nil
}

func (t *sendTool) BindProposal(ctx context.Context, args json.RawMessage) (tools.ProposalBinding, error) {
	user, err := identity.UserFrom(ctx)
	if err != nil {
		return tools.ProposalBinding{}, err
	}
	var a composeArgs
	if err := decodeArgs(args, &a); err != nil {
		return tools.ProposalBinding{}, err
	}
	if len(a.Attachments) > MaxAttachmentsPerMessage {
		return tools.ProposalBinding{}, fmt.Errorf("%w: at most %d attachments allowed", tools.ErrValidation, MaxAttachmentsPerMessage)
	}
	acct, err := resolveAccount(ctx, t.st, user, a.Account)
	if err != nil {
		return tools.ProposalBinding{}, err
	}
	if _, err := OpenSMTPConfig(ctx, t.st, t.sealer, user, acct); err != nil {
		return tools.ProposalBinding{}, err
	}
	v, err := ValidateComposeInput(ComposeInput{
		FromAddress: acct.Address,
		FromName:    acct.DisplayName,
		To:          a.To,
		Cc:          a.Cc,
		Subject:     a.Subject,
		Body:        a.Body,
		InReplyTo:   a.InReplyTo,
		References:  a.References,
		Date:        t.now().UTC(),
	})
	if err != nil {
		return tools.ProposalBinding{}, err
	}

	var (
		boundAtts []boundAttachment
		boundJSON json.RawMessage
	)
	if len(a.Attachments) > 0 {
		boundAtts, err = bindSendAttachments(ctx, t.st, t.sealer, t.provider, user, acct.Account, a.Attachments)
		if err != nil {
			return tools.ProposalBinding{}, err
		}
		rawBound, err := json.Marshal(boundSendPayload{
			TargetAccount: acct.Account,
			Attachments:   boundAtts,
		})
		if err != nil {
			return tools.ProposalBinding{}, fmt.Errorf("marshal bound attachment metadata: %w", err)
		}
		boundJSON = json.RawMessage(rawBound)
	}

	var b strings.Builder
	b.WriteString("Send email")
	fmt.Fprintf(&b, "\nFrom: %s", formatDisplayAddress(v.From))
	fmt.Fprintf(&b, "\nTo: %s", formatAddressSlice(v.To))
	if len(v.Cc) > 0 {
		fmt.Fprintf(&b, "\nCc: %s", formatAddressSlice(v.Cc))
	}
	fmt.Fprintf(&b, "\nSubject: %s", SanitizeText(v.Subject))
	if v.InReplyTo != "" {
		fmt.Fprintf(&b, "\nIn-Reply-To: <%s>", SanitizeText(v.InReplyTo))
	}
	if len(boundAtts) > 0 {
		fmt.Fprintf(&b, "\nAttachments (%d):", len(boundAtts))
		for _, ba := range boundAtts {
			origLabel := ba.OrigFilename
			if origLabel == "" {
				origLabel = "(unnamed)"
			}
			renameNote := ""
			if ba.RenameTo != "" && ba.EffectiveFilename != origLabel {
				renameNote = fmt.Sprintf(" [renamed from %s]", origLabel)
			}
			fmt.Fprintf(&b, "\n- %s%s (%s, %s, from %s/%s uid=%d uv=%d part=%s)",
				ba.EffectiveFilename, renameNote, ba.MIMEType, formatHumanBytes(ba.EncodedSizeBytes),
				ba.SourceAccount, ba.SourceFolder, ba.UID, ba.UIDValidity, ba.PartID)
		}
	}
	fmt.Fprintf(&b, "\n\n%s", v.Body)
	return tools.ProposalBinding{
		Preview:   b.String(),
		BoundJSON: boundJSON,
	}, nil
}

func (t *sendTool) Execute(ctx context.Context, args json.RawMessage) (tools.Result, error) {
	return t.ExecuteBound(ctx, args, nil)
}

func (t *sendTool) ExecuteBound(ctx context.Context, args, bound json.RawMessage) (tools.Result, error) {
	user, err := identity.UserFrom(ctx)
	if err != nil {
		return tools.Result{}, err
	}
	var a composeArgs
	if err := decodeArgs(args, &a); err != nil {
		return tools.Result{}, err
	}
	acct, err := resolveAccount(ctx, t.st, user, a.Account)
	if err != nil {
		return tools.Result{}, err
	}

	mu := t.locker.lockFor(user, acct.Account)
	mu.Lock()
	defer mu.Unlock()

	smtpCfg, err := OpenSMTPConfig(ctx, t.st, t.sealer, user, acct)
	if err != nil {
		return tools.Result{}, err
	}

	now := t.now().UTC()
	hourCount, err := t.st.CountMailSendsSince(ctx, user, acct.Account, now.Add(-time.Hour))
	if err != nil {
		return tools.Result{}, fmt.Errorf("check hourly send limit: %w", err)
	}
	if hourCount >= acct.MaxSendsPerHour {
		return tools.Result{}, fmt.Errorf("hourly send limit reached for account %q (%d/%d in the last hour)", acct.Account, hourCount, acct.MaxSendsPerHour)
	}
	dayCount, err := t.st.CountMailSendsSince(ctx, user, acct.Account, now.Add(-24*time.Hour))
	if err != nil {
		return tools.Result{}, fmt.Errorf("check daily send limit: %w", err)
	}
	if dayCount >= acct.MaxSendsPerDay {
		return tools.Result{}, fmt.Errorf("daily send limit reached for account %q (%d/%d in the last 24 hours)", acct.Account, dayCount, acct.MaxSendsPerDay)
	}

	composeIn := ComposeInput{
		FromAddress: acct.Address,
		FromName:    acct.DisplayName,
		To:          a.To,
		Cc:          a.Cc,
		Subject:     a.Subject,
		Body:        a.Body,
		InReplyTo:   a.InReplyTo,
		References:  a.References,
		Date:        now,
	}

	var attachedNames []string
	trimmedBound := bytes.TrimSpace(bound)
	if len(trimmedBound) == 0 {
		if len(a.Attachments) > 0 {
			return tools.Result{}, &sendFailureError{
				reason: "source_integrity_mismatch",
				err:    errors.New("mail_send with attachments requires bound proposal metadata"),
			}
		}
	} else {
		var payload boundSendPayload
		dec := json.NewDecoder(bytes.NewReader(trimmedBound))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&payload); err != nil {
			return tools.Result{}, &sendFailureError{
				reason: "source_integrity_mismatch",
				err:    fmt.Errorf("decode bound metadata: %w", err),
			}
		}
		if payload.TargetAccount != acct.Account || len(payload.Attachments) != len(a.Attachments) || len(payload.Attachments) > MaxAttachmentsPerMessage {
			return tools.Result{}, &sendFailureError{
				reason: "source_integrity_mismatch",
				err:    errors.New("bound attachment metadata does not match approved proposal"),
			}
		}
		if len(payload.Attachments) > 0 {
			atts, names, err := fetchVerifiedBoundAttachments(ctx, t.st, t.sealer, t.provider, t.sem, user, payload.Attachments)
			if err != nil {
				return tools.Result{}, err
			}
			composeIn.Attachments = atts
			attachedNames = names
		}
	}

	raw, msgID, rcpts, err := ComposeMessage(composeIn)
	composeIn.Attachments = nil
	if err != nil {
		if errors.Is(err, ErrAttachmentTooLarge) {
			return tools.Result{}, &sendFailureError{reason: "attachment_cap_exceeded", err: err}
		}
		return tools.Result{}, err
	}

	res, err := t.provider.SendMessage(ctx, smtpCfg, SendRequest{
		From:       acct.Address,
		Recipients: rcpts,
		Raw:        raw,
		MessageID:  msgID,
	})
	if err != nil {
		return tools.Result{}, &sendFailureError{reason: "target_smtp_rejected", err: err}
	}
	if err := t.st.RecordMailSend(ctx, user, acct.Account, now); err != nil {
		slog.ErrorContext(ctx, "record mail send failed after smtp submission", "account", acct.Account, "error", err)
	}
	sentID := res.MessageID
	if sentID == "" {
		sentID = msgID
	}
	if len(attachedNames) > 0 {
		return tools.Result{Content: fmt.Sprintf("Sent email from %s to %s (message_id: %s, attachments: %d (%s))", SanitizeText(acct.Address), SanitizeText(strings.Join(rcpts, ", ")), SanitizeText(sentID), len(attachedNames), strings.Join(attachedNames, ", "))}, nil
	}
	return tools.Result{Content: fmt.Sprintf("Sent email from %s to %s (message_id: %s)", SanitizeText(acct.Address), SanitizeText(strings.Join(rcpts, ", ")), SanitizeText(sentID))}, nil
}

type resolvedSourceRef struct {
	origIndex   int
	account     store.MailAccount
	imapCfg     IMAPConfig
	folder      string
	uidvalidity uint32
	uid         uint32
	partID      string
	renameTo    string
}

type folderGroupKey struct {
	account string
	folder  string
}

func resolveSourceRefs(
	ctx context.Context,
	st Store,
	sealer *credentials.Sealer,
	user identity.UserID,
	defaultAccount string,
	refs []attachmentRefArg,
) ([]resolvedSourceRef, error) {
	if len(refs) > MaxAttachmentsPerMessage {
		return nil, fmt.Errorf("%w: at most %d attachments allowed", tools.ErrValidation, MaxAttachmentsPerMessage)
	}
	acctCache := make(map[string]store.MailAccount)
	cfgCache := make(map[string]IMAPConfig)
	out := make([]resolvedSourceRef, len(refs))

	for i, ref := range refs {
		if ref.UID == 0 {
			return nil, fmt.Errorf("%w: attachment[%d] uid must be >= 1", tools.ErrValidation, i)
		}
		if strings.TrimSpace(ref.SourceFolder) == "" {
			return nil, fmt.Errorf("%w: attachment[%d] source_folder is required", tools.ErrValidation, i)
		}
		folder, err := normalizeFolder(ref.SourceFolder)
		if err != nil {
			return nil, err
		}
		partID := strings.TrimSpace(ref.PartID)
		if _, err := parsePartPath(partID); err != nil {
			return nil, err
		}
		if strings.TrimSpace(ref.RenameTo) != "" {
			if _, err := SanitizeAttachmentFilename(ref.RenameTo, "placeholder", partID, ""); err != nil {
				return nil, err
			}
		}
		srcSlug := strings.TrimSpace(ref.SourceAccount)
		if srcSlug == "" {
			srcSlug = defaultAccount
		}
		acct, ok := acctCache[srcSlug]
		if !ok {
			acct, err = resolveAccount(ctx, st, user, srcSlug)
			if err != nil {
				return nil, err
			}
			cfg, err := OpenIMAPConfig(ctx, st, sealer, user, acct)
			if err != nil {
				return nil, err
			}
			acctCache[srcSlug] = acct
			cfgCache[srcSlug] = cfg
		}
		out[i] = resolvedSourceRef{
			origIndex:   i,
			account:     acct,
			imapCfg:     cfgCache[srcSlug],
			folder:      folder,
			uidvalidity: ref.UIDValidity,
			uid:         ref.UID,
			partID:      partID,
			renameTo:    ref.RenameTo,
		}
	}
	return out, nil
}

func fetchDraftAttachments(
	ctx context.Context,
	st Store,
	sealer *credentials.Sealer,
	provider Provider,
	sem chan struct{},
	user identity.UserID,
	defaultAccount string,
	refs []attachmentRefArg,
) ([]ComposeAttachment, []string, error) {
	resolved, err := resolveSourceRefs(ctx, st, sealer, user, defaultAccount, refs)
	if err != nil {
		return nil, nil, err
	}
	if err := acquireAttachmentSlot(ctx, sem); err != nil {
		return nil, nil, err
	}
	defer releaseAttachmentSlot(sem)

	var groupOrder []folderGroupKey
	groups := make(map[folderGroupKey][]resolvedSourceRef)
	for _, r := range resolved {
		k := folderGroupKey{account: r.account.Account, folder: r.folder}
		if _, exists := groups[k]; !exists {
			groupOrder = append(groupOrder, k)
		}
		groups[k] = append(groups[k], r)
	}

	composeAtts := make([]ComposeAttachment, len(refs))
	names := make([]string, len(refs))
	var totalDecoded int64

	for _, gk := range groupOrder {
		grp := groups[gk]
		items := make([]FetchAttachmentsItem, len(grp))
		for i, r := range grp {
			items[i] = FetchAttachmentsItem{
				ExpectedUIDValidity: r.uidvalidity,
				UID:                 r.uid,
				PartID:              r.partID,
			}
		}
		remaining := MaxTotalAttachmentBytes - totalDecoded
		if remaining < 0 {
			remaining = 0
		}
		fetchedList, err := provider.FetchAttachments(ctx, grp[0].imapCfg, FetchAttachmentsRequest{
			Folder:        gk.folder,
			Items:         items,
			MaxTotalBytes: remaining,
		})
		if err != nil {
			return nil, nil, err
		}
		if len(fetchedList) != len(grp) {
			return nil, nil, fmt.Errorf("fetch attachments returned %d items, want %d", len(fetchedList), len(grp))
		}
		for i, fa := range fetchedList {
			r := grp[i]
			if fa.TooLarge {
				return nil, nil, ErrAttachmentTooLarge
			}
			totalDecoded += int64(len(fa.Raw))
			if totalDecoded > MaxTotalAttachmentBytes {
				return nil, nil, ErrAttachmentTooLarge
			}
			normMIME := NormalizeAttachmentMIME(fa.MIMEType)
			effName, err := SanitizeAttachmentFilename(r.renameTo, fa.Filename, fa.PartID, normMIME)
			if err != nil {
				return nil, nil, err
			}
			composeAtts[r.origIndex] = ComposeAttachment{
				Filename: effName,
				MIMEType: normMIME,
				Data:     fa.Raw,
			}
			names[r.origIndex] = effName
		}
	}
	return composeAtts, names, nil
}

func bindSendAttachments(
	ctx context.Context,
	st Store,
	sealer *credentials.Sealer,
	provider Provider,
	user identity.UserID,
	defaultAccount string,
	refs []attachmentRefArg,
) ([]boundAttachment, error) {
	resolved, err := resolveSourceRefs(ctx, st, sealer, user, defaultAccount, refs)
	if err != nil {
		return nil, err
	}

	type msgCacheKey struct {
		account     string
		folder      string
		uidvalidity uint32
		uid         uint32
	}
	idxCache := make(map[msgCacheKey]*store.IndexedMessageMeta)
	imapCache := make(map[msgCacheKey]*MessageDetail)

	out := make([]boundAttachment, len(resolved))
	for i, r := range resolved {
		ck := msgCacheKey{account: r.account.Account, folder: r.folder, uidvalidity: r.uidvalidity, uid: r.uid}

		var (
			resolvedUV    uint32
			resolvedMsgID string
			origFilename  string
			mimeType      string
			sizeBytes     int64
			contentSHA256 string
			matchedFromDB bool
		)

		metaPtr, cachedDB := idxCache[ck]
		if !cachedDB {
			meta, err := st.GetIndexedMessageAttachmentMeta(ctx, user, r.account.Account, r.folder, r.uidvalidity, r.uid)
			if err != nil && !errors.Is(err, store.ErrIndexedEmailNotFound) {
				// Preserve DB/scoping failures unwrapped so agent.go treats them as fatal store errors.
				return nil, err
			}
			if err == nil {
				mCopy := meta
				metaPtr = &mCopy
			}
			idxCache[ck] = metaPtr
		}
		if metaPtr != nil && metaPtr.UIDValidity > 0 {
			for _, att := range metaPtr.Attachments {
				if att.PartID == r.partID && att.ContentSHA256 != "" {
					resolvedUV = metaPtr.UIDValidity
					resolvedMsgID = metaPtr.RFCMessageID
					origFilename = SanitizeText(att.Filename)
					mimeType = att.MIMEType
					sizeBytes = att.SizeBytes
					contentSHA256 = att.ContentSHA256
					matchedFromDB = true
					break
				}
			}
		}

		if !matchedFromDB {
			detPtr, cachedIMAP := imapCache[ck]
			if !cachedIMAP {
				det, err := provider.ReadMessage(ctx, r.imapCfg, ReadRequest{Folder: r.folder, UID: r.uid})
				if err != nil {
					return nil, fmt.Errorf("%w: source attachment lookup (%s/%s uid=%d): %v", tools.ErrValidation, r.account.Account, r.folder, r.uid, err)
				}
				dCopy := det
				detPtr = &dCopy
				imapCache[ck] = detPtr
			}
			if r.uidvalidity != 0 && detPtr.UIDValidity != 0 && detPtr.UIDValidity != r.uidvalidity {
				return nil, fmt.Errorf("%w: source uidvalidity mismatch (got %d, want %d)", ErrUIDValidityMismatch, detPtr.UIDValidity, r.uidvalidity)
			}
			var foundPart *AttachmentMeta
			for j := range detPtr.Attachments {
				if detPtr.Attachments[j].PartID == r.partID {
					foundPart = &detPtr.Attachments[j]
					break
				}
			}
			if foundPart == nil {
				return nil, fmt.Errorf("%w: part %q on %s/%s uid %d", ErrAttachmentNotFound, r.partID, r.account.Account, r.folder, r.uid)
			}
			resolvedUV = detPtr.UIDValidity
			if resolvedUV == 0 {
				resolvedUV = r.uidvalidity
			}
			resolvedMsgID = detPtr.MessageID
			origFilename = SanitizeText(foundPart.Filename)
			mimeType = foundPart.MIMEType
			sizeBytes = foundPart.SizeBytes
		}

		normMIME := NormalizeAttachmentMIME(mimeType)
		if sizeBytes > proposalWireSizeCeiling(normMIME) {
			return nil, fmt.Errorf("%w: source attachment %q exceeds 25 MiB limit", ErrAttachmentTooLarge, r.partID)
		}
		effName, err := SanitizeAttachmentFilename(r.renameTo, origFilename, r.partID, normMIME)
		if err != nil {
			return nil, err
		}
		out[i] = boundAttachment{
			SourceAccount:     r.account.Account,
			SourceFolder:      r.folder,
			UIDValidity:       resolvedUV,
			UID:               r.uid,
			PartID:            r.partID,
			MessageID:         SanitizeText(resolvedMsgID),
			OrigFilename:      origFilename,
			MIMEType:          normMIME,
			EncodedSizeBytes:  sizeBytes,
			ContentSHA256:     contentSHA256,
			RenameTo:          strings.TrimSpace(r.renameTo),
			EffectiveFilename: effName,
		}
	}
	return out, nil
}

func proposalWireSizeCeiling(normMIME string) int64 {
	if strings.HasPrefix(normMIME, "text/") || normMIME == "message/rfc822" || normMIME == "application/json" {
		return 80 << 20 // Allows worst-case quoted-printable expansion for 25 MiB text
	}
	return 38 << 20 // Allows 25 MiB base64 + CRLFs
}

func fetchVerifiedBoundAttachments(
	ctx context.Context,
	st Store,
	sealer *credentials.Sealer,
	provider Provider,
	sem chan struct{},
	user identity.UserID,
	boundAtts []boundAttachment,
) ([]ComposeAttachment, []string, error) {
	if err := acquireAttachmentSlot(ctx, sem); err != nil {
		return nil, nil, err
	}
	defer releaseAttachmentSlot(sem)

	type indexedBound struct {
		idx int
		b   boundAttachment
	}
	var groupOrder []folderGroupKey
	groups := make(map[folderGroupKey][]indexedBound)
	for i, b := range boundAtts {
		k := folderGroupKey{account: b.SourceAccount, folder: b.SourceFolder}
		if _, exists := groups[k]; !exists {
			groupOrder = append(groupOrder, k)
		}
		groups[k] = append(groups[k], indexedBound{idx: i, b: b})
	}

	composeAtts := make([]ComposeAttachment, len(boundAtts))
	names := make([]string, len(boundAtts))
	var totalDecoded int64

	for _, gk := range groupOrder {
		grp := groups[gk]
		srcAcct, err := resolveAccount(ctx, st, user, gk.account)
		if err != nil {
			return nil, nil, &sendFailureError{reason: "source_not_found", err: err}
		}
		imapCfg, err := OpenIMAPConfig(ctx, st, sealer, user, srcAcct)
		if err != nil {
			return nil, nil, &sendFailureError{reason: "source_imap_error", err: err}
		}
		items := make([]FetchAttachmentsItem, len(grp))
		for i, ib := range grp {
			items[i] = FetchAttachmentsItem{
				ExpectedUIDValidity: ib.b.UIDValidity,
				UID:                 ib.b.UID,
				PartID:              ib.b.PartID,
			}
		}
		remaining := MaxTotalAttachmentBytes - totalDecoded
		if remaining < 0 {
			remaining = 0
		}
		fetchedList, err := provider.FetchAttachments(ctx, imapCfg, FetchAttachmentsRequest{
			Folder:        gk.folder,
			Items:         items,
			MaxTotalBytes: remaining,
		})
		if err != nil {
			switch {
			case errors.Is(err, ErrUIDValidityMismatch):
				return nil, nil, &sendFailureError{reason: "source_uidvalidity_mismatch", err: err}
			case errors.Is(err, ErrAttachmentNotFound), errors.Is(err, ErrMessageNotFound):
				return nil, nil, &sendFailureError{reason: "source_not_found", err: err}
			case errors.Is(err, ErrAttachmentTooLarge):
				return nil, nil, &sendFailureError{reason: "attachment_cap_exceeded", err: err}
			default:
				return nil, nil, &sendFailureError{reason: "source_imap_error", err: err}
			}
		}
		if len(fetchedList) != len(grp) {
			return nil, nil, &sendFailureError{
				reason: "source_imap_error",
				err:    fmt.Errorf("fetch attachments returned %d items, want %d", len(fetchedList), len(grp)),
			}
		}
		for i, fa := range fetchedList {
			ib := grp[i]
			b := ib.b
			if fa.TooLarge {
				return nil, nil, &sendFailureError{reason: "attachment_cap_exceeded", err: ErrAttachmentTooLarge}
			}
			totalDecoded += int64(len(fa.Raw))
			if totalDecoded > MaxTotalAttachmentBytes {
				return nil, nil, &sendFailureError{reason: "attachment_cap_exceeded", err: ErrAttachmentTooLarge}
			}
			if b.UIDValidity != 0 && fa.UIDValidity != 0 && fa.UIDValidity != b.UIDValidity {
				return nil, nil, &sendFailureError{
					reason: "source_uidvalidity_mismatch",
					err:    fmt.Errorf("%w: got %d, want %d", ErrUIDValidityMismatch, fa.UIDValidity, b.UIDValidity),
				}
			}
			if fa.PartID != b.PartID {
				return nil, nil, &sendFailureError{
					reason: "source_integrity_mismatch",
					err:    fmt.Errorf("part_id mismatch: got %q, want %q", fa.PartID, b.PartID),
				}
			}
			if b.MessageID != "" && fa.MessageID != "" && wrapMsgID(fa.MessageID) != wrapMsgID(b.MessageID) {
				return nil, nil, &sendFailureError{
					reason: "source_integrity_mismatch",
					err:    fmt.Errorf("message_id mismatch: got %q, want %q", fa.MessageID, b.MessageID),
				}
			}
			if NormalizeAttachmentMIME(fa.MIMEType) != b.MIMEType {
				return nil, nil, &sendFailureError{
					reason: "source_integrity_mismatch",
					err:    fmt.Errorf("mime_type mismatch: got %q, want %q", fa.MIMEType, b.MIMEType),
				}
			}
			if b.EncodedSizeBytes > 0 && fa.SizeBytes > 0 && fa.SizeBytes != b.EncodedSizeBytes {
				return nil, nil, &sendFailureError{
					reason: "source_integrity_mismatch",
					err:    fmt.Errorf("size_bytes mismatch: got %d, want %d", fa.SizeBytes, b.EncodedSizeBytes),
				}
			}
			if b.ContentSHA256 != "" {
				sum := sha256.Sum256(fa.Raw)
				gotHex := hex.EncodeToString(sum[:])
				if gotHex != b.ContentSHA256 {
					return nil, nil, &sendFailureError{
						reason: "source_integrity_mismatch",
						err:    errors.New("source attachment sha256 digest changed after proposal"),
					}
				}
			}
			composeAtts[ib.idx] = ComposeAttachment{
				Filename: b.EffectiveFilename,
				MIMEType: b.MIMEType,
				Data:     fa.Raw,
			}
			names[ib.idx] = b.EffectiveFilename
		}
	}
	return composeAtts, names, nil
}

func formatHumanBytes(n int64) string {
	switch {
	case n < 1024:
		return fmt.Sprintf("%d B", n)
	case n < 1<<20:
		return fmt.Sprintf("%.1f KiB", float64(n)/1024)
	default:
		return fmt.Sprintf("%.1f MiB", float64(n)/(1<<20))
	}
}
