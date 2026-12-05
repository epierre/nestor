package mail

import (
	"bytes"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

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
