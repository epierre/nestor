package people

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/epierre/nestor/internal/approval"
	"github.com/epierre/nestor/internal/identity"
	"github.com/epierre/nestor/internal/store"
	"github.com/epierre/nestor/internal/testutil"
	"github.com/epierre/nestor/internal/tools"
)

const (
	owner    = identity.UserID(1)
	stranger = identity.UserID(2)
)

type harness struct {
	st   *testutil.FakeStore
	reg  *tools.Registry
	gate *approval.Gate
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	st := testutil.NewFakeStore()
	reg := tools.NewRegistry()
	for _, tool := range Tools(st) {
		if err := reg.Register(tool); err != nil {
			t.Fatalf("Register %s: %v", tool.Name(), err)
		}
	}
	return &harness{st: st, reg: reg, gate: approval.New(st, reg, time.Hour)}
}

func as(user identity.UserID) context.Context {
	return identity.WithUser(context.Background(), user)
}

func (h *harness) call(t *testing.T, user identity.UserID, name, rawArgs string) (tools.Result, error) {
	t.Helper()
	args := json.RawMessage(rawArgs)
	if err := h.reg.Validate(name, args); err != nil {
		return tools.Result{}, err
	}
	tool, err := h.reg.Lookup(name)
	if err != nil {
		t.Fatalf("Lookup %s: %v", name, err)
	}
	return tool.Execute(as(user), args)
}

func TestPeopleSaveAndLink(t *testing.T) {
	h := newHarness(t)

	// Create person with aliases, tags, and initial note (reversible, no pending action).
	res, err := h.call(t, owner, "person_save", `{
		"display_name": "  Marc  ",
		"aliases": ["Marco", "  marco ", "M."],
		"tags": ["College Friends", "Lyon"],
		"note": "  Drinks Barolo and lives in Croix-Rousse  "
	}`)
	if err != nil {
		t.Fatalf("person_save create: %v", err)
	}
	if !strings.Contains(res.Content, "#") || !strings.Contains(res.Content, "Marc") {
		t.Errorf("unexpected create result: %q", res.Content)
	}

	people, err := h.st.SearchPeople(as(owner), owner, store.PersonFilter{})
	if err != nil || len(people) != 1 {
		t.Fatalf("SearchPeople = (%+v, %v)", people, err)
	}
	marc := people[0]
	if !reflect.DeepEqual(marc.Aliases, []string{"Marco", "M."}) {
		t.Errorf("Aliases = %v, want case-insensitively deduplicated [Marco M.]", marc.Aliases)
	}
	if !reflect.DeepEqual(marc.Tags, []string{"college-friends", "lyon"}) {
		t.Errorf("Tags = %v, want [college-friends lyon]", marc.Tags)
	}
	if len(marc.Notes) != 1 || marc.Notes[0].Body != "Drinks Barolo and lives in Croix-Rousse" {
		t.Errorf("Notes = %+v", marc.Notes)
	}

	// Link Google resource via ID update, then upsert without ID using same google_resource_name.
	if _, err := h.call(t, owner, "person_save", fmt.Sprintf(`{"id": %d, "google_resource_name": "people/c123"}`, marc.ID)); err != nil {
		t.Fatalf("link by ID: %v", err)
	}
	if _, err := h.call(t, owner, "person_save", `{
		"google_resource_name": "people/c123",
		"tags": ["climbing"],
		"note": "Prefers morning coffees"
	}`); err != nil {
		t.Fatalf("upsert by google_resource_name: %v", err)
	}
	all, _ := h.st.SearchPeople(as(owner), owner, store.PersonFilter{})
	if len(all) != 1 {
		t.Fatalf("upsert created duplicate person: %+v", all)
	}
	if all[0].DisplayName != "Marc" || !reflect.DeepEqual(all[0].Aliases, []string{"Marco", "M."}) {
		t.Errorf("upsert overwrote omitted fields: %+v", all[0])
	}
	if !reflect.DeepEqual(all[0].Tags, []string{"climbing", "college-friends", "lyon"}) {
		t.Errorf("upsert tags = %v", all[0].Tags)
	}
	if len(all[0].Notes) != 2 {
		t.Errorf("upsert notes len = %d, want 2", len(all[0].Notes))
	}

	// Upsert with display_name overwrites display_name; update by ID clears aliases and unlinks google_resource_name.
	if _, err := h.call(t, owner, "person_save", fmt.Sprintf(`{
		"id": %d,
		"display_name": "Marc Dupont",
		"aliases": [],
		"google_resource_name": ""
	}`, marc.ID)); err != nil {
		t.Fatalf("update & unlink: %v", err)
	}
	reloaded, err := h.st.GetPerson(as(owner), owner, marc.ID)
	if err != nil {
		t.Fatalf("GetPerson: %v", err)
	}
	if reloaded.DisplayName != "Marc Dupont" || len(reloaded.Aliases) != 0 || reloaded.GoogleResourceName != "" {
		t.Errorf("reloaded = %+v", reloaded)
	}

	// Now people/c123 can be linked to a new person, while conflicting link on another fails.
	if _, err := h.call(t, owner, "person_save", `{"display_name": "Claire", "google_resource_name": "people/c123"}`); err != nil {
		t.Fatalf("create Claire with unlinked resource: %v", err)
	}
	if _, err := h.call(t, owner, "person_save", fmt.Sprintf(`{"id": %d, "google_resource_name": "people/c123"}`, marc.ID)); !errors.Is(err, store.ErrPersonConflict) {
		t.Errorf("conflicting link err = %v, want ErrPersonConflict", err)
	}

	// Validation rejections leave no partial person row.
	beforeCount := len(all) + 1 // Marc + Claire = 2
	invalidCases := []struct {
		name string
		args string
	}{
		{"missing display_name on create", `{"tags": ["friend"]}`},
		{"blank display_name", `{"display_name": "   "}`},
		{"oversized display_name", fmt.Sprintf(`{"display_name": %q}`, strings.Repeat("a", 201))},
		{"blank alias", `{"display_name": "Bob", "aliases": ["  "]}`},
		{"too many aliases", func() string {
			arr := make([]string, 21)
			for i := range arr {
				arr[i] = fmt.Sprintf("a%d", i)
			}
			b, _ := json.Marshal(map[string]any{"display_name": "Bob", "aliases": arr})
			return string(b)
		}()},
		{"malformed google resource traversal", `{"display_name": "Bob", "google_resource_name": "people/../me"}`},
		{"malformed google resource prefix", `{"display_name": "Bob", "google_resource_name": "invalid/1"}`},
		{"valid name with invalid tag leaves no row", `{"display_name": "Ghost", "tags": ["-bad"]}`},
		{"valid name with blank note leaves no row", `{"display_name": "Ghost", "note": "   "}`},
		{"empty update by id", fmt.Sprintf(`{"id": %d}`, marc.ID)},
		{"unknown user_id field rejected by schema", `{"display_name": "Bob", "user_id": 2}`},
	}
	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := h.call(t, owner, "person_save", tc.args); err == nil {
				t.Errorf("expected error for %s", tc.name)
			}
		})
	}
	after, _ := h.st.SearchPeople(as(owner), owner, store.PersonFilter{})
	if len(after) != beforeCount {
		t.Errorf("invalid calls mutated store: got %d people, want %d", len(after), beforeCount)
	}
}

