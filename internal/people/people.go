// Package people provides built-in tools for managing user-scoped people profiles, tags, and notes.
package people

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/epierre/nestor/internal/identity"
	"github.com/epierre/nestor/internal/store"
	"github.com/epierre/nestor/internal/tools"
)

const (
	maxDisplayNameRunes     = 200
	maxAliases              = 20
	maxAliasRunes           = 100
	maxGoogleResourceBytes  = 128
	maxTagRunes             = 64
	maxTagsPerCall          = 50
	maxNoteRunes            = 1000
	defaultSearchLimit      = 20
	maxSearchLimit          = 50
	maxSearchNotesPerPerson = 3
	maxResultBytes          = 32768
)

var googleResourceRe = regexp.MustCompile(`^people/[A-Za-z0-9._-]+$`)

// Store is the subset of store.Store used by the people tools.
type Store interface {
	CreatePerson(ctx context.Context, user identity.UserID, person store.Person) (store.Person, error)
	UpdatePerson(ctx context.Context, user identity.UserID, id int64, upd store.PersonUpdate) (store.Person, error)
	GetPerson(ctx context.Context, user identity.UserID, id int64) (store.Person, error)
	GetPersonByGoogleResource(ctx context.Context, user identity.UserID, resourceName string) (store.Person, error)
	SearchPeople(ctx context.Context, user identity.UserID, filter store.PersonFilter) ([]store.Person, error)
	ListPersonTags(ctx context.Context, user identity.UserID) ([]store.TagCount, error)
	UpdatePersonTags(ctx context.Context, user identity.UserID, personID int64, add, remove []string) ([]string, error)
	AddPersonNote(ctx context.Context, user identity.UserID, personID int64, body string) (store.PersonNote, error)
	DeletePersonNote(ctx context.Context, user identity.UserID, noteID int64) (store.PersonNote, error)
	DeletePerson(ctx context.Context, user identity.UserID, id int64) error
}

// Tools returns the built-in people-notes tools bound to st.
func Tools(st Store) []tools.Tool {
	return []tools.Tool{
		&searchTool{st: st},
		&getTool{st: st},
		&listTagsTool{st: st},
		&saveTool{st: st},
		&addNoteTool{st: st},
		&deleteNoteTool{st: st},
		&tagTool{st: st},
		&deleteTool{st: st},
	}
}

func decode(args json.RawMessage, v any) error {
	if len(bytes.TrimSpace(args)) == 0 {
		args = json.RawMessage("{}")
	}
	dec := json.NewDecoder(bytes.NewReader(args))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return fmt.Errorf("%w: %v", tools.ErrValidation, err)
	}
	return nil
}

func normalizeDisplayName(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	n := utf8.RuneCountInString(s)
	if n < 1 || n > maxDisplayNameRunes {
		return "", fmt.Errorf("%w: display_name must be 1 to %d characters", tools.ErrValidation, maxDisplayNameRunes)
	}
	return s, nil
}

func normalizeAliases(raw []string) ([]string, error) {
	if len(raw) > maxAliases {
		return nil, fmt.Errorf("%w: at most %d aliases allowed", tools.ErrValidation, maxAliases)
	}
	seen := make(map[string]struct{}, len(raw))
	out := make([]string, 0, len(raw))
	for _, entry := range raw {
		s := strings.TrimSpace(entry)
		n := utf8.RuneCountInString(s)
		if n < 1 || n > maxAliasRunes {
			return nil, fmt.Errorf("%w: each alias must be 1 to %d characters", tools.ErrValidation, maxAliasRunes)
		}
		key := strings.ToLower(s)
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, s)
	}
	return out, nil
}

func validateGoogleResource(raw string) (string, error) {
	if raw == "" {
		return "", nil
	}
	if len(raw) > maxGoogleResourceBytes || !googleResourceRe.MatchString(raw) || raw == "people/." || raw == "people/.." {
		return "", fmt.Errorf("%w: invalid google_resource_name", tools.ErrValidation)
	}
	return raw, nil
}

