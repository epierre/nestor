// Package store defines persistence for user data. Every method is scoped to one user.
package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/epierre/nestor/internal/identity"
	"github.com/epierre/nestor/internal/model"
	"github.com/epierre/nestor/internal/tools"
)

var (
	// ErrUserMismatch is returned when a store call names a different user than its context.
	ErrUserMismatch = errors.New("user ID does not match context")
	// ErrConversationNotFound is returned when a conversation does not exist or belongs to
	// another user. The two are not told apart.
	ErrConversationNotFound = errors.New("conversation not found")
	// ErrIdentityNotFound is returned when a platform identity is unknown or disabled. The two
	// are not told apart.
	ErrIdentityNotFound = errors.New("identity not found")
	// ErrModelCallNotFound is returned when a model call does not exist or belongs to another
	// user. The two are not told apart.
	ErrModelCallNotFound = errors.New("model call not found")
	// ErrToolCallNotFound is returned when a tool call does not exist or belongs to another user.
	// The two are not told apart.
	ErrToolCallNotFound = errors.New("tool call not found")
	// ErrSyncStateNotFound is returned when no sync cursor exists yet for a user's folder.
	ErrSyncStateNotFound = errors.New("email sync state not found")
	// ErrEmailInboxEventNotFound is returned when an email inbox event does not exist or belongs
	// to another user.
	ErrEmailInboxEventNotFound = errors.New("email inbox event not found")
	// ErrIndexedEmailNotFound is returned when an indexed email message does not exist or belongs
	// to another user.
	ErrIndexedEmailNotFound = errors.New("indexed email not found")
	// ErrTrustedContactNotFound is returned when a trusted email contact does not exist or
	// belongs to another user.
	ErrTrustedContactNotFound = errors.New("trusted email contact not found")
	// ErrBriefingScheduleNotFound is returned when a briefing schedule does not exist or belongs
	// to another user.
	ErrBriefingScheduleNotFound = errors.New("briefing schedule not found")
	// ErrBriefingRunNotFound is returned when a briefing run does not exist or belongs to another
	// user.
	ErrBriefingRunNotFound = errors.New("briefing run not found")
	// ErrBriefingRunAlreadyActive is returned when a manual briefing run is already in flight for
	// the same user and kind.
	ErrBriefingRunAlreadyActive = errors.New("briefing run already in flight")
	// ErrBriefingCursorNotFound is returned when no afternoon mail cursor exists yet for a user's
	// mail account.
	ErrBriefingCursorNotFound = errors.New("briefing mail cursor not found")
	// ErrUserNotFound is returned when an internal user row does not exist.
	ErrUserNotFound = errors.New("user not found")
	// ErrWebCredentialNotFound is returned when no web credential exists for the requested login or user.
	ErrWebCredentialNotFound = errors.New("web credential not found")
	// ErrHTTPSessionNotFound is returned when an HTTP session is missing, expired, or inactive.
	ErrHTTPSessionNotFound = errors.New("http session not found")
	// ErrLoginNameTaken is returned when a web login name is already assigned to another user.
	ErrLoginNameTaken = errors.New("login name already taken")
	// ErrInvalidConversationTitle is returned when a manual conversation title is blank, malformed,
	// or exceeds MaxManualTitleRunes.
	ErrInvalidConversationTitle = errors.New("conversation title must be 1 to 120 characters")
	// ErrTurnInProgress is returned when a message is submitted to an active 'app' conversation.
	ErrTurnInProgress = errors.New("conversation turn already in progress")
	// ErrTurnCapacityExceeded is returned when background 'app' turn concurrency limits are full.
	ErrTurnCapacityExceeded = errors.New("conversation turn capacity exceeded")
)

// WebCredentialRecord holds a pre-authentication login credential row resolved by login_name.
type WebCredentialRecord struct {
	UserID       identity.UserID
	DisplayName  string
	LoginName    string
	PasswordHash string
	Active       bool
}

// HTTPSessionUser represents the authenticated active user resolved from an HTTP session token.
type HTTPSessionUser struct {
	UserID      identity.UserID
	DisplayName string
	LoginName   string
}

// AuthUserSummary describes one user's identity and web credential status for admin CLI listing.
type AuthUserSummary struct {
	UserID         identity.UserID
	DisplayName    string
	UserDisabled   bool
	LoginName      string
	HasCredential  bool
	WebDisabled    bool
	ActiveSessions int
}

// Conversation read-API limits and message kind constants.
const (
	DefaultConversationsLimit        = 30
	MaxConversationsLimit            = 100
	DefaultConversationMessagesLimit = 50
	MaxConversationMessagesLimit     = 200
	MaxConversationPreviewRunes      = 160
	MaxAppFallbackTitleRunes         = 60
	MaxAppAutoTitleRunes             = 80
	MaxManualTitleRunes              = 120
	MaxConversationTitleRunes        = 200
	MaxClientCreateKeyRunes          = 128

	MessageKindMessage          = "message"
	MessageKindSyntheticTrigger = "synthetic_trigger"
	MessageKindEmailData        = "email_data"
	MessageKindApprovalStatus   = "approval_status"

	TitleSourceNone     = "none"
	TitleSourceFallback = "fallback"
	TitleSourceAuto     = "auto"
	TitleSourceManual   = "manual"

	ModelPurposeChat      = "chat"
	ModelPurposeWebSearch = "web_search"
	ModelPurposeBriefing  = "briefing"
	ModelPurposeTitle     = "title"
)

const pureForwardUserPlaceholder = "[Owner forwarded an email without additional commentary. Inspect the untrusted email data below.]"

// ConversationSummary summarizes one owner conversation for listing and detail APIs.
type ConversationSummary struct {
	ID            int64
	UserID        identity.UserID
	Channel       string
	Title         string
	TitleSource   string
	Preview       string
	MessageCount  int
	StartedAt     time.Time
	EndedAt       *time.Time
	LastMessageAt *time.Time
	ActivityAt    time.Time
	LastTurnError string
}

// ConversationCursor identifies a keyset pagination position in ListConversations.
type ConversationCursor struct {
	ActivityAt time.Time
	ID         int64
}

// ConversationListFilter configures ListConversations pagination.
type ConversationListFilter struct {
	Limit  int
	Cursor *ConversationCursor
}

// ConversationListPage holds one keyset page of ConversationSummary rows.
type ConversationListPage struct {
	Conversations []ConversationSummary
	NextCursor    *ConversationCursor
}

