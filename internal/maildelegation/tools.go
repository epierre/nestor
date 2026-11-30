// Package maildelegation implements the strictly isolated Tier 2 receptionist mode for
// allowlisted external contacts emailing nestor@.
package maildelegation

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/epierre/nestor/internal/credentials"
	"github.com/epierre/nestor/internal/identity"
	"github.com/epierre/nestor/internal/mail"
	"github.com/epierre/nestor/internal/store"
	"github.com/epierre/nestor/internal/tools"
)

const (
	maxThreadReplies = 5
	workdayStartHour = 8
	workdayEndHour   = 18
	maxFreeBusyDays  = 14
)

// BusyWindow is a stripped calendar busy interval with zero private metadata.
type BusyWindow struct {
	Start time.Time
	End   time.Time
}

// CalendarEventInput describes a meeting to create once approved by the owner in Telegram.
type CalendarEventInput struct {
	Start       time.Time
	End         time.Time
	Title       string
	Description string
	Attendee    string
}

// CalendarAdapter abstracts calendar free/busy lookup and event creation.
type CalendarAdapter interface {
	ListBusyWindows(ctx context.Context, user identity.UserID, start, end time.Time) ([]BusyWindow, error)
	CreateEvent(ctx context.Context, user identity.UserID, ev CalendarEventInput) error
}

// ReceptionistContext binds a Tier 2 receptionist turn to the DKIM-verified contact and thread.
type ReceptionistContext struct {
	Contact          store.TrustedEmailContact
	AssistantAccount store.MailAccount
	ThreadKey        string
	MessageID        string
	References       []string
	Subject          string
	ReplySent        *bool
}

type receptionistKey struct{}

// WithReceptionistContext attaches rc to ctx.
func WithReceptionistContext(ctx context.Context, rc ReceptionistContext) context.Context {
	return context.WithValue(ctx, receptionistKey{}, rc)
}

func receptionistFrom(ctx context.Context) (ReceptionistContext, bool) {
	rc, ok := ctx.Value(receptionistKey{}).(ReceptionistContext)
	return rc, ok
}

func contactHasCap(c store.TrustedEmailContact, capName string) bool {
	return c.Enabled && slices.Contains(c.Capabilities, capName)
}

// UserNotifier sends operational alerts to the owner's Telegram DM.
type UserNotifier interface {
	NotifyUser(ctx context.Context, user identity.UserID, text string) error
}

// ReceptionistDeps configures the restricted receptionist tool registry.
type ReceptionistDeps struct {
	Store    store.Store
	Sealer   *credentials.Sealer
	Provider mail.Provider
	Calendar CalendarAdapter
	Notifier UserNotifier
	Loc      *time.Location
	Now      func() time.Time
}

// NewReceptionistRegistry returns a dedicated tools.Registry containing ONLY the 4 code-enforced
// receptionist tools (never personal mail, Drive, Docs, Contacts, people, skills, or web_search).
func NewReceptionistRegistry(deps ReceptionistDeps) *tools.Registry {
	if deps.Loc == nil {
		deps.Loc = time.UTC
	}
	if deps.Now == nil {
		deps.Now = time.Now
	}
	reg := tools.NewRegistry()
	_ = reg.Register(&freeBusyTool{deps: deps})
	_ = reg.Register(&proposeMeetingTool{deps: deps})
	_ = reg.Register(&intakeAddTool{deps: deps})
	_ = reg.Register(&replyThreadTool{deps: deps})
	return reg
}

// --- 1. calendar_free_busy (RiskRead) ---

type freeBusyTool struct{ deps ReceptionistDeps }

