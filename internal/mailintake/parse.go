package mailintake

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"

	"github.com/epierre/nestor/internal/mail"
	"github.com/epierre/nestor/internal/store"
)

const maxThreadKeyBytes = 512

var forwardMarkers = []string{
	"---------- forwarded message ---------",
	"-------- original message --------",
	"begin forwarded message:",
	"--- original message ---",
	"message transféré",
	"message transfere",
	"weitergeleitete nachricht",
}

// NormalizeThreadKey derives a deterministic, bounded thread key from root References[0],
// In-Reply-To, Message-ID, or uid:<uidvalidity>:<uid>.
func NormalizeThreadKey(references []string, inReplyTo, messageID string, uidValidity, uid uint32) string {
	var raw string
	for _, r := range references {
		if trimmed := strings.TrimSpace(r); trimmed != "" {
			raw = trimmed
			break
		}
	}
	if raw == "" {
		raw = strings.TrimSpace(inReplyTo)
	}
	if raw == "" {
		raw = strings.TrimSpace(messageID)
	}
	if raw == "" {
		return fmt.Sprintf("uid:%d:%d", uidValidity, uid)
	}
	if len(raw) <= maxThreadKeyBytes {
		return raw
	}
	sum := sha256.Sum256([]byte(raw))
	return "sha256:" + hex.EncodeToString(sum[:])
}

// SplitForwardedContent separates the owner's top instruction text from any forwarded email block
// or leading '>' quoted reply block.
func SplitForwardedContent(sanitizedBody string) (ownerText, forwardedBlock string) {
	norm := strings.ReplaceAll(sanitizedBody, "\r\n", "\n")
	norm = strings.ReplaceAll(norm, "\r", "\n")
	lines := strings.Split(norm, "\n")

	splitIdx := -1
	for i, line := range lines {
		lower := strings.ToLower(strings.TrimSpace(line))
		if lower == "" {
			continue
		}
		if strings.HasPrefix(lower, ">") {
			splitIdx = i
			break
		}
		matched := false
		for _, marker := range forwardMarkers {
			if strings.Contains(lower, marker) {
				matched = true
				break
			}
		}
		if matched {
			splitIdx = i
			break
		}
	}
	if splitIdx < 0 {
		return strings.TrimSpace(norm), ""
	}
	owner := strings.TrimSpace(strings.Join(lines[:splitIdx], "\n"))
	fwd := strings.TrimSpace(strings.Join(lines[splitIdx:], "\n"))
	return owner, fwd
}

// FormatMixedTrustTurn builds the RoleUser owner instruction and optional [data]-intended RoleTool
// payload from an indexed email and its extracted attachments.
func FormatMixedTrustTurn(detail store.IndexedEmailDetail) (ownerText, dataPayload string) {
	ownerText, fwd := SplitForwardedContent(mail.SanitizeText(detail.BodyText))
	if ownerText == "" {
		if fwd != "" || len(detail.Attachments) > 0 {
			ownerText = "[Owner forwarded an email without additional commentary. Inspect the untrusted email data below.]"
		} else {
			ownerText = "[Owner sent an empty email.]"
		}
	}

	if fwd == "" && len(detail.Attachments) == 0 {
		return ownerText, ""
	}

	var b strings.Builder
	if detail.Account != "" || detail.Folder != "" || detail.UIDValidity != 0 || detail.UID != 0 {
		fmt.Fprintf(&b, "[source: account=%s folder=%s uidvalidity=%d uid=%d]",
			mail.SanitizeText(detail.Account),
			mail.SanitizeText(detail.Folder),
			detail.UIDValidity,
			detail.UID,
		)
	}
	if fwd != "" {
		if b.Len() > 0 {
			b.WriteByte('\n')
		}
		b.WriteString("Forwarded/quoted email payload:\n")
		b.WriteString(fwd)
	}
	for _, att := range detail.Attachments {
		if b.Len() > 0 {
			b.WriteString("\n\n")
		}
		fmt.Fprintf(&b, "Attachment: %s (%s, %d bytes, part_id=%s, status=%s)",
			mail.SanitizeText(att.Filename),
			mail.SanitizeText(att.MIMEType),
			att.SizeBytes,
			mail.SanitizeText(att.PartID),
			mail.SanitizeText(att.ExtractionStatus),
		)
		if att.TextTruncated {
			b.WriteString(" [extracted text truncated at 256 KiB; use mail_read_attachment to inspect]")
		}
		if text := strings.TrimSpace(mail.SanitizeText(att.ExtractedText)); text != "" {
			b.WriteByte('\n')
			b.WriteString(text)
		}
	}
	if b.Len() == 0 {
		return ownerText, ""
	}
	payload, _ := mail.TruncateOutput(b.String(), mail.MaxOutputBytes)
	return ownerText, payload
}
