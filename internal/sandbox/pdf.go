package sandbox

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"
)

// PDFExtractorImage is the only image sandboxd uses for PDF text extraction.
// Built from deploy/pdf-extractor/Dockerfile.
const PDFExtractorImage = "nestor-pdf-extractor"

const pdfExtractLabel = "org.nestor.pdf-extract"

const (
	MaxPDFBytes              = 25 << 20
	DefaultPDFTimeout        = 10 * time.Second
	DefaultPDFMemory         = 128 << 20
	DefaultPDFMaxOutputBytes = 256 << 10
)

const pdfTmpfsOptions = "rw,noexec,nosuid,size=32m,uid=65532,gid=65532,mode=0700"

// PDFResult is the outcome of running pdftotext in a throwaway container.
type PDFResult struct {
	Text       string `json:"text"`
	Truncated  bool   `json:"truncated"`
	TimedOut   bool   `json:"timed_out"`
	ExitCode   int    `json:"exit_code"`
	DurationMS int64  `json:"duration_ms"`
}

// PDFExtractor runs pdftotext inside an isolated, networkless throwaway container, serialized on
// its own slot so PDF jobs never block skill scripts or exhaust host memory.
type PDFExtractor struct {
	Engine         Engine
	Log            *slog.Logger
	Timeout        time.Duration
	Memory         int64
	MaxOutputBytes int

	once sync.Once
	slot chan struct{}
}

func (p *PDFExtractor) acquire(ctx context.Context) error {
	p.once.Do(func() { p.slot = make(chan struct{}, 1) })
	select {
	case p.slot <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (p *PDFExtractor) timeout() time.Duration {
	if p.Timeout > 0 {
		return p.Timeout
	}
	return DefaultPDFTimeout
}

func (p *PDFExtractor) memory() int64 {
	if p.Memory > 0 {
		return p.Memory
	}
	return DefaultPDFMemory
}

func (p *PDFExtractor) maxOutput() int {
	if p.MaxOutputBytes > 0 {
		return p.MaxOutputBytes
	}
	return DefaultPDFMaxOutputBytes
}

// Extract runs `pdftotext -enc UTF-8 -nopgbrk - -` in a fresh networkless container, streaming
// pdfBytes via stdin and reading stdout-only up to MaxOutputBytes.
func (p *PDFExtractor) Extract(ctx context.Context, pdfBytes []byte) (PDFResult, error) {
	if len(pdfBytes) == 0 {
		return PDFResult{}, fmt.Errorf("%w: empty pdf payload", ErrRefused)
	}
	if len(pdfBytes) > MaxPDFBytes {
		return PDFResult{}, fmt.Errorf("%w: pdf exceeds %d bytes", ErrRefused, MaxPDFBytes)
	}
	if err := p.acquire(ctx); err != nil {
		return PDFResult{}, err
	}
	defer func() { <-p.slot }()

	mem := p.memory()
	spec := ContainerSpec{
		Image:           PDFExtractorImage,
		Cmd:             []string{"-enc", "UTF-8", "-nopgbrk", "-", "-"},
		User:            runUser,
		WorkingDir:      "/tmp",
		NetworkDisabled: true,
		AttachStdin:     true,
		OpenStdin:       true,
		StdinOnce:       true,
		Labels:          map[string]string{pdfExtractLabel: "pdftotext"},
		HostConfig: HostConfig{
			NetworkMode:    "none",
			ReadonlyRootfs: true,
			Tmpfs: map[string]string{
				"/tmp": pdfTmpfsOptions,
			},
			CapDrop:     []string{"ALL"},
			SecurityOpt: []string{"no-new-privileges"},
			Memory:      mem,
			MemorySwap:  mem,
			NanoCPUs:    1e9,
			PidsLimit:   32,
		},
	}

	start := time.Now()
	id, err := p.Engine.Create(ctx, spec)
	if err != nil {
		return PDFResult{}, fmt.Errorf("create pdf container: %w", err)
	}
	defer func() {
		rmCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), removeTimeout)
		defer cancel()
		if err := p.Engine.Remove(rmCtx, id); err != nil && p.Log != nil {
			p.Log.Error("pdf extractor container not removed", "container", id, "error", err)
		}
	}()

	stdin, err := p.Engine.AttachStdin(ctx, id)
	if err != nil {
		return PDFResult{}, fmt.Errorf("attach pdf container stdin: %w", err)
	}

	if err := p.Engine.Start(ctx, id); err != nil {
		_ = stdin.Close()
		return PDFResult{}, fmt.Errorf("start pdf container: %w", err)
	}

	writeDone := make(chan error, 1)
	go func() {
		_, werr := stdin.Write(pdfBytes)
		cerr := stdin.Close()
		if werr != nil {
			writeDone <- werr
			return
		}
		writeDone <- cerr
	}()

	waitCtx, cancel := context.WithTimeout(ctx, p.timeout())
	exitCode, waitErr := p.Engine.Wait(waitCtx, id)
	cancel()
	// Ensure stdin writer finishes (container exit unblocks any broken pipe).
	<-writeDone

	res := PDFResult{ExitCode: exitCode}
	switch {
	case waitErr == nil:
	case errors.Is(waitErr, context.DeadlineExceeded) && ctx.Err() == nil:
		res.TimedOut = true
		res.ExitCode = -1
	default:
		return PDFResult{}, fmt.Errorf("wait for pdf container: %w", waitErr)
	}
	res.DurationMS = time.Since(start).Milliseconds()

	logCtx, cancelLogs := context.WithTimeout(context.WithoutCancel(ctx), removeTimeout)
	defer cancelLogs()
	out, truncated, err := p.Engine.StdoutLogs(logCtx, id, p.maxOutput())
	if err != nil {
		return PDFResult{}, fmt.Errorf("read pdf output: %w", err)
	}
	res.Text = string(out)
	res.Truncated = truncated

	if p.Log != nil {
		p.Log.Info("pdf extraction finished",
			"exit_code", res.ExitCode,
			"timed_out", res.TimedOut,
			"output_bytes", len(out),
			"truncated", truncated,
			"duration_ms", res.DurationMS,
		)
	}
	return res, nil
}