// ConversationMessage is one transcript entry mapped for read-only presentation.
type ConversationMessage struct {
	ID        int64
	Role      model.Role
	Kind      string
	Content   string
	CreatedAt time.Time
}

// ConversationMessagePage holds one chronological page of transcript messages.
type ConversationMessagePage struct {
	Messages     []ConversationMessage
	HasMore      bool
	NextBeforeID int64
}

// ClassifyConversationMessage maps a stored message row to its read-only role/kind representation,
// stripping internal [data] delimiters on tool rows and tagging synthetic user triggers.
func ClassifyConversationMessage(m Message) ConversationMessage {
	out := ConversationMessage{
		ID:        m.ID,
		Role:      m.Role,
		Kind:      MessageKindMessage,
		Content:   m.Content,
		CreatedAt: m.CreatedAt,
	}
	switch m.Role {
	case model.RoleUser:
		if isSyntheticTrigger(m.Content) {
			out.Kind = MessageKindSyntheticTrigger
		}
	case model.RoleAssistant:
		out.Kind = MessageKindMessage
	case model.RoleTool:
		out.Kind = MessageKindEmailData
		out.Content = strings.TrimPrefix(m.Content, "[data]\n")
	case model.RoleSystem:
		out.Kind = MessageKindApprovalStatus
	}
	return out
}

func isSyntheticTrigger(content string) bool {
	if content == pureForwardUserPlaceholder {
		return true
	}
	if !strings.HasSuffix(content, " briefing]") {
		return false
	}
	return strings.HasPrefix(content, "[Scheduled ") ||
		strings.HasPrefix(content, "[Manual ") ||
		strings.HasPrefix(content, "[Catch-up ")
}

// FormatConversationPreview strips [data] framing on tool rows, removes control characters,
// collapses whitespace, and truncates cleanly to MaxConversationPreviewRunes.
func FormatConversationPreview(role model.Role, raw string) string {
	if role == model.RoleTool {
		raw = strings.TrimPrefix(raw, "[data]\n")
	}
	cleaned := SanitizeConversationTitle(raw)
	runes := []rune(cleaned)
	if len(runes) > MaxConversationPreviewRunes {
		return string(runes[:MaxConversationPreviewRunes])
	}
	return cleaned
}

// SanitizeConversationTitle replaces control characters with spaces and collapses whitespace.
func SanitizeConversationTitle(raw string) string {
	var b strings.Builder
	b.Grow(len(raw))
	for _, r := range raw {
		if unicode.IsControl(r) {
			b.WriteByte(' ')
		} else {
			b.WriteRune(r)
		}
	}
	return strings.Join(strings.Fields(b.String()), " ")
}

func truncateRunes(s string, maxRunes int) string {
	if maxRunes <= 0 {
		return ""
	}
	if utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	runes := []rune(s)
	return string(runes[:maxRunes])
}

// FallbackConversationTitle derives a sanitized opening title capped at MaxAppFallbackTitleRunes.
func FallbackConversationTitle(firstMessage string) string {
	return truncateRunes(SanitizeConversationTitle(firstMessage), MaxAppFallbackTitleRunes)
}

// ValidateManualTitle validates and sanitizes a user-supplied conversation title.
func ValidateManualTitle(raw string) (string, error) {
	if !utf8.ValidString(raw) || strings.ContainsRune(raw, 0) {
		return "", ErrInvalidConversationTitle
	}
	cleaned := SanitizeConversationTitle(raw)
	n := utf8.RuneCountInString(cleaned)
	if n == 0 || n > MaxManualTitleRunes {
		return "", ErrInvalidConversationTitle
	}
	return cleaned, nil
}

// FormatAutoTitle normalizes model-generated titles by stripping surrounding matching quotes,
// removing control characters, collapsing whitespace, and capping at MaxAppAutoTitleRunes.
func FormatAutoTitle(raw string) string {
	s := strings.TrimSpace(raw)
	if len(s) >= 2 && ((s[0] == '"' && s[len(s)-1] == '"') || (s[0] == '\'' && s[len(s)-1] == '\'')) {
		s = s[1 : len(s)-1]
	}
	return truncateRunes(SanitizeConversationTitle(s), MaxAppAutoTitleRunes)
}

// Channel constants for conversations.
const (
	ChannelTelegram     = "telegram"
	ChannelEmail        = "email"
	ChannelTrustedEmail = "trusted_email"
	ChannelApp          = "app"
)

// Trusted-contact capability and intake task constants.
const (
	CapabilityScheduleMeeting = "schedule_meeting"
	CapabilityIntakeRequest   = "intake_request"
	TrustedIntakeTaskPrefix   = "[From "
)

// TrustedEmailContact configures one allowlisted external contact for isolated Tier 2
// receptionist delegation on nestor@.
type TrustedEmailContact struct {
	ID               int64
	UserID           identity.UserID
	Email            string
	DisplayName      string
	Enabled          bool
	Capabilities     []string
	MaxRepliesPerDay int
	CreatedAt        time.Time
	UpdatedAt        time.Time
}

// Conversation is a sequence of messages owned by one user.
type Conversation struct {
	ID              int64
	UserID          identity.UserID
	Channel         string
	ThreadKey       string
	Title           string
	TitleSource     string
	LastTurnError   string
	ClientCreateKey string
	StartedAt       time.Time
	EndedAt         *time.Time // nil while the conversation is open
}

// Message is one stored message of a conversation.
type Message struct {
	ID             int64
	UserID         identity.UserID
	ConversationID int64
	Role           model.Role
	Content        string
	CreatedAt      time.Time
}

// Values of ModelCall.Status.
const (
	CallStatusOK    = "ok"
	CallStatusError = "error"
)

// ModelCall is one row of the call log.
type ModelCall struct {
	ID               int64
	UserID           identity.UserID
	ConversationID   int64
	Model            string
	Purpose          string
	StartedAt        time.Time
	Latency          time.Duration
	PromptTokens     int
	CompletionTokens int
	CostUSD          *float64 // nil, not zero, when the proxy reports no cost
	Status           string
	Error            string
	RequestJSON      json.RawMessage
	ResponseJSON     json.RawMessage
}

// Values of ToolCall.Status.
const (
	ToolCallStatusExecuted  = "executed"
	ToolCallStatusRejected  = "rejected"
	ToolCallStatusError     = "error"
	ToolCallStatusProposed  = "proposed"
	ToolCallStatusTruncated = "truncated"
)

// ToolCall is one row of the tool call log.
type ToolCall struct {
	ID             int64
	UserID         identity.UserID
	ConversationID int64
	ModelCallID    *int64
	ToolName       string
	ArgsJSON       json.RawMessage
	Risk           tools.Risk
	Status         string
	ResultJSON     json.RawMessage
	Error          string
	StartedAt      time.Time
	Latency        time.Duration
}

