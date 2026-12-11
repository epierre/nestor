package mail

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"mime"
	netmail "net/mail"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	gomail "github.com/emersion/go-message/mail"
	"github.com/epierre/nestor/internal/mailtext"
	"github.com/epierre/nestor/internal/tools"
)

const (
	maxRecipientsPerField      = 50
	maxSubjectRunes            = 255
	maxReferencesCount         = 20
	MaxAttachmentsPerMessage   = 10
	MaxTotalAttachmentBytes    = 25 << 20
	maxAttachmentFilenameBytes = 255
)

// ComposeAttachment describes one MIME attachment part included in a multipart/mixed message.
type ComposeAttachment struct {
	Filename string
	MIMEType string
	Data     []byte
}

// ComposeInput specifies the fields for composing a plain UTF-8 or multipart/mixed RFC 5322 email or draft.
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
	Attachments   []ComposeAttachment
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

// NormalizeAttachmentMIME parses raw media type and falls back to application/octet-stream when
// empty, malformed, or multipart/*.
func NormalizeAttachmentMIME(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "application/octet-stream"
	}
	mt, _, err := mime.ParseMediaType(trimmed)
	if err != nil || mt == "" {
		return "application/octet-stream"
	}
	mt = strings.ToLower(strings.TrimSpace(mt))
	if strings.HasPrefix(mt, "multipart/") {
		return "application/octet-stream"
	}
	return mt
}

// SanitizeAttachmentFilename produces a safe attachment filename (<=255 UTF-8 bytes) free of path
// traversal segments, quotes, control/bidi characters, and leading dots. If requested (rename_to)
// is empty, sourceFilename is sanitized or synthesized as attachment-<part_id><ext>.
func SanitizeAttachmentFilename(requested, sourceFilename, partID, mimeType string) (string, error) {
	explicit := strings.TrimSpace(requested) != ""
	raw := sourceFilename
	if explicit {
		raw = requested
	}
	if !explicit && strings.TrimSpace(raw) == "" {
		return synthesizeAttachmentFilename(partID, mimeType), nil
	}

	cleaned := strings.NewReplacer("\r", "", "\n", "", "\t", " ", "\x00", "", `"`, "", `'`, "").Replace(raw)
	cleaned = mailtext.SanitizeText(cleaned)

	parts := strings.FieldsFunc(cleaned, func(r rune) bool { return r == '/' || r == '\\' })
	var kept []string
	for _, seg := range parts {
		seg = strings.TrimSpace(seg)
		if seg == "" || seg == "." || seg == ".." {
			continue
		}
		kept = append(kept, seg)
	}
	joined := strings.Join(kept, "_")
	for strings.Contains(joined, "..") {
		joined = strings.ReplaceAll(joined, "..", "")
	}
	joined = strings.TrimLeft(strings.TrimSpace(joined), ".")
	joined = strings.TrimSpace(joined)

	if joined == "" {
		if explicit {
			return "", fmt.Errorf("%w: rename_to must yield a valid filename", tools.ErrValidation)
		}
		return synthesizeAttachmentFilename(partID, mimeType), nil
	}
	if len(joined) > maxAttachmentFilenameBytes {
		if explicit {
			return "", fmt.Errorf("%w: rename_to must be at most %d UTF-8 bytes", tools.ErrValidation, maxAttachmentFilenameBytes)
		}
		joined = mailtext.TruncateUTF8Bytes(joined, maxAttachmentFilenameBytes)
	}
	return joined, nil
}

func synthesizeAttachmentFilename(partID, mimeType string) string {
	label := strings.Map(func(r rune) rune {
		if (r >= '0' && r <= '9') || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || r == '.' || r == '-' || r == '_' {
			return r
		}
		return '_'
	}, strings.TrimSpace(partID))
	label = strings.Trim(label, "._")
	if label == "" {
		label = "part"
	}
	return "attachment-" + label + extensionForMIME(NormalizeAttachmentMIME(mimeType))
}

