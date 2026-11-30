package sandbox

import (
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"mime"
	"net/http"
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
		refused := func(status int, msg string) {
			log.Warn("pdf extract request refused", "reason", msg)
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

		body := http.MaxBytesReader(w, req.Body, MaxPDFBytes)
		pdfBytes, err := io.ReadAll(body)
		if err != nil {
			var tooLarge *http.MaxBytesError
			if errors.As(err, &tooLarge) {
				refused(http.StatusRequestEntityTooLarge, "pdf exceeds max size")
				return
			}
			refused(http.StatusBadRequest, "read pdf body: "+err.Error())
			return
		}
		if len(pdfBytes) == 0 {
			refused(http.StatusBadRequest, "empty pdf payload")
			return
		}

		res, err := pdf.Extract(req.Context(), pdfBytes)
		switch {
		case errors.Is(err, ErrRefused):
			refused(http.StatusBadRequest, err.Error())
		case err != nil:
			log.Error("pdf extraction failed", "error", err)
			writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		default:
			writeJSON(w, http.StatusOK, res)
		}
	})
	return mux
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}