func (t *freeBusyTool) Name() string { return "calendar_free_busy" }
func (t *freeBusyTool) Description() string {
	return "Checks bare busy and free time windows within working hours (08:00-18:00) for a date range (max 14 days). Returns no event titles, descriptions, or attendees."
}
func (t *freeBusyTool) Schema() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"properties": {
			"start_date": {"type": "string", "description": "YYYY-MM-DD"},
			"end_date":   {"type": "string", "description": "YYYY-MM-DD"}
		},
		"required": ["start_date", "end_date"],
		"additionalProperties": false
	}`)
}
func (t *freeBusyTool) Risk() tools.Risk { return tools.RiskRead }
func (t *freeBusyTool) Preview(json.RawMessage) (string, error) {
	return "Check calendar free/busy", nil
}
func (t *freeBusyTool) EnabledFor(ctx context.Context, _ identity.UserID) bool {
	rc, ok := receptionistFrom(ctx)
	return ok && contactHasCap(rc.Contact, store.CapabilityScheduleMeeting)
}

func (t *freeBusyTool) Execute(ctx context.Context, args json.RawMessage) (tools.Result, error) {
	user, err := identity.UserFrom(ctx)
	if err != nil {
		return tools.Result{}, err
	}
	var in struct {
		StartDate string `json:"start_date"`
		EndDate   string `json:"end_date"`
	}
	if err := json.Unmarshal(args, &in); err != nil {
		return tools.Result{}, fmt.Errorf("%w: %v", tools.ErrValidation, err)
	}
	startDay, err := time.ParseInLocation("2006-01-02", strings.TrimSpace(in.StartDate), t.deps.Loc)
	if err != nil {
		return tools.Result{}, fmt.Errorf("%w: invalid start_date (want YYYY-MM-DD)", tools.ErrValidation)
	}
	endDay, err := time.ParseInLocation("2006-01-02", strings.TrimSpace(in.EndDate), t.deps.Loc)
	if err != nil {
		return tools.Result{}, fmt.Errorf("%w: invalid end_date (want YYYY-MM-DD)", tools.ErrValidation)
	}
	if endDay.Before(startDay) || endDay.Sub(startDay) > maxFreeBusyDays*24*time.Hour {
		return tools.Result{}, fmt.Errorf("%w: date range must be 0..14 days", tools.ErrValidation)
	}
	if t.deps.Calendar == nil {
		return tools.Result{Content: "Calendar unavailable right now; apologize and record an intake request for the owner."}, nil
	}
	rangeStart := time.Date(startDay.Year(), startDay.Month(), startDay.Day(), 0, 0, 0, 0, t.deps.Loc)
	rangeEnd := time.Date(endDay.Year(), endDay.Month(), endDay.Day(), 23, 59, 59, 0, t.deps.Loc)
	busy, err := t.deps.Calendar.ListBusyWindows(ctx, user, rangeStart, rangeEnd)
	if err != nil {
		return tools.Result{Content: "Calendar temporarily unavailable; apologize and record an intake request for the owner."}, nil
	}

	var b strings.Builder
	fmt.Fprintf(&b, "Timezone: %s (working hours %02d:00-%02d:00)\n", t.deps.Loc.String(), workdayStartHour, workdayEndHour)
	for day := startDay; !day.After(endDay); day = day.AddDate(0, 0, 1) {
		winStart := time.Date(day.Year(), day.Month(), day.Day(), workdayStartHour, 0, 0, 0, t.deps.Loc)
		winEnd := time.Date(day.Year(), day.Month(), day.Day(), workdayEndHour, 0, 0, 0, t.deps.Loc)
		free, dayBusy := computeFreeAndBusy(winStart, winEnd, busy, t.deps.Loc)
		fmt.Fprintf(&b, "%s:\n", day.Format("2006-01-02 (Mon)"))
		if len(dayBusy) == 0 {
			b.WriteString("  Busy: none\n")
		} else {
			b.WriteString("  Busy: " + formatWindows(dayBusy) + "\n")
		}
		if len(free) == 0 {
			b.WriteString("  Free: none\n")
		} else {
			b.WriteString("  Free: " + formatWindows(free) + "\n")
		}
	}
	return tools.Result{Content: strings.TrimSpace(b.String())}, nil
}

func computeFreeAndBusy(winStart, winEnd time.Time, all []BusyWindow, loc *time.Location) (free, busy []BusyWindow) {
	for _, w := range all {
		s := w.Start.In(loc)
		e := w.End.In(loc)
		if !e.After(winStart) || !s.Before(winEnd) {
			continue
		}
		if s.Before(winStart) {
			s = winStart
		}
		if e.After(winEnd) {
			e = winEnd
		}
		busy = append(busy, BusyWindow{Start: s, End: e})
	}
	slices.SortFunc(busy, func(a, b BusyWindow) int {
		return a.Start.Compare(b.Start)
	})
	var merged []BusyWindow
	for _, w := range busy {
		if len(merged) == 0 || w.Start.After(merged[len(merged)-1].End) {
			merged = append(merged, w)
			continue
		}
		if w.End.After(merged[len(merged)-1].End) {
			merged[len(merged)-1].End = w.End
		}
	}
	cursor := winStart
	for _, w := range merged {
		if w.Start.After(cursor) {
			free = append(free, BusyWindow{Start: cursor, End: w.Start})
		}
		if w.End.After(cursor) {
			cursor = w.End
		}
	}
	if cursor.Before(winEnd) {
		free = append(free, BusyWindow{Start: cursor, End: winEnd})
	}
	return free, merged
}

func formatWindows(ws []BusyWindow) string {
	parts := make([]string, 0, len(ws))
	for _, w := range ws {
		parts = append(parts, fmt.Sprintf("%s-%s", w.Start.Format("15:04"), w.End.Format("15:04")))
	}
	return strings.Join(parts, ", ")
}

// --- 2. propose_trusted_meeting (RiskCritical — Decision B1) ---

type proposeMeetingArgs struct {
	Start            string `json:"start"`
	End              string `json:"end"`
	Title            string `json:"title"`
	ConfirmationNote string `json:"confirmation_note"`
	ContactEmail     string `json:"contact_email"`
	Account          string `json:"account"`
	ThreadKey        string `json:"thread_key"`
}

type proposeMeetingTool struct{ deps ReceptionistDeps }

func (t *proposeMeetingTool) Name() string { return "propose_trusted_meeting" }
func (t *proposeMeetingTool) Description() string {
	return "Proposes a calendar meeting booking with the trusted contact for owner approval in Telegram (Decision B1). On approval, books the calendar event and emails confirmation in-thread. Must pass the current contact_email, account, and thread_key."
}
func (t *proposeMeetingTool) Schema() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"properties": {
			"start":             {"type": "string", "description": "RFC 3339 start time"},
			"end":               {"type": "string", "description": "RFC 3339 end time"},
			"title":             {"type": "string", "minLength": 1, "maxLength": 120},
			"confirmation_note": {"type": "string", "minLength": 1, "maxLength": 500},
			"contact_email":     {"type": "string", "minLength": 3, "maxLength": 254},
			"account":           {"type": "string", "minLength": 1, "maxLength": 32},
			"thread_key":        {"type": "string", "minLength": 1, "maxLength": 512}
		},
		"required": ["start", "end", "title", "confirmation_note", "contact_email", "account", "thread_key"],
		"additionalProperties": false
	}`)
}
func (t *proposeMeetingTool) Risk() tools.Risk { return tools.RiskCritical }
func (t *proposeMeetingTool) EnabledFor(ctx context.Context, _ identity.UserID) bool {
	rc, ok := receptionistFrom(ctx)
	return ok && contactHasCap(rc.Contact, store.CapabilityScheduleMeeting)
}

