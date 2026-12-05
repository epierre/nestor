package briefings

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	netmail "net/mail"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/epierre/nestor/internal/credentials"
	"github.com/epierre/nestor/internal/identity"
	"github.com/epierre/nestor/internal/mail"
	"github.com/epierre/nestor/internal/store"
)

const (
	coldStartLookback      = 7 * 24 * time.Hour
	catchUpMaxLookback     = 30 * 24 * time.Hour
	maxAfternoonEmails     = 50
	maxEmailExcerptBytes   = 2000
	maxAfternoonTotalBytes = 48 * 1024
)

// AfternoonSnapshot is the JSON structure framed inside [data] for Afternoon Email Digest synthesis.
type AfternoonSnapshot struct {
	WindowStart   string           `json:"window_start"`
	WindowEnd     string           `json:"window_end"`
	Timezone      string           `json:"timezone"`
	Trigger       string           `json:"trigger"`
	Emails        []AfternoonEmail `json:"emails"`
	EmailsOmitted int              `json:"emails_omitted,omitempty"`
}

// AfternoonEmail is one projected unarchived personal INBOX email.
type AfternoonEmail struct {
	Account     string   `json:"account"`
	UID         uint32   `json:"uid"`
	Date        string   `json:"date"`
	From        string   `json:"from"`
	To          []string `json:"to,omitempty"`
	Cc          []string `json:"cc,omitempty"`
	Subject     string   `json:"subject"`
	Unread      bool     `json:"unread,omitempty"`
	Labels      []string `json:"labels,omitempty"`
	Attachments []string `json:"attachments,omitempty"`
	BodyExcerpt string   `json:"body_excerpt,omitempty"`

	sortTime time.Time
}