func TestPeopleTagNormalizationAndListing(t *testing.T) {
	h := newHarness(t)
	if _, err := h.call(t, owner, "person_save", `{"display_name": "Marc"}`); err != nil {
		t.Fatalf("person_save: %v", err)
	}
	people, _ := h.st.SearchPeople(as(owner), owner, store.PersonFilter{})
	id := people[0].ID

	// Add normalized tags, list, then remove one.
	res, err := h.call(t, owner, "person_tag", fmt.Sprintf(`{"person_id": %d, "add": ["  Wine Lover  ", "Lyon", "wine   lover"]}`, id))
	if err != nil {
		t.Fatalf("person_tag add: %v", err)
	}
	if !strings.Contains(res.Content, "lyon") || !strings.Contains(res.Content, "wine-lover") {
		t.Errorf("tag result = %q", res.Content)
	}

	listRes, err := h.call(t, owner, "people_list_tags", `{}`)
	if err != nil {
		t.Fatalf("people_list_tags: %v", err)
	}
	if !strings.Contains(listRes.Content, "wine-lover: 1") || !strings.Contains(listRes.Content, "lyon: 1") {
		t.Errorf("people_list_tags = %q", listRes.Content)
	}

	if _, err := h.call(t, owner, "person_tag", fmt.Sprintf(`{"person_id": %d, "remove": ["Lyon"]}`, id)); err != nil {
		t.Fatalf("person_tag remove: %v", err)
	}
	p, _ := h.st.GetPerson(as(owner), owner, id)
	if !reflect.DeepEqual(p.Tags, []string{"wine-lover"}) {
		t.Errorf("tags after remove = %v, want [wine-lover]", p.Tags)
	}

	// Reject invalid, empty, >50, and overlapping tags without mutating.
	invalid := []string{
		fmt.Sprintf(`{"person_id": %d}`, id),
		fmt.Sprintf(`{"person_id": %d, "add": [], "remove": []}`, id),
		fmt.Sprintf(`{"person_id": %d, "add": ["!@#"]}`, id),
		fmt.Sprintf(`{"person_id": %d, "add": ["-bad"]}`, id),
		fmt.Sprintf(`{"person_id": %d, "add": ["   "]}`, id),
		fmt.Sprintf(`{"person_id": %d, "add": [%q]}`, id, strings.Repeat("a", 65)),
		fmt.Sprintf(`{"person_id": %d, "add": ["Wine Lover"], "remove": ["wine-lover"]}`, id),
	}
	var tooMany []string
	for i := range 51 {
		tooMany = append(tooMany, fmt.Sprintf("tag%d", i))
	}
	tooManyJSON, _ := json.Marshal(map[string]any{"person_id": id, "add": tooMany})
	invalid = append(invalid, string(tooManyJSON))

	for _, args := range invalid {
		if _, err := h.call(t, owner, "person_tag", args); err == nil {
			t.Errorf("expected error for %s", args)
		}
	}
	pAfter, _ := h.st.GetPerson(as(owner), owner, id)
	if !reflect.DeepEqual(pAfter.Tags, []string{"wine-lover"}) {
		t.Errorf("tags mutated on invalid calls: %v", pAfter.Tags)
	}
}

