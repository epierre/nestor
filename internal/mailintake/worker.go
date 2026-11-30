package mailintake

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	netmail "net/mail"
	"strings"
	"time"

	"github.com/epierre/nestor/internal/credentials"
	"github.com/epierre/nestor/internal/identity"
	"github.com/epierre/nestor/internal/mail"
	"github.com/epierre/nestor/internal/obs"
	"github.com/epierre/nestor/internal/store"
)

const (
	defaultStaleSendingAfter = 5 * time.Minute
	maxDKIMTempFailAttempts  = 3
)

var (
	defaultDKIMRetryBackoffs = []time.Duration{30 * time.Second, 2 * time.Minute, 5 * time.Minute}
	defaultSMTPRetryDelays   = []time.Duration{time.Second, 3 * time.Second}
)

// ThreadAgent runs one turn of an email-thread conversation.
type ThreadAgent interface {
	HandleEmailThread(ctx context.Context, conversationID int64, convStarted time.Time, ownerText, dataPayload string) (string, error)
}

// UserNotifier sends operational alerts to a user's Telegram DM.
type UserNotifier interface {
	NotifyUser(ctx context.Context, user identity.UserID, text string) error
}

// DMContextProvider attaches a user's Telegram DM chat to ctx at the channel boundary.
type DMContextProvider func(ctx context.Context, user identity.UserID) (context.Context, error)

// TrustedHandler handles Tier 2 DKIM-verified emails from allowlisted external contacts.
type TrustedHandler interface {
	HandleTrustedEmail(
		ctx context.Context,
		user identity.UserID,
		ev store.EmailInboxEvent,
		assistant store.MailAccount,
		contact store.TrustedEmailContact,
		detail store.IndexedEmailDetail,
	) error
}

// Worker processes queued assistant-mailbox intake events for active users.
type Worker struct {
	Store             store.Store
	Sealer            *credentials.Sealer
	Provider          mail.Provider
	Agent             ThreadAgent
	Delegation        TrustedHandler
	Notifier          UserNotifier
	DMContext         DMContextProvider
	LookupTXT         TXTResolver
	TLSConfig         *tls.Config
	Now               func() time.Time
	Log               *slog.Logger
	StaleSendingAfter time.Duration
	RetryBackoffs     []time.Duration
	SMTPRetryDelays   []time.Duration
}

func (w *Worker) now() time.Time {
	if w.Now != nil {
		return w.Now().UTC()
	}
	return time.Now().UTC()
}

func (w *Worker) log() *slog.Logger {
	if w.Log != nil {
		return w.Log
	}
	return slog.Default()
}

func (w *Worker) staleSendingAfter() time.Duration {
	if w.StaleSendingAfter > 0 {
		return w.StaleSendingAfter
	}
	return defaultStaleSendingAfter
}

func (w *Worker) dkimRetryDelay(attempt int) time.Duration {
	backoffs := w.RetryBackoffs
	if len(backoffs) == 0 {
		backoffs = defaultDKIMRetryBackoffs
	}
	idx := min(max(attempt, 0), len(backoffs)-1)
	return backoffs[idx]
}

func (w *Worker) smtpRetryDelays() []time.Duration {
	if w.SMTPRetryDelays != nil {
		return w.SMTPRetryDelays
	}
	return defaultSMTPRetryDelays
}

// SweepAll processes all ready email_inbox_events across every active user.
func (w *Worker) SweepAll(ctx context.Context) error {
	users, err := w.Store.ListActiveUsers(ctx)
	if err != nil {
		return fmt.Errorf("list active users for mail intake: %w", err)
	}
	var sweepErr error
	for _, user := range users {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		userCtx := obs.WithRequestID(identity.WithUser(ctx, user), obs.NewRequestID())
		if err := w.SweepUser(userCtx, user); err != nil {
			w.log().WarnContext(userCtx, "user mail intake sweep failed", "error", err)
			sweepErr = errors.Join(sweepErr, err)
		}
	}
	return sweepErr
}

// SweepUser claims and processes ready email_inbox_events for user until none remain ready.
func (w *Worker) SweepUser(ctx context.Context, user identity.UserID) error {
	for ctx.Err() == nil {
		now := w.now()
		staleBefore := now.Add(-w.staleSendingAfter())
		ev, found, err := w.Store.ClaimNextEmailInboxEvent(ctx, user, now, staleBefore)
		if err != nil {
			return fmt.Errorf("claim inbox event: %w", err)
		}
		if !found {
			return nil
		}
		w.processEvent(ctx, user, ev)
	}
	return ctx.Err()
}