// CollectAfternoon performs a live read-only EXAMINE INBOX scan across all personal mail accounts
// for user, filtering strictly by bare To/Cc addr-spec equality (no + folding) and dual-anchor
// watermarks, hydrating bodies from PostgreSQL with single-session BODY.PEEK fallback.
func CollectAfternoon(
	ctx context.Context,
	st store.Store,
	sealer *credentials.Sealer,
	provider mail.Provider,
	user identity.UserID,
	conversationID int64,
	run store.BriefingRun,
	now time.Time,
	loc *time.Location,
) (CollectedBriefing, error) {
	if loc == nil {
		loc = time.UTC
	}
	if sealer == nil || provider == nil {
		return CollectedBriefing{}, &StageError{
			Stage:     "imap",
			Code:      "mail_unconfigured",
			Permanent: true,
			Hint:      "configure CREDENTIALS_KEY and personal mail accounts",
		}
	}

	windowEnd := now.UTC()
	accounts, err := st.ListMailAccounts(ctx, user)
	if err != nil {
		return CollectedBriefing{}, &StageError{Stage: "imap", Code: "store_error", Err: err}
	}

	personalAccounts, canonicalAddrs := buildPersonalAccountsAndAddressSet(accounts)
	if len(personalAccounts) == 0 {
		return CollectedBriefing{}, &StageError{
			Stage:     "imap",
			Code:      "no_personal_account",
			Permanent: true,
			Hint:      "configure a personal mail account before enabling the afternoon digest",
		}
	}

	var (
		allMatched    []AfternoonEmail
		cursorUpdates []store.BriefingMailCursor
		totalScanned  int
		earliestStart time.Time
	)

	for _, acct := range personalAccounts {
		// Load and decrypt mail_imap_<account>.
		credKey := mail.IMAPCredentialKey(acct.Account)
		cred, err := st.GetCredential(ctx, user, credKey)
		if err != nil {
			perm := errors.Is(err, store.ErrCredentialNotFound)
			return CollectedBriefing{}, &StageError{
				Stage:     "imap",
				Code:      "invalid_credentials",
				Permanent: perm,
				Hint:      "check personal IMAP credentials with `nestor mail`",
				Err:       err,
			}
		}
		secret, err := sealer.Open(user, credKey, cred.Ciphertext, cred.Nonce)
		if err != nil {
			return CollectedBriefing{}, &StageError{
				Stage:     "imap",
				Code:      "invalid_credentials",
				Permanent: true,
				Hint:      "check personal IMAP credentials with `nestor mail`",
				Err:       err,
			}
		}

		// Load existing watermark cursor for (user, account).
		var (
			cursor        store.BriefingMailCursor
			hasCursor     bool
			searchSince   time.Time
			lookbackFloor = windowEnd.Add(-catchUpMaxLookback)
		)
		cur, err := st.GetBriefingMailCursor(ctx, user, acct.Account)
		switch {
		case err == nil:
			cursor = cur
			hasCursor = true
			searchSince = cur.LastScheduledAt
			if searchSince.Before(lookbackFloor) {
				searchSince = lookbackFloor
			}
		case errors.Is(err, store.ErrBriefingCursorNotFound):
			searchSince = windowEnd.Add(-coldStartLookback)
		default:
			return CollectedBriefing{}, &StageError{Stage: "imap", Code: "cursor_error", Err: err}
		}
		if earliestStart.IsZero() || searchSince.Before(earliestStart) {
			earliestStart = searchSince
		}

		var (
			hydratedByUID map[uint32]store.IndexedEmailDetail
			matchedUIDSet map[uint32]struct{}
			hydrateErr    error
		)

		scanStart := time.Now()
		callID, _ := recordCollectorToolStart(ctx, st, user, conversationID, "briefing_scan_inbox", mustJSON(map[string]any{
			"account": acct.Account,
			"since":   searchSince.Format(time.RFC3339),
		}))

		imapCfg := mail.IMAPConfig{
			Host:       acct.IMAPHost,
			Port:       acct.IMAPPort,
			Username:   acct.IMAPUsername,
			Secret:     string(secret),
			AuthMethod: mail.AuthPlain,
		}
		scanRes, err := provider.ScanInboxWindow(ctx, imapCfg, mail.InboxScanRequest{
			Folder: "INBOX",
			Since:  searchSince,
			SelectBodiesFor: func(uidvalidity uint32, headers []mail.InboxMessageHeader) []uint32 {
				var matched []mail.InboxMessageHeader
				for _, h := range headers {
					if !matchesWatermark(h, hasCursor, cursor, uidvalidity, searchSince, lookbackFloor) {
						continue
					}
					if !matchesCanonicalRecipients(h.To, h.Cc, canonicalAddrs) {
						continue
					}
					matched = append(matched, h)
				}
				// Sort newest-first and cap at maxAfternoonEmails before hydrating bodies.
				slices.SortFunc(matched, func(a, b mail.InboxMessageHeader) int {
					if c := b.InternalDate.Compare(a.InternalDate); c != 0 {
						return c
					}
					return cmp.Compare(b.UID, a.UID)
				})
				if len(matched) > maxAfternoonEmails {
					matched = matched[:maxAfternoonEmails]
				}
				matchedUIDSet = make(map[uint32]struct{}, len(matched))
				uids := make([]uint32, 0, len(matched))
				for _, m := range matched {
					matchedUIDSet[m.UID] = struct{}{}
					uids = append(uids, m.UID)
				}
				if len(uids) == 0 {
					return nil
				}
				indexed, err := st.GetIndexedEmailsByUIDs(ctx, user, acct.Account, "INBOX", uidvalidity, uids)
				if err != nil {
					hydrateErr = err
					return uids
				}
				hydratedByUID = make(map[uint32]store.IndexedEmailDetail, len(indexed))
				for _, d := range indexed {
					hydratedByUID[d.UID] = d
				}
				var missing []uint32
				for _, uid := range uids {
					d, ok := hydratedByUID[uid]
					if !ok || strings.TrimSpace(d.BodyText) == "" {
						missing = append(missing, uid)
					}
				}
				return missing
			},
		})
		scanLatency := time.Since(scanStart)
		if err != nil {
			finishCollectorToolCall(ctx, st, user, callID, store.ToolCallStatusError, nil, err.Error(), scanLatency)
			return CollectedBriefing{}, classifyIMAPError(err)
		}
		if hydrateErr != nil {
			// Postgres hydration failed, but BODY.PEEK fallback still fetched bodies; log and continue.
			_ = hydrateErr
		}

		totalScanned += len(scanRes.Messages)
		finishCollectorToolCall(ctx, st, user, callID, store.ToolCallStatusExecuted, mustJSON(map[string]any{
			"account": acct.Account,
			"scanned": len(scanRes.Messages),
			"matched": len(matchedUIDSet),
		}), "", scanLatency)

		for _, h := range scanRes.Messages {
			if _, ok := matchedUIDSet[h.UID]; !ok {
				// Also support FakeMailProvider tests where OnScan didn't invoke SelectBodiesFor.
				if matchedUIDSet != nil {
					continue
				}
				if !matchesWatermark(h, hasCursor, cursor, scanRes.UIDValidity, searchSince, lookbackFloor) {
					continue
				}
				if !matchesCanonicalRecipients(h.To, h.Cc, canonicalAddrs) {
					continue
				}
			}

			body := h.Body
			var attNames []string
			if d, ok := hydratedByUID[h.UID]; ok {
				if strings.TrimSpace(d.BodyText) != "" {
					body = d.BodyText
				}
				for _, a := range d.Attachments {
					attNames = append(attNames, formatAttachmentLabel(a.Filename, a.MIMEType))
				}
			}
			if len(attNames) == 0 && len(h.Attachments) > 0 {
				for _, a := range h.Attachments {
					attNames = append(attNames, formatAttachmentLabel(a.Filename, a.MIMEType))
				}
			}
			msgDate := h.Date
			if msgDate.IsZero() {
				msgDate = h.InternalDate
			}
			allMatched = append(allMatched, AfternoonEmail{
				Account:     acct.Account,
				UID:         h.UID,
				Date:        msgDate.In(loc).Format(time.RFC3339),
				From:        h.From,
				To:          h.To,
				Cc:          h.Cc,
				Subject:     h.Subject,
				Unread:      h.Unread,
				Labels:      h.Keywords,
				Attachments: attNames,
				BodyExcerpt: truncateUTF8Bytes(strings.TrimSpace(body), maxEmailExcerptBytes),
				sortTime:    h.InternalDate,
			})
		}

		lastUID := scanRes.MaxUID
		if lastUID == 0 && hasCursor && scanRes.UIDValidity == cursor.UIDValidity {
			lastUID = cursor.LastUID
		}
		cursorUpdates = append(cursorUpdates, store.BriefingMailCursor{
			Account:         acct.Account,
			UIDValidity:     scanRes.UIDValidity,
			LastUID:         lastUID,
			LastScheduledAt: windowEnd,
		})
	}

	slices.SortFunc(allMatched, func(a, b AfternoonEmail) int {
		if c := b.sortTime.Compare(a.sortTime); c != 0 {
			return c
		}
		return cmp.Compare(b.UID, a.UID)
	})

	winStart := earliestStart.UTC()
	if len(allMatched) == 0 {
		msg := fmt.Sprintf("Afternoon briefing: no new personal emails needing review since %s.", earliestStart.In(loc).Format("2006-01-02 15:04 MST"))
		if !run.AdvancesCursor {
			msg += " (Manual run: scheduled cursor was not advanced.)"
		}
		return CollectedBriefing{
			Empty:         true,
			EmptyMessage:  msg,
			ItemsScanned:  totalScanned,
			WindowStart:   &winStart,
			WindowEnd:     &windowEnd,
			CursorUpdates: cursorUpdates,
		}, nil
	}

	omitted := 0
	truncated := false
	if len(allMatched) > maxAfternoonEmails {
		omitted = len(allMatched) - maxAfternoonEmails
		allMatched = allMatched[:maxAfternoonEmails]
		truncated = true
	}

	snap := AfternoonSnapshot{
		WindowStart:   earliestStart.In(loc).Format(time.RFC3339),
		WindowEnd:     windowEnd.In(loc).Format(time.RFC3339),
		Timezone:      loc.String(),
		Trigger:       run.Trigger,
		Emails:        allMatched,
		EmailsOmitted: omitted,
	}

	for len(snap.Emails) > 0 {
		raw, _ := json.Marshal(snap)
		if len(raw) <= maxAfternoonTotalBytes {
			break
		}
		// Shed oldest email (last element since sorted newest-first).
		snap.Emails = snap.Emails[:len(snap.Emails)-1]
		snap.EmailsOmitted++
		truncated = true
	}

	raw, err := json.Marshal(snap)
	if err != nil {
		return CollectedBriefing{}, fmt.Errorf("marshal afternoon snapshot: %w", err)
	}
	return CollectedBriefing{
		SnapshotJSON:  string(raw),
		ItemsScanned:  totalScanned,
		ItemsIncluded: len(snap.Emails),
		Truncated:     truncated,
		WindowStart:   &winStart,
		WindowEnd:     &windowEnd,
		CursorUpdates: cursorUpdates,
	}, nil
}

