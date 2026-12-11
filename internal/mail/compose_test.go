package mail

import (
	"bytes"
	"errors"
	"io"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-message"
	gomail "github.com/emersion/go-message/mail"
	"github.com/epierre/nestor/internal/tools"
)

func TestComposeThreadedRFC5322(t *testing.T) {
	now := time.Date(2026, 11, 30, 14, 0, 0, 0, time.UTC)
	raw, msgID, rcpts, err := ComposeMessage(ComposeInput{
		FromAddress: "alice@example.com",
		FromName:    "Alice",
		To:          []string{"bob@example.com", "Carol <carol@example.com>"},
		Cc:          []string{"dave@example.com"},
		Subject:     "Re: Budget review",
		Body:        "Looks good.\nSee attached notes.",
		InReplyTo:   "<msg-2@example.com>",
		References:  []string{"<msg-1@example.com>"},
		Date:        now,
	})
	if err != nil {
		t.Fatalf("ComposeMessage: %v", err)
	}
	if !strings.HasPrefix(msgID, "<") || !strings.HasSuffix(msgID, "@example.com>") {
		t.Errorf("msgID = %q, want <...@example.com>", msgID)
	}
	if !reflect.DeepEqual(rcpts, []string{"bob@example.com", "carol@example.com", "dave@example.com"}) {
		t.Errorf("recipients = %v", rcpts)
	}

	mr, err := gomail.CreateReader(bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("CreateReader: %v", err)
	}
	from, _ := mr.Header.AddressList("From")
	if len(from) != 1 || from[0].Address != "alice@example.com" || from[0].Name != "Alice" {
		t.Errorf("From = %+v", from)
	}
	subj, _ := mr.Header.Subject()
	if subj != "Re: Budget review" {
		t.Errorf("Subject = %q", subj)
	}
	inReplyTo, _ := mr.Header.MsgIDList("In-Reply-To")
	if !reflect.DeepEqual(inReplyTo, []string{"msg-2@example.com"}) {
		t.Errorf("In-Reply-To = %v", inReplyTo)
	}
	refs, _ := mr.Header.MsgIDList("References")
	if !reflect.DeepEqual(refs, []string{"msg-1@example.com", "msg-2@example.com"}) {
		t.Errorf("References = %v", refs)
	}

	// Reject header-injection attempts, blank subjects/bodies, and malformed Message-IDs.
	badInputs := []struct {
		name string
		in   ComposeInput
	}{
		{
			name: "crlf in subject",
			in: ComposeInput{
				FromAddress: "alice@example.com",
				To:          []string{"bob@example.com"},
				Subject:     "Hi\r\nBcc: evil@example.com",
				Body:        "hello",
			},
		},
		{
			name: "crlf in recipient name",
			in: ComposeInput{
				FromAddress: "alice@example.com",
				To:          []string{"\"Bob\r\nBcc: evil@example.com\" <bob@example.com>"},
				Subject:     "Hi",
				Body:        "hello",
			},
		},
		{
			name: "blank subject",
			in: ComposeInput{
				FromAddress: "alice@example.com",
				To:          []string{"bob@example.com"},
				Subject:     "   ",
				Body:        "hello",
			},
		},
		{
			name: "blank body",
			in: ComposeInput{
				FromAddress: "alice@example.com",
				To:          []string{"bob@example.com"},
				Subject:     "Hi",
				Body:        "   \n ",
			},
		},
		{
			name: "bad in_reply_to",
			in: ComposeInput{
				FromAddress: "alice@example.com",
				To:          []string{"bob@example.com"},
				Subject:     "Hi",
				Body:        "hello",
				InReplyTo:   "not-a-msg-id",
			},
		},
		{
			name: "in_reply_to with space",
			in: ComposeInput{
				FromAddress: "alice@example.com",
				To:          []string{"bob@example.com"},
				Subject:     "Hi",
				Body:        "hello",
				InReplyTo:   "<a b@example.com>",
			},
		},
	}
	for _, tc := range badInputs {
		t.Run(tc.name, func(t *testing.T) {
			if _, _, _, err := ComposeMessage(tc.in); !errors.Is(err, tools.ErrValidation) {
				t.Errorf("got err = %v, want tools.ErrValidation", err)
			}
		})
	}
}