func (t *proposeMeetingTool) Preview(args json.RawMessage) (string, error) {
	var a proposeMeetingArgs
	_ = json.Unmarshal(args, &a)
	return fmt.Sprintf("Book meeting %q with %s (%s - %s)", a.Title, a.ContactEmail, a.Start, a.End), nil
}

func (t *proposeMeetingTool) PreviewFor(ctx context.Context, args json.RawMessage) (string, error) {
	rc, ok := receptionistFrom(ctx)
	if !ok {
		return "", fmt.Errorf("%w: missing receptionist context", tools.ErrValidation)
	}
	var a proposeMeetingArgs
	if err := json.Unmarshal(args, &a); err != nil {
		return "", fmt.Errorf("%w: %v", tools.ErrValidation, err)
	}
	if !strings.EqualFold(strings.TrimSpace(a.ContactEmail), rc.Contact.Email) ||
		strings.TrimSpace(a.Account) != rc.AssistantAccount.Account ||
		strings.TrimSpace(a.ThreadKey) != rc.ThreadKey {
		return "", fmt.Errorf("%w: contact_email, account, and thread_key must match current trusted thread", tools.ErrValidation)
	}
	start, err := time.Parse(time.RFC3339, strings.TrimSpace(a.Start))
	if err != nil {
		return "", fmt.Errorf("%w: invalid start RFC 3339 timestamp", tools.ErrValidation)
	}
	end, err := time.Parse(time.RFC3339, strings.TrimSpace(a.End))
	if err != nil || !end.After(start) {
		return "", fmt.Errorf("%w: end must be RFC 3339 after start", tools.ErrValidation)
	}
	contactLabel := rc.Contact.Email
	if rc.Contact.DisplayName != "" {
		contactLabel = fmt.Sprintf("%s <%s>", rc.Contact.DisplayName, rc.Contact.Email)
	}
	return fmt.Sprintf(
		"Book trusted meeting:\nContact: %s\nWhen: %s -> %s\nTitle: %s\nConfirm reply: %s",
		contactLabel,
		start.In(t.deps.Loc).Format("Mon 2006-01-02 15:04 MST"),
		end.In(t.deps.Loc).Format("15:04 MST"),
		strings.TrimSpace(a.Title),
		strings.TrimSpace(a.ConfirmationNote),
	), nil
}

