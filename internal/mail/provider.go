// Package mail implements user-scoped IMAP/SMTP email reading, FairEmail-compatible keyword
// labelling, threaded draft composition, and approval-gated personal email sending.
package mail

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"regexp"
	"time"
)

// Credential key prefixes in user_credentials.
const (
	IMAPCredentialPrefix = "mail_imap_"
	SMTPCredentialPrefix = "mail_smtp_"
)

// AccountSlugPattern validates per-user account identifiers.
var accountSlugPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,31}$`)

// ValidateAccountSlug checks that account is a 1..32 character lowercase ASCII slug.
func ValidateAccountSlug(account string) error {
	if !accountSlugPattern.MatchString(account) {
		return errors.New("account slug must be 1..32 lowercase ASCII chars matching ^[a-z0-9][a-z0-9_-]*$")
	}
	return nil
}

// IMAPCredentialKey returns the user_credentials key for account's IMAP secret.
func IMAPCredentialKey(account string) string {
	return IMAPCredentialPrefix + account
}

// SMTPCredentialKey returns the user_credentials key for account's SMTP secret.
func SMTPCredentialKey(account string) string {
	return SMTPCredentialPrefix + account
}

// AuthMethod identifies the SASL mechanism used for IMAP/SMTP authentication.
type AuthMethod string

const (
	AuthPlain   AuthMethod = "plain"
	AuthXOAUTH2 AuthMethod = "xoauth2"
)

// Sentinel errors returned by Provider implementations.
var (
	ErrCustomKeywordsUnsupported = errors.New("imap server does not allow custom keywords (PERMANENTFLAGS lacks \\*)")
	ErrDraftsFolderNotFound      = errors.New("drafts folder not found")
	ErrMessageNotFound           = errors.New("message not found")
	ErrIMAPAuthFailed            = errors.New("imap authentication failed")
)

// IMAPConfig configures one IMAP connection. Secret must never be logged.
type IMAPConfig struct {
	Host       string
	Port       int
	Username   string
	Secret     string
	AuthMethod AuthMethod
	// TLSConfig overrides default TLS verification in tests only. Production callers leave it nil.
	TLSConfig *tls.Config
}

// SMTPConfig configures one SMTP submission connection. Secret must never be logged.
type SMTPConfig struct {
	Host       string
	Port       int
	TLSMode    string
	Username   string
	Secret     string
	AuthMethod AuthMethod
	// TLSConfig overrides default TLS verification in tests only. Production callers leave it nil.
	TLSConfig *tls.Config
}

// ListRequest selects messages from one IMAP folder.
type ListRequest struct {
	Folder     string
	UnreadOnly bool
	Limit      int
}

// MessageSummary is one sanitized header-level summary returned by ListMessages.
type MessageSummary struct {
	UID            uint32
	Date           time.Time
	From           string
	Subject        string
	Unread         bool
	HasAttachments bool
	Keywords       []string
}

// ReadRequest selects one message UID from one IMAP folder.
type ReadRequest struct {
	Folder string
	UID    uint32
}

// AttachmentMeta describes one non-inline or named attachment without fetching its payload.
type AttachmentMeta struct {
	PartID    string
	Filename  string
	MIMEType  string
	SizeBytes int64
}

// MessageDetail holds sanitized headers, threading IDs, plain-text body, and attachment metadata.
type MessageDetail struct {
	UID         uint32
	Date        time.Time
	From        string
	To          []string
	Cc          []string
	Subject     string
	MessageID   string
	InReplyTo   string
	References  []string
	Unread      bool
	Keywords    []string
	Body        string
	Attachments []AttachmentMeta
}

// UpdateLabelsRequest adds or removes custom IMAP keywords on one UID.
type UpdateLabelsRequest struct {
	Folder string
	UID    uint32
	Add    []string
	Remove []string
}

// AppendDraftRequest appends a composed RFC 5322 message to the mailbox's Drafts folder.
type AppendDraftRequest struct {
	Raw []byte
}

// AppendDraftResult reports where the draft was stored.
type AppendDraftResult struct {
	Folder string
	UID    uint32
}

// SendRequest submits a composed RFC 5322 message via SMTP.
type SendRequest struct {
	From       string
	Recipients []string
	Raw        []byte
	MessageID  string
}

// SendResult reports the outcome of SendMessage.
type SendResult struct {
	MessageID string
}

// InboxScanRequest configures a read-only EXAMINE INBOX window scan for proactive briefings.
type InboxScanRequest struct {
	Folder string    // defaults to "INBOX"
	Since  time.Time // padded back by 24h for IMAP SEARCH SINCE
	// SelectBodiesFor is called while the read-only IMAP session is open, receiving UIDVALIDITY
	// and all fetched headers, and returns UIDs whose bodies should be fetched via BODY.PEEK on
	// the same session without modifying \Seen.
	SelectBodiesFor func(uidvalidity uint32, headers []InboxMessageHeader) []uint32
}

// InboxMessageHeader carries live INBOX metadata fetched under EXAMINE without altering \Seen.
type InboxMessageHeader struct {
	UID          uint32
	InternalDate time.Time
	Date         time.Time
	From         string
	To           []string
	Cc           []string
	Subject      string
	MessageID    string
	Unread       bool
	Keywords     []string
	Attachments  []AttachmentMeta
	Body         string // populated only for UIDs returned by SelectBodiesFor
}

// InboxScanResult holds the live read-only EXAMINE INBOX snapshot.
type InboxScanResult struct {
	UIDValidity uint32
	MaxUID      uint32
	Messages    []InboxMessageHeader
}

// IMAPTestResult summarizes an IMAP connectivity and capability check.
type IMAPTestResult struct {
	DraftsFolder   string
	CustomKeywords bool
}

// Provider abstracts mail transport (Migadu IMAP/SMTP now, future household Gmail XOAUTH2 later).
type Provider interface {
	ListMessages(ctx context.Context, cfg IMAPConfig, req ListRequest) ([]MessageSummary, error)
	ReadMessage(ctx context.Context, cfg IMAPConfig, req ReadRequest) (MessageDetail, error)
	UpdateLabels(ctx context.Context, cfg IMAPConfig, req UpdateLabelsRequest) ([]string, error)
	AppendDraft(ctx context.Context, cfg IMAPConfig, req AppendDraftRequest) (AppendDraftResult, error)
	SendMessage(ctx context.Context, cfg SMTPConfig, req SendRequest) (SendResult, error)
	TestIMAP(ctx context.Context, cfg IMAPConfig) (IMAPTestResult, error)
	TestSMTP(ctx context.Context, cfg SMTPConfig) error
	ScanInboxWindow(ctx context.Context, cfg IMAPConfig, req InboxScanRequest) (InboxScanResult, error)
}

func fmtPortAddr(host string, port int) string {
	return fmt.Sprintf("%s:%d", host, port)
}