func buildPersonalAccountsAndAddressSet(accounts []store.MailAccount) ([]store.MailAccount, map[string]struct{}) {
	var personal []store.MailAccount
	personalAddrs := make(map[string]struct{})
	assistantAddrs := make(map[string]struct{})
	canonical := make(map[string]struct{})

	for _, a := range accounts {
		if a.Role == store.MailRolePersonal {
			if strings.TrimSpace(a.IMAPHost) != "" {
				personal = append(personal, a)
			}
			if bare := normalizeBareAddr(a.Address); bare != "" {
				personalAddrs[bare] = struct{}{}
				canonical[bare] = struct{}{}
			}
		} else if a.Role == store.MailRoleAssistant {
			if bare := normalizeBareAddr(a.Address); bare != "" {
				assistantAddrs[bare] = struct{}{}
			}
		}
	}
	for _, a := range accounts {
		for _, oa := range a.OwnerAddresses {
			if bare := normalizeBareAddr(oa); bare != "" {
				canonical[bare] = struct{}{}
			}
		}
	}
	// Strictly exclude assistant.address unless it is also explicitly a personal account address.
	for assist := range assistantAddrs {
		if _, isPersonal := personalAddrs[assist]; !isPersonal {
			delete(canonical, assist)
		}
	}
	return personal, canonical
}