func (t *proposeMeetingTool) Execute(ctx context.Context, args json.RawMessage) (tools.Result, error) {
	user, err := identity.UserFrom(ctx)
	if err != nil {
		return tools.Result{}, err
	}
	var a proposeMeetingArgs
	if err := json.Unmarshal(args, &a); err != nil {
		return tools.Result{}, fmt.Errorf("%w: %v", tools.ErrValidation, err)
	}
	start, err := time.Parse(time.RFC3339, strings.TrimSpace(a.Start))
	if err != nil {
		return tools.Result{}, fmt.Errorf("%w: invalid start", tools.ErrValidation)
	}
	end, err := time.Parse(time.RFC3339, strings.TrimSpace(a.End))
	if err != nil || !end.After(start) {
		return tools.Result{}, fmt.Errorf("%w: invalid end", tools.ErrValidation)
	}

	contact, err := t.deps.Store.GetTrustedContact(ctx, user, a.ContactEmail)
	if err != nil || !contact.Enabled || !contactHasCap(contact, store.CapabilityScheduleMeeting) {
		return tools.Result{}, errors.New("trusted contact is no longer enabled for scheduling")
	}
	acct, err := t.deps.Store.GetMailAccount(ctx, user, a.Account)
	if err != nil || acct.Role != store.MailRoleAssistant {
		return tools.Result{}, errors.New("assistant mail account not available")
	}
	if t.deps.Calendar == nil {
		return tools.Result{}, errors.New("calendar integration is not configured")
	}
	if err := t.deps.Calendar.CreateEvent(ctx, user, CalendarEventInput{
		Start:       start,
		End:         end,
		Title:       strings.TrimSpace(a.Title),
		Description: strings.TrimSpace(a.ConfirmationNote),
		Attendee:    contact.Email,
	}); err != nil {
		return tools.Result{}, fmt.Errorf("create calendar event: %w", err)
	}

	if err := sendTrustedThreadEmail(t.deps, ctx, user, acct, contact, a.ThreadKey, "", nil, "Meeting confirmed: "+strings.TrimSpace(a.Title), strings.TrimSpace(a.ConfirmationNote)); err != nil {
		return tools.Result{Content: fmt.Sprintf("Calendar event %q booked, but confirmation email failed: %v", a.Title, err)}, nil
	}
	return tools.Result{Content: fmt.Sprintf("Booked meeting %q and sent confirmation to %s", a.Title, contact.Email)}, nil
}

// --- 3. intake_add_request (RiskReversible) ---

type intakeAddTool struct{ deps ReceptionistDeps }