func TestComposeMessageAutoSubmittedHeader(t *testing.T) {
	raw, _, _, err := ComposeMessage(ComposeInput{
		FromAddress:   "nestor@example.com",
		To:            []string{"owner@example.com"},
		Subject:       "Re: Schedule",
		Body:          "Done.",
		AutoSubmitted: "auto-replied",
	})
	if err != nil {
		t.Fatalf("ComposeMessage: %v", err)
	}
	if !strings.Contains(string(raw), "Auto-Submitted: auto-replied") {
		t.Errorf("composed message missing Auto-Submitted header:\n%s", raw)
	}

	if _, _, _, err := ComposeMessage(ComposeInput{
		FromAddress:   "nestor@example.com",
		To:            []string{"owner@example.com"},
		Subject:       "Re: Schedule",
		Body:          "Done.",
		AutoSubmitted: "auto-replied\r\nBcc: evil@example.com",
	}); !errors.Is(err, tools.ErrValidation) {
		t.Errorf("header injection in AutoSubmitted: got %v, want tools.ErrValidation", err)
	}
}

func TestComposeMessageZeroAttachmentsStaysSinglePartPlain(t *testing.T) {
	raw, _, _, err := ComposeMessage(ComposeInput{
		FromAddress: "alice@example.com",
		To:          []string{"bob@example.com"},
		Subject:     "Plain check",
		Body:        "Just text.",
		Date:        time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC),
	})
	if err != nil {
		t.Fatalf("ComposeMessage: %v", err)
	}
	ent, err := message.Read(bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("message.Read: %v", err)
	}
	ct, _, _ := ent.Header.ContentType()
	if ct != "text/plain" {
		t.Fatalf("top-level Content-Type = %q, want text/plain (not multipart)", ct)
	}
}

