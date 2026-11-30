package extract

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/epierre/nestor/internal/mail"
	"github.com/epierre/nestor/internal/sandbox"
	"github.com/epierre/nestor/internal/store"
)

const defaultPDFHTTPTimeout = 25 * time.Second

// PDFClient delegates PDF text extraction to sandboxd's POST /extract-pdf endpoint.
type PDFClient struct {
	baseURL string
	http    *http.Client
}

// NewPDFClient returns a PDFClient talking to baseURL. If baseURL is empty, ExtractPDF returns
// pending so message sync continues without halting.
func NewPDFClient(baseURL string) *PDFClient {
	return &PDFClient{
		baseURL: strings.TrimRight(strings.TrimSpace(baseURL), "/"),
		http:    &http.Client{Timeout: defaultPDFHTTPTimeout},
	}
}

// ExtractPDF implements PDFExtractor.
func (c *PDFClient) ExtractPDF(ctx context.Context, pdfBytes []byte) PDFExtractResult {
	if int64(len(pdfBytes)) > MaxAttachmentBytes {
		return PDFExtractResult{Status: store.AttachmentStatusTooLarge}
	}
	if c == nil || c.baseURL == "" {
		return PDFExtractResult{Status: store.AttachmentStatusPending}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/extract-pdf", bytes.NewReader(pdfBytes))
	if err != nil {
		return PDFExtractResult{Status: store.AttachmentStatusPending}
	}
	req.Header.Set("Content-Type", "application/pdf")

	resp, err := c.http.Do(req)
	if err != nil {
		return PDFExtractResult{Status: store.AttachmentStatusPending}
	}
	defer resp.Body.Close()

	switch {
	case resp.StatusCode == http.StatusRequestEntityTooLarge:
		return PDFExtractResult{Status: store.AttachmentStatusTooLarge}
	case resp.StatusCode >= 500:
		return PDFExtractResult{Status: store.AttachmentStatusPending}
	case resp.StatusCode >= 400:
		return PDFExtractResult{Status: store.AttachmentStatusFailed}
	}

	var out sandbox.PDFResult
	if err := json.NewDecoder(io.LimitReader(resp.Body, MaxExtractedTextBytes*2)).Decode(&out); err != nil {
		return PDFExtractResult{Status: store.AttachmentStatusFailed}
	}
	if out.TimedOut || out.ExitCode != 0 {
		return PDFExtractResult{Status: store.AttachmentStatusFailed}
	}
	cleaned := strings.TrimSpace(mail.SanitizeText(strings.ToValidUTF8(out.Text, "\uFFFD")))
	if cleaned == "" {
		return PDFExtractResult{Status: store.AttachmentStatusEmpty}
	}
	return PDFExtractResult{
		Status: store.AttachmentStatusOK,
		Text:   TruncateUTF8(cleaned, MaxExtractedTextBytes),
	}
}
