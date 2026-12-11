package mail

import (
	"bytes"
	"context"
	"encoding/json"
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
		&createDraftTool{st: st, sealer: sealer, provider: provider, now: now},
		&sendTool{st: st, sealer: sealer, provider: provider, now: now, locker: locker},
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

type composeArgs struct {
	Account    string   `json:"account"`
	To         []string `json:"to"`
	Cc         []string `json:"cc"`
	Subject    string   `json:"subject"`
	Body       string   `json:"body"`
	InReplyTo  string   `json:"in_reply_to"`
	References []string `json:"references"`
}

type createDraftTool struct {
	st       Store
	sealer   *credentials.Sealer
	provider Provider
	now      func() time.Time
}

func (t *createDraftTool) Name() string { return "mail_create_draft" }
func (t *createDraftTool) Description() string {
	return "Creates a threaded email draft in the mailbox's Drafts folder without sending it."
}
func (t *createDraftTool) Schema() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"properties": {
			"account": {"type": "string", "minLength": 1, "maxLength": 32},
			"to": {"type": "array", "items": {"type": "string", "minLength": 3, "maxLength": 254}, "minItems": 1, "maxItems": 50},
			"cc": {"type": "array", "items": {"type": "string", "minLength": 3, "maxLength": 254}, "maxItems": 50},
			"subject": {"type": "string", "minLength": 1, "maxLength": 255},
			"body": {"type": "string", "minLength": 1},
			"in_reply_to": {"type": "string", "minLength": 5, "maxLength": 255},
			"references": {"type": "array", "items": {"type": "string", "minLength": 5, "maxLength": 255}, "maxItems": 20}
		},
		"required": ["to", "subject", "body"],
		"additionalProperties": false
	}`)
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
	acct, err := resolveAccount(ctx, t.st, user, a.Account)
	if err != nil {
		return tools.Result{}, err
	}
	imapCfg, err := OpenIMAPConfig(ctx, t.st, t.sealer, user, acct)
	if err != nil {
		return tools.Result{}, err
	}
	raw, msgID, _, err := ComposeMessage(ComposeInput{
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
		return tools.Result{}, err
	}
	res, err := t.provider.AppendDraft(ctx, imapCfg, AppendDraftRequest{Raw: raw})
	if err != nil {
		return tools.Result{}, err
	}
	if res.UID > 0 {
		return tools.Result{Content: fmt.Sprintf("Saved draft in %s (account: %s, uid: %d, message_id: %s)", SanitizeText(res.Folder), SanitizeText(acct.Account), res.UID, SanitizeText(msgID))}, nil
	}
	return tools.Result{Content: fmt.Sprintf("Saved draft in %s (account: %s, message_id: %s)", SanitizeText(res.Folder), SanitizeText(acct.Account), SanitizeText(msgID))}, nil
}

type sendTool struct {
	st       Store
	sealer   *credentials.Sealer
	provider Provider
	now      func() time.Time
	locker   *sendLocker
}

func (t *sendTool) Name() string { return "mail_send" }
func (t *sendTool) Description() string {
	return "Sends a personal email via SMTP. Always requires explicit owner approval via Telegram first."
}
func (t *sendTool) Schema() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"properties": {
			"account": {"type": "string", "minLength": 1, "maxLength": 32},
			"to": {"type": "array", "items": {"type": "string", "minLength": 3, "maxLength": 254}, "minItems": 1, "maxItems": 50},
			"cc": {"type": "array", "items": {"type": "string", "minLength": 3, "maxLength": 254}, "maxItems": 50},
			"subject": {"type": "string", "minLength": 1, "maxLength": 255},
			"body": {"type": "string", "minLength": 1},
			"in_reply_to": {"type": "string", "minLength": 5, "maxLength": 255},
			"references": {"type": "array", "items": {"type": "string", "minLength": 5, "maxLength": 255}, "maxItems": 20}
		},
		"required": ["to", "subject", "body"],
		"additionalProperties": false
	}`)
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
	user, err := identity.UserFrom(ctx)
	if err != nil {
		return "", err
	}
	var a composeArgs
	if err := decodeArgs(args, &a); err != nil {
		return "", err
	}
	acct, err := resolveAccount(ctx, t.st, user, a.Account)
	if err != nil {
		return "", err
	}
	if _, err := OpenSMTPConfig(ctx, t.st, t.sealer, user, acct); err != nil {
		return "", err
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
		return "", err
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
	fmt.Fprintf(&b, "\n\n%s", v.Body)
	return b.String(), nil
}

func (t *sendTool) Execute(ctx context.Context, args json.RawMessage) (tools.Result, error) {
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

	raw, msgID, rcpts, err := ComposeMessage(ComposeInput{
		FromAddress: acct.Address,
		FromName:    acct.DisplayName,
		To:          a.To,
		Cc:          a.Cc,
		Subject:     a.Subject,
		Body:        a.Body,
		InReplyTo:   a.InReplyTo,
		References:  a.References,
		Date:        now,
	})
	if err != nil {
		return tools.Result{}, err
	}

	res, err := t.provider.SendMessage(ctx, smtpCfg, SendRequest{
		From:       acct.Address,
		Recipients: rcpts,
		Raw:        raw,
		MessageID:  msgID,
	})
	if err != nil {
		return tools.Result{}, err
	}
	if err := t.st.RecordMailSend(ctx, user, acct.Account, now); err != nil {
		slog.ErrorContext(ctx, "record mail send failed after smtp submission", "account", acct.Account, "error", err)
	}
	sentID := res.MessageID
	if sentID == "" {
		sentID = msgID
	}
	return tools.Result{Content: fmt.Sprintf("Sent email from %s to %s (message_id: %s)", SanitizeText(acct.Address), SanitizeText(strings.Join(rcpts, ", ")), SanitizeText(sentID))}, nil
}
