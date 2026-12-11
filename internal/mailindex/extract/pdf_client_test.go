package extract

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/epierre/nestor/internal/obs"
	"github.com/epierre/nestor/internal/sandbox"
	"github.com/epierre/nestor/internal/store"
)

func TestPDFClientFailureModes(t *testing.T) {
	ctx := context.Background()
	samplePDF := []byte("%PDF-1.4\n...")

	t.Run("empty baseURL returns pending", func(t *testing.T) {
		c := NewPDFClient("")
		res := c.ExtractPDF(ctx, samplePDF)
		if res.Status != store.AttachmentStatusPending {
			t.Errorf("Status = %q, want pending", res.Status)
		}
	})

	t.Run("unreachable sandboxd returns pending", func(t *testing.T) {
		c := NewPDFClient("http://127.0.0.1:1")
		res := c.ExtractPDF(ctx, samplePDF)
		if res.Status != store.AttachmentStatusPending {
			t.Errorf("Status = %q, want pending", res.Status)
		}
	})

	t.Run("502 returns pending, 413 returns too_large, 400 returns failed", func(t *testing.T) {
		for _, tc := range []struct {
			code int
			want string
		}{
			{http.StatusBadGateway, store.AttachmentStatusPending},
			{http.StatusRequestEntityTooLarge, store.AttachmentStatusTooLarge},
			{http.StatusBadRequest, store.AttachmentStatusFailed},
		} {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.code)
			}))
			res := NewPDFClient(srv.URL).ExtractPDF(ctx, samplePDF)
			srv.Close()
			if res.Status != tc.want {
				t.Errorf("HTTP %d -> %q, want %q", tc.code, res.Status, tc.want)
			}
		}
	})

	t.Run("timeout or nonzero exit returns failed", func(t *testing.T) {
		for _, payload := range []sandbox.PDFResult{
			{TimedOut: true, ExitCode: -1},
			{ExitCode: 1, Text: "partial"},
		} {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_ = json.NewEncoder(w).Encode(payload)
			}))
			res := NewPDFClient(srv.URL).ExtractPDF(ctx, samplePDF)
			srv.Close()
			if res.Status != store.AttachmentStatusFailed {
				t.Errorf("%+v -> %q, want failed", payload, res.Status)
			}
		}
	})

	t.Run("empty stdout returns empty, text returns ok sanitized and capped", func(t *testing.T) {
		srvEmpty := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_ = json.NewEncoder(w).Encode(sandbox.PDFResult{ExitCode: 0, Text: "  \n\t "})
		}))
		resEmpty := NewPDFClient(srvEmpty.URL).ExtractPDF(ctx, samplePDF)
		srvEmpty.Close()
		if resEmpty.Status != store.AttachmentStatusEmpty {
			t.Errorf("empty text -> %q, want empty", resEmpty.Status)
		}

		srvOK := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/extract-pdf" || r.Header.Get("Content-Type") != "application/pdf" {
				t.Errorf("unexpected request %s %s", r.URL.Path, r.Header.Get("Content-Type"))
			}
			if r.Header.Get("X-Request-Id") != "req-pdf-client" || r.Header.Get("X-Caller") != "nestor" {
				t.Errorf("correlation headers = (X-Request-Id=%q, X-Caller=%q)", r.Header.Get("X-Request-Id"), r.Header.Get("X-Caller"))
			}
			_ = json.NewEncoder(w).Encode(sandbox.PDFResult{
				ExitCode:  0,
				Truncated: true,
				Text:      "Facture\x07\u202e " + strings.Repeat("a", MaxExtractedTextBytes+100),
			})
		}))
		reqCtx := obs.WithRequestID(ctx, "req-pdf-client")
		resOK := NewPDFClient(srvOK.URL).WithCaller("nestor").ExtractPDF(reqCtx, samplePDF)
		srvOK.Close()
		if resOK.Status != store.AttachmentStatusOK || !resOK.Truncated {
			t.Fatalf("ok -> (%q, truncated=%v), want (ok, true)", resOK.Status, resOK.Truncated)
		}
		if len(resOK.Text) != MaxExtractedTextBytes || strings.ContainsRune(resOK.Text, '\u202e') {
			t.Errorf("len=%d, contains bidi=%v", len(resOK.Text), strings.ContainsRune(resOK.Text, '\u202e'))
		}
	})
}
