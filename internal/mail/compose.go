package mail

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	netmail "net/mail"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	gomail "github.com/emersion/go-message/mail"
	"github.com/epierre/nestor/internal/tools"
)

const (
	maxRecipientsPerField = 50
	maxSubjectRunes       = 255
	maxReferencesCount    = 20
)

// ComposeInput specifies the fields for composing a plain UTF-8 RFC 5322 email or draft.
type ComposeInput struct {
	FromAddress   string
	FromName      string
	To            []string
	Cc            []string
	Subject       string
	Body          string
	InReplyTo     string
	References    []string
	AutoSubmitted string
	Date          time.Time
}

// ValidatedMessage holds parsed, header-injection-checked fields ready for preview or composition.
type ValidatedMessage struct {
	From          *gomail.Address
	To            []*gomail.Address
	Cc            []*gomail.Address
	Recipients    []string
	Subject       string
	Body          string
	InReplyTo     string
	References    []string
	AutoSubmitted string
	Date          time.Time
}

// ValidateComposeInput validates addresses, subject, body, and threading IDs without contacting
// any mail server.
func ValidateComposeInput(in ComposeInput) (ValidatedMessage, error) {
	if containsHeaderCtl(in.FromAddress) || containsHeaderCtl(in.FromName) {
		return ValidatedMessage{}, fmt.Errorf("%w: invalid control characters in From", tools.ErrValidation)
	}
	fromAddr, err := netmail.ParseAddress(strings.TrimSpace(in.FromAddress))
	if err != nil {
		return ValidatedMessage{}, fmt.Errorf("%w: invalid From address", tools.ErrValidation)
	}
	from := &gomail.Address{Name: strings.TrimSpace(in.FromName), Address: fromAddr.Address}

	toAddrs, toEmails, err := parseRecipientList("to", in.To, true)
	if err != nil {
		return ValidatedMessage{}, err
	}
	ccAddrs, ccEmails, err := parseRecipientList("cc", in.Cc, false)
	if err != nil {
		return ValidatedMessage{}, err
	}

	if containsHeaderCtl(in.Subject) {
		return ValidatedMessage{}, fmt.Errorf("%w: subject cannot contain line breaks or NUL", tools.ErrValidation)
	}
	subj := strings.TrimSpace(in.Subject)
	if n := utf8.RuneCountInString(subj); n < 1 || n > maxSubjectRunes {
		return ValidatedMessage{}, fmt.Errorf("%w: subject must be 1 to %d characters", tools.ErrValidation, maxSubjectRunes)
	}

	if strings.ContainsRune(in.Body, '\x00') {
		return ValidatedMessage{}, fmt.Errorf("%w: body cannot contain NUL bytes", tools.ErrValidation)
	}
	if strings.TrimSpace(in.Body) == "" {
		return ValidatedMessage{}, fmt.Errorf("%w: body must not be blank", tools.ErrValidation)
	}
	body := strings.ReplaceAll(in.Body, "\r\n", "\n")
	body = strings.ReplaceAll(body, "\r", "\n")

	var inReplyTo string
	if strings.TrimSpace(in.InReplyTo) != "" {
		bare, err := validateMsgID("in_reply_to", in.InReplyTo)
		if err != nil {
			return ValidatedMessage{}, err
		}
		inReplyTo = bare
	}

	if len(in.References) > maxReferencesCount {
		return ValidatedMessage{}, fmt.Errorf("%w: at most %d references allowed", tools.ErrValidation, maxReferencesCount)
	}
	refs := make([]string, 0, len(in.References)+1)
	for _, r := range in.References {
		bare, err := validateMsgID("references", r)
		if err != nil {
			return ValidatedMessage{}, err
		}
		if !slices.Contains(refs, bare) {
			refs = append(refs, bare)
		}
	}
	if inReplyTo != "" && !slices.Contains(refs, inReplyTo) {
		refs = append(refs, inReplyTo)
	}

	if containsHeaderCtl(in.AutoSubmitted) {
		return ValidatedMessage{}, fmt.Errorf("%w: invalid control characters in Auto-Submitted", tools.ErrValidation)
	}
	autoSubmitted := strings.TrimSpace(in.AutoSubmitted)

	date := in.Date
	if date.IsZero() {
		date = time.Now().UTC()
	}

	recipients := make([]string, 0, len(toEmails)+len(ccEmails))
	recipients = append(recipients, toEmails...)
	recipients = append(recipients, ccEmails...)

	return ValidatedMessage{
		From:          from,
		To:            toAddrs,
		Cc:            ccAddrs,
		Recipients:    recipients,
		Subject:       subj,
		Body:          body,
		InReplyTo:     inReplyTo,
		References:    refs,
		AutoSubmitted: autoSubmitted,
		Date:          date,
	}, nil
}

