package sandbox

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/epierre/nestor/internal/obs"
	"github.com/epierre/nestor/internal/skills"
)

func post(t *testing.T, h http.Handler, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, path, strings.NewReader(body)))
	return rec
}

func TestHandler(t *testing.T) {
	tests := []struct {
		name     string
		path     string
		body     string
		wantCode int
		wantBody string
		wantRun  bool
	}{
		{"runs a bundled script", "/run", `{"skill":"probe","script":"scripts/hello.py","args":{"x":1}}`, 200, `"output":"hello\n"`, true},
		{"arbitrary image refused", "/run", `{"skill":"probe","script":"scripts/hello.py","image":"alpine"}`, 400, "unknown field", false},
		{"arbitrary command refused", "/run", `{"skill":"probe","script":"scripts/hello.py","cmd":["sh","-c","id"]}`, 400, "unknown field", false},
		{"limits from request refused", "/run", `{"skill":"probe","script":"scripts/hello.py","timeout":"1h"}`, 400, "unknown field", false},
		{"unbundled command refused", "/run", `{"skill":"probe","script":"/bin/sh"}`, 400, "not a bundled script", false},
		{"missing script refused", "/run", `{"skill":"probe"}`, 400, "skill and script are required", false},
		{"trailing data refused", "/run", `{"skill":"probe","script":"scripts/hello.py"}{}`, 400, "single JSON object", false},
		{"oversized body refused", "/run", `{"skill":"probe","script":"scripts/hello.py","args":{"x":"` + strings.Repeat("a", 70*1024) + `"}}`, 400, "too large", false},
		{"other path not found", "/containers/create", `{}`, 404, "", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r, eng, _ := newFixture(t, skills.ScriptLimits{})
			var logs bytes.Buffer
			h := Handler(r, slog.New(slog.NewTextHandler(&logs, nil)))
			rec := post(t, h, tt.path, tt.body)
			if rec.Code != tt.wantCode || !strings.Contains(rec.Body.String(), tt.wantBody) {
				t.Fatalf("POST %s = %d %s, want %d containing %q", tt.path, rec.Code, rec.Body.String(), tt.wantCode, tt.wantBody)
			}
			if ran := len(eng.specs) > 0; ran != tt.wantRun {
				t.Fatalf("container created = %v, want %v", ran, tt.wantRun)
			}
			if tt.wantCode == 400 && !strings.Contains(logs.String(), "sandbox request refused") {
				t.Errorf("refusal not logged:\n%s", logs.String())
			}
		})
	}
}

func TestHandlerRunFailure(t *testing.T) {
	r, eng, _ := newFixture(t, skills.ScriptLimits{})
	eng.createErr = errInjected
	rec := post(t, Handler(r, slog.Default()), "/run", `{"skill":"probe","script":"scripts/hello.py"}`)
	var body map[string]string
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if rec.Code != http.StatusBadGateway || !strings.Contains(body["error"], "injected") {
		t.Fatalf("POST /run = %d %v, want 502 with the error", rec.Code, body)
	}
}