// Values of PendingAction.State. Only the proposed state is written so far; the others are
// listed so the stored states match the design.
const (
	PendingProposed   = "proposed"
	PendingApproved   = "approved"
	PendingRejected   = "rejected"
	PendingExecuted   = "executed"
	PendingFailed     = "failed"
	PendingExpired    = "expired"
	PendingSuperseded = "superseded"
)

// OutcomeUnknownError is the error of an approved action that was never recorded as executed. Such
// an action may or may not have run, so it is failed and never retried.
const OutcomeUnknownError = "outcome unknown: may or may not have run; not retried"

// ErrActionNotFound is returned when a pending action does not exist or belongs to another user.
// The two are not told apart.
var ErrActionNotFound = errors.New("pending action not found")

// PendingAction is a critical tool call waiting for its user's approval. ArgsJSON (and optional
// BoundJSON) are the exact bytes that ArgsHash covers.
type PendingAction struct {
	ID             string
	UserID         identity.UserID
	ConversationID *int64 // set when proposed from a conversation
	ToolCallID     *int64 // set when proposed from a recorded tool call
	ToolName       string
	ArgsJSON       json.RawMessage
	BoundJSON      json.RawMessage // optional server-resolved metadata bound at proposal time
	ArgsHash       string
	Preview        string
	State          string
	CreatedAt      time.Time
	ExpiresAt      time.Time
	DecidedAt      *time.Time // nil until the user or the clock decides
	ExecutedAt     *time.Time // nil until the tool has run, or failed to
	ResultJSON     json.RawMessage
	Error          string
	SupersededBy   string     // set when a replacement for this action was proposed
	CardSentAt     *time.Time // nil until its approval card was delivered
	// NotifyChatID is the chat the card went to, where notices for this action are sent. 0 when
	// none was recorded.
	NotifyChatID        int64
	OutcomeNoticeSentAt *time.Time // nil until the outcome-unknown notice was delivered
}

// FailedApproval is an approved action that the sweep marked failed as outcome unknown.
type FailedApproval struct {
	ID             string
	UserID         identity.UserID
	ConversationID *int64
	Preview        string
	ChatID         int64 // 0 when no card chat was recorded
}

// PendingUpdate sets the fields that a decision changes. A nil time leaves the stored one alone.
type PendingUpdate struct {
	State      string
	DecidedAt  *time.Time
	ExecutedAt *time.Time
	ResultJSON json.RawMessage
	Error      string
}

// ErrTaskNotFound is returned when a task does not exist or belongs to another user. The two are
// not told apart.
var ErrTaskNotFound = errors.New("task not found")

// ErrReminderNotFound is returned when a reminder does not exist, belongs to another user, or is
// no longer pending (delivered or cancelled). These are not told apart.
var ErrReminderNotFound = errors.New("reminder not found")

// ErrCredentialNotFound is returned when user has no stored credential under that key.
var ErrCredentialNotFound = errors.New("credential not found")

// ErrToolPinNotFound is returned when approving, inspecting, or revoking a tool that has never
// been seen on connect.
var ErrToolPinNotFound = errors.New("tool pin not found")

// ErrToolPinChanged is returned when a tool's seen version changes between review and approval.
var ErrToolPinChanged = errors.New("tool pin changed while awaiting confirmation")

// ErrPersonNotFound is returned when a person does not exist or belongs to another user. The two
// are not told apart.
var ErrPersonNotFound = errors.New("person not found")

// ErrPersonNoteNotFound is returned when an active person note does not exist, was already
// deleted, or belongs to another user. These are not told apart.
var ErrPersonNoteNotFound = errors.New("person note not found")

// ErrPersonConflict is returned when linking a Google resource name already linked to another
// person owned by the same user.
var ErrPersonConflict = errors.New("person already linked to that google resource")

// ErrMailAccountNotFound is returned when a mail account does not exist or belongs to another
// user. The two are not told apart.
var ErrMailAccountNotFound = errors.New("mail account not found")

// ToolPinState is what is known about one MCP tool: the version an administrator approved, if
// any, and the latest version seen on connect. NewlySeen is set when the seen version changed with
// the call that returned it, so the administrator is told once per version.
type ToolPinState struct {
	Approved  *ToolPin
	Seen      ToolPin
	SeenAt    time.Time
	NewlySeen bool
}

// ToolPinApproval binds a batch approval entry for Tool to the exact seen hash reviewed.
type ToolPinApproval struct {
	Tool             string
	ExpectedSeenHash string
}

// ToolPin is one version of an MCP tool's description and input schema. It is host-wide
// configuration, not user data. Hash covers both description and schema. ApprovedAt is set only
// on an approved version.
type ToolPin struct {
	Server      string
	Tool        string
	Description string
	SchemaJSON  json.RawMessage
	Hash        string
	ApprovedAt  time.Time
}

// Credential is an encrypted per-user secret as stored. Open it with internal/credentials.
type Credential struct {
	Ciphertext []byte
	Nonce      []byte
	UpdatedAt  time.Time
}

// Task is a task the owner keeps. DueDate is a calendar day, YYYY-MM-DD, or empty for none.
type Task struct {
	ID        int64
	UserID    identity.UserID
	Title     string
	DueDate   string
	CreatedAt time.Time
	DoneAt    *time.Time // nil while the task is open
}

// Reminder asks for Text to be sent to ChatID at DueAt.
type Reminder struct {
	ID          int64
	UserID      identity.UserID
	Text        string
	DueAt       time.Time
	ChatID      int64
	CreatedAt   time.Time
	DeliveredAt *time.Time // nil until sent
	CancelledAt *time.Time // nil unless cancelled
}

// Person is a user-scoped profile for a person Nestor remembers across conversations.
type Person struct {
	ID                 int64
	UserID             identity.UserID
	DisplayName        string
	Aliases            []string
	GoogleResourceName string
	Tags               []string
	Notes              []PersonNote
	CreatedAt          time.Time
	UpdatedAt          time.Time
}

// PersonNote is one timestamped note attached to a person.
type PersonNote struct {
	ID        int64
	UserID    identity.UserID
	PersonID  int64
	Body      string
	CreatedAt time.Time
	DeletedAt *time.Time // nil while active
}

// PersonFilter filters SearchPeople queries. Limit defaults to 20 and is capped at 50.
type PersonFilter struct {
	Query string
	Tag   string
	Limit int
}