// ComposeMessage validates input and encodes an RFC 5322 plain UTF-8 message, returning the raw
// bytes, generated Message-ID (with angle brackets), and flat SMTP RCPT TO addresses.
func ComposeMessage(in ComposeInput) (raw []byte, msgID string, recipients []string, err error) {
	v, err := ValidateComposeInput(in)
	if err != nil {
		return nil, "", nil, err
	}

	bareID, err := newMessageID(v.From.Address)
	if err != nil {
		return nil, "", nil, err
	}

	var hdr gomail.Header
	hdr.SetDate(v.Date)
	hdr.SetAddressList("From", []*gomail.Address{v.From})
	hdr.SetAddressList("To", v.To)
	if len(v.Cc) > 0 {
		hdr.SetAddressList("Cc", v.Cc)
	}
	hdr.SetSubject(v.Subject)
	hdr.SetMessageID(bareID)
	if v.InReplyTo != "" {
		hdr.SetMsgIDList("In-Reply-To", []string{v.InReplyTo})
	}
	if len(v.References) > 0 {
		hdr.SetMsgIDList("References", v.References)
	}
	if v.AutoSubmitted != "" {
		hdr.Set("Auto-Submitted", v.AutoSubmitted)
	}
	hdr.SetContentType("text/plain", map[string]string{"charset": "utf-8"})

	var buf bytes.Buffer
	w, err := gomail.CreateSingleInlineWriter(&buf, hdr)
	if err != nil {
		return nil, "", nil, fmt.Errorf("create message writer: %w", err)
	}
	if _, err := w.Write([]byte(v.Body)); err != nil {
		_ = w.Close()
		return nil, "", nil, fmt.Errorf("write message body: %w", err)
	}
	if err := w.Close(); err != nil {
		return nil, "", nil, fmt.Errorf("close message writer: %w", err)
	}
	return buf.Bytes(), "<" + bareID + ">", v.Recipients, nil
}

func parseRecipientList(field string, raw []string, required bool) ([]*gomail.Address, []string, error) {
	if required && len(raw) == 0 {
		return nil, nil, fmt.Errorf("%w: %s must contain at least one recipient", tools.ErrValidation, field)
	}
	if len(raw) > maxRecipientsPerField {
		return nil, nil, fmt.Errorf("%w: at most %d recipients allowed in %s", tools.ErrValidation, maxRecipientsPerField, field)
	}
	addrs := make([]*gomail.Address, 0, len(raw))
	emails := make([]string, 0, len(raw))
	for _, entry := range raw {
		if containsHeaderCtl(entry) {
			return nil, nil, fmt.Errorf("%w: invalid control characters in %s", tools.ErrValidation, field)
		}
		trimmed := strings.TrimSpace(entry)
		if trimmed == "" {
			return nil, nil, fmt.Errorf("%w: empty entry in %s", tools.ErrValidation, field)
		}
		parsed, err := netmail.ParseAddress(trimmed)
		if err != nil || parsed.Address == "" {
			return nil, nil, fmt.Errorf("%w: invalid email address in %s", tools.ErrValidation, field)
		}
		addrs = append(addrs, parsed)
		emails = append(emails, parsed.Address)
	}
	return addrs, emails, nil
}

func validateMsgID(field, raw string) (string, error) {
	if containsHeaderCtl(raw) {
		return "", fmt.Errorf("%w: invalid control characters in %s", tools.ErrValidation, field)
	}
	s := strings.TrimSpace(raw)
	if !strings.HasPrefix(s, "<") || !strings.HasSuffix(s, ">") || len(s) < 5 {
		return "", fmt.Errorf("%w: %s must be a bracketed Message-ID like <id@domain>", tools.ErrValidation, field)
	}
	bare := s[1 : len(s)-1]
	if strings.ContainsAny(bare, "<> \t") {
		return "", fmt.Errorf("%w: malformed Message-ID in %s", tools.ErrValidation, field)
	}
	local, domain, ok := strings.Cut(bare, "@")
	if !ok || local == "" || domain == "" {
		return "", fmt.Errorf("%w: %s must contain local@domain", tools.ErrValidation, field)
	}
	return bare, nil
}

func containsHeaderCtl(s string) bool {
	return strings.ContainsAny(s, "\r\n\x00")
}

func newMessageID(fromAddress string) (string, error) {
	var b [12]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("generate message-id: %w", err)
	}
	_, domain, ok := strings.Cut(fromAddress, "@")
	if !ok || domain == "" {
		domain = "localhost"
	}
	return fmt.Sprintf("%d.%s@%s", time.Now().UTC().UnixNano(), hex.EncodeToString(b[:]), domain), nil
}