func (w *Worker) processEvent(ctx context.Context, user identity.UserID, ev store.EmailInboxEvent) {
	now := w.now()
	if ev.ReplySendingAt != nil {
		if now.Sub(*ev.ReplySendingAt) >= w.staleSendingAfter() {
			w.log().WarnContext(ctx, "stale smtp reply_sending_at recovered without retry", "event_id", ev.ID)
			if err := w.Store.CompleteEmailInboxEvent(ctx, user, ev.ID, store.InboxEventStatusFailed, "smtp_outcome_unknown", now); err != nil {
				w.log().ErrorContext(ctx, "complete stale inbox event failed", "event_id", ev.ID, "error", err)
			}
			w.notifyUser(ctx, user, "An email reply on nestor@ may or may not have been sent before a restart; it was not retried.")
		}
		return
	}

	if ev.RawTooLarge || len(ev.RawMessage) == 0 {
		w.complete(ctx, user, ev.ID, store.InboxEventStatusRejected, "raw_too_large_or_missing", now)
		return
	}

	accounts, err := w.Store.ListMailAccounts(ctx, user)
	if err != nil {
		w.log().WarnContext(ctx, "list mail accounts failed", "event_id", ev.ID, "error", err)
		return
	}
	var (
		assistant      *store.MailAccount
		ownerAllowlist []string
	)
	for i := range accounts {
		a := &accounts[i]
		if a.Account == ev.Account && a.Role == store.MailRoleAssistant {
			assistant = a
		}
		if a.Role == store.MailRolePersonal && strings.TrimSpace(a.Address) != "" {
			ownerAllowlist = append(ownerAllowlist, a.Address)
		}
	}
	if assistant == nil {
		w.complete(ctx, user, ev.ID, store.InboxEventStatusRejected, "assistant_account_missing", now)
		return
	}
	ownerAllowlist = append(ownerAllowlist, assistant.OwnerAddresses...)

	if reason, skip := CheckLoopAndAutomated(ev.RawMessage, assistant.Address); skip {
		w.log().InfoContext(ctx, "ignored automated/loop email", "event_id", ev.ID, "reason", reason)
		w.complete(ctx, user, ev.ID, store.InboxEventStatusIgnored, reason, now)
		return
	}

	verifiedFrom, reason, err := VerifyOwnerDKIM(ctx, ev.RawMessage, assistant.Address, ownerAllowlist, w.LookupTXT)
	if err != nil {
		var tf *TempFailError
		if errors.As(err, &tf) && ev.Attempts+1 < maxDKIMTempFailAttempts {
			nextRetry := now.Add(w.dkimRetryDelay(ev.Attempts))
			w.log().WarnContext(ctx, "dkim dns tempfail; requeueing", "event_id", ev.ID, "attempt", ev.Attempts+1, "next_retry", nextRetry)
			if rqErr := w.Store.RequeueEmailInboxEvent(ctx, user, ev.ID, nextRetry, reason); rqErr != nil {
				w.log().ErrorContext(ctx, "requeue inbox event failed", "event_id", ev.ID, "error", rqErr)
			}
			return
		}
		w.log().WarnContext(ctx, "dkim verification failed", "event_id", ev.ID, "reason", reason)
		w.complete(ctx, user, ev.ID, store.InboxEventStatusRejected, reason, now)
		return
	}
	if reason != "" {
		if reason == "sender_not_allowlisted" && w.Delegation != nil {
			if candidate := singleFromAddress(ev.RawMessage); candidate != "" {
				if contact, tcErr := w.Store.GetTrustedContact(ctx, user, candidate); tcErr == nil && contact.Enabled {
					// Re-verify aligned DKIM against the trusted contact's own address.
					if _, dkimReason, dkimErr := VerifyOwnerDKIM(ctx, ev.RawMessage, assistant.Address, []string{candidate}, w.LookupTXT); dkimErr == nil && dkimReason == "" {
						detail, detErr := w.loadIndexedDetail(ctx, user, ev)
						if detErr != nil {
							w.complete(ctx, user, ev.ID, store.InboxEventStatusFailed, "indexed_email_unavailable", now)
							return
						}
						turnCtx := ctx
						if w.DMContext != nil {
							if dmCtx, dmErr := w.DMContext(ctx, user); dmErr == nil {
								turnCtx = dmCtx
							}
						}
						if delErr := w.Delegation.HandleTrustedEmail(turnCtx, user, ev, *assistant, contact, detail); delErr != nil {
							w.log().WarnContext(ctx, "trusted delegation failed", "event_id", ev.ID, "error", delErr)
						}
						return
					}
				}
			}
		}
		w.log().WarnContext(ctx, "rejected unverified/non-owner email", "event_id", ev.ID, "reason", reason)
		w.complete(ctx, user, ev.ID, store.InboxEventStatusRejected, reason, now)
		return
	}

	detail, err := w.loadIndexedDetail(ctx, user, ev)
	if err != nil {
		w.log().WarnContext(ctx, "load indexed email failed", "event_id", ev.ID, "error", err)
		w.complete(ctx, user, ev.ID, store.InboxEventStatusFailed, "indexed_email_unavailable", now)
		return
	}

	threadKey := NormalizeThreadKey(detail.ReferencesIDs, detail.InReplyTo, detail.MessageID, ev.UIDValidity, ev.UID)
	conv, err := w.Store.EmailThreadConversation(ctx, user, threadKey)
	if err != nil {
		w.log().ErrorContext(ctx, "load email thread conversation failed", "event_id", ev.ID, "error", err)
		return
	}

	ownerText, dataPayload := FormatMixedTrustTurn(detail)
	turnCtx := ctx
	if w.DMContext != nil {
		if dmCtx, dmErr := w.DMContext(ctx, user); dmErr == nil {
			turnCtx = dmCtx
		}
	}

	reply, err := w.Agent.HandleEmailThread(turnCtx, conv.ID, conv.StartedAt, ownerText, dataPayload)
	if err != nil {
		w.log().ErrorContext(ctx, "email thread agent failed", "event_id", ev.ID, "error", err)
		w.complete(ctx, user, ev.ID, store.InboxEventStatusFailed, "agent_error", now)
		w.notifyUser(ctx, user, "Failed to process your email to nestor@. Please check Telegram or try again.")
		return
	}
	if strings.TrimSpace(reply) == "" {
		w.complete(ctx, user, ev.ID, store.InboxEventStatusProcessed, "empty_reply", now)
		return
	}

	w.sendThreadedReply(ctx, user, ev, *assistant, verifiedFrom, detail, reply)
}

