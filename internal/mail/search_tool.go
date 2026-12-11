package mail

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/epierre/nestor/internal/credentials"
	"github.com/epierre/nestor/internal/identity"
	"github.com/epierre/nestor/internal/store"
	"github.com/epierre/nestor/internal/tools"
)

const (
	defaultSearchLimit   = 10
	maxSearchLimit       = 30
	maxSearchQueries     = 6
	maxSearchQueryRunes  = 200
	maxSearchFilterRunes = 200
	maxSearchLabels      = 10
)

type searchQueryArg struct {
	Lang string `json:"lang"`
	Q    string `json:"q"`
}

type searchArgs struct {
	Queries       []searchQueryArg `json:"queries"`
	Account       string           `json:"account"`
	Folder        string           `json:"folder"`
	From          string           `json:"from"`
	To            string           `json:"to"`
	After         string           `json:"after"`
	Before        string           `json:"before"`
	HasAttachment *bool            `json:"has_attachment"`
	Filename      string           `json:"filename"`
	Labels        []string         `json:"labels"`
	Limit         int              `json:"limit"`
}

type searchTool struct {
	st     Store
	sealer *credentials.Sealer
	loc    *time.Location
}

func (t *searchTool) Name() string { return "mail_search" }

func (t *searchTool) Description() string {
	return "Searches the owner's locally indexed emails and text attachments across French (fr), English (en), and German (de). " +
		"When the user searches in one language, expand their intent into equivalent queries across fr, en, and de " +
		"(including common German compound or root variants, e.g. Stromrechnung and Rechnung) in a single queries array."
}

