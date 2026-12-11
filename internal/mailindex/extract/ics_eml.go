package extract

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"mime"
	"strings"

	_ "github.com/emersion/go-message/charset"
	gomail "github.com/emersion/go-message/mail"
	"github.com/epierre/nestor/internal/mailtext"
	"github.com/epierre/nestor/internal/store"
)

var icsUnescaper = strings.NewReplacer(
	`\n`, "\n",
	`\N`, "\n",
	`\,`, ",",
	`\;`, ";",
	`\\`, `\`,
)

func extractICS(raw string) string {
	normalized := strings.ReplaceAll(raw, "\r\n", "\n")
	normalized = strings.ReplaceAll(normalized, "\r", "\n")
	// Unfold RFC 5545 continuation lines starting with space or horizontal tab.
	normalized = strings.ReplaceAll(normalized, "\n ", "")
	normalized = strings.ReplaceAll(normalized, "\n\t", "")

	var lines []string
	for _, line := range strings.Split(normalized, "\n") {
		colon := strings.IndexByte(line, ':')
		if colon <= 0 {
			continue
		}
		propPart := line[:colon]
		val := strings.TrimSpace(icsUnescaper.Replace(line[colon+1:]))
		if val == "" {
			continue
		}
		propName := strings.ToUpper(propPart)
		if semi := strings.IndexByte(propName, ';'); semi >= 0 {
			propName = propName[:semi]
		}
		switch propName {
		case "SUMMARY", "DESCRIPTION", "LOCATION", "ORGANIZER", "ATTENDEE", "DTSTART", "DTEND":
			val = strings.TrimPrefix(val, "mailto:")
			val = strings.TrimPrefix(val, "MAILTO:")
			lines = append(lines, propName+": "+val)
		}
	}
	return strings.Join(lines, "\n")
}

func extractEML(ctx context.Context, raw []byte, pdf PDFExtractor, depth int) (string, error) {
	mr, err := gomail.CreateReader(bytes.NewReader(raw))
	if err != nil {
		return "", err
	}
	defer mr.Close()

	var b strings.Builder
	if subj, err := mr.Header.Subject(); err == nil && strings.TrimSpace(subj) != "" {
		fmt.Fprintf(&b, "Subject: %s\n", mailtext.SanitizeText(subj))
	}
	if from, err := mr.Header.AddressList("From"); err == nil && len(from) > 0 {
		fmt.Fprintf(&b, "From: %s\n", formatAddrList(from))
	}
	if to, err := mr.Header.AddressList("To"); err == nil && len(to) > 0 {
		fmt.Fprintf(&b, "To: %s\n", formatAddrList(to))
	}

	var plainText, htmlText string
	var nestedTexts []string
	for {
		p, err := mr.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			break
		}
		switch h := p.Header.(type) {
		case *gomail.InlineHeader:
			ct, _, _ := mime.ParseMediaType(h.Get("Content-Type"))
			partBytes, readErr := io.ReadAll(io.LimitReader(p.Body, MaxAttachmentBytes+1))
			if readErr != nil || int64(len(partBytes)) > MaxAttachmentBytes {
				continue
			}
			switch strings.ToLower(ct) {
			case "", "text/plain":
				if plainText == "" {
					plainText = mailtext.SanitizeText(strings.ToValidUTF8(string(partBytes), "\uFFFD"))
				}
			case "text/html":
				if htmlText == "" {
					htmlText = mailtext.HTMLToText(strings.ToValidUTF8(string(partBytes), "\uFFFD"))
				}
			}
		case *gomail.AttachmentHeader:
			fname, _ := h.Filename()
			ct, _, _ := mime.ParseMediaType(h.Get("Content-Type"))
			partBytes, readErr := io.ReadAll(io.LimitReader(p.Body, MaxAttachmentBytes+1))
			if readErr != nil || int64(len(partBytes)) > MaxAttachmentBytes {
				continue
			}
			// Never run PDF sandbox recursively inside nested EML past MaxEMLDepth.
			var nestedPDF PDFExtractor
			if depth < MaxEMLDepth {
				nestedPDF = pdf
			}
			out := extractAtDepth(ctx, ct, fname, partBytes, nestedPDF, depth)
			if out.Status == store.AttachmentStatusOK && out.Text != "" {
				nestedTexts = append(nestedTexts, fmt.Sprintf("[Attachment %s]\n%s", mailtext.SanitizeText(fname), out.Text))
			}
		}
	}

	if plainText != "" {
		b.WriteString(plainText)
	} else if htmlText != "" {
		b.WriteString(htmlText)
	}
	for _, nt := range nestedTexts {
		b.WriteString("\n\n")
		b.WriteString(nt)
	}
	return b.String(), nil
}

func formatAddrList(addrs []*gomail.Address) string {
	parts := make([]string, 0, len(addrs))
	for _, a := range addrs {
		if a.Name != "" {
			parts = append(parts, fmt.Sprintf("%s <%s>", mailtext.SanitizeText(a.Name), mailtext.SanitizeText(a.Address)))
		} else {
			parts = append(parts, mailtext.SanitizeText(a.Address))
		}
	}
	return strings.Join(parts, ", ")
}