func (w *Worker) loadIndexedDetail(ctx context.Context, user identity.UserID, ev store.EmailInboxEvent) (store.IndexedEmailDetail, error) {
	if ev.EmailMessageID != nil {
		return w.Store.GetIndexedEmailWithAttachments(ctx, user, *ev.EmailMessageID)
	}
	return store.IndexedEmailDetail{}, store.ErrIndexedEmailNotFound
}

func (w *Worker) sendThreadedReply(
	ctx context.Context,
	user identity.UserID,
	ev store.EmailInboxEvent,
	assistant store.MailAccount,
	verifiedFrom string,
	detail store.IndexedEmailDetail,
	reply string,
) {
	now := w.now()
	if assistant.MaxSendsPerHour > 0 {
		hCount, err := w.Store.CountMailSendsSince(ctx, user, assistant.Account, now.Add(-time.Hour))
		if err != nil {
			w.log().WarnContext(ctx, "count hourly mail sends failed", "event_id", ev.ID, "error", err)
			w.complete(ctx, user, ev.ID, store.InboxEventStatusFailed, "rate_limit_check_failed", now)
			return
		}
		if hCount >= assistant.MaxSendsPerHour {
			w.complete(ctx, user, ev.ID, store.InboxEventStatusFailed, "rate_limited", now)
			w.notifyUser(ctx, user, fmt.Sprintf("Hourly email reply cap (%d/h) reached for %s; reply not sent.", assistant.MaxSendsPerHour, assistant.Address))
			return
		}
	}
	if assistant.MaxSendsPerDay > 0 {
		dCount, err := w.Store.CountMailSendsSince(ctx, user, assistant.Account, now.Add(-24*time.Hour))
		if err != nil {
			w.log().WarnContext(ctx, "count daily mail sends failed", "event_id", ev.ID, "error", err)
			w.complete(ctx, user, ev.ID, store.InboxEventStatusFailed, "rate_limit_check_failed", now)
			return
		}
		if dCount >= assistant.MaxSendsPerDay {
			w.complete(ctx, user, ev.ID, store.InboxEventStatusFailed, "rate_limited", now)
			w.notifyUser(ctx, user, fmt.Sprintf("Daily email reply cap (%d/d) reached for %s; reply not sent.", assistant.MaxSendsPerDay, assistant.Address))
			return
		}
	}

	smtpCfg, err := w.openSMTPConfig(ctx, user, assistant)
	if err != nil {
		w.log().WarnContext(ctx, "open assistant smtp config failed", "event_id", ev.ID, "error", err)
		w.complete(ctx, user, ev.ID, store.InboxEventStatusFailed, "smtp_credential_missing", now)
		w.notifyUser(ctx, user, "Could not send email reply from nestor@: SMTP credentials are missing or invalid.")
		return
	}

	var refs []string
	for _, r := range detail.ReferencesIDs {
		if strings.TrimSpace(r) != "" {
			refs = append(refs, r)
		}
	}
	inReplyTo := strings.TrimSpace(detail.MessageID)
	raw, msgID, recipients, err := mail.ComposeMessage(mail.ComposeInput{
		FromAddress:   assistant.Address,
		FromName:      assistant.DisplayName,
		To:            []string{verifiedFrom},
		Subject:       ensureRePrefix(detail.Subject),
		Body:          reply,
		InReplyTo:     inReplyTo,
		References:    refs,
		AutoSubmitted: "auto-replied",
		Date:          now,
	})
	if err != nil {
		w.log().WarnContext(ctx, "compose threaded reply failed", "event_id", ev.ID, "error", err)
		w.complete(ctx, user, ev.ID, store.InboxEventStatusFailed, "compose_failed", now)
		w.notifyUser(ctx, user, "Could not compose email reply from nestor@.")
		return
	}

	if err := w.Store.MarkEmailInboxEventSending(ctx, user, ev.ID, now); err != nil {
		w.log().WarnContext(ctx, "mark reply_sending_at failed", "event_id", ev.ID, "error", err)
		return
	}

	sendReq := mail.SendRequest{
		From:       assistant.Address,
		Recipients: recipients,
		Raw:        raw,
		MessageID:  msgID,
	}
	delays := w.smtpRetryDelays()
	var sendErr error
	for attempt := 0; attempt <= len(delays); attempt++ {
		if _, sendErr = w.Provider.SendMessage(ctx, smtpCfg, sendReq); sendErr == nil {
			break
		}
		if attempt < len(delays) {
			timer := time.NewTimer(delays[attempt])
			select {
			case <-ctx.Done():
				timer.Stop()
				w.complete(ctx, user, ev.ID, store.InboxEventStatusFailed, "smtp_canceled", w.now())
				return
			case <-timer.C:
			}
		}
	}
	if sendErr != nil {
		w.log().WarnContext(ctx, "assistant smtp reply failed", "event_id", ev.ID, "error", sendErr)
		w.complete(ctx, user, ev.ID, store.InboxEventStatusFailed, "smtp_send_failed", w.now())
		w.notifyUser(ctx, user, "Failed to send email reply from nestor@ over SMTP.")
		return
	}

	sentAt := w.now()
	if err := w.Store.RecordMailSend(ctx, user, assistant.Account, sentAt); err != nil {
		w.log().ErrorContext(ctx, "record assistant mail send failed", "event_id", ev.ID, "error", err)
	}
	w.complete(ctx, user, ev.ID, store.InboxEventStatusProcessed, "", sentAt)
}