func matchesWatermark(h mail.InboxMessageHeader, hasCursor bool, cur store.BriefingMailCursor, uidvalidity uint32, searchSince, lookbackFloor time.Time) bool {
	if !hasCursor {
		return !h.InternalDate.Before(searchSince)
	}
	if uidvalidity == cur.UIDValidity && cur.UIDValidity != 0 {
		return h.UID > cur.LastUID && !h.InternalDate.Before(lookbackFloor)
	}
	return !h.InternalDate.Before(searchSince)
}

func matchesCanonicalRecipients(to, cc []string, canonical map[string]struct{}) bool {
	for _, list := range [][]string{to, cc} {
		for _, raw := range list {
			for _, bare := range extractBareAddrs(raw) {
				if _, ok := canonical[bare]; ok {
					return true
				}
			}
		}
	}
	return false
}

func extractBareAddrs(raw string) []string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	if list, err := netmail.ParseAddressList(raw); err == nil && len(list) > 0 {
		out := make([]string, 0, len(list))
		for _, a := range list {
			if addr := strings.ToLower(strings.TrimSpace(a.Address)); addr != "" {
				out = append(out, addr)
			}
		}
		return out
	}
	if addr := normalizeBareAddr(raw); addr != "" {
		return []string{addr}
	}
	return nil
}

func normalizeBareAddr(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if parsed, err := netmail.ParseAddress(raw); err == nil {
		return strings.ToLower(strings.TrimSpace(parsed.Address))
	}
	raw = strings.Trim(raw, "<>")
	return strings.ToLower(strings.TrimSpace(raw))
}

func classifyIMAPError(err error) *StageError {
	if errors.Is(err, mail.ErrIMAPAuthFailed) {
		return &StageError{
			Stage:     "imap",
			Code:      "auth_failed",
			Permanent: true,
			Hint:      "check your personal IMAP credentials with `nestor mail`",
			Err:       err,
		}
	}
	return &StageError{
		Stage:     "imap",
		Code:      "upstream_error",
		Permanent: false,
		Hint:      "check personal mail IMAP connectivity",
		Err:       err,
	}
}

func formatAttachmentLabel(filename, mimeType string) string {
	filename = strings.TrimSpace(filename)
	mimeType = strings.TrimSpace(mimeType)
	if filename != "" && mimeType != "" {
		return filename + " (" + mimeType + ")"
	}
	if filename != "" {
		return filename
	}
	return mimeType
}

func truncateUTF8Bytes(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	n := maxBytes
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}