func normalizeTag(raw string) (string, error) {
	parts := strings.Fields(strings.ToLower(raw))
	if len(parts) == 0 {
		return "", fmt.Errorf("%w: tag cannot be blank", tools.ErrValidation)
	}
	tag := strings.Join(parts, "-")
	n := utf8.RuneCountInString(tag)
	if n < 1 || n > maxTagRunes {
		return "", fmt.Errorf("%w: tag must be 1 to %d characters", tools.ErrValidation, maxTagRunes)
	}
	for _, r := range tag {
		if !isTagRune(r) {
			return "", fmt.Errorf("%w: tag contains unsupported character", tools.ErrValidation)
		}
	}
	first, _ := utf8.DecodeRuneInString(tag)
	last, _ := utf8.DecodeLastRuneInString(tag)
	if !isTagEdgeRune(first) || !isTagEdgeRune(last) {
		return "", fmt.Errorf("%w: tag must start and end with a letter or digit", tools.ErrValidation)
	}
	return tag, nil
}

func isTagEdgeRune(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsDigit(r)
}

func isTagRune(r rune) bool {
	return isTagEdgeRune(r) || r == '-' || r == '_' || r == '.'
}

func normalizeTagList(raw []string, field string) ([]string, error) {
	if len(raw) > maxTagsPerCall {
		return nil, fmt.Errorf("%w: %s exceeds %d items", tools.ErrValidation, field, maxTagsPerCall)
	}
	seen := make(map[string]struct{}, len(raw))
	out := make([]string, 0, len(raw))
	for _, entry := range raw {
		tag, err := normalizeTag(entry)
		if err != nil {
			return nil, err
		}
		if _, dup := seen[tag]; dup {
			continue
		}
		seen[tag] = struct{}{}
		out = append(out, tag)
	}
	return out, nil
}

func normalizeNote(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	n := utf8.RuneCountInString(s)
	if n < 1 || n > maxNoteRunes {
		return "", fmt.Errorf("%w: note must be 1 to %d characters", tools.ErrValidation, maxNoteRunes)
	}
	return s, nil
}

// capResult caps text to at most maxBytes on a valid UTF-8 rune boundary, appending a byte-count
// omission marker when truncated.
func capResult(text string, maxBytes int) (string, bool) {
	if maxBytes <= 0 || len(text) <= maxBytes {
		return text, false
	}
	cut := maxBytes
	for cut > 0 {
		for cut > 0 && !utf8.RuneStart(text[cut]) {
			cut--
		}
		suffix := fmt.Sprintf("\n[truncated: %d bytes omitted]", len(text)-cut)
		if cut+len(suffix) <= maxBytes {
			return text[:cut] + suffix, true
		}
		over := cut + len(suffix) - maxBytes
		cut = max(0, cut-over)
	}
	suffix := fmt.Sprintf("\n[truncated: %d bytes omitted]", len(text))
	if len(suffix) <= maxBytes {
		return suffix, true
	}
	return suffix[:maxBytes], true
}

func formatPersonSummary(p store.Person, noteLimit int) string {
	var b strings.Builder
	fmt.Fprintf(&b, "#%d %s", p.ID, p.DisplayName)
	if len(p.Aliases) > 0 {
		fmt.Fprintf(&b, " (aliases: %s)", strings.Join(p.Aliases, ", "))
	}
	if p.GoogleResourceName != "" {
		fmt.Fprintf(&b, " [google: %s]", p.GoogleResourceName)
	}
	if len(p.Tags) > 0 {
		fmt.Fprintf(&b, "\n  Tags: %s", strings.Join(p.Tags, ", "))
	}
	if len(p.Notes) > 0 {
		shown := p.Notes
		if noteLimit > 0 && len(shown) > noteLimit {
			shown = shown[:noteLimit]
		}
		for _, n := range shown {
			fmt.Fprintf(&b, "\n  - #%d (%s): %s", n.ID, n.CreatedAt.UTC().Format("2006-01-02 15:04 UTC"), n.Body)
		}
		if noteLimit > 0 && len(p.Notes) > noteLimit {
			fmt.Fprintf(&b, "\n  (+%d earlier notes; use person_get for all)", len(p.Notes)-noteLimit)
		}
	}
	return b.String()
}

