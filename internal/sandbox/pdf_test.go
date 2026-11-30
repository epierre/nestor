package sandbox

import (
	"context"
	"log/slog"
	"reflect"
	"slices"
	"testing"
	"time"
)

func TestPDFExtractorSandboxContainerSpec(t *testing.T) {
	eng := &fakeEngine{stdoutOut: []byte("Extracted PDF text\n")}
	ext := &PDFExtractor{
		Engine: eng,
		Log:    slog.Default(),
	}

	pdfBytes := []byte("%PDF-1.4\n%fake\n")
	res, err := ext.Extract(context.Background(), pdfBytes)
	if err != nil {
		t.Fatalf("Extract: %v", err)
	}
	if res.Text != "Extracted PDF text\n" || res.ExitCode != 0 || res.TimedOut || res.Truncated {
		t.Errorf("unexpected PDFResult: %+v", res)
	}
	if got := eng.stdinBuf.Bytes(); !slices.Equal(got, pdfBytes) {
		t.Errorf("stdin bytes = %q, want %q", got, pdfBytes)
	}
	if len(eng.removed) != 1 || eng.removed[0] != "c1" {
		t.Errorf("removed = %v, want [c1]", eng.removed)
	}

	if len(eng.specs) != 1 {
		t.Fatalf("created %d containers, want 1", len(eng.specs))
	}
	spec := eng.specs[0]
	if spec.Image != PDFExtractorImage {
		t.Errorf("Image = %q, want %q", spec.Image, PDFExtractorImage)
	}
	wantCmd := []string{"-enc", "UTF-8", "-nopgbrk", "-", "-"}
	if !reflect.DeepEqual(spec.Cmd, wantCmd) {
		t.Errorf("Cmd = %v, want %v", spec.Cmd, wantCmd)
	}
	if !spec.AttachStdin || !spec.OpenStdin || !spec.StdinOnce {
		t.Errorf("stdin attach flags not enabled: %+v", spec)
	}
	if !spec.NetworkDisabled || spec.HostConfig.NetworkMode != "none" {
		t.Errorf("network not disabled: %+v", spec)
	}
	if !spec.HostConfig.ReadonlyRootfs {
		t.Error("ReadonlyRootfs must be true")
	}
	if !slices.Contains(spec.HostConfig.CapDrop, "ALL") {
		t.Errorf("CapDrop = %v, want ALL", spec.HostConfig.CapDrop)
	}
	if !slices.Contains(spec.HostConfig.SecurityOpt, "no-new-privileges") {
		t.Errorf("SecurityOpt = %v, want no-new-privileges", spec.HostConfig.SecurityOpt)
	}
	if spec.HostConfig.Memory != DefaultPDFMemory || spec.HostConfig.PidsLimit != 32 {
		t.Errorf("limits = mem:%d pids:%d", spec.HostConfig.Memory, spec.HostConfig.PidsLimit)
	}
}

func TestPDFExtractorTimeoutAndTruncation(t *testing.T) {
	eng := &fakeEngine{block: true}
	ext := &PDFExtractor{
		Engine:  eng,
		Timeout: 20 * time.Millisecond,
	}
	res, err := ext.Extract(context.Background(), []byte("%PDF-1.4\n"))
	if err != nil {
		t.Fatalf("Extract timeout: %v", err)
	}
	if !res.TimedOut || res.ExitCode != -1 {
		t.Errorf("expected TimedOut=true ExitCode=-1, got %+v", res)
	}
	if len(eng.removed) != 1 {
		t.Errorf("container not removed on timeout: %v", eng.removed)
	}

	eng2 := &fakeEngine{stdoutOut: bytesRepeat('x', 300)}
	ext2 := &PDFExtractor{
		Engine:         eng2,
		MaxOutputBytes: 128,
	}
	res2, err := ext2.Extract(context.Background(), []byte("%PDF-1.4\n"))
	if err != nil {
		t.Fatalf("Extract truncation: %v", err)
	}
	if !res2.Truncated || len(res2.Text) != 128 {
		t.Errorf("got truncated=%v len=%d, want true and 128", res2.Truncated, len(res2.Text))
	}
}

func bytesRepeat(b byte, n int) []byte {
	out := make([]byte, n)
	for i := range out {
		out[i] = b
	}
	return out
}