// PersonUpdate updates selected fields on a person in one transaction. Nil pointer fields leave
// the existing value unchanged; a non-nil empty Aliases slice clears aliases; a non-nil empty
// GoogleResourceName clears the link.
type PersonUpdate struct {
	DisplayName        *string
	Aliases            *[]string
	GoogleResourceName *string
	AddTags            []string
	AddNote            *string
}

// TagCount reports how many people of a user carry Tag.
type TagCount struct {
	Tag   string
	Count int
}

// Mail account role, provider, and SMTP TLS constants.
const (
	MailRolePersonal     = "personal"
	MailRoleAssistant    = "assistant"
	MailProviderIMAPSMTP = "imap_smtp"
	SMTPTLSImplicit      = "implicit"
	SMTPTLSStartTLS      = "starttls"
)

// MailAccount holds non-secret per-user mailbox metadata and send rate limits. Secrets live
// separately in user_credentials under mail_imap_<account> and mail_smtp_<account>.
type MailAccount struct {
	UserID          identity.UserID
	Account         string
	Role            string
	Address         string
	DisplayName     string
	Provider        string
	IMAPHost        string
	IMAPPort        int
	IMAPUsername    string
	SMTPHost        string
	SMTPPort        int
	SMTPTLS         string
	SMTPUsername    string
	MaxSendsPerHour int
	MaxSendsPerDay  int
	OwnerAddresses  []string
	CreatedAt       time.Time
	UpdatedAt       time.Time
}

// Extraction status constants for email_attachments.
const (
	AttachmentStatusPending     = "pending"
	AttachmentStatusOK          = "ok"
	AttachmentStatusEmpty       = "empty"
	AttachmentStatusUnsupported = "unsupported"
	AttachmentStatusTooLarge    = "too_large"
	AttachmentStatusFailed      = "failed"
)

// MailSearchQuery pairs a normalized language stemmer ("french", "english", "german", or
// "simple") with a search query string for SearchIndexedMail.
type MailSearchQuery struct {
	Lang  string
	Query string
}

// MailSearchFilter filters and ranks SearchIndexedMail queries for one user.
type MailSearchFilter struct {
	Queries       []MailSearchQuery
	Account       string
	Folder        string
	From          string
	To            string
	After         *time.Time
	Before        *time.Time
	HasAttachment *bool
	Filename      string
	Labels        []string
	Limit         int
}

// MailAttachmentHit summarizes one attachment belonging to a SearchIndexedMail hit.
type MailAttachmentHit struct {
	PartID           string
	Filename         string
	MIMEType         string
	SizeBytes        int64
	ExtractionStatus string
	Snippet          string
	Matched          bool
}

// MailSearchHit represents one ranked email match returned by SearchIndexedMail.
type MailSearchHit struct {
	Account     string
	Folder      string
	UIDValidity uint32
	UID         uint32
	MessageID   string
	From        string
	To          []string
	Cc          []string
	Subject     string
	SentAt      time.Time
	Flags       []string
	BodySnippet string
	Attachments []MailAttachmentHit
	Rank        float64
}

// EmailSyncState records the incremental IMAP sync cursor for one (user, account, folder).
type EmailSyncState struct {
	UserID        identity.UserID
	Account       string
	Folder        string
	UIDValidity   uint32
	LastUID       uint32
	HighestModSeq uint64
	LastSyncedAt  time.Time
}

// IndexedMailAccount holds a user's IMAP account metadata and encrypted mail_imap_* credential
// loaded by the least-privilege mail-indexer role.
type IndexedMailAccount struct {
	UserID        identity.UserID
	Account       string
	Role          string
	Address       string
	DisplayName   string
	Provider      string
	IMAPHost      string
	IMAPPort      int
	IMAPUsername  string
	CredentialKey string
	Ciphertext    []byte
	Nonce         []byte
}

// IndexedAttachmentInput carries attachment metadata and extracted text to upsert into email_attachments.
type IndexedAttachmentInput struct {
	PartID           string
	Filename         string
	MIMEType         string
	SizeBytes        int64
	ContentSHA256    string
	ExtractionStatus string
	ExtractedText    string
	TextTruncated    bool
	DetectedLang     string
}

// InboxEventInput carries raw RFC 5322 bytes for an arriving assistant INBOX message to enqueue
// atomically in email_inbox_events alongside indexing.
type InboxEventInput struct {
	RFCMessageID string
	RawMessage   []byte
	RawTooLarge  bool
}

// IndexedEmailInput carries one parsed message and its attachments to upsert into email_messages.
type IndexedEmailInput struct {
	Account       string
	Folder        string
	UIDValidity   uint32
	UID           uint32
	MessageID     string
	InReplyTo     string
	ReferencesIDs []string
	From          string
	To            []string
	Cc            []string
	Subject       string
	SentAt        time.Time
	Flags         []string
	BodyText      string
	DetectedLang  string
	Attachments   []IndexedAttachmentInput
	InboxEvent    *InboxEventInput
}

// EmailInboxEvent status constants.
const (
	InboxEventStatusPending   = "pending"
	InboxEventStatusProcessed = "processed"
	InboxEventStatusRejected  = "rejected"
	InboxEventStatusIgnored   = "ignored"
	InboxEventStatusFailed    = "failed"
)

// EmailInboxEvent represents one queued arrival in an assistant mailbox INBOX.
type EmailInboxEvent struct {
	ID              int64
	UserID          identity.UserID
	Account         string
	Folder          string
	UIDValidity     uint32
	UID             uint32
	RFCMessageID    string
	EmailMessageID  *int64
	RawMessage      []byte
	RawTooLarge     bool
	Attempts        int
	NextRetryAt     *time.Time
	ReplySendingAt  *time.Time
	Status          string
	RejectionReason string
	CreatedAt       time.Time
	ProcessedAt     *time.Time
}

// MailAttachmentDetail carries attachment metadata and extracted text for an indexed message.
type MailAttachmentDetail struct {
	PartID           string
	Filename         string
	MIMEType         string
	SizeBytes        int64
	ContentSHA256    string
	ExtractionStatus string
	ExtractedText    string
	TextTruncated    bool
}

// IndexedAttachmentRecord carries one indexed email attachment row with its owning message locators.
type IndexedAttachmentRecord struct {
	Account          string
	Folder           string
	UIDValidity      uint32
	UID              uint32
	MessageID        string
	PartID           string
	Filename         string
	MIMEType         string
	SizeBytes        int64
	ContentSHA256    string
	ExtractionStatus string
	ExtractedText    string
	TextTruncated    bool
}