type searchArgs struct {
	Query string `json:"query"`
	Tag   string `json:"tag"`
	Limit int    `json:"limit"`
}

type searchTool struct{ st Store }

func (t *searchTool) Name() string { return "people_search" }
func (t *searchTool) Description() string {
	return "Searches the user's saved people profiles, tags, and notes. With empty arguments, lists recently updated people."
}
func (t *searchTool) Schema() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"properties": {
			"query": {"type": "string", "maxLength": 200},
			"tag": {"type": "string", "maxLength": 64},
			"limit": {"type": "integer", "minimum": 1, "maximum": 50}
		},
		"additionalProperties": false
	}`)
}
func (t *searchTool) Risk() tools.Risk { return tools.RiskRead }
func (t *searchTool) Preview(args json.RawMessage) (string, error) {
	var a searchArgs
	_ = decode(args, &a)
	return fmt.Sprintf("Search people (query=%q, tag=%q)", a.Query, a.Tag), nil
}

func (t *searchTool) Execute(ctx context.Context, args json.RawMessage) (tools.Result, error) {
	user, err := identity.UserFrom(ctx)
	if err != nil {
		return tools.Result{}, err
	}
	var a searchArgs
	if err := decode(args, &a); err != nil {
		return tools.Result{}, err
	}
	var tag string
	if a.Tag != "" {
		tag, err = normalizeTag(a.Tag)
		if err != nil {
			return tools.Result{}, err
		}
	}
	limit := a.Limit
	if limit <= 0 {
		limit = defaultSearchLimit
	}
	if limit > maxSearchLimit {
		return tools.Result{}, fmt.Errorf("%w: limit must be 1 to %d", tools.ErrValidation, maxSearchLimit)
	}
	people, err := t.st.SearchPeople(ctx, user, store.PersonFilter{
		Query: strings.TrimSpace(a.Query),
		Tag:   tag,
		Limit: limit,
	})
	if err != nil {
		return tools.Result{}, err
	}
	if len(people) == 0 {
		return tools.Result{Content: "No people found."}, nil
	}
	blocks := make([]string, len(people))
	for i, p := range people {
		blocks[i] = formatPersonSummary(p, maxSearchNotesPerPerson)
	}
	content, truncated := capResult(strings.Join(blocks, "\n\n"), maxResultBytes)
	return tools.Result{Content: content, Truncated: truncated}, nil
}

type getArgs struct {
	ID                 *int64  `json:"id"`
	GoogleResourceName *string `json:"google_resource_name"`
}

type getTool struct{ st Store }

func (t *getTool) Name() string { return "person_get" }
func (t *getTool) Description() string {
	return "Fetches one saved person profile with all tags and timestamped notes by ID or Google resource name."
}
func (t *getTool) Schema() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"properties": {
			"id": {"type": "integer", "minimum": 1},
			"google_resource_name": {"type": "string", "maxLength": 128}
		},
		"additionalProperties": false
	}`)
}
func (t *getTool) Risk() tools.Risk { return tools.RiskRead }
func (t *getTool) Preview(args json.RawMessage) (string, error) {
	var a getArgs
	_ = decode(args, &a)
	if a.ID != nil {
		return fmt.Sprintf("Get person #%d", *a.ID), nil
	}
	return "Get person", nil
}