func TestSandboxdExtractPDFHandler(t *testing.T) {
	t.Run("extracts valid pdf without accepting image or command args", func(t *testing.T) {
		r, eng, _ := newFixture(t, skills.ScriptLimits{})
		eng.stdoutOut = []byte("Rechnung 2025\n")
		h := Handler(r, slog.Default())

		req := httptest.NewRequest(http.MethodPost, "/extract-pdf", strings.NewReader("%PDF-1.4\nbody"))
		req.Header.Set("Content-Type", "application/pdf")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("POST /extract-pdf = %d %s, want 200", rec.Code, rec.Body.String())
		}
		var res PDFResult
		if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil {
			t.Fatal(err)
		}
		if res.Text != "Rechnung 2025\n" || res.ExitCode != 0 {
			t.Errorf("unexpected PDFResult: %+v", res)
		}
		if len(eng.specs) != 1 || eng.specs[0].Image != PDFExtractorImage {
			t.Errorf("unexpected container specs: %+v", eng.specs)
		}
	})

	t.Run("rejects wrong content-type and empty body", func(t *testing.T) {
		r, eng, _ := newFixture(t, skills.ScriptLimits{})
		h := Handler(r, slog.Default())

		req := httptest.NewRequest(http.MethodPost, "/extract-pdf", strings.NewReader(`{"image":"alpine"}`))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("wrong content-type = %d, want 400", rec.Code)
		}

		reqEmpty := httptest.NewRequest(http.MethodPost, "/extract-pdf", strings.NewReader(""))
		reqEmpty.Header.Set("Content-Type", "application/pdf")
		recEmpty := httptest.NewRecorder()
		h.ServeHTTP(recEmpty, reqEmpty)
		if recEmpty.Code != http.StatusBadRequest {
			t.Errorf("empty body = %d, want 400", recEmpty.Code)
		}
		if len(eng.specs) != 0 {
			t.Errorf("expected no containers created, got %d", len(eng.specs))
		}
	})

	t.Run("rejects oversized body with 413 and propagates engine failure as 502", func(t *testing.T) {
		r, eng, _ := newFixture(t, skills.ScriptLimits{})
		h := Handler(r, slog.Default())

		oversized := bytes.NewReader(make([]byte, MaxPDFBytes+1))
		req := httptest.NewRequest(http.MethodPost, "/extract-pdf", oversized)
		req.Header.Set("Content-Type", "application/pdf")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusRequestEntityTooLarge {
			t.Errorf("oversized body = %d, want 413", rec.Code)
		}

		eng.createErr = errInjected
		reqFail := httptest.NewRequest(http.MethodPost, "/extract-pdf", strings.NewReader("%PDF-1.4\n"))
		reqFail.Header.Set("Content-Type", "application/pdf")
		recFail := httptest.NewRecorder()
		h.ServeHTTP(recFail, reqFail)
		if recFail.Code != http.StatusBadGateway {
			t.Errorf("engine failure = %d, want 502", recFail.Code)
		}
	})
}

type trackingReader struct {
	data   []byte
	offset int
	read   atomic.Bool
}

func (r *trackingReader) Read(p []byte) (int, error) {
	r.read.Store(true)
	if r.offset >= len(r.data) {
		return 0, io.EOF
	}
	n := copy(p, r.data[r.offset:])
	r.offset += n
	return n, nil
}

type chunkedZeroReader struct {
	remaining int64
}

func (r *chunkedZeroReader) Read(p []byte) (int, error) {
	if r.remaining <= 0 {
		return 0, io.EOF
	}
	n := len(p)
	if int64(n) > r.remaining {
		n = int(r.remaining)
	}
	for i := range n {
		p[i] = 'a'
	}
	r.remaining -= int64(n)
	return n, nil
}