// IndexedAttachmentMeta summarizes indexed attachment identity and digest without text blobs.
type IndexedAttachmentMeta struct {
	PartID           string
	Filename         string
	MIMEType         string
	SizeBytes        int64
	ContentSHA256    string
	ExtractionStatus string
	TextTruncated    bool
}

// IndexedMessageMeta summarizes an indexed email and its attachments without extracted text blobs.
type IndexedMessageMeta struct {
	Account      string
	Folder       string
	UIDValidity  uint32
	UID          uint32
	RFCMessageID string
	Subject      string
	Attachments  []IndexedAttachmentMeta
}

// AttachmentExtractionUpdate carries extraction results written back by mail-indexer.
type AttachmentExtractionUpdate struct {
	Status        string
	Text          string
	DetectedLang  string
	ContentSHA256 string
	TextTruncated bool
}

// IndexedEmailDetail carries indexed headers, sanitized body, and attachment text for intake framing.
type IndexedEmailDetail struct {
	ID            int64
	Account       string
	Folder        string
	UIDValidity   uint32
	UID           uint32
	MessageID     string
	InReplyTo     string
	ReferencesIDs []string
	From          string
	To            []string
	Cc            []string
	Subject       string
	SentAt        time.Time
	BodyText      string
	Attachments   []MailAttachmentDetail
}

// PendingAttachment identifies one email attachment awaiting deferred extraction (e.g. PDF retry).
type PendingAttachment struct {
	ID          int64
	UserID      identity.UserID
	Account     string
	Folder      string
	UIDValidity uint32
	UID         uint32
	PartID      string
	Filename    string
	MIMEType    string
	SizeBytes   int64
}

// Briefing kind, trigger, and run status constants.
const (
	BriefingKindMorning   = "morning"
	BriefingKindAfternoon = "afternoon"

	BriefingTriggerScheduled = "scheduled"
	BriefingTriggerCatchup   = "catchup"
	BriefingTriggerManual    = "manual"

	BriefingStatusPending      = "pending"
	BriefingStatusRunning      = "running"
	BriefingStatusRetrying     = "retrying"
	BriefingStatusGenerated    = "generated"
	BriefingStatusDelivered    = "delivered"
	BriefingStatusFailed       = "failed"
	BriefingStatusSkippedStale = "skipped_stale"

	// MaxBriefingCalendarIDs is the maximum number of explicit calendar IDs allowed on a morning
	// briefing schedule.
	MaxBriefingCalendarIDs = 25
)

// BriefingSchedule configures one recurring proactive briefing for a user.
type BriefingSchedule struct {
	UserID      identity.UserID
	Kind        string
	Enabled     bool
	DaysOfWeek  []int      // 0=Sun..6=Sat, sorted and deduplicated
	TimeOfDay   string     // "HH:MM"
	Timezone    string     // optional IANA timezone; "" falls back to host TIMEZONE
	PauseUntil  string     // optional exclusive "YYYY-MM-DD"; "" means not paused
	CalendarIDs []string   // optional morning calendar ID allowlist; empty means all calendars
	NextRunAt   *time.Time // nil when disabled
	CreatedAt   time.Time
	UpdatedAt   time.Time
}

// NormalizeBriefingCalendarIDs validates, trims, and deduplicates an explicit briefing calendar_ids
// list while preserving order. An empty list is returned as a non-nil empty slice for any kind;
// non-empty lists are permitted only for morning briefings.
func NormalizeBriefingCalendarIDs(kind string, ids []string) ([]string, error) {
	if len(ids) == 0 {
		return []string{}, nil
	}
	if kind != BriefingKindMorning {
		return nil, errors.New("calendar_ids is only supported for morning briefings")
	}
	out := make([]string, 0, len(ids))
	seen := make(map[string]struct{}, len(ids))
	for _, raw := range ids {
		for _, r := range raw {
			if unicode.IsControl(r) {
				return nil, errors.New("calendar_ids entries must not contain control characters")
			}
		}
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			return nil, errors.New("calendar_ids entries must not be blank")
		}
		if _, ok := seen[trimmed]; ok {
			continue
		}
		seen[trimmed] = struct{}{}
		out = append(out, trimmed)
	}
	if len(out) > MaxBriefingCalendarIDs {
		return nil, fmt.Errorf("calendar_ids supports at most %d entries", MaxBriefingCalendarIDs)
	}
	return out, nil
}

// BriefingRun tracks one scheduled, catch-up, or manual proactive briefing execution.
type BriefingRun struct {
	ID                  int64
	UserID              identity.UserID
	Kind                string
	Trigger             string
	ScheduledLocalDate  string     // "YYYY-MM-DD" for scheduled/catchup, "" for manual
	ScheduledAt         *time.Time // nil for manual
	AdvancesCursor      bool
	Status              string
	Attempts            int
	NextRetryAt         *time.Time
	StartedAt           *time.Time
	WindowStart         *time.Time
	WindowEnd           *time.Time
	RenderedText        string
	ConversationID      *int64
	ItemsScanned        int
	ItemsIncluded       int
	Truncated           bool
	FailureStage        string
	ErrorCode           string
	CreatedAt           time.Time
	DeliveredAt         *time.Time
	FailureNoticeSentAt *time.Time
}

// BriefingMailCursor tracks the scheduled afternoon digest watermark for one (user, account).
type BriefingMailCursor struct {
	UserID          identity.UserID
	Account         string
	UIDValidity     uint32
	LastUID         uint32
	LastScheduledAt time.Time
	UpdatedAt       time.Time
}