func TestPeopleNotesAddDeleteAndValidation(t *testing.T) {
	h := newHarness(t)
	if _, err := h.call(t, owner, "person_save", `{"display_name": "Marc"}`); err != nil {
		t.Fatalf("person_save: %v", err)
	}
	people, _ := h.st.SearchPeople(as(owner), owner, store.PersonFilter{})
	id := people[0].ID

	if _, err := h.call(t, owner, "person_add_note", fmt.Sprintf(`{"person_id": %d, "note": "First note"}`, id)); err != nil {
		t.Fatalf("add note 1: %v", err)
	}
	if _, err := h.call(t, owner, "person_add_note", fmt.Sprintf(`{"person_id": %d, "note": "Second note"}`, id)); err != nil {
		t.Fatalf("add note 2: %v", err)
	}
	p, _ := h.st.GetPerson(as(owner), owner, id)
	if len(p.Notes) != 2 {
		t.Fatalf("notes len = %d, want 2", len(p.Notes))
	}
	firstNoteID := p.Notes[1].ID // newest first, so index 1 is First note

	delRes, err := h.call(t, owner, "person_delete_note", fmt.Sprintf(`{"note_id": %d}`, firstNoteID))
	if err != nil {
		t.Fatalf("person_delete_note: %v", err)
	}
	if !strings.Contains(delRes.Content, "First note") || !strings.Contains(delRes.Content, fmt.Sprintf("#%d", firstNoteID)) {
		t.Errorf("delete note result = %q, want ID and body", delRes.Content)
	}
	if _, err := h.call(t, owner, "person_delete_note", fmt.Sprintf(`{"note_id": %d}`, firstNoteID)); !errors.Is(err, store.ErrPersonNoteNotFound) {
		t.Errorf("repeat delete err = %v, want ErrPersonNoteNotFound", err)
	}

	pAfter, _ := h.st.GetPerson(as(owner), owner, id)
	if len(pAfter.Notes) != 1 || pAfter.Notes[0].Body != "Second note" {
		t.Errorf("remaining notes = %+v", pAfter.Notes)
	}

	// Blank and >1000-rune notes rejected.
	for _, note := range []string{"   ", strings.Repeat("é", 1001)} {
		b, _ := json.Marshal(map[string]any{"person_id": id, "note": note})
		if _, err := h.call(t, owner, "person_add_note", string(b)); err == nil {
			t.Errorf("accepted invalid note %q", note)
		}
	}
}

