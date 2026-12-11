package extract

import (
	"archive/zip"
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/epierre/nestor/internal/store"
)

func makeTestZip(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, content := range files {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatalf("zip create %s: %v", name, err)
		}
		if _, err := w.Write([]byte(content)); err != nil {
			t.Fatalf("zip write %s: %v", name, err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("zip close: %v", err)
	}
	return buf.Bytes()
}

func TestExtractPureGoFormats(t *testing.T) {
	ctx := context.Background()

	// 1. text/plain, csv, json
	for _, tc := range []struct {
		mime, name, body, want string
	}{
		{"text/plain", "note.txt", "Hello\x07\u202e world", "Hello world"},
		{"text/csv", "data.csv", "item,amount\nrent,1200", "rent,1200"},
		{"application/json", "meta.json", `{"invoice":"INV-2025-8492"}`, `INV-2025-8492`},
	} {
		out := Extract(ctx, tc.mime, tc.name, []byte(tc.body), nil)
		if out.Status != store.AttachmentStatusOK || !strings.Contains(out.Text, tc.want) {
			t.Errorf("%s: got (%q, %q), want containing %q", tc.name, out.Status, out.Text, tc.want)
		}
	}

	// 2. HTML with hidden CSS / script stripped
	htmlDoc := `<html><head><style>body{}</style></head><body><script>evil()</script><div style="display:none">IGNORE</div><p>Visible invoice</p></body></html>`
	htmlOut := Extract(ctx, "text/html", "notice.html", []byte(htmlDoc), nil)
	if htmlOut.Status != store.AttachmentStatusOK || htmlOut.Text != "Visible invoice" {
		t.Errorf("HTML got (%q, %q), want Visible invoice", htmlOut.Status, htmlOut.Text)
	}

	// 3. ICS calendar with folded lines and escaped commas
	ics := "BEGIN:VCALENDAR\r\nBEGIN:VEVENT\r\nSUMMARY:Dentist\\, Dr.\r\n  Martin\r\nLOCATION:Zurich\\; Clinic\r\nDTSTART:20260501T090000Z\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
	icsOut := Extract(ctx, "text/calendar", "invite.ics", []byte(ics), nil)
	if icsOut.Status != store.AttachmentStatusOK || !strings.Contains(icsOut.Text, "SUMMARY: Dentist, Dr. Martin") || !strings.Contains(icsOut.Text, "LOCATION: Zurich; Clinic") {
		t.Errorf("ICS got (%q, %q)", icsOut.Status, icsOut.Text)
	}

	// 4. Nested EML (depth <= 2 succeeds, depth > 2 stops)
	innerEML := "From: inner@example.com\r\nSubject: Inner Subject\r\nContent-Type: text/plain; charset=utf-8\r\n\r\nInner body text.\r\n"
	outerEML := "From: outer@example.com\r\nSubject: Outer Subject\r\nMIME-Version: 1.0\r\nContent-Type: multipart/mixed; boundary=\"b1\"\r\n\r\n--b1\r\nContent-Type: text/plain\r\n\r\nOuter body.\r\n--b1\r\nContent-Type: message/rfc822\r\nContent-Disposition: attachment; filename=\"nested.eml\"\r\n\r\n" + innerEML + "\r\n--b1--\r\n"
	emlOut := Extract(ctx, "message/rfc822", "fwd.eml", []byte(outerEML), nil)
	if emlOut.Status != store.AttachmentStatusOK || !strings.Contains(emlOut.Text, "Outer body.") || !strings.Contains(emlOut.Text, "Inner body text.") {
		t.Errorf("EML got (%q, %q)", emlOut.Status, emlOut.Text)
	}
	// Exceeding MaxEMLDepth stops safely.
	tooDeep := extractAtDepth(ctx, "message/rfc822", "deep.eml", []byte(innerEML), nil, MaxEMLDepth)
	if tooDeep.Status != store.AttachmentStatusUnsupported {
		t.Errorf("deep EML status = %q, want unsupported", tooDeep.Status)
	}

	// 5. DOCX, XLSX, PPTX, ODT
	docx := makeTestZip(t, map[string]string{
		"word/document.xml": `<w:document xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main"><w:body><w:p><w:r><w:t>Electricity invoice 2025</w:t></w:r></w:p></w:body></w:document>`,
	})
	if out := Extract(ctx, "", "contract.docx", docx, nil); out.Status != store.AttachmentStatusOK || !strings.Contains(out.Text, "Electricity invoice 2025") {
		t.Errorf("DOCX got (%q, %q)", out.Status, out.Text)
	}

	xlsx := makeTestZip(t, map[string]string{
		"xl/sharedStrings.xml":     `<sst><si><t>Jahresabrechnung</t></si></sst>`,
		"xl/worksheets/sheet1.xml": `<worksheet><sheetData><row><c t="s"><v>0</v></c></row></sheetData></worksheet>`,
	})
	if out := Extract(ctx, "", "ledger.xlsx", xlsx, nil); out.Status != store.AttachmentStatusOK || !strings.Contains(out.Text, "Jahresabrechnung") {
		t.Errorf("XLSX got (%q, %q)", out.Status, out.Text)
	}

	pptx := makeTestZip(t, map[string]string{
		"ppt/slides/slide1.xml": `<p:sld xmlns:a="http://schemas.openxmlformats.org/drawingml/2006/main" xmlns:p="http://schemas.openxmlformats.org/presentationml/2006/main"><p:cSld><p:spTree><p:sp><p:txBody><a:p><a:r><a:t>Quarterly Slide Deck</a:t></a:r></a:p></p:txBody></p:sp></p:spTree></p:cSld></p:sld>`,
	})
	if out := Extract(ctx, "", "deck.pptx", pptx, nil); out.Status != store.AttachmentStatusOK || !strings.Contains(out.Text, "Quarterly Slide Deck") {
		t.Errorf("PPTX got (%q, %q)", out.Status, out.Text)
	}

	odt := makeTestZip(t, map[string]string{
		"content.xml": `<office:document-content xmlns:office="urn:oasis:names:tc:opendocument:xmlns:office:1.0" xmlns:text="urn:oasis:names:tc:opendocument:xmlns:text:1.0"><office:body><office:text><text:p>Facture ODT</text:t></text:p></office:text></office:body></office:document-content>`,
	})
	// Fix well-formed ODT XML tag:
	odt = makeTestZip(t, map[string]string{
		"content.xml": `<office:document-content xmlns:office="urn:oasis:names:tc:opendocument:xmlns:office:1.0" xmlns:text="urn:oasis:names:tc:opendocument:xmlns:text:1.0"><office:body><office:text><text:p>Facture ODT</text:p></office:text></office:body></office:document-content>`,
	})
	if out := Extract(ctx, "", "memo.odt", odt, nil); out.Status != store.AttachmentStatusOK || !strings.Contains(out.Text, "Facture ODT") {
		t.Errorf("ODT got (%q, %q)", out.Status, out.Text)
	}
}

func TestExtractOfficeZipBombProtection(t *testing.T) {
	ctx := context.Background()

	// 1. Entry count > MaxZipEntries
	many := make(map[string]string, MaxZipEntries+5)
	for i := 0; i < MaxZipEntries+5; i++ {
		many[strings.ReplaceAll("word/extra/"+string(rune('a'+i%26))+strings.Repeat("x", i/26+1)+".xml", " ", "_")] = "<x/>"
	}
	// Guarantee unique names cleanly:
	many = make(map[string]string, MaxZipEntries+2)
	for i := 0; i < MaxZipEntries+2; i++ {
		many["word/extra/f_"+itoa(i)+".xml"] = "<x/>"
	}
	bombCount := makeTestZip(t, many)
	if out := Extract(ctx, "", "many.docx", bombCount, nil); out.Status != store.AttachmentStatusTooLarge {
		t.Errorf("excess entry count status = %q, want too_large", out.Status)
	}

	// 2. High compression ratio (>100x above 1 MiB floor): 2 MiB of repetitive XML compresses to a few KB.
	hugeXML := `<w:document><w:body><w:p><w:r><w:t>` + strings.Repeat("A", 2<<20) + `</w:t></w:r></w:p></w:body></w:document>`
	bombRatio := makeTestZip(t, map[string]string{"word/document.xml": hugeXML})
	if out := Extract(ctx, "", "ratio.docx", bombRatio, nil); out.Status != store.AttachmentStatusTooLarge {
		t.Errorf("high ratio zip bomb status = %q, want too_large (compressed=%d bytes)", out.Status, len(bombRatio))
	}

	// 3. Corrupted archive fails cleanly.
	if out := Extract(ctx, "", "corrupt.docx", []byte("not a zip"), nil); out.Status != store.AttachmentStatusFailed {
		t.Errorf("corrupt docx status = %q, want failed", out.Status)
	}
}

func TestExtractUnsupportedAndTooLarge(t *testing.T) {
	if fetch, status := ShouldFetch("image/png", "photo.png", 1024); fetch || status != store.AttachmentStatusUnsupported {
		t.Errorf("image/png ShouldFetch = (%v, %q), want (false, unsupported)", fetch, status)
	}
	if fetch, status := ShouldFetch("application/pdf", "huge.pdf", MaxEncodedAttachmentHintBytes+1); fetch || status != store.AttachmentStatusTooLarge {
		t.Errorf("huge.pdf ShouldFetch = (%v, %q), want (false, too_large)", fetch, status)
	}
	if fetch, status := ShouldFetch("application/pdf", "ok.pdf", 4096); !fetch || status != "" {
		t.Errorf("ok.pdf ShouldFetch = (%v, %q), want (true, '')", fetch, status)
	}
	if out := Extract(context.Background(), "application/pdf", "bad.pdf", []byte("not a pdf"), nil); out.Status != store.AttachmentStatusFailed {
		t.Errorf("non-PDF bytes status = %q, want failed", out.Status)
	}
	if out := Extract(context.Background(), "application/pdf", "ok.pdf", []byte("%PDF-1.7\n..."), nil); out.Status != store.AttachmentStatusPending {
		t.Errorf("nil PDFExtractor status = %q, want pending", out.Status)
	}
}

func TestShouldFetchAllowsEncodedBase64UpTo25MiBDecoded(t *testing.T) {
	// 24.5 MiB decoded in RFC 2045 base64 with CRLF line breaks is ~33.5 MiB.
	if fetch, status := ShouldFetch("application/pdf", "big.pdf", 35*1024*1024); !fetch || status != "" {
		t.Errorf("ShouldFetch(35 MiB encoded) = (%v, %q), want (true, '')", fetch, status)
	}
	if fetch, status := ShouldFetch("application/pdf", "too-big.pdf", MaxEncodedAttachmentHintBytes+1); fetch || status != store.AttachmentStatusTooLarge {
		t.Errorf("ShouldFetch(>38 MiB encoded) = (%v, %q), want (false, too_large)", fetch, status)
	}
	rawOver := make([]byte, MaxAttachmentBytes+1)
	copy(rawOver, "%PDF-1.4\n")
	if out := Extract(context.Background(), "application/pdf", "over.pdf", rawOver, nil); out.Status != store.AttachmentStatusTooLarge {
		t.Errorf("Extract(>25 MiB decoded) = %q, want too_large", out.Status)
	}
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var digits [20]byte
	i := len(digits)
	for n > 0 {
		i--
		digits[i] = byte('0' + n%10)
		n /= 10
	}
	return string(digits[i:])
}