func TestComposeMessageMultipartMixed25MiBCapFilenameSanitizationAndRFC822(t *testing.T) {
	// Filename sanitization & MIME normalization checks.
	if got, err := SanitizeAttachmentFilename("../../signed\r\ninvoice.pdf", "ignored.pdf", "1.2", "application/pdf"); err != nil || got != "signedinvoice.pdf" {
		t.Errorf("SanitizeAttachmentFilename traversal+CTL = (%q, %v), want signedinvoice.pdf", got, err)
	}
	if got, err := SanitizeAttachmentFilename("", "", "2", "application/pdf"); err != nil || got != "attachment-2.pdf" {
		t.Errorf("SanitizeAttachmentFilename unnamed = (%q, %v), want attachment-2.pdf", got, err)
	}
	if _, err := SanitizeAttachmentFilename("../../..", "orig.pdf", "2", "application/pdf"); !errors.Is(err, tools.ErrValidation) {
		t.Errorf("empty traversal rename_to err = %v, want ErrValidation", err)
	}
	if _, err := SanitizeAttachmentFilename(strings.Repeat("a", 256), "orig.pdf", "2", "application/pdf"); !errors.Is(err, tools.ErrValidation) {
		t.Errorf(">255 byte rename_to err = %v, want ErrValidation", err)
	}
	if got := NormalizeAttachmentMIME("multipart/mixed; boundary=x"); got != "application/octet-stream" {
		t.Errorf("NormalizeAttachmentMIME multipart = %q, want application/octet-stream", got)
	}

	nestedEML := "From: Carol <carol@example.com>\r\nTo: Alice <alice@example.com>\r\nSubject: Inner\r\nContent-Type: text/plain; charset=utf-8\r\n\r\nHello inner.\r\n"
	pdfBytes := []byte("%PDF-1.4 fake pdf")
	raw, _, _, err := ComposeMessage(ComposeInput{
		FromAddress: "alice@example.com",
		To:          []string{"bob@example.com"},
		Subject:     "Fwd docs",
		Body:        "Attached files.",
		Date:        time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC),
		Attachments: []ComposeAttachment{
			{Filename: "../../signed\r\ninvoice.pdf", MIMEType: "application/pdf", Data: pdfBytes},
			{Filename: "", MIMEType: "message/rfc822", Data: []byte(nestedEML)},
		},
	})
	if err != nil {
		t.Fatalf("ComposeMessage multipart: %v", err)
	}

	// Verify multipart/mixed top-level container and RFC 2046 transfer encoding on message/rfc822.
	ent, err := message.Read(bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("message.Read: %v", err)
	}
	topCT, _, _ := ent.Header.ContentType()
	if topCT != "multipart/mixed" {
		t.Fatalf("top Content-Type = %q, want multipart/mixed", topCT)
	}
	mr := ent.MultipartReader()
	if mr == nil {
		t.Fatal("expected multipart reader")
	}
	partIdx := 0
	for {
		p, perr := mr.NextPart()
		if perr == io.EOF {
			break
		}
		if perr != nil {
			t.Fatalf("NextPart: %v", perr)
		}
		data, _ := io.ReadAll(p.Body)
		ct, _, _ := p.Header.ContentType()
		cte := strings.ToLower(strings.TrimSpace(p.Header.Get("Content-Transfer-Encoding")))
		switch partIdx {
		case 0:
			if ct != "text/plain" || string(data) != "Attached files." {
				t.Errorf("part 0 = (ct=%q body=%q)", ct, string(data))
			}
		case 1:
			disp, params, _ := p.Header.ContentDisposition()
			if ct != "application/pdf" || disp != "attachment" || params["filename"] != "signedinvoice.pdf" || !bytes.Equal(data, pdfBytes) {
				t.Errorf("part 1 = (ct=%q disp=%q filename=%q len=%d)", ct, disp, params["filename"], len(data))
			}
		case 2:
			if ct != "message/rfc822" || cte == "base64" || cte == "quoted-printable" {
				t.Errorf("message/rfc822 part has invalid ct=%q or encoding=%q (must satisfy RFC 2046)", ct, cte)
			}
			if string(data) != nestedEML {
				t.Errorf("message/rfc822 body mismatch: %q", string(data))
			}
		default:
			t.Errorf("unexpected extra part %d", partIdx)
		}
		partIdx++
	}
	if partIdx != 3 {
		t.Fatalf("part count = %d, want 3", partIdx)
	}

	// Enforce 10-part ceiling and 25 MiB decoded ceiling.
	var eleven []ComposeAttachment
	for range MaxAttachmentsPerMessage + 1 {
		eleven = append(eleven, ComposeAttachment{Filename: "a.txt", MIMEType: "text/plain", Data: []byte("ok")})
	}
	if _, _, _, err := ComposeMessage(ComposeInput{
		FromAddress: "alice@example.com", To: []string{"bob@example.com"}, Subject: "11", Body: "body", Attachments: eleven,
	}); !errors.Is(err, tools.ErrValidation) {
		t.Errorf("11 attachments err = %v, want ErrValidation", err)
	}

	if _, _, _, err := ComposeMessage(ComposeInput{
		FromAddress: "alice@example.com",
		To:          []string{"bob@example.com"},
		Subject:     ">25 MiB",
		Body:        "body",
		Attachments: []ComposeAttachment{
			{Filename: "a.bin", MIMEType: "application/octet-stream", Data: make([]byte, 20<<20)},
			{Filename: "b.bin", MIMEType: "application/octet-stream", Data: make([]byte, (5<<20)+1)},
		},
	}); !errors.Is(err, ErrAttachmentTooLarge) || !errors.Is(err, tools.ErrValidation) {
		t.Errorf(">25 MiB cumulative err = %v, want ErrAttachmentTooLarge + ErrValidation", err)
	}
}