func (t *getTool) Execute(ctx context.Context, args json.RawMessage) (tools.Result, error) {
	user, err := identity.UserFrom(ctx)
	if err != nil {
		return tools.Result{}, err
	}
	var a getArgs
	if err := decode(args, &a); err != nil {
		return tools.Result{}, err
	}
	hasID := a.ID != nil
	hasGoogle := a.GoogleResourceName != nil
	if hasID == hasGoogle {
		return tools.Result{}, fmt.Errorf("%w: provide exactly one of id or google_resource_name", tools.ErrValidation)
	}
	var p store.Person
	if hasID {
		if *a.ID < 1 {
			return tools.Result{}, fmt.Errorf("%w: id must be >= 1", tools.ErrValidation)
		}
		p, err = t.st.GetPerson(ctx, user, *a.ID)
	} else {
		if *a.GoogleResourceName == "" {
			return tools.Result{}, fmt.Errorf("%w: google_resource_name cannot be empty", tools.ErrValidation)
		}
		resName, valErr := validateGoogleResource(*a.GoogleResourceName)
		if valErr != nil {
			return tools.Result{}, valErr
		}
		p, err = t.st.GetPersonByGoogleResource(ctx, user, resName)
	}
	if err != nil {
		return tools.Result{}, err
	}
	content, truncated := capResult(formatPersonSummary(p, 0), maxResultBytes)
	return tools.Result{Content: content, Truncated: truncated}, nil
}

type listTagsTool struct{ st Store }

func (t *listTagsTool) Name() string { return "people_list_tags" }
func (t *listTagsTool) Description() string {
	return "Lists all distinct people tags used by the user with person counts."
}
func (t *listTagsTool) Schema() json.RawMessage {
	return json.RawMessage(`{"type": "object", "additionalProperties": false}`)
}
func (t *listTagsTool) Risk() tools.Risk { return tools.RiskRead }
func (t *listTagsTool) Preview(json.RawMessage) (string, error) {
	return "List people tags", nil
}

func (t *listTagsTool) Execute(ctx context.Context, args json.RawMessage) (tools.Result, error) {
	user, err := identity.UserFrom(ctx)
	if err != nil {
		return tools.Result{}, err
	}
	var empty struct{}
	if err := decode(args, &empty); err != nil {
		return tools.Result{}, err
	}
	counts, err := t.st.ListPersonTags(ctx, user)
	if err != nil {
		return tools.Result{}, err
	}
	if len(counts) == 0 {
		return tools.Result{Content: "No tags."}, nil
	}
	lines := make([]string, len(counts))
	for i, c := range counts {
		lines[i] = fmt.Sprintf("%s: %d", c.Tag, c.Count)
	}
	content, truncated := capResult(strings.Join(lines, "\n"), maxResultBytes)
	return tools.Result{Content: content, Truncated: truncated}, nil
}

type saveArgs struct {
	ID                 *int64    `json:"id"`
	DisplayName        *string   `json:"display_name"`
	Aliases            *[]string `json:"aliases"`
	GoogleResourceName *string   `json:"google_resource_name"`
	Tags               []string  `json:"tags"`
	Note               *string   `json:"note"`
}

type saveTool struct{ st Store }