func extensionForMIME(mimeType string) string {
	switch mimeType {
	case "application/pdf":
		return ".pdf"
	case "text/plain":
		return ".txt"
	case "text/html":
		return ".html"
	case "text/csv":
		return ".csv"
	case "application/json":
		return ".json"
	case "text/calendar", "application/ics":
		return ".ics"
	case "message/rfc822":
		return ".eml"
	case "application/zip":
		return ".zip"
	case "application/vnd.openxmlformats-officedocument.wordprocessingml.document":
		return ".docx"
	case "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet":
		return ".xlsx"
	case "application/vnd.openxmlformats-officedocument.presentationml.presentation":
		return ".pptx"
	case "application/vnd.oasis.opendocument.text":
		return ".odt"
	}
	if exts, err := mime.ExtensionsByType(mimeType); err == nil && len(exts) > 0 && len(exts[0]) <= 16 {
		return exts[0]
	}
	return ".bin"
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

// ComposeMessage validates input and encodes an RFC 5322 message (single-part text/plain when 0
// attachments are supplied, or pre-sized multipart/mixed otherwise), returning raw wire bytes,
// generated Message-ID (with angle brackets), and flat SMTP RCPT TO addresses.
func ComposeMessage(in ComposeInput) (raw []byte, msgID string, recipients []string, err error) {
	v, err := ValidateComposeInput(in)
	if err != nil {
		return nil, "", nil, err
	}
	if len(in.Attachments) > MaxAttachmentsPerMessage {
		return nil, "", nil, fmt.Errorf("%w: at most %d attachments allowed", tools.ErrValidation, MaxAttachmentsPerMessage)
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

	if len(in.Attachments) == 0 {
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

	type preparedAtt struct {
		filename string
		mimeType string
		data     []byte
	}
	prepared := make([]preparedAtt, len(in.Attachments))
	var totalBytes int64
	estimatedBytes := 2048 + len(v.Body)
	for i, att := range in.Attachments {
		totalBytes += int64(len(att.Data))
		if totalBytes > MaxTotalAttachmentBytes {
			return nil, "", nil, fmt.Errorf("%w: cumulative decoded attachment bytes exceed %d", ErrAttachmentTooLarge, MaxTotalAttachmentBytes)
		}
		normMIME := NormalizeAttachmentMIME(att.MIMEType)
		var filename string
		if strings.TrimSpace(att.Filename) != "" {
			filename, err = SanitizeAttachmentFilename(att.Filename, "", strconv.Itoa(i+1), normMIME)
		} else {
			filename, err = SanitizeAttachmentFilename("", "", strconv.Itoa(i+1), normMIME)
		}
		if err != nil {
			return nil, "", nil, err
		}
		if normMIME == "message/rfc822" {
			estimatedBytes += 512 + len(att.Data)
		} else {
			estimatedBytes += 512 + len(att.Data)*4/3 + (len(att.Data)/57)*2
		}
		prepared[i] = preparedAtt{
			filename: filename,
			mimeType: normMIME,
			data:     att.Data,
		}
	}

	var buf bytes.Buffer
	buf.Grow(estimatedBytes)
	mw, err := gomail.CreateWriter(&buf, hdr)
	if err != nil {
		return nil, "", nil, fmt.Errorf("create multipart writer: %w", err)
	}

	var ih gomail.InlineHeader
	ih.SetContentType("text/plain", map[string]string{"charset": "utf-8"})
	bw, err := mw.CreateSingleInline(ih)
	if err != nil {
		_ = mw.Close()
		return nil, "", nil, fmt.Errorf("create text body part: %w", err)
	}
	if _, err := bw.Write([]byte(v.Body)); err != nil {
		_ = bw.Close()
		_ = mw.Close()
		return nil, "", nil, fmt.Errorf("write text body part: %w", err)
	}
	if err := bw.Close(); err != nil {
		_ = mw.Close()
		return nil, "", nil, fmt.Errorf("close text body part: %w", err)
	}

	for i := range prepared {
		pa := &prepared[i]
		var ah gomail.AttachmentHeader
		ah.SetContentType(pa.mimeType, nil)
		ah.SetFilename(pa.filename)
		if pa.mimeType == "message/rfc822" {
			ah.Set("Content-Transfer-Encoding", rfc822TransferEncoding(pa.data))
		}
		aw, err := mw.CreateAttachment(ah)
		if err != nil {
			_ = mw.Close()
			return nil, "", nil, fmt.Errorf("create attachment part %q: %w", pa.filename, err)
		}
		if _, err := aw.Write(pa.data); err != nil {
			_ = aw.Close()
			_ = mw.Close()
			return nil, "", nil, fmt.Errorf("write attachment part %q: %w", pa.filename, err)
		}
		if err := aw.Close(); err != nil {
			_ = mw.Close()
			return nil, "", nil, fmt.Errorf("close attachment part %q: %w", pa.filename, err)
		}
		pa.data = nil
	}
	if err := mw.Close(); err != nil {
		return nil, "", nil, fmt.Errorf("close multipart writer: %w", err)
	}
	return buf.Bytes(), "<" + bareID + ">", v.Recipients, nil
}

func rfc822TransferEncoding(data []byte) string {
	hasEightBit := false
	lineLen := 0
	for _, b := range data {
		if b == 0 {
			return "binary"
		}
		if b == '\n' || b == '\r' {
			lineLen = 0
			continue
		}
		lineLen++
		if lineLen > 998 {
			return "binary"
		}
		if b >= 0x80 {
			hasEightBit = true
		}
	}
	if hasEightBit {
		return "8bit"
	}
	return "7bit"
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
