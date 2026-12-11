package sandbox

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"strings"

	"github.com/epierre/nestor/internal/obs"
)

// maxRequestBytes caps a skill run request, arguments included.
const maxRequestBytes = 64 << 10

// Handler serves POST /run and POST /extract-pdf using r's engine for PDF extraction.
func Handler(r *Runner, log *slog.Logger) http.Handler {
	var pdf *PDFExtractor
	if r != nil && r.Engine != nil {
		pdf = &PDFExtractor{Engine: r.Engine, Log: log}
	}
	return NewHandler(r, pdf, log)
}

// NewHandler serves sandboxd's two fixed reviewed operations: POST /run for bundled skill scripts
// and POST /extract-pdf for isolated pdftotext extraction.
func NewHandler(r *Runner, pdf *PDFExtractor, log *slog.Logger) http.Handler {
	if log == nil {
		log = slog.Default()
	}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /run", func(w http.ResponseWriter, req *http.Request) {
		refused := func(msg string) {
			log.Warn("sandbox request refused", "reason", msg)
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": msg})
		}

		body := http.MaxBytesReader(w, req.Body, maxRequestBytes)
		dec := json.NewDecoder(body)
		dec.DisallowUnknownFields()
		var run Request
		if err := dec.Decode(&run); err != nil {
			var tooLarge *http.MaxBytesError
			if errors.As(err, &tooLarge) {
				refused("request too large")
				return
			}
			refused("invalid request: " + err.Error())
			return
		}
		if _, err := dec.Token(); !errors.Is(err, io.EOF) {
			refused("body must be a single JSON object")
			return
		}
		if run.Skill == "" || run.Script == "" {
			refused("skill and script are required")
			return
		}

		res, err := r.Run(req.Context(), run)
		switch {
		case errors.Is(err, ErrRefused):
			refused(err.Error())
		case err != nil:
			log.Error("sandbox run failed", "skill", run.Skill, "script", run.Script, "error", err)
			writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		default:
			writeJSON(w, http.StatusOK, res)
		}
	})

	mux.HandleFunc("POST /extract-pdf", func(w http.ResponseWriter, req *http.Request) {
		reqID := sanitizeHeaderToken(req.Header.Get("X-Request-Id"), 128)
		if reqID == "" {
			reqID = obs.NewRequestID()
		}
		ctx := obs.WithRequestID(req.Context(), reqID)
		caller := sanitizeHeaderToken(req.Header.Get("X-Caller"), 64)
		if caller == "" {
			caller = "unknown"
		}

		refused := func(status int, msg string) {
			log.WarnContext(ctx, "pdf extract request refused", "caller", caller, "reason", msg)
			writeJSON(w, status, map[string]string{"error": msg})
		}
		if pdf == nil {
			writeJSON(w, http.StatusBadGateway, map[string]string{"error": "pdf extractor not configured"})
			return
		}
		mt, _, err := mime.ParseMediaType(req.Header.Get("Content-Type"))
		if err != nil || mt != "application/pdf" {
			refused(http.StatusBadRequest, "Content-Type must be application/pdf")
			return
		}
		if req.ContentLength > MaxPDFBytes {
			refused(http.StatusRequestEntityTooLarge, "pdf exceeds max size")
			return
		}

		body := http.MaxBytesReader(w, req.Body, MaxPDFBytes)
		res, err := pdf.ExtractStream(ctx, body, caller)
		var tooLarge *http.MaxBytesError
		switch {
		case errors.Is(err, ErrPDFTooLarge) || errors.As(err, &tooLarge):
			refused(http.StatusRequestEntityTooLarge, "pdf exceeds max size")
		case errors.Is(err, ErrRefused):
			refused(http.StatusBadRequest, err.Error())
		case errors.Is(err, errPDFBodyRead):
			refused(http.StatusBadRequest, err.Error())
		case errors.Is(err, context.Canceled) && req.Context().Err() != nil:
			refused(http.StatusRequestTimeout, "request canceled")
		case err != nil:
			log.ErrorContext(ctx, "pdf extraction failed", "caller", caller, "error", err)
			writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		default:
			writeJSON(w, http.StatusOK, res)
		}
	})
	return mux
}

func sanitizeHeaderToken(raw string, maxLen int) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || maxLen <= 0 {
		return ""
	}
	var b strings.Builder
	b.Grow(min(len(trimmed), maxLen))
	for i := 0; i < len(trimmed) && b.Len() < maxLen; i++ {
		c := trimmed[i]
		if c > 0x20 && c < 0x7f {
			b.WriteByte(c)
		}
	}
	return b.String()
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}
