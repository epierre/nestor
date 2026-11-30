package mailintake

import "testing"

func TestLoopAndAutomatedHeaderFilter(t *testing.T) {
	tests := []struct {
		name       string
		raw        string
		wantSkip   bool
		wantReason string
	}{
		{
			name:     "normal owner email",
			raw:      "From: owner@example.com\r\nAuto-Submitted: no\r\nSubject: Hi\r\n\r\nHello",
			wantSkip: false,
		},
		{
			name:       "self sender",
			raw:        "From: Nestor <nestor@example.com>\r\nSubject: Re: Hi\r\n\r\nLoop",
			wantSkip:   true,
			wantReason: "self_sender",
		},
		{
			name:       "auto-submitted auto-replied",
			raw:        "From: owner@example.com\r\nAuto-Submitted: auto-replied\r\nSubject: OOO\r\n\r\nAway",
			wantSkip:   true,
			wantReason: "auto_submitted",
		},
		{
			name:       "precedence bulk",
			raw:        "From: owner@example.com\r\nPrecedence: bulk\r\nSubject: News\r\n\r\nUpdate",
			wantSkip:   true,
			wantReason: "precedence_automated",
		},
		{
			name:       "list-unsubscribe",
			raw:        "From: owner@example.com\r\nList-Unsubscribe: <mailto:unsub@example.com>\r\nSubject: Digest\r\n\r\nItems",
			wantSkip:   true,
			wantReason: "mailing_list",
		},
		{
			name:       "list-id",
			raw:        "From: owner@example.com\r\nList-Id: <dev.example.com>\r\nSubject: Patch\r\n\r\nDiff",
			wantSkip:   true,
			wantReason: "mailing_list",
		},
		{
			name:       "null return-path bounce",
			raw:        "Return-Path: <>\r\nFrom: owner@example.com\r\nSubject: Delivery failed\r\n\r\nBounce",
			wantSkip:   true,
			wantReason: "null_return_path",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			reason, skip := CheckLoopAndAutomated([]byte(tc.raw), "nestor@example.com")
			if skip != tc.wantSkip || reason != tc.wantReason {
				t.Errorf("got (reason=%q, skip=%v), want (reason=%q, skip=%v)", reason, skip, tc.wantReason, tc.wantSkip)
			}
		})
	}
}