func (t *saveTool) Name() string { return "person_save" }
func (t *saveTool) Description() string {
	return "Creates or updates a saved person profile with optional aliases, Google resource link, tags, and note."
}
func (t *saveTool) Schema() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"properties": {
			"id": {"type": "integer", "minimum": 1},
			"display_name": {"type": "string", "minLength": 1, "maxLength": 200},
			"aliases": {"type": "array", "maxItems": 20, "items": {"type": "string", "minLength": 1, "maxLength": 100}},
			"google_resource_name": {"type": "string", "maxLength": 128},
			"tags": {"type": "array", "maxItems": 50, "items": {"type": "string", "minLength": 1, "maxLength": 64}},
			"note": {"type": "string", "minLength": 1, "maxLength": 1000}
		},
		"additionalProperties": false
	}`)
}
func (t *saveTool) Risk() tools.Risk { return tools.RiskReversible }
func (t *saveTool) Preview(args json.RawMessage) (string, error) {
	var a saveArgs
	_ = decode(args, &a)
	if a.ID != nil {
		return fmt.Sprintf("Update person #%d", *a.ID), nil
	}
	if a.DisplayName != nil {
		return "Save person: " + *a.DisplayName, nil
	}
	return "Save person", nil
}

func (t *saveTool) Execute(ctx context.Context, args json.RawMessage) (tools.Result, error) {
	user, err := identity.UserFrom(ctx)
	if err != nil {
		return tools.Result{}, err
	}
	var a saveArgs
	if err := decode(args, &a); err != nil {
		return tools.Result{}, err
	}
	upd, err := parseSaveUpdate(a)
	if err != nil {
		return tools.Result{}, err
	}

	if a.ID != nil {
		if *a.ID < 1 {
			return tools.Result{}, fmt.Errorf("%w: id must be >= 1", tools.ErrValidation)
		}
		if upd.DisplayName == nil && upd.Aliases == nil && upd.GoogleResourceName == nil && len(upd.AddTags) == 0 && upd.AddNote == nil {
			return tools.Result{}, fmt.Errorf("%w: at least one field, tag, or note must be provided", tools.ErrValidation)
		}
		saved, err := t.st.UpdatePerson(ctx, user, *a.ID, upd)
		if err != nil {
			return tools.Result{}, err
		}
		return tools.Result{Content: fmt.Sprintf("Updated person #%d: %s", saved.ID, saved.DisplayName)}, nil
	}

	if upd.GoogleResourceName != nil && *upd.GoogleResourceName != "" {
		existing, err := t.st.GetPersonByGoogleResource(ctx, user, *upd.GoogleResourceName)
		if err == nil {
			saved, err := t.st.UpdatePerson(ctx, user, existing.ID, upd)
			if err != nil {
				return tools.Result{}, err
			}
			return tools.Result{Content: fmt.Sprintf("Updated person #%d: %s", saved.ID, saved.DisplayName)}, nil
		}
		if !errors.Is(err, store.ErrPersonNotFound) {
			return tools.Result{}, err
		}
	}

	if upd.DisplayName == nil {
		return tools.Result{}, fmt.Errorf("%w: display_name is required when creating a person", tools.ErrValidation)
	}
	toCreate := store.Person{
		DisplayName: *upd.DisplayName,
		Tags:        upd.AddTags,
	}
	if upd.Aliases != nil {
		toCreate.Aliases = *upd.Aliases
	}
	if upd.GoogleResourceName != nil {
		toCreate.GoogleResourceName = *upd.GoogleResourceName
	}
	if upd.AddNote != nil {
		toCreate.Notes = []store.PersonNote{{Body: *upd.AddNote}}
	}
	created, err := t.st.CreatePerson(ctx, user, toCreate)
	if err != nil {
		return tools.Result{}, err
	}
	return tools.Result{Content: fmt.Sprintf("Saved person #%d: %s", created.ID, created.DisplayName)}, nil
}

func parseSaveUpdate(a saveArgs) (store.PersonUpdate, error) {
	var upd store.PersonUpdate
	if a.DisplayName != nil {
		dn, err := normalizeDisplayName(*a.DisplayName)
		if err != nil {
			return store.PersonUpdate{}, err
		}
		upd.DisplayName = &dn
	}
	if a.Aliases != nil {
		als, err := normalizeAliases(*a.Aliases)
		if err != nil {
			return store.PersonUpdate{}, err
		}
		upd.Aliases = &als
	}
	if a.GoogleResourceName != nil {
		gr, err := validateGoogleResource(*a.GoogleResourceName)
		if err != nil {
			return store.PersonUpdate{}, err
		}
		upd.GoogleResourceName = &gr
	}
	if len(a.Tags) > 0 {
		tags, err := normalizeTagList(a.Tags, "tags")
		if err != nil {
			return store.PersonUpdate{}, err
		}
		upd.AddTags = tags
	}
	if a.Note != nil {
		note, err := normalizeNote(*a.Note)
		if err != nil {
			return store.PersonUpdate{}, err
		}
		upd.AddNote = &note
	}
	return upd, nil
}

type addNoteArgs struct {
	PersonID int64  `json:"person_id"`
	Note     string `json:"note"`
}

type addNoteTool struct{ st Store }

func (t *addNoteTool) Name() string { return "person_add_note" }
func (t *addNoteTool) Description() string {
	return "Appends a timestamped note to an existing person profile."
}
func (t *addNoteTool) Schema() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"properties": {
			"person_id": {"type": "integer", "minimum": 1},
			"note": {"type": "string", "minLength": 1, "maxLength": 1000}
		},
		"required": ["person_id", "note"],
		"additionalProperties": false
	}`)
}
func (t *addNoteTool) Risk() tools.Risk { return tools.RiskReversible }
func (t *addNoteTool) Preview(args json.RawMessage) (string, error) {
	var a addNoteArgs
	_ = decode(args, &a)
	return fmt.Sprintf("Add note to person #%d", a.PersonID), nil
}