func (t *intakeAddTool) Name() string { return "intake_add_request" }
func (t *intakeAddTool) Description() string {
	return "Records an out-of-scope request from the trusted contact as a task for the owner's next Telegram interaction."
}
func (t *intakeAddTool) Schema() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"properties": {
			"summary": {"type": "string", "minLength": 1, "maxLength": 160}
		},
		"required": ["summary"],
		"additionalProperties": false
	}`)
}
func (t *intakeAddTool) Risk() tools.Risk { return tools.RiskReversible }
func (t *intakeAddTool) Preview(json.RawMessage) (string, error) {
	return "Record trusted contact intake request", nil
}
func (t *intakeAddTool) EnabledFor(ctx context.Context, _ identity.UserID) bool {
	rc, ok := receptionistFrom(ctx)
	return ok && contactHasCap(rc.Contact, store.CapabilityIntakeRequest)
}

func (t *intakeAddTool) Execute(ctx context.Context, args json.RawMessage) (tools.Result, error) {
	user, err := identity.UserFrom(ctx)
	if err != nil {
		return tools.Result{}, err
	}
	rc, ok := receptionistFrom(ctx)
	if !ok {
		return tools.Result{}, errors.New("missing receptionist context")
	}
	var in struct {
		Summary string `json:"summary"`
	}
	if err := json.Unmarshal(args, &in); err != nil {
		return tools.Result{}, fmt.Errorf("%w: %v", tools.ErrValidation, err)
	}
	summary := mail.SanitizeText(strings.TrimSpace(in.Summary))
	if summary == "" {
		return tools.Result{}, fmt.Errorf("%w: summary must not be empty", tools.ErrValidation)
	}
	label := rc.Contact.DisplayName
	if label == "" {
		label = rc.Contact.Email
	}
	ref := rc.MessageID
	if ref == "" {
		ref = rc.ThreadKey
	}
	if len(ref) > 40 {
		ref = ref[:40]
	}
	title := fmt.Sprintf("[From %s] %s (thread %s)", label, summary, ref)
	if len([]rune(title)) > 200 {
		title = string([]rune(title)[:200])
	}
	added, err := t.deps.Store.AddTask(ctx, user, store.Task{Title: title})
	if err != nil {
		return tools.Result{}, err
	}
	return tools.Result{Content: fmt.Sprintf("Recorded intake task #%d for the owner.", added.ID)}, nil
}

// --- 4. nestor_reply_thread (RiskReversible, recipient-locked) ---

type replyThreadTool struct{ deps ReceptionistDeps }

func (t *replyThreadTool) Name() string { return "nestor_reply_thread" }
func (t *replyThreadTool) Description() string {
	return "Sends a threaded email reply from nestor@ strictly to the verified sender of the current email thread."
}
func (t *replyThreadTool) Schema() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"properties": {
			"body": {"type": "string", "minLength": 1, "maxLength": 4000}
		},
		"required": ["body"],
		"additionalProperties": false
	}`)
}
func (t *replyThreadTool) Risk() tools.Risk { return tools.RiskReversible }
func (t *replyThreadTool) Preview(json.RawMessage) (string, error) {
	return "Reply to trusted contact in thread", nil
}
func (t *replyThreadTool) EnabledFor(ctx context.Context, _ identity.UserID) bool {
	rc, ok := receptionistFrom(ctx)
	return ok && rc.Contact.Enabled
}

func (t *replyThreadTool) Execute(ctx context.Context, args json.RawMessage) (tools.Result, error) {
	user, err := identity.UserFrom(ctx)
	if err != nil {
		return tools.Result{}, err
	}
	rc, ok := receptionistFrom(ctx)
	if !ok {
		return tools.Result{}, errors.New("missing receptionist context")
	}
	var in struct {
		Body string `json:"body"`
	}
	if err := json.Unmarshal(args, &in); err != nil {
		return tools.Result{}, fmt.Errorf("%w: %v", tools.ErrValidation, err)
	}
	body := strings.TrimSpace(in.Body)
	if body == "" {
		return tools.Result{}, fmt.Errorf("%w: body must not be empty", tools.ErrValidation)
	}
	subj := ensureRe(rc.Subject)
	if err := sendTrustedThreadEmail(t.deps, ctx, user, rc.AssistantAccount, rc.Contact, rc.ThreadKey, rc.MessageID, rc.References, subj, body); err != nil {
		return tools.Result{}, err
	}
	if rc.ReplySent != nil {
		*rc.ReplySent = true
	}
	return tools.Result{Content: fmt.Sprintf("Sent threaded reply to %s.", rc.Contact.Email)}, nil
}