func (t *searchTool) Schema() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"properties": {
			"queries": {
				"type": "array",
				"maxItems": 6,
				"items": {
					"type": "object",
					"properties": {
						"lang": {"type": "string", "enum": ["en", "fr", "de", "simple"]},
						"q": {"type": "string", "minLength": 1, "maxLength": 200}
					},
					"required": ["lang", "q"],
					"additionalProperties": false
				}
			},
			"account": {"type": "string", "minLength": 1, "maxLength": 32},
			"folder": {"type": "string", "minLength": 1, "maxLength": 200},
			"from": {"type": "string", "minLength": 1, "maxLength": 200},
			"to": {"type": "string", "minLength": 1, "maxLength": 200},
			"after": {"type": "string", "minLength": 1, "maxLength": 64},
			"before": {"type": "string", "minLength": 1, "maxLength": 64},
			"has_attachment": {"type": "boolean"},
			"filename": {"type": "string", "minLength": 1, "maxLength": 200},
			"labels": {
				"type": "array",
				"maxItems": 10,
				"items": {"type": "string", "minLength": 1, "maxLength": 64}
			},
			"limit": {"type": "integer", "minimum": 1, "maximum": 30}
		},
		"additionalProperties": false
	}`)
}

func (t *searchTool) Risk() tools.Risk { return tools.RiskRead }

func (t *searchTool) Preview(json.RawMessage) (string, error) {
	return "Search indexed emails", nil
}

func (t *searchTool) EnabledFor(ctx context.Context, user identity.UserID) bool {
	return userHasIMAPCredential(ctx, t.st, t.sealer, user)
}

func (t *searchTool) Execute(ctx context.Context, args json.RawMessage) (tools.Result, error) {
	user, err := identity.UserFrom(ctx)
	if err != nil {
		return tools.Result{}, err
	}
	var a searchArgs
	if err := decodeArgs(args, &a); err != nil {
		return tools.Result{}, err
	}
	filter, err := buildSearchFilter(a, t.loc)
	if err != nil {
		return tools.Result{}, err
	}

	hits, err := t.st.SearchIndexedMail(ctx, user, filter)
	if err != nil {
		return tools.Result{}, err
	}
	if len(hits) == 0 {
		return tools.Result{Content: "No indexed emails matched."}, nil
	}

	var b strings.Builder
	for i, h := range hits {
		if i > 0 {
			b.WriteString("\n\n")
		}
		flags := strings.Join(sanitizeSlice(h.Flags), ",")
		if flags == "" {
			flags = "(none)"
		}
		fmt.Fprintf(&b, "[uid=%d uidvalidity=%d account=%s folder=%s date=%s flags=%s]\nFrom: %s\nSubject: %s",
			h.UID,
			h.UIDValidity,
			SanitizeText(h.Account),
			SanitizeText(h.Folder),
			h.SentAt.In(t.loc).Format("2006-01-02"),
			flags,
			SanitizeText(h.From),
			SanitizeText(h.Subject),
		)
		if len(h.To) > 0 {
			fmt.Fprintf(&b, "\nTo: %s", strings.Join(sanitizeSlice(h.To), ", "))
		}
		if snip := strings.TrimSpace(SanitizeText(h.BodySnippet)); snip != "" {
			fmt.Fprintf(&b, "\nSnippet: %s", snip)
		}
		for _, att := range h.Attachments {
			fname := SanitizeText(att.Filename)
			mime := SanitizeText(att.MIMEType)
			partID := SanitizeText(att.PartID)
			if att.Matched {
				if snip := strings.TrimSpace(SanitizeText(att.Snippet)); snip != "" {
					fmt.Fprintf(&b, "\nmatched in attachment %q (%s): %s [part_id=%s size_bytes=%d]", fname, mime, snip, partID, att.SizeBytes)
				} else {
					fmt.Fprintf(&b, "\nmatched in attachment %q (%s) [part_id=%s size_bytes=%d]", fname, mime, partID, att.SizeBytes)
				}
			} else {
				fmt.Fprintf(&b, "\nAttachment: %s (%s, %s) [part_id=%s size_bytes=%d]", fname, mime, SanitizeText(att.ExtractionStatus), partID, att.SizeBytes)
			}
		}
	}
	out, truncated := TruncateOutput(b.String(), MaxOutputBytes)
	return tools.Result{Content: out, Truncated: truncated}, nil
}

func sanitizeSlice(in []string) []string {
	out := make([]string, 0, len(in))
	for _, s := range in {
		if cleaned := strings.TrimSpace(SanitizeText(s)); cleaned != "" {
			out = append(out, cleaned)
		}
	}
	return out
}

func buildSearchFilter(a searchArgs, loc *time.Location) (store.MailSearchFilter, error) {
	if loc == nil {
		loc = time.UTC
	}
	if len(a.Queries) > maxSearchQueries {
		return store.MailSearchFilter{}, fmt.Errorf("%w: at most %d queries allowed", tools.ErrValidation, maxSearchQueries)
	}
	var queries []store.MailSearchQuery
	for _, q := range a.Queries {
		lang, ok := normalizeToolSearchLang(q.Lang)
		if !ok {
			return store.MailSearchFilter{}, fmt.Errorf("%w: invalid query lang %q (must be en, fr, de, or simple)", tools.ErrValidation, q.Lang)
		}
		text := strings.TrimSpace(q.Q)
		if text == "" || strings.ContainsAny(text, "\r\n\x00") || utf8.RuneCountInString(text) > maxSearchQueryRunes {
			return store.MailSearchFilter{}, fmt.Errorf("%w: query text must be 1..%d single-line characters", tools.ErrValidation, maxSearchQueryRunes)
		}
		queries = append(queries, store.MailSearchQuery{Lang: lang, Query: text})
	}

	var account string
	if acct := strings.TrimSpace(a.Account); acct != "" {
		if err := ValidateAccountSlug(acct); err != nil {
			return store.MailSearchFilter{}, fmt.Errorf("%w: %v", tools.ErrValidation, err)
		}
		account = acct
	}

	var folder string
	if strings.TrimSpace(a.Folder) != "" {
		f, err := normalizeFolder(a.Folder)
		if err != nil {
			return store.MailSearchFilter{}, err
		}
		folder = f
	}

	from, err := normalizeFilterText("from", a.From)
	if err != nil {
		return store.MailSearchFilter{}, err
	}
	to, err := normalizeFilterText("to", a.To)
	if err != nil {
		return store.MailSearchFilter{}, err
	}
	filename, err := normalizeFilterText("filename", a.Filename)
	if err != nil {
		return store.MailSearchFilter{}, err
	}

	after, err := parseSearchBound(a.After, loc, false)
	if err != nil {
		return store.MailSearchFilter{}, fmt.Errorf("%w: after: %v", tools.ErrValidation, err)
	}
	before, err := parseSearchBound(a.Before, loc, true)
	if err != nil {
		return store.MailSearchFilter{}, fmt.Errorf("%w: before: %v", tools.ErrValidation, err)
	}
	if after != nil && before != nil && !after.Before(*before) {
		return store.MailSearchFilter{}, fmt.Errorf("%w: after must be earlier than before", tools.ErrValidation)
	}

	if len(a.Labels) > maxSearchLabels {
		return store.MailSearchFilter{}, fmt.Errorf("%w: at most %d labels allowed", tools.ErrValidation, maxSearchLabels)
	}
	var labels []string
	for _, raw := range a.Labels {
		lbl := strings.TrimSpace(raw)
		if !isValidSearchLabel(lbl) {
			return store.MailSearchFilter{}, fmt.Errorf("%w: invalid label %q", tools.ErrValidation, raw)
		}
		labels = append(labels, lbl)
	}

	if len(queries) == 0 && from == "" && to == "" && after == nil && before == nil &&
		a.HasAttachment == nil && filename == "" && len(labels) == 0 {
		return store.MailSearchFilter{}, fmt.Errorf("%w: at least one search query or filter is required", tools.ErrValidation)
	}

	limit := a.Limit
	if limit <= 0 {
		limit = defaultSearchLimit
	} else if limit > maxSearchLimit {
		limit = maxSearchLimit
	}

	return store.MailSearchFilter{
		Queries:       queries,
		Account:       account,
		Folder:        folder,
		From:          from,
		To:            to,
		After:         after,
		Before:        before,
		HasAttachment: a.HasAttachment,
		Filename:      filename,
		Labels:        labels,
		Limit:         limit,
	}, nil
}

func normalizeToolSearchLang(lang string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(lang)) {
	case "fr", "french":
		return "french", true
	case "en", "english":
		return "english", true
	case "de", "german":
		return "german", true
	case "simple":
		return "simple", true
	default:
		return "", false
	}
}

func normalizeFilterText(field, raw string) (string, error) {
	if strings.ContainsAny(raw, "\r\n\x00") {
		return "", fmt.Errorf("%w: %s contains invalid control characters", tools.ErrValidation, field)
	}
	s := strings.TrimSpace(raw)
	if utf8.RuneCountInString(s) > maxSearchFilterRunes {
		return "", fmt.Errorf("%w: %s must be at most %d characters", tools.ErrValidation, field, maxSearchFilterRunes)
	}
	return s, nil
}

func parseSearchBound(raw string, loc *time.Location, exclusiveEndOfDay bool) (*time.Time, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return nil, nil
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return &t, nil
	}
	if d, err := time.ParseInLocation("2006-01-02", s, loc); err == nil {
		if exclusiveEndOfDay {
			d = d.AddDate(0, 0, 1)
		}
		return &d, nil
	}
	return nil, fmt.Errorf("expected RFC 3339 timestamp or YYYY-MM-DD date, got %q", raw)
}

func isValidSearchLabel(lbl string) bool {
	switch lbl {
	case `\Seen`, `\Flagged`, `\Answered`, `\Draft`:
		return true
	default:
		return ValidateLabel(lbl) == nil
	}
}
