package extract

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/epierre/nestor/internal/mailtext"
	"github.com/epierre/nestor/internal/obs"
	"github.com/epierre/nestor/internal/sandbox"
	"github.com/epierre/nestor/internal/store"
)

const defaultPDFHTTPTimeout = 25 * time.Second

// PDFClient delegates PDF text extraction to sandboxd's POST /extract-pdf endpoint.
type PDFClient struct {
	baseURL string
	caller  string
	http    *http.Client
}

// NewPDFClient returns a PDFClient talking to baseURL. If baseURL is empty, ExtractPDF returns
// pending so message sync continues without halting.
func NewPDFClient(baseURL string) *PDFClient {
	return &PDFClient{
		baseURL: strings.TrimRight(strings.TrimSpace(baseURL), "/"),
		caller:  "mail-indexer",
		http:    &http.Client{Timeout: defaultPDFHTTPTimeout},
	}
}

// WithCaller returns a copy of c tagged with caller for sandboxd X-Caller telemetry.
func (c *PDFClient) WithCaller(caller string) *PDFClient {
	if c == nil {
		return nil
	}
	cp := *c
	if trimmed := strings.TrimSpace(caller); trimmed != "" {
		cp.caller = trimmed
	}
	return &cp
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
	if reqID := obs.RequestIDFrom(ctx); reqID != "" {
		req.Header.Set("X-Request-Id", reqID)
	}
	caller := c.caller
	if caller == "" {
		caller = "mail-indexer"
	}
	req.Header.Set("X-Caller", caller)

	resp, err := c.http.Do(req)
	if err != nil {
		slog.WarnContext(ctx, "sandboxd pdf extract request failed",
			"caller", caller, "input_bytes", len(pdfBytes), "error", err)
		return PDFExtractResult{Status: store.AttachmentStatusPending}
	}
	defer resp.Body.Close()

	switch {
	case resp.StatusCode == http.StatusRequestEntityTooLarge:
		slog.WarnContext(ctx, "sandboxd pdf extract rejected oversize",
			"caller", caller, "input_bytes", len(pdfBytes), "status", resp.StatusCode)
		return PDFExtractResult{Status: store.AttachmentStatusTooLarge}
	case resp.StatusCode >= 500:
		slog.WarnContext(ctx, "sandboxd pdf extract unavailable",
			"caller", caller, "input_bytes", len(pdfBytes), "status", resp.StatusCode)
		return PDFExtractResult{Status: store.AttachmentStatusPending}
	case resp.StatusCode >= 400:
		slog.WarnContext(ctx, "sandboxd pdf extract client error",
			"caller", caller, "input_bytes", len(pdfBytes), "status", resp.StatusCode)
		return PDFExtractResult{Status: store.AttachmentStatusFailed}
	}

	var out sandbox.PDFResult
	if err := json.NewDecoder(io.LimitReader(resp.Body, MaxExtractedTextBytes*2)).Decode(&out); err != nil {
		slog.WarnContext(ctx, "sandboxd pdf extract invalid response",
			"caller", caller, "input_bytes", len(pdfBytes), "error", err)
		return PDFExtractResult{Status: store.AttachmentStatusFailed}
	}
	if out.TimedOut || out.ExitCode != 0 {
		slog.WarnContext(ctx, "sandboxd pdf extract container failed",
			"caller", caller, "input_bytes", len(pdfBytes),
			"exit_code", out.ExitCode, "timed_out", out.TimedOut,
			"oom_killed", !out.TimedOut && out.ExitCode == 137)
		return PDFExtractResult{Status: store.AttachmentStatusFailed}
	}
	cleaned := strings.TrimSpace(mailtext.SanitizeText(strings.ToValidUTF8(out.Text, "\uFFFD")))
	if cleaned == "" {
		return PDFExtractResult{Status: store.AttachmentStatusEmpty}
	}
	return PDFExtractResult{
		Status:    store.AttachmentStatusOK,
		Text:      TruncateUTF8(cleaned, MaxExtractedTextBytes),
		Truncated: out.Truncated || len(cleaned) > MaxExtractedTextBytes,
	}
}