func sendTrustedThreadEmail(
	deps ReceptionistDeps,
	ctx context.Context,
	user identity.UserID,
	acct store.MailAccount,
	contact store.TrustedEmailContact,
	threadKey string,
	inReplyTo string,
	refs []string,
	subject string,
	body string,
) error {
	now := time.Now().UTC()
	if deps.Now != nil {
		now = deps.Now().UTC()
	}
	if contact.MaxRepliesPerDay > 0 {
		n, err := deps.Store.CountTrustedContactSendsSince(ctx, user, contact.Email, now.Add(-24*time.Hour))
		if err != nil {
			return err
		}
		if n >= contact.MaxRepliesPerDay {
			notifyCap(deps, ctx, user, fmt.Sprintf("Daily reply cap (%d/d) reached for trusted contact %s.", contact.MaxRepliesPerDay, contact.Email))
			return fmt.Errorf("daily reply cap reached for %s", contact.Email)
		}
	}
	threadCount, err := deps.Store.CountTrustedThreadReplies(ctx, user, contact.Email, threadKey)
	if err != nil {
		return err
	}
	if threadCount >= maxThreadReplies {
		notifyCap(deps, ctx, user, fmt.Sprintf("Thread reply cap (%d) reached for trusted contact %s.", maxThreadReplies, contact.Email))
		return fmt.Errorf("max replies per thread (%d) reached", maxThreadReplies)
	}
	if acct.MaxSendsPerHour > 0 {
		hCount, err := deps.Store.CountMailSendsSince(ctx, user, acct.Account, now.Add(-time.Hour))
		if err != nil {
			return err
		}
		if hCount >= acct.MaxSendsPerHour {
			return fmt.Errorf("assistant hourly send cap reached")
		}
	}
	if acct.MaxSendsPerDay > 0 {
		dCount, err := deps.Store.CountMailSendsSince(ctx, user, acct.Account, now.Add(-24*time.Hour))
		if err != nil {
			return err
		}
		if dCount >= acct.MaxSendsPerDay {
			return fmt.Errorf("assistant daily send cap reached")
		}
	}

	if deps.Sealer == nil {
		return errors.New("CREDENTIALS_KEY is not configured")
	}
	key := mail.SMTPCredentialKey(acct.Account)
	cred, err := deps.Store.GetCredential(ctx, user, key)
	if err != nil {
		return fmt.Errorf("read %s: %w", key, err)
	}
	plain, err := deps.Sealer.Open(user, key, cred.Ciphertext, cred.Nonce)
	if err != nil {
		return fmt.Errorf("decrypt %s: %w", key, err)
	}
	smtpCfg := mail.SMTPConfig{
		Host:       acct.SMTPHost,
		Port:       acct.SMTPPort,
		TLSMode:    acct.SMTPTLS,
		Username:   acct.SMTPUsername,
		Secret:     string(plain),
		AuthMethod: mail.AuthPlain,
	}

	raw, msgID, recipients, err := mail.ComposeMessage(mail.ComposeInput{
		FromAddress:   acct.Address,
		FromName:      acct.DisplayName,
		To:            []string{contact.Email}, // Recipient locked in Go code to verified sender.
		Subject:       subject,
		Body:          body,
		InReplyTo:     inReplyTo,
		References:    refs,
		AutoSubmitted: "auto-replied",
		Date:          now,
	})
	if err != nil {
		return err
	}
	if _, err := deps.Provider.SendMessage(ctx, smtpCfg, mail.SendRequest{
		From:       acct.Address,
		Recipients: recipients,
		Raw:        raw,
		MessageID:  msgID,
	}); err != nil {
		return err
	}
	_ = deps.Store.RecordMailSend(ctx, user, acct.Account, now)
	_ = deps.Store.RecordTrustedContactSend(ctx, user, contact.Email, threadKey, now)
	return nil
}

func notifyCap(deps ReceptionistDeps, ctx context.Context, user identity.UserID, msg string) {
	if deps.Notifier != nil {
		_ = deps.Notifier.NotifyUser(ctx, user, msg)
	}
}

func ensureRe(subject string) string {
	trimmed := strings.TrimSpace(subject)
	if trimmed == "" {
		return "Re: nestor"
	}
	if len(trimmed) >= 3 && strings.EqualFold(trimmed[:3], "Re:") {
		return trimmed
	}
	return "Re: " + trimmed
}