func TestPDFHandlerStreamsAfterSlotAcquireAndRejectsOversize(t *testing.T) {
	t.Run("acquires PDFExtractor.slot before reading request body and respects cancellation", func(t *testing.T) {
		r, eng, _ := newFixture(t, skills.ScriptLimits{})
		eng.block = true
		pdf := &PDFExtractor{Engine: eng, Timeout: 5 * time.Second}
		h := NewHandler(r, pdf, slog.Default())

		// Hold slot busy with an in-flight extraction.
		holderDone := make(chan struct{})
		holderCtx, cancelHolder := context.WithCancel(context.Background())
		go func() {
			defer close(holderDone)
			_, _ = pdf.Extract(holderCtx, []byte("%PDF-1.4\nfirst"))
		}()

		deadline := time.Now().Add(2 * time.Second)
		for {
			eng.mu.Lock()
			started := len(eng.started)
			eng.mu.Unlock()
			if started == 1 {
				break
			}
			if time.Now().After(deadline) {
				cancelHolder()
				t.Fatal("first PDF extraction did not start in time")
			}
			time.Sleep(2 * time.Millisecond)
		}

		// Canceled queued request never calls req.Body.Read and does not leak slot.
		canceledReader := &trackingReader{data: []byte("%PDF-1.4\ncanceled")}
		reqCtx, cancelReq := context.WithCancel(context.Background())
		reqCanceled := httptest.NewRequest(http.MethodPost, "/extract-pdf", canceledReader).WithContext(reqCtx)
		reqCanceled.Header.Set("Content-Type", "application/pdf")
		recCanceled := httptest.NewRecorder()
		doneCanceled := make(chan struct{})
		go func() {
			defer close(doneCanceled)
			h.ServeHTTP(recCanceled, reqCanceled)
		}()
		time.Sleep(15 * time.Millisecond)
		if canceledReader.read.Load() {
			t.Fatal("queued request read body before acquiring PDFExtractor.slot")
		}
		cancelReq()
		<-doneCanceled
		if canceledReader.read.Load() {
			t.Fatal("canceled queued request read body after cancellation")
		}

		// Queued valid request waits on slot before reading body, then proceeds after slot release.
		secondReader := &trackingReader{data: []byte("%PDF-1.4\nsecond")}
		reqSecond := httptest.NewRequest(http.MethodPost, "/extract-pdf", secondReader)
		reqSecond.Header.Set("Content-Type", "application/pdf")
		recSecond := httptest.NewRecorder()
		doneSecond := make(chan struct{})
		go func() {
			defer close(doneSecond)
			h.ServeHTTP(recSecond, reqSecond)
		}()
		time.Sleep(15 * time.Millisecond)
		if secondReader.read.Load() {
			t.Fatal("second request read body while slot was held")
		}

		eng.mu.Lock()
		eng.block = false
		eng.stdoutOut = []byte("ok\n")
		eng.mu.Unlock()
		cancelHolder()
		<-holderDone
		<-doneSecond

		if !secondReader.read.Load() {
			t.Error("second request never read body after slot release")
		}
		if recSecond.Code != http.StatusOK {
			t.Errorf("second request status = %d %s, want 200", recSecond.Code, recSecond.Body.String())
		}
	})

	t.Run("chunked oversize stream rejects with 413 and removes container", func(t *testing.T) {
		r, eng, _ := newFixture(t, skills.ScriptLimits{})
		h := Handler(r, slog.Default())

		req := httptest.NewRequest(http.MethodPost, "/extract-pdf", &chunkedZeroReader{remaining: MaxPDFBytes + 1})
		req.ContentLength = -1
		req.Header.Set("Content-Type", "application/pdf")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)

		if rec.Code != http.StatusRequestEntityTooLarge {
			t.Fatalf("chunked oversize status = %d %s, want 413", rec.Code, rec.Body.String())
		}
		if len(eng.removed) != len(eng.specs) {
			t.Errorf("removed %v != created specs %d", eng.removed, len(eng.specs))
		}
	})

	t.Run("empty stream returns 400 with zero containers created", func(t *testing.T) {
		r, eng, _ := newFixture(t, skills.ScriptLimits{})
		h := Handler(r, slog.Default())

		req := httptest.NewRequest(http.MethodPost, "/extract-pdf", &chunkedZeroReader{remaining: 0})
		req.ContentLength = -1
		req.Header.Set("Content-Type", "application/pdf")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)

		if rec.Code != http.StatusBadRequest {
			t.Fatalf("empty chunked status = %d %s, want 400", rec.Code, rec.Body.String())
		}
		if len(eng.specs) != 0 {
			t.Errorf("created %d containers on empty body, want 0", len(eng.specs))
		}
	})
}

func TestPDFHandlerLogsRequestIDAndOOMExit137(t *testing.T) {
	r, eng, _ := newFixture(t, skills.ScriptLimits{})
	eng.exitCode = 137
	eng.stdoutOut = []byte("CONFIDENTIAL-STDOUT-TEXT")
	var logs bytes.Buffer
	logger := slog.New(obs.NewHandler(slog.NewJSONHandler(&logs, nil)))
	h := Handler(r, logger)

	payloadSecret := "%PDF-1.4\nCONFIDENTIAL-PDF-PAYLOAD\n"
	req := httptest.NewRequest(http.MethodPost, "/extract-pdf", strings.NewReader(payloadSecret))
	req.Header.Set("Content-Type", "application/pdf")
	req.Header.Set("X-Request-Id", "req-pdf-137")
	req.Header.Set("X-Caller", "nestor")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("POST /extract-pdf = %d %s, want 200 with exit_code=137", rec.Code, rec.Body.String())
	}

	rawLogs := logs.String()
	if strings.Contains(rawLogs, "CONFIDENTIAL") {
		t.Fatalf("logs leaked payload or extracted text:\n%s", rawLogs)
	}
	var entry map[string]any
	if err := json.Unmarshal(bytes.TrimSpace(logs.Bytes()), &entry); err != nil {
		t.Fatalf("decode log JSON %q: %v", rawLogs, err)
	}
	if entry["request_id"] != "req-pdf-137" || entry["caller"] != "nestor" {
		t.Errorf("log correlation = %v", entry)
	}
	if entry["exit_code"] != float64(137) || entry["oom_killed"] != true {
		t.Errorf("log oom fields = %v", entry)
	}
	if _, ok := entry["queue_wait_ms"]; !ok {
		t.Errorf("log missing queue_wait_ms: %v", entry)
	}
	if entry["input_bytes"] != float64(len(payloadSecret)) {
		t.Errorf("log input_bytes = %v, want %d", entry["input_bytes"], len(payloadSecret))
	}
}