func (t *addNoteTool) Execute(ctx context.Context, args json.RawMessage) (tools.Result, error) {
	user, err := identity.UserFrom(ctx)
	if err != nil {
		return tools.Result{}, err
	}
	var a addNoteArgs
	if err := decode(args, &a); err != nil {
		return tools.Result{}, err
	}
	if a.PersonID < 1 {
		return tools.Result{}, fmt.Errorf("%w: person_id must be >= 1", tools.ErrValidation)
	}
	body, err := normalizeNote(a.Note)
	if err != nil {
		return tools.Result{}, err
	}
	note, err := t.st.AddPersonNote(ctx, user, a.PersonID, body)
	if err != nil {
		return tools.Result{}, err
	}
	return tools.Result{Content: fmt.Sprintf("Added note #%d to person #%d.", note.ID, a.PersonID)}, nil
}

type deleteNoteArgs struct {
	NoteID int64 `json:"note_id"`
}

type deleteNoteTool struct{ st Store }

func (t *deleteNoteTool) Name() string { return "person_delete_note" }
func (t *deleteNoteTool) Description() string {
	return "Removes one individual note by ID and returns the removed note text."
}
func (t *deleteNoteTool) Schema() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"properties": {
			"note_id": {"type": "integer", "minimum": 1}
		},
		"required": ["note_id"],
		"additionalProperties": false
	}`)
}
func (t *deleteNoteTool) Risk() tools.Risk { return tools.RiskReversible }
func (t *deleteNoteTool) Preview(args json.RawMessage) (string, error) {
	var a deleteNoteArgs
	_ = decode(args, &a)
	return fmt.Sprintf("Delete note #%d", a.NoteID), nil
}

func (t *deleteNoteTool) Execute(ctx context.Context, args json.RawMessage) (tools.Result, error) {
	user, err := identity.UserFrom(ctx)
	if err != nil {
		return tools.Result{}, err
	}
	var a deleteNoteArgs
	if err := decode(args, &a); err != nil {
		return tools.Result{}, err
	}
	if a.NoteID < 1 {
		return tools.Result{}, fmt.Errorf("%w: note_id must be >= 1", tools.ErrValidation)
	}
	removed, err := t.st.DeletePersonNote(ctx, user, a.NoteID)
	if err != nil {
		return tools.Result{}, err
	}
	return tools.Result{Content: fmt.Sprintf("Deleted note #%d: %s", removed.ID, removed.Body)}, nil
}

type tagArgs struct {
	PersonID int64    `json:"person_id"`
	Add      []string `json:"add"`
	Remove   []string `json:"remove"`
}

type tagTool struct{ st Store }

func (t *tagTool) Name() string { return "person_tag" }
func (t *tagTool) Description() string {
	return "Adds or removes normalized tags on one of the user's people."
}
func (t *tagTool) Schema() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"properties": {
			"person_id": {"type": "integer", "minimum": 1},
			"add": {"type": "array", "maxItems": 50, "items": {"type": "string", "minLength": 1, "maxLength": 64}},
			"remove": {"type": "array", "maxItems": 50, "items": {"type": "string", "minLength": 1, "maxLength": 64}}
		},
		"required": ["person_id"],
		"additionalProperties": false
	}`)
}
func (t *tagTool) Risk() tools.Risk { return tools.RiskReversible }
func (t *tagTool) Preview(args json.RawMessage) (string, error) {
	var a tagArgs
	_ = decode(args, &a)
	return fmt.Sprintf("Update tags on person #%d", a.PersonID), nil
}

