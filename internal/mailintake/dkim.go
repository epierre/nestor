// Package mailintake implements cryptographic DKIM verification, loop/automated filtering,
// mixed-trust forward/attachment framing, and the intake worker/listener for nestor@ owner emails.
package mailintake

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	netmail "net/mail"
	"strings"

	"github.com/emersion/go-msgauth/dkim"
)

// TXTResolver looks up DNS TXT records for domain. Nil defaults to net.DefaultResolver.
type TXTResolver func(ctx context.Context, domain string) ([]string, error)

// TempFailError wraps a transient DNS failure encountered during DKIM verification.
type TempFailError struct {
	Cause error
}

func (e *TempFailError) Error() string {
	return fmt.Sprintf("dkim temporary dns failure: %v", e.Cause)
}

func (e *TempFailError) Unwrap() error {
	return e.Cause
}

// VerifyOwnerDKIM verifies that raw is a valid RFC 5322 email with:
//   - a single valid From: address matching ownerAllowlist (excluding assistantAddr), and
//   - a passing DKIM signature whose verified d= domain aligns with the From: domain.
//
// On transient DNS failures it returns a *TempFailError so callers can retry with backoff and
// never fail open. Non-empty reason indicates the rejection reason for telemetry/audit.
func VerifyOwnerDKIM(
	ctx context.Context,
	raw []byte,
	assistantAddr string,
	ownerAllowlist []string,
	lookup TXTResolver,
) (verifiedFrom string, reason string, err error) {
	if len(raw) == 0 {
		return "", "raw_unavailable", nil
	}
	msg, err := netmail.ReadMessage(bytes.NewReader(raw))
	if err != nil {
		return "", "malformed_rfc5322", nil
	}
	fromRaw := strings.TrimSpace(msg.Header.Get("From"))
	if fromRaw == "" {
		return "", "invalid_from", nil
	}
	addrs, err := netmail.ParseAddressList(fromRaw)
	if err != nil || len(addrs) != 1 || strings.TrimSpace(addrs[0].Address) == "" {
		return "", "invalid_from", nil
	}
	fromEmail := strings.ToLower(strings.TrimSpace(addrs[0].Address))
	_, fromDomain, ok := strings.Cut(fromEmail, "@")
	if !ok || fromDomain == "" {
		return "", "invalid_from", nil
	}

	assistantNorm := strings.ToLower(strings.TrimSpace(assistantAddr))
	if assistantNorm != "" && fromEmail == assistantNorm {
		return "", "self_sender", nil
	}
	allowed := make(map[string]struct{}, len(ownerAllowlist))
	for _, a := range ownerAllowlist {
		norm := strings.ToLower(strings.TrimSpace(a))
		if norm == "" || norm == assistantNorm {
			continue
		}
		allowed[norm] = struct{}{}
	}
	if len(allowed) == 0 {
		return "", "empty_owner_allowlist", nil
	}
	if _, ok := allowed[fromEmail]; !ok {
		return "", "sender_not_allowlisted", nil
	}

	if lookup == nil {
		resolver := &net.Resolver{}
		lookup = resolver.LookupTXT
	}
	verifications, dkimErr := dkim.VerifyWithOptions(bytes.NewReader(raw), &dkim.VerifyOptions{
		LookupTXT: func(domain string) ([]string, error) {
			return lookup(ctx, domain)
		},
	})
	if dkimErr != nil {
		if isTempDNSFailure(dkimErr) {
			return "", "dkim_dns_tempfail", &TempFailError{Cause: dkimErr}
		}
		return "", "dkim_failed_or_unaligned", nil
	}
	var tempFail error
	for _, v := range verifications {
		if v == nil {
			continue
		}
		if v.Err == nil && strings.EqualFold(strings.TrimSuffix(v.Domain, "."), fromDomain) {
			return fromEmail, "", nil
		}
		if v.Err != nil && tempFail == nil && isTempDNSFailure(v.Err) {
			tempFail = v.Err
		}
	}
	if tempFail != nil {
		return "", "dkim_dns_tempfail", &TempFailError{Cause: tempFail}
	}
	return "", "dkim_failed_or_unaligned", nil
}

func isTempDNSFailure(err error) bool {
	if dkim.IsTempFail(err) {
		return true
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return true
	}
	var dnsErr *net.DNSError
	return errors.As(err, &dnsErr) && (dnsErr.IsTemporary || dnsErr.IsTimeout)
}