func TestPeopleSearchGetAndTruncation(t *testing.T) {
	h := newHarness(t)

	// Seed a person with >3 notes and literal SQL wildcards, plus multi-byte UTF-8 text.
	if _, err := h.call(t, owner, "person_save", `{
		"display_name": "Marc",
		"aliases": ["Marco"],
		"google_resource_name": "people/c1",
		"tags": ["College Friends"],
		"note": "100% Barolo fan_club"
	}`); err != nil {
		t.Fatalf("person_save: %v", err)
	}
	people, _ := h.st.SearchPeople(as(owner), owner, store.PersonFilter{})
	id := people[0].ID
	for i := 2; i <= 5; i++ {
		if _, err := h.call(t, owner, "person_add_note", fmt.Sprintf(`{"person_id": %d, "note": "Note %d"}`, id, i)); err != nil {
			t.Fatalf("add note %d: %v", i, err)
		}
	}

	// Empty {} lists recent people; up to 3 recent notes shown with earlier-notes hint.
	browse, err := h.call(t, owner, "people_search", `{}`)
	if err != nil {
		t.Fatalf("people_search {}: %v", err)
	}
	if !strings.Contains(browse.Content, "Marc") || !strings.Contains(browse.Content, "(+2 earlier notes; use person_get for all)") {
		t.Errorf("browse content = %q", browse.Content)
	}
	if strings.Contains(browse.Content, "100% Barolo") {
		t.Errorf("browse should show only 3 most recent notes, got %q", browse.Content)
	}

	// Tag filter normalizes "College Friends" -> "college-friends", invalid tag errors.
	tagRes, err := h.call(t, owner, "people_search", `{"tag": "College Friends", "query": "marco"}`)
	if err != nil || !strings.Contains(tagRes.Content, "Marc") {
		t.Errorf("normalized tag search = (%+v, %v)", tagRes, err)
	}
	if _, err := h.call(t, owner, "people_search", `{"tag": "!@#"}`); !errors.Is(err, tools.ErrValidation) {
		t.Errorf("invalid tag filter err = %v, want ErrValidation", err)
	}

	// person_get requires exactly one of id or google_resource_name and returns all active notes.
	getByID, err := h.call(t, owner, "person_get", fmt.Sprintf(`{"id": %d}`, id))
	if err != nil || !strings.Contains(getByID.Content, "100% Barolo fan_club") || !strings.Contains(getByID.Content, "Note 5") {
		t.Errorf("person_get by id = (%+v, %v)", getByID, err)
	}
	getByGoogle, err := h.call(t, owner, "person_get", `{"google_resource_name": "people/c1"}`)
	if err != nil || !strings.Contains(getByGoogle.Content, "Marc") {
		t.Errorf("person_get by google_resource_name = (%+v, %v)", getByGoogle, err)
	}
	for _, bad := range []string{`{}`, fmt.Sprintf(`{"id": %d, "google_resource_name": "people/c1"}`, id), `{"google_resource_name": "invalid/1"}`} {
		if _, err := h.call(t, owner, "person_get", bad); err == nil {
			t.Errorf("person_get %s succeeded, want error", bad)
		}
	}

	// Truncation across people_search, person_get, and people_list_tags with multi-byte UTF-8.
	longNote := strings.Repeat("é", 900)
	for i := range 22 {
		b, _ := json.Marshal(map[string]any{
			"display_name": fmt.Sprintf("Person %02d", i),
			"tags":         []string{fmt.Sprintf("étag-%02d-%s", i, strings.Repeat("x", 40))},
			"note":         longNote,
		})
		if _, err := h.call(t, owner, "person_save", string(b)); err != nil {
			t.Fatalf("seed person %d: %v", i, err)
		}
	}
	// Add many notes to Marc so person_get exceeds 32 KiB too.
	for i := range 40 {
		b, _ := json.Marshal(map[string]any{"person_id": id, "note": fmt.Sprintf("%02d %s", i, longNote)})
		if _, err := h.call(t, owner, "person_add_note", string(b)); err != nil {
			t.Fatalf("seed Marc note %d: %v", i, err)
		}
	}

	searchBig, err := h.call(t, owner, "people_search", `{"limit": 50}`)
	if err != nil {
		t.Fatalf("people_search big: %v", err)
	}
	assertTruncatedUTF8(t, "people_search", searchBig)

	getBig, err := h.call(t, owner, "person_get", fmt.Sprintf(`{"id": %d}`, id))
	if err != nil {
		t.Fatalf("person_get big: %v", err)
	}
	assertTruncatedUTF8(t, "person_get", getBig)

	// Add enough distinct multi-byte tags across people to exceed 32 KiB in people_list_tags.
	for bIdx := range 12 {
		tags := make([]string, 0, 50)
		for tIdx := range 50 {
			tags = append(tags, fmt.Sprintf("café-%02d-%02d-%s", bIdx, tIdx, strings.Repeat("z", 40)))
		}
		if _, err := h.st.UpdatePersonTags(as(owner), owner, id, tags, nil); err != nil {
			t.Fatalf("seed tags %d: %v", bIdx, err)
		}
	}
	tagsBig, err := h.call(t, owner, "people_list_tags", `{}`)
	if err != nil {
		t.Fatalf("people_list_tags big: %v", err)
	}
	assertTruncatedUTF8(t, "people_list_tags", tagsBig)
}