// Store persists conversations, messages and model calls. Every user-data method takes the user
// ID explicitly and must call RequireUser before doing any work; ListActiveUsers reads only the
// identity directory so background loops can visit active users one by one.
type Store interface {
	// ListActiveUsers returns the IDs of enabled users that have at least one enabled platform
	// identity, in ascending ID order.
	ListActiveUsers(ctx context.Context) ([]identity.UserID, error)
	// ActiveConversation returns the user's open conversation, creating one if there is none.
	ActiveConversation(ctx context.Context, user identity.UserID) (Conversation, error)
	// CloseConversation ends the user's open conversation, if any.
	CloseConversation(ctx context.Context, user identity.UserID) error
	AppendMessage(ctx context.Context, user identity.UserID, conversationID int64, role model.Role, content string) (Message, error)
	// RecentMessages returns up to limit of the newest messages, oldest first.
	RecentMessages(ctx context.Context, user identity.UserID, conversationID int64, limit int) ([]Message, error)
	// RecordModelCall stores a model call for user and returns its row ID.
	RecordModelCall(ctx context.Context, user identity.UserID, call ModelCall) (int64, error)
	// RecordToolCall stores a tool call for user and returns its row ID.
	RecordToolCall(ctx context.Context, user identity.UserID, call ToolCall) (int64, error)
	// CompleteToolCall updates the status, result or error, and latency of user's tool call.
	CompleteToolCall(ctx context.Context, user identity.UserID, id int64, status string, resultJSON json.RawMessage, errText string, latency time.Duration) error
	// ProposeAction stores a new pending action owned by user.
	ProposeAction(ctx context.Context, user identity.UserID, action PendingAction) error
	// LinkActionToolCall links user's pending action to the triggering tool call for user.
	LinkActionToolCall(ctx context.Context, user identity.UserID, actionID string, toolCallID int64) error
	// GetPendingAction returns one of the user's pending actions, or ErrActionNotFound.
	GetPendingAction(ctx context.Context, user identity.UserID, id string) (PendingAction, error)
	// UpdatePendingAction applies update only while the user's action is in state from. It
	// reports false when it is in another state, which is how a repeated decision loses the race.
	UpdatePendingAction(ctx context.Context, user identity.UserID, id, from string, update PendingUpdate) (bool, error)
	// FailStaleApprovals marks the user's actions approved before cutoff as failed as outcome
	// unknown, and returns those actions.
	FailStaleApprovals(ctx context.Context, user identity.UserID, cutoff time.Time) ([]FailedApproval, error)
	// UnnotifiedOutcomes returns the user's actions failed as outcome unknown whose notice was not
	// delivered yet.
	UnnotifiedOutcomes(ctx context.Context, user identity.UserID) ([]PendingAction, error)
	// MarkOutcomeNoticed records that the outcome-unknown notice for the action was delivered.
	MarkOutcomeNoticed(ctx context.Context, user identity.UserID, id string, at time.Time) error
	// SupersedePending marks the user's proposed actions for tool, other than byID and keepIDs, as
	// superseded by byID, and returns how many it changed.
	SupersedePending(ctx context.Context, user identity.UserID, tool, byID string, keepIDs ...string) (int64, error)
	// ProposedActions returns the user's proposed, unexpired actions in creation order.
	ProposedActions(ctx context.Context, user identity.UserID, now time.Time) ([]PendingAction, error)
	// MarkCardSent records that the action's card was delivered, to chatID.
	MarkCardSent(ctx context.Context, user identity.UserID, id string, chatID int64, at time.Time) error
	// UnsentCards returns the user's proposed, unexpired actions whose cards were not delivered.
	UnsentCards(ctx context.Context, user identity.UserID, now time.Time) ([]PendingAction, error)

	// AddTask stores a task and returns it with its ID.
	AddTask(ctx context.Context, user identity.UserID, task Task) (Task, error)
	// ListTasks returns the user's tasks, open ones first in due-day order with undated last. Done
	// tasks are included only when includeDone is set.
	ListTasks(ctx context.Context, user identity.UserID, includeDone bool) ([]Task, error)
	// GetTask returns one of the user's tasks, or ErrTaskNotFound.
	GetTask(ctx context.Context, user identity.UserID, id int64) (Task, error)
	// CompleteTask marks one of the user's tasks done at the given time. Completing a done task
	// changes nothing.
	CompleteTask(ctx context.Context, user identity.UserID, id int64, at time.Time) error
	// DeleteTask removes one of the user's tasks.
	DeleteTask(ctx context.Context, user identity.UserID, id int64) error

	// AddReminder stores a reminder and returns it with its ID.
	AddReminder(ctx context.Context, user identity.UserID, reminder Reminder) (Reminder, error)
	// GetReminder returns one of the user's reminders, or ErrReminderNotFound.
	GetReminder(ctx context.Context, user identity.UserID, id int64) (Reminder, error)
	// ListReminders returns the user's pending reminders, earliest first.
	ListReminders(ctx context.Context, user identity.UserID) ([]Reminder, error)
	// DueReminders returns the user's pending reminders whose time has come by now.
	DueReminders(ctx context.Context, user identity.UserID, now time.Time) ([]Reminder, error)
	// CancelReminder cancels one of the user's pending reminders. Otherwise ErrReminderNotFound.
	CancelReminder(ctx context.Context, user identity.UserID, id int64, at time.Time) error
	// MarkReminderDelivered records that a pending reminder was sent. It reports false when the
	// reminder was no longer pending.
	MarkReminderDelivered(ctx context.Context, user identity.UserID, id int64, at time.Time) (bool, error)
	// SetCredential stores the encrypted credential key for user, replacing any earlier value. The
	// store never sees plaintext; callers encrypt with internal/credentials first.
	SetCredential(ctx context.Context, user identity.UserID, key string, ciphertext, nonce []byte) error
	// ExternalIdentity returns user's active identity on platform, such as a Telegram user ID, or
	// ErrIdentityNotFound. Only the channel for that platform may use it.
	ExternalIdentity(ctx context.Context, user identity.UserID, platform string) (string, error)
	// GetCredential returns user's encrypted credential key, or ErrCredentialNotFound.
	GetCredential(ctx context.Context, user identity.UserID, key string) (Credential, error)

	// CreatePerson stores a person profile with optional initial tags and notes in one
	// transaction and returns the populated Person.
	CreatePerson(ctx context.Context, user identity.UserID, person Person) (Person, error)
	// UpdatePerson updates specified fields, adds tags, and appends an optional note on one of the
	// user's people in one transaction, returning the populated Person.
	UpdatePerson(ctx context.Context, user identity.UserID, id int64, upd PersonUpdate) (Person, error)
	// GetPerson returns one of the user's people with sorted tags and newest-first active notes.
	GetPerson(ctx context.Context, user identity.UserID, id int64) (Person, error)
	// GetPersonByGoogleResource returns the user's person linked to resourceName, or ErrPersonNotFound.
	GetPersonByGoogleResource(ctx context.Context, user identity.UserID, resourceName string) (Person, error)
	// SearchPeople returns the user's matching people ordered by updated_at DESC, id ASC.
	SearchPeople(ctx context.Context, user identity.UserID, filter PersonFilter) ([]Person, error)
	// ListPersonTags returns distinct tags used by the user ordered by count DESC, tag ASC.
	ListPersonTags(ctx context.Context, user identity.UserID) ([]TagCount, error)
	// UpdatePersonTags adds and removes tags on one of the user's people in one transaction,
	// returning the updated sorted tag list.
	UpdatePersonTags(ctx context.Context, user identity.UserID, personID int64, add, remove []string) ([]string, error)
	// AddPersonNote appends an active note to one of the user's people.
	AddPersonNote(ctx context.Context, user identity.UserID, personID int64, body string) (PersonNote, error)
	// DeletePersonNote soft-deletes one of the user's active notes and returns it.
	DeletePersonNote(ctx context.Context, user identity.UserID, noteID int64) (PersonNote, error)
	// DeletePerson permanently deletes one of the user's people and cascades its tags and notes.
	DeletePerson(ctx context.Context, user identity.UserID, id int64) error

	// UpsertMailAccount creates or updates non-secret metadata for one of the user's mail accounts.
	UpsertMailAccount(ctx context.Context, user identity.UserID, acct MailAccount) (MailAccount, error)
	// GetMailAccount returns one of the user's mail accounts, or ErrMailAccountNotFound.
	GetMailAccount(ctx context.Context, user identity.UserID, account string) (MailAccount, error)
	// ListMailAccounts returns all of the user's mail accounts ordered by account slug ascending.
	ListMailAccounts(ctx context.Context, user identity.UserID) ([]MailAccount, error)
	// DeleteMailAccount atomically removes the user's mail account, its send log, and its
	// mail_imap_<account> and mail_smtp_<account> credentials.
	DeleteMailAccount(ctx context.Context, user identity.UserID, account string) error
	// CountMailSendsSince returns how many successful sends were logged for user's account at or after since.
	CountMailSendsSince(ctx context.Context, user identity.UserID, account string, since time.Time) (int, error)
	// RecordMailSend records one successful SMTP submission for user's account at sentAt.
	RecordMailSend(ctx context.Context, user identity.UserID, account string, sentAt time.Time) error
	// SearchIndexedMail searches the user's locally indexed emails and extracted attachments.
	SearchIndexedMail(ctx context.Context, user identity.UserID, filter MailSearchFilter) ([]MailSearchHit, error)

	// EmailThreadConversation returns or creates the user's email conversation for threadKey.
	EmailThreadConversation(ctx context.Context, user identity.UserID, threadKey string) (Conversation, error)
	// ClaimNextEmailInboxEvent claims the oldest unprocessed inbox event for user that is ready
	// to process (next_retry_at IS NULL or <= now), or returns found=false when none is ready.
	ClaimNextEmailInboxEvent(ctx context.Context, user identity.UserID, now, staleSendingBefore time.Time) (EmailInboxEvent, bool, error)
	// MarkEmailInboxEventSending records reply_sending_at before attempting an SMTP reply.
	MarkEmailInboxEventSending(ctx context.Context, user identity.UserID, eventID int64, at time.Time) error
	// RequeueEmailInboxEvent increments attempts, clears reply_sending_at, and schedules nextRetryAt.
	RequeueEmailInboxEvent(ctx context.Context, user identity.UserID, eventID int64, nextRetryAt time.Time, reason string) error
	// CompleteEmailInboxEvent marks an inbox event finished with status/reason and clears raw_message.
	CompleteEmailInboxEvent(ctx context.Context, user identity.UserID, eventID int64, status, reason string, at time.Time) error
	// GetIndexedEmailWithAttachments returns an indexed message and its attachment texts for user.
	GetIndexedEmailWithAttachments(ctx context.Context, user identity.UserID, emailMessageID int64) (IndexedEmailDetail, error)

	// UpsertTrustedContact creates or updates a trusted external contact for user.
	UpsertTrustedContact(ctx context.Context, user identity.UserID, contact TrustedEmailContact) (TrustedEmailContact, error)
	// GetTrustedContact returns one of user's trusted contacts by normalized email, or ErrTrustedContactNotFound.
	GetTrustedContact(ctx context.Context, user identity.UserID, email string) (TrustedEmailContact, error)
	// ListTrustedContacts returns all trusted contacts for user ordered by email ascending.
	ListTrustedContacts(ctx context.Context, user identity.UserID) ([]TrustedEmailContact, error)
	// DeleteTrustedContact removes one of user's trusted contacts by email.
	DeleteTrustedContact(ctx context.Context, user identity.UserID, email string) error
	// TrustedEmailThreadConversation returns or creates an isolated trusted_email conversation
	// for (user, contactEmail, threadKey).
	TrustedEmailThreadConversation(ctx context.Context, user identity.UserID, contactEmail, threadKey string) (Conversation, error)
	// CountTrustedContactSendsSince counts receptionist replies sent to contactEmail at or after since.
	CountTrustedContactSendsSince(ctx context.Context, user identity.UserID, contactEmail string, since time.Time) (int, error)
	// CountTrustedThreadReplies counts receptionist replies sent in (contactEmail, threadKey).
	CountTrustedThreadReplies(ctx context.Context, user identity.UserID, contactEmail, threadKey string) (int, error)
	// RecordTrustedContactSend logs one receptionist reply to (contactEmail, threadKey).
	RecordTrustedContactSend(ctx context.Context, user identity.UserID, contactEmail, threadKey string, sentAt time.Time) error
	// ListOpenTrustedIntakeTasks returns up to limit open tasks prefixed "[From " for user.
	ListOpenTrustedIntakeTasks(ctx context.Context, user identity.UserID, limit int) ([]Task, error)

	// UpsertBriefingSchedule creates or updates one briefing schedule for user.
	UpsertBriefingSchedule(ctx context.Context, user identity.UserID, sched BriefingSchedule) (BriefingSchedule, error)
	// GetBriefingSchedule returns one briefing schedule for user, or ErrBriefingScheduleNotFound.
	GetBriefingSchedule(ctx context.Context, user identity.UserID, kind string) (BriefingSchedule, error)
	// ListBriefingSchedules returns all configured briefing schedules for user ordered by kind.
	ListBriefingSchedules(ctx context.Context, user identity.UserID) ([]BriefingSchedule, error)
	// EnqueueScheduledBriefingRun atomically inserts an optional scheduled/catch-up run (with
	// ON CONFLICT DO NOTHING on (user_id, kind, scheduled_local_date)) and advances the
	// schedule's next_run_at. Returns inserted=true when a new run row was created.
	EnqueueScheduledBriefingRun(ctx context.Context, user identity.UserID, run *BriefingRun, kind string, nextRunAt *time.Time) (BriefingRun, bool, error)
	// EnqueueManualBriefingRun inserts a manual briefing run (advances_cursor=false, status=pending),
	// or returns ErrBriefingRunAlreadyActive when a manual run for (user, kind) is already in flight.
	EnqueueManualBriefingRun(ctx context.Context, user identity.UserID, kind string) (BriefingRun, error)
	// ClaimNextBriefingRun claims one ready run for user (pending, retryable/generated with
	// next_retry_at <= now, or stale running with started_at <= staleRunningBefore), marking it
	// running with started_at=now while preserving rendered_text.
	ClaimNextBriefingRun(ctx context.Context, user identity.UserID, now, staleRunningBefore time.Time) (BriefingRun, bool, error)
	// MarkBriefingRunGenerated persists rendered_text and collection metadata on a run and sets
	// status='generated' before Telegram delivery.
	MarkBriefingRunGenerated(ctx context.Context, user identity.UserID, runID int64, update BriefingRun) error
	// MarkBriefingRunDelivered marks a briefing run delivered at deliveredAt.
	MarkBriefingRunDelivered(ctx context.Context, user identity.UserID, runID int64, conversationID *int64, deliveredAt time.Time) error
	// RequeueBriefingRun increments attempts and schedules nextRetryAt with the given status
	// ('retrying' or 'generated'), failure stage, and error code.
	RequeueBriefingRun(ctx context.Context, user identity.UserID, runID int64, status string, nextRetryAt time.Time, failureStage, errorCode string) error
	// FailBriefingRun transitions a briefing run to terminal status='failed'.
	FailBriefingRun(ctx context.Context, user identity.UserID, runID int64, failureStage, errorCode string) error
	// CancelPendingBriefingRetries marks pending/retrying scheduled or catch-up runs for (user, kind)
	// as skipped_stale and returns how many rows were updated.
	CancelPendingBriefingRetries(ctx context.Context, user identity.UserID, kind string) (int64, error)
	// ListUnnotifiedFailedBriefingRuns returns failed runs for user created at or after since
	// whose failure_notice_sent_at is NULL, oldest first.
	ListUnnotifiedFailedBriefingRuns(ctx context.Context, user identity.UserID, since time.Time) ([]BriefingRun, error)
	// MarkBriefingFailureNoticed latches failure_notice_sent_at on a failed briefing run.
	MarkBriefingFailureNoticed(ctx context.Context, user identity.UserID, runID int64, at time.Time) error
	// LatestBriefingRun returns the most recent run for (user, kind), or ErrBriefingRunNotFound.
	LatestBriefingRun(ctx context.Context, user identity.UserID, kind string) (BriefingRun, error)
	// GetBriefingMailCursor returns the afternoon mail cursor for (user, account), or ErrBriefingCursorNotFound.
	GetBriefingMailCursor(ctx context.Context, user identity.UserID, account string) (BriefingMailCursor, error)
	// ListBriefingMailCursors returns all afternoon mail cursors for user ordered by account.
	ListBriefingMailCursors(ctx context.Context, user identity.UserID) ([]BriefingMailCursor, error)
	// UpsertBriefingMailCursor creates or updates the afternoon mail cursor for (user, account).
	UpsertBriefingMailCursor(ctx context.Context, user identity.UserID, cursor BriefingMailCursor) (BriefingMailCursor, error)
	// GetIndexedEmailsByUIDs batch-loads indexed messages and attachment metadata for
	// (user, account, folder, uidvalidity, uid IN uids).
	GetIndexedEmailsByUIDs(ctx context.Context, user identity.UserID, account, folder string, uidvalidity uint32, uids []uint32) ([]IndexedEmailDetail, error)
	// GetIndexedAttachment returns one indexed attachment row for (user, account, folder,
	// uidvalidity, uid, partID). A zero uidvalidity selects the latest indexed row for that UID.
	GetIndexedAttachment(ctx context.Context, user identity.UserID, account, folder string, uidvalidity, uid uint32, partID string) (IndexedAttachmentRecord, error)
	// GetIndexedMessageAttachmentMeta returns indexed message headers and attachment metadata
	// (without extracted_text blobs). A zero uidvalidity selects the latest indexed row for that UID.
	GetIndexedMessageAttachmentMeta(ctx context.Context, user identity.UserID, account, folder string, uidvalidity, uid uint32) (IndexedMessageMeta, error)

	// ListConversations returns a keyset-paginated slice of the user's telegram, email, and app
	// conversations ordered by activity_at DESC, id DESC.
	ListConversations(ctx context.Context, user identity.UserID, filter ConversationListFilter) (ConversationListPage, error)
	// GetConversationSummary returns the user's summary for one telegram, email, or app
	// conversation, or ErrConversationNotFound.
	GetConversationSummary(ctx context.Context, user identity.UserID, id int64) (ConversationSummary, error)
	// ListConversationMessages returns chronological messages for one telegram, email, or app
	// conversation owned by user, paginating backward with beforeID.
	ListConversationMessages(ctx context.Context, user identity.UserID, conversationID int64, beforeID int64, limit int) (ConversationMessagePage, error)
	// ListConversationMessagesAfter returns chronological messages after afterID for one telegram,
	// email, or app conversation owned by user.
	ListConversationMessagesAfter(ctx context.Context, user identity.UserID, conversationID int64, afterID int64, limit int) (ConversationMessagePage, error)
	// CreateAppConversation atomically creates a new 'app' conversation (idempotent per
	// (user, clientCreateKey) when non-empty) with a fallback title and its first user message.
	CreateAppConversation(ctx context.Context, user identity.UserID, firstMessage, fallbackTitle, clientCreateKey string) (ConversationSummary, Message, bool, error)
	// RenameConversation sets a custom manual title (title_source = 'manual') on one telegram,
	// email, or app conversation owned by user.
	RenameConversation(ctx context.Context, user identity.UserID, conversationID int64, title string) (ConversationSummary, error)
	// ConditionalAutoTitle sets title and title_source = 'auto' on an 'app' conversation owned by
	// user only while title_source = 'fallback'. Reports whether the row was updated.
	ConditionalAutoTitle(ctx context.Context, user identity.UserID, conversationID int64, title string) (bool, error)
	// SetConversationTurnError persists or clears out-of-band last_turn_error on an 'app'
	// conversation owned by user.
	SetConversationTurnError(ctx context.Context, user identity.UserID, conversationID int64, errText string) error
}

// RequireUser returns an error unless ctx carries user, so that a call made outside a user's
// request performs no query.
func RequireUser(ctx context.Context, user identity.UserID) error {
	got, err := identity.UserFrom(ctx)
	if err != nil {
		return err
	}
	if got != user {
		return ErrUserMismatch
	}
	return nil
}