func (w *Worker) openSMTPConfig(ctx context.Context, user identity.UserID, acct store.MailAccount) (mail.SMTPConfig, error) {
	if w.Sealer == nil {
		return mail.SMTPConfig{}, errors.New("CREDENTIALS_KEY is not configured")
	}
	if strings.TrimSpace(acct.SMTPHost) == "" || acct.SMTPPort <= 0 || strings.TrimSpace(acct.SMTPUsername) == "" {
		return mail.SMTPConfig{}, errors.New("incomplete SMTP settings")
	}
	key := mail.SMTPCredentialKey(acct.Account)
	cred, err := w.Store.GetCredential(ctx, user, key)
	if err != nil {
		return mail.SMTPConfig{}, err
	}
	plain, err := w.Sealer.Open(user, key, cred.Ciphertext, cred.Nonce)
	if err != nil {
		return mail.SMTPConfig{}, err
	}
	return mail.SMTPConfig{
		Host:       acct.SMTPHost,
		Port:       acct.SMTPPort,
		TLSMode:    acct.SMTPTLS,
		Username:   acct.SMTPUsername,
		Secret:     string(plain),
		AuthMethod: mail.AuthPlain,
		TLSConfig:  w.TLSConfig,
	}, nil
}

func (w *Worker) complete(ctx context.Context, user identity.UserID, eventID int64, status, reason string, at time.Time) {
	if err := w.Store.CompleteEmailInboxEvent(ctx, user, eventID, status, reason, at); err != nil {
		w.log().ErrorContext(ctx, "complete email inbox event failed", "event_id", eventID, "status", status, "error", err)
	}
}

func (w *Worker) notifyUser(ctx context.Context, user identity.UserID, text string) {
	if w.Notifier == nil {
		return
	}
	if err := w.Notifier.NotifyUser(ctx, user, text); err != nil {
		w.log().WarnContext(ctx, "notify user failed", "error", err)
	}
}

func singleFromAddress(raw []byte) string {
	msg, err := netmail.ReadMessage(bytes.NewReader(raw))
	if err != nil {
		return ""
	}
	addrs, err := netmail.ParseAddressList(strings.TrimSpace(msg.Header.Get("From")))
	if err != nil || len(addrs) != 1 {
		return ""
	}
	return strings.ToLower(strings.TrimSpace(addrs[0].Address))
}

func ensureRePrefix(subject string) string {
	trimmed := strings.TrimSpace(subject)
	if trimmed == "" {
		return "Re: nestor"
	}
	if len(trimmed) >= 3 && strings.EqualFold(trimmed[:3], "Re:") {
		return trimmed
	}
	return "Re: " + trimmed
}