func assertTruncatedUTF8(t *testing.T, name string, res tools.Result) {
	t.Helper()
	if !res.Truncated {
		t.Errorf("%s Truncated = false, want true", name)
	}
	if len(res.Content) > maxResultBytes {
		t.Errorf("%s len = %d > %d", name, len(res.Content), maxResultBytes)
	}
	if !utf8.ValidString(res.Content) {
		t.Errorf("%s produced invalid UTF-8 after truncation", name)
	}
	if !strings.Contains(res.Content, "[truncated:") || !strings.HasSuffix(res.Content, "bytes omitted]") {
		t.Errorf("%s missing truncation marker: %q", name, res.Content[max(0, len(res.Content)-80):])
	}
}

func TestPersonDeletePreviewAndIsolation(t *testing.T) {
	h := newHarness(t)

	// Risk levels match spec.
	wantRisks := map[string]tools.Risk{
		"people_search":      tools.RiskRead,
		"person_get":         tools.RiskRead,
		"people_list_tags":   tools.RiskRead,
		"person_save":        tools.RiskReversible,
		"person_add_note":    tools.RiskReversible,
		"person_delete_note": tools.RiskReversible,
		"person_tag":         tools.RiskReversible,
		"person_delete":      tools.RiskCritical,
	}
	for name, want := range wantRisks {
		tool, err := h.reg.Lookup(name)
		if err != nil {
			t.Fatalf("Lookup %s: %v", name, err)
		}
		if tool.Risk() != want {
			t.Errorf("%s risk = %v, want %v", name, tool.Risk(), want)
		}
	}

	// Owner creates Marc with 2 tags, 3 active notes, and 1 soft-deleted note, linked to people/c123.
	if _, err := h.call(t, owner, "person_save", `{
		"display_name": "Marc",
		"google_resource_name": "people/c123",
		"tags": ["lyon", "college-friends"],
		"note": "Note 1"
	}`); err != nil {
		t.Fatalf("person_save: %v", err)
	}
	people, _ := h.st.SearchPeople(as(owner), owner, store.PersonFilter{})
	marcID := people[0].ID
	for _, body := range []string{"Note 2", "Note 3", "Soft deleted"} {
		if _, err := h.call(t, owner, "person_add_note", fmt.Sprintf(`{"person_id": %d, "note": %q}`, marcID, body)); err != nil {
			t.Fatalf("add note: %v", err)
		}
	}
	marc, _ := h.st.GetPerson(as(owner), owner, marcID)
	if _, err := h.call(t, owner, "person_delete_note", fmt.Sprintf(`{"note_id": %d}`, marc.Notes[0].ID)); err != nil {
		t.Fatalf("soft-delete note: %v", err)
	}

	// Cross-user isolation: stranger gets not-found on direct ID/resource operations, empty on search/list,
	// and creates an independent record when calling person_save without id using people/c123.
	if _, err := h.call(t, stranger, "person_get", fmt.Sprintf(`{"id": %d}`, marcID)); !errors.Is(err, store.ErrPersonNotFound) {
		t.Errorf("stranger person_get(id) err = %v, want ErrPersonNotFound", err)
	}
	if _, err := h.call(t, stranger, "person_get", `{"google_resource_name": "people/c123"}`); !errors.Is(err, store.ErrPersonNotFound) {
		t.Errorf("stranger person_get(google) err = %v, want ErrPersonNotFound", err)
	}
	if _, err := h.call(t, stranger, "person_save", fmt.Sprintf(`{"id": %d, "display_name": "Hijack"}`, marcID)); !errors.Is(err, store.ErrPersonNotFound) {
		t.Errorf("stranger person_save(id) err = %v, want ErrPersonNotFound", err)
	}
	if _, err := h.call(t, stranger, "person_tag", fmt.Sprintf(`{"person_id": %d, "add": ["x"]}`, marcID)); !errors.Is(err, store.ErrPersonNotFound) {
		t.Errorf("stranger person_tag err = %v, want ErrPersonNotFound", err)
	}
	if _, err := h.call(t, stranger, "person_add_note", fmt.Sprintf(`{"person_id": %d, "note": "x"}`, marcID)); !errors.Is(err, store.ErrPersonNotFound) {
		t.Errorf("stranger person_add_note err = %v, want ErrPersonNotFound", err)
	}
	if _, err := h.call(t, stranger, "person_delete_note", fmt.Sprintf(`{"note_id": %d}`, marc.Notes[1].ID)); !errors.Is(err, store.ErrPersonNoteNotFound) {
		t.Errorf("stranger person_delete_note err = %v, want ErrPersonNoteNotFound", err)
	}
	if sRes, err := h.call(t, stranger, "people_search", `{}`); err != nil || sRes.Content != "No people found." {
		t.Errorf("stranger people_search = (%+v, %v)", sRes, err)
	}
	if tRes, err := h.call(t, stranger, "people_list_tags", `{}`); err != nil || tRes.Content != "No tags." {
		t.Errorf("stranger people_list_tags = (%+v, %v)", tRes, err)
	}
	if _, err := h.call(t, stranger, "person_save", `{"display_name": "Alice", "google_resource_name": "people/c123"}`); err != nil {
		t.Fatalf("stranger person_save without id using shared google resource failed: %v", err)
	}
	strangerPeople, _ := h.st.SearchPeople(as(stranger), stranger, store.PersonFilter{})
	if len(strangerPeople) != 1 || strangerPeople[0].DisplayName != "Alice" {
		t.Errorf("strangerPeople = %+v", strangerPeople)
	}

	// Stranger proposing person_delete on owner's ID sees "(no such person)" and execution fails with ErrPersonNotFound.
	delTool, _ := h.reg.Lookup("person_delete")
	strangerAction, err := h.gate.Propose(as(stranger), stranger, delTool, json.RawMessage(fmt.Sprintf(`{"id": %d}`, marcID)))
	if err != nil {
		t.Fatalf("stranger Propose: %v", err)
	}
	wantUnknownPreview := fmt.Sprintf("Delete person #%d (no such person)", marcID)
	if strangerAction.Preview != wantUnknownPreview {
		t.Errorf("stranger preview = %q, want %q", strangerAction.Preview, wantUnknownPreview)
	}
	decided, err := h.gate.Decide(as(stranger), stranger, strangerAction.ID, approval.Approve)
	if !errors.Is(err, store.ErrPersonNotFound) || decided.State != store.PendingFailed {
		t.Errorf("stranger Decide = (%+v, %v), want PendingFailed with ErrPersonNotFound", decided, err)
	}

	// Owner's Marc is untouched; owner proposes deletion and sees "Delete person: Marc (2 tags, 3 notes)".
	ownerAction, err := h.gate.Propose(as(owner), owner, delTool, json.RawMessage(fmt.Sprintf(`{"id": %d}`, marcID)))
	if err != nil {
		t.Fatalf("owner Propose: %v", err)
	}
	if ownerAction.Preview != "Delete person: Marc (2 tags, 3 notes)" {
		t.Errorf("owner preview = %q, want %q", ownerAction.Preview, "Delete person: Marc (2 tags, 3 notes)")
	}
	// Still exists before approval.
	if _, err := h.st.GetPerson(as(owner), owner, marcID); err != nil {
		t.Fatalf("Marc deleted before approval: %v", err)
	}

	// Stranger cannot approve owner's action.
	if _, err := h.gate.Decide(as(stranger), stranger, ownerAction.ID, approval.Approve); !errors.Is(err, approval.ErrNoPendingAction) {
		t.Errorf("stranger approving owner's action err = %v, want ErrNoPendingAction", err)
	}

	// Owner approves -> hard-deleted and cascaded, double approve rejected.
	if decided, err := h.gate.Decide(as(owner), owner, ownerAction.ID, approval.Approve); err != nil || decided.State != store.PendingExecuted {
		t.Fatalf("owner Decide = (%+v, %v), want PendingExecuted", decided, err)
	}
	if _, err := h.st.GetPerson(as(owner), owner, marcID); !errors.Is(err, store.ErrPersonNotFound) {
		t.Errorf("Marc still present after approval: %v", err)
	}
	if tags, _ := h.st.ListPersonTags(as(owner), owner); len(tags) != 0 {
		t.Errorf("owner tags remained after delete: %+v", tags)
	}
	if _, err := h.gate.Decide(as(owner), owner, ownerAction.ID, approval.Approve); !errors.Is(err, approval.ErrNoPendingAction) {
		t.Errorf("second Decide err = %v, want ErrNoPendingAction", err)
	}
}
