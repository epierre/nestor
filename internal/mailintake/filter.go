package mailintake

import (
	"bytes"
	netmail "net/mail"
	"strings"
)

// CheckLoopAndAutomated inspects RFC 5322 headers for self-senders, automated responses, and
// mailing-list headers that MUST be ignored silently without invoking the agent or replying.
func CheckLoopAndAutomated(raw []byte, assistantAddr string) (reason string, skip bool) {
	if len(raw) == 0 {
		return "", false
	}
	msg, err := netmail.ReadMessage(bytes.NewReader(raw))
	if err != nil {
		return "", false
	}

	assistantNorm := strings.ToLower(strings.TrimSpace(assistantAddr))
	if assistantNorm != "" {
		if addrs, err := netmail.ParseAddressList(msg.Header.Get("From")); err == nil {
			for _, a := range addrs {
				if strings.EqualFold(strings.TrimSpace(a.Address), assistantNorm) {
					return "self_sender", true
				}
			}
		}
	}

	if autoSub := strings.ToLower(strings.TrimSpace(msg.Header.Get("Auto-Submitted"))); autoSub != "" && autoSub != "no" {
		return "auto_submitted", true
	}

	switch strings.ToLower(strings.TrimSpace(msg.Header.Get("Precedence"))) {
	case "bulk", "junk", "list", "auto_reply":
		return "precedence_automated", true
	}

	if strings.TrimSpace(msg.Header.Get("List-Unsubscribe")) != "" || strings.TrimSpace(msg.Header.Get("List-Id")) != "" {
		return "mailing_list", true
	}

	if strings.TrimSpace(msg.Header.Get("Return-Path")) == "<>" {
		return "null_return_path", true
	}

	return "", false
}
