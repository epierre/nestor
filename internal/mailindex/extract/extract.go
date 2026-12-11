// Package extract implements safe text-only extraction for email attachments with strict
// size, zip-bomb, recursion-depth, and isolated PDF sandbox limits.
package extract

import (
	"bytes"
	"context"
	"path"
	"strings"

	"github.com/epierre/nestor/internal/mailtext"
	"github.com/epierre/nestor/internal/store"
)

const (
	MaxAttachmentBytes            = 25 << 20  // 25 MiB decoded raw attachment limit
	MaxEncodedAttachmentHintBytes = 38 << 20  // ~25 MiB base64 + RFC 2045 CRLFs wire hint
	MaxExtractedTextBytes         = 256 << 10 // 256 KiB stored text limit (below Postgres 1 MiB tsvector cap)
	MaxZipEntries                 = 2000
	MaxZipEntryBytes              = 8 << 20
	MaxZipTotalBytes              = 16 << 20
	MaxZipRatio                   = 100
	MaxEMLDepth                   = 2
)

// PDFExtractResult is the outcome of delegating a PDF payload to sandboxd.
type PDFExtractResult struct {
	Status    string // one of store.AttachmentStatus*
	Text      string
	Truncated bool
}

// PDFExtractor extracts plain text from PDF bytes inside an isolated sandbox.
type PDFExtractor interface {
	ExtractPDF(ctx context.Context, pdfBytes []byte) PDFExtractResult
}

// Outcome is the normalized result of extracting text from an attachment.
type Outcome struct {
	Status    string
	Text      string
	Truncated bool
}

// ShouldFetch reports whether an attachment of mimeType, filename, and sizeBytes (wire
// BODYSTRUCTURE estimate) should be downloaded from IMAP for text extraction, or skipped with a
// terminal extraction_status.
func ShouldFetch(mimeType, filename string, sizeBytes int64) (fetch bool, skipStatus string) {
	if sizeBytes > MaxEncodedAttachmentHintBytes {
		return false, store.AttachmentStatusTooLarge
	}
	kind := classifyType(mimeType, filename)
	if kind == kindUnsupported {
		return false, store.AttachmentStatusUnsupported
	}
	return true, ""
}

// Extract extracts sanitized, capped plain text from raw attachment bytes.
func Extract(ctx context.Context, mimeType, filename string, raw []byte, pdf PDFExtractor) Outcome {
	return extractAtDepth(ctx, mimeType, filename, raw, pdf, 0)
}

type attachmentKind int

const (
	kindUnsupported attachmentKind = iota
	kindPlainText
	kindHTML
	kindICS
	kindEML
	kindDOCX
	kindXLSX
	kindPPTX
	kindODT
	kindPDF
)

func classifyType(mimeType, filename string) attachmentKind {
	mime := strings.ToLower(strings.TrimSpace(mimeType))
	if idx := strings.IndexByte(mime, ';'); idx >= 0 {
		mime = strings.TrimSpace(mime[:idx])
	}
	ext := strings.ToLower(path.Ext(strings.TrimSpace(filename)))

	switch mime {
	case "text/plain", "text/csv", "application/json", "text/markdown":
		return kindPlainText
	case "text/html":
		return kindHTML
	case "text/calendar", "application/ics":
		return kindICS
	case "message/rfc822":
		return kindEML
	case "application/pdf":
		return kindPDF
	case "application/vnd.openxmlformats-officedocument.wordprocessingml.document":
		return kindDOCX
	case "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet":
		return kindXLSX
	case "application/vnd.openxmlformats-officedocument.presentationml.presentation":
		return kindPPTX
	case "application/vnd.oasis.opendocument.text":
		return kindODT
	}

	if strings.HasPrefix(mime, "image/") || strings.HasPrefix(mime, "audio/") || strings.HasPrefix(mime, "video/") {
		return kindUnsupported
	}

	switch ext {
	case ".txt", ".csv", ".log", ".md", ".json":
		return kindPlainText
	case ".html", ".htm":
		return kindHTML
	case ".ics":
		return kindICS
	case ".eml":
		return kindEML
	case ".docx":
		return kindDOCX
	case ".xlsx":
		return kindXLSX
	case ".pptx":
		return kindPPTX
	case ".odt":
		return kindODT
	case ".pdf":
		return kindPDF
	default:
		return kindUnsupported
	}
}

func extractAtDepth(ctx context.Context, mimeType, filename string, raw []byte, pdf PDFExtractor, depth int) Outcome {
	if int64(len(raw)) > MaxAttachmentBytes {
		return Outcome{Status: store.AttachmentStatusTooLarge}
	}
	kind := classifyType(mimeType, filename)
	switch kind {
	case kindUnsupported:
		return Outcome{Status: store.AttachmentStatusUnsupported}
	case kindPlainText:
		return finalizeText(mailtext.SanitizeText(strings.ToValidUTF8(string(raw), "\uFFFD")))
	case kindHTML:
		return finalizeText(mailtext.HTMLToText(strings.ToValidUTF8(string(raw), "\uFFFD")))
	case kindICS:
		return finalizeText(extractICS(strings.ToValidUTF8(string(raw), "\uFFFD")))
	case kindEML:
		if depth >= MaxEMLDepth {
			return Outcome{Status: store.AttachmentStatusUnsupported}
		}
		text, err := extractEML(ctx, raw, pdf, depth+1)
		if err != nil {
			return Outcome{Status: store.AttachmentStatusFailed}
		}
		return finalizeText(text)
	case kindDOCX, kindXLSX, kindPPTX, kindODT:
		text, status, archTrunc := extractOfficeArchive(kind, raw)
		if status != store.AttachmentStatusOK {
			return Outcome{Status: status}
		}
		out := finalizeText(text)
		out.Truncated = out.Truncated || archTrunc
		return out
	case kindPDF:
		if !bytes.HasPrefix(bytes.TrimLeft(raw, " \t\r\n"), []byte("%PDF-")) {
			return Outcome{Status: store.AttachmentStatusFailed}
		}
		if pdf == nil {
			return Outcome{Status: store.AttachmentStatusPending}
		}
		res := pdf.ExtractPDF(ctx, raw)
		if res.Status != store.AttachmentStatusOK {
			return Outcome{Status: res.Status}
		}
		out := finalizeText(mailtext.SanitizeText(strings.ToValidUTF8(res.Text, "\uFFFD")))
		out.Truncated = out.Truncated || res.Truncated
		return out
	default:
		return Outcome{Status: store.AttachmentStatusUnsupported}
	}
}

func finalizeText(text string) Outcome {
	cleaned := strings.TrimSpace(mailtext.SanitizeText(text))
	if cleaned == "" {
		return Outcome{Status: store.AttachmentStatusEmpty}
	}
	return Outcome{
		Status:    store.AttachmentStatusOK,
		Text:      TruncateUTF8(cleaned, MaxExtractedTextBytes),
		Truncated: len(cleaned) > MaxExtractedTextBytes,
	}
}

// TruncateUTF8 caps s at maxBytes on a valid UTF-8 rune boundary.
func TruncateUTF8(s string, maxBytes int) string {
	return mailtext.TruncateUTF8Bytes(s, maxBytes)
}