func (t *tagTool) Execute(ctx context.Context, args json.RawMessage) (tools.Result, error) {
	user, err := identity.UserFrom(ctx)
	if err != nil {
		return tools.Result{}, err
	}
	var a tagArgs
	if err := decode(args, &a); err != nil {
		return tools.Result{}, err
	}
	if a.PersonID < 1 {
		return tools.Result{}, fmt.Errorf("%w: person_id must be >= 1", tools.ErrValidation)
	}
	if len(a.Add) == 0 && len(a.Remove) == 0 {
		return tools.Result{}, fmt.Errorf("%w: at least one of add or remove must be non-empty", tools.ErrValidation)
	}
	add, err := normalizeTagList(a.Add, "add")
	if err != nil {
		return tools.Result{}, err
	}
	remove, err := normalizeTagList(a.Remove, "remove")
	if err != nil {
		return tools.Result{}, err
	}
	for _, r := range remove {
		if slices.Contains(add, r) {
			return tools.Result{}, fmt.Errorf("%w: tag %q cannot appear in both add and remove", tools.ErrValidation, r)
		}
	}
	updated, err := t.st.UpdatePersonTags(ctx, user, a.PersonID, add, remove)
	if err != nil {
		return tools.Result{}, err
	}
	if len(updated) == 0 {
		return tools.Result{Content: fmt.Sprintf("Person #%d tags: (none)", a.PersonID)}, nil
	}
	return tools.Result{Content: fmt.Sprintf("Person #%d tags: %s", a.PersonID, strings.Join(updated, ", "))}, nil
}

type deleteArgs struct {
	ID int64 `json:"id"`
}

// deleteTool is critical: deleting an entire person profile and cascading all tags and notes
// requires the owner's approval, so Execute runs only from the approval gate.
type deleteTool struct{ st Store }

func (t *deleteTool) Name() string { return "person_delete" }
func (t *deleteTool) Description() string {
	return "Deletes one of the user's saved person profiles and all of its tags and notes, by ID. The owner must approve the deletion first."
}
func (t *deleteTool) Schema() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"properties": {"id": {"type": "integer", "minimum": 1}},
		"required": ["id"],
		"additionalProperties": false
	}`)
}
func (t *deleteTool) Risk() tools.Risk { return tools.RiskCritical }
func (t *deleteTool) Preview(args json.RawMessage) (string, error) {
	var a deleteArgs
	_ = decode(args, &a)
	return fmt.Sprintf("Delete person #%d", a.ID), nil
}

// PreviewFor names the stored person and tag/active-note counts so the owner sees what will be deleted.
func (t *deleteTool) PreviewFor(ctx context.Context, args json.RawMessage) (string, error) {
	user, err := identity.UserFrom(ctx)
	if err != nil {
		return "", err
	}
	var a deleteArgs
	if err := decode(args, &a); err != nil {
		return "", err
	}
	p, err := t.st.GetPerson(ctx, user, a.ID)
	if errors.Is(err, store.ErrPersonNotFound) {
		return fmt.Sprintf("Delete person #%d (no such person)", a.ID), nil
	}
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("Delete person: %s (%d tags, %d notes)", p.DisplayName, len(p.Tags), len(p.Notes)), nil
}

func (t *deleteTool) Execute(ctx context.Context, args json.RawMessage) (tools.Result, error) {
	user, err := identity.UserFrom(ctx)
	if err != nil {
		return tools.Result{}, err
	}
	var a deleteArgs
	if err := decode(args, &a); err != nil {
		return tools.Result{}, err
	}
	p, err := t.st.GetPerson(ctx, user, a.ID)
	if err != nil {
		return tools.Result{}, err
	}
	if err := t.st.DeletePerson(ctx, user, a.ID); err != nil {
		return tools.Result{}, err
	}
	return tools.Result{Content: "Deleted person: " + p.DisplayName}, nil
}
