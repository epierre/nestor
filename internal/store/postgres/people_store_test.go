//go:build integration

package postgres

import (
	"errors"
	"reflect"
	"testing"

	"github.com/epierre/nestor/internal/store"
)

func TestPeopleStoreIsolationAndCRUD(t *testing.T) {
	st, _, a, b, ctxA, ctxB := twoScoped(t)

	// User A creates Marc with aliases, Google resource link, tags, and an initial note.
	marc, err := st.CreatePerson(ctxA, a, store.Person{
		DisplayName:        "Marc",
		Aliases:            []string{"Marco", "M."},
		GoogleResourceName: "people/c123",
		Tags:               []string{"lyon", "college-friends"},
		Notes:              []store.PersonNote{{Body: "100% Barolo fan_club"}},
	})
	if err != nil {
		t.Fatalf("CreatePerson Marc: %v", err)
	}
	if marc.UserID != a || marc.DisplayName != "Marc" || marc.GoogleResourceName != "people/c123" {
		t.Fatalf("unexpected created person: %+v", marc)
	}
	if !reflect.DeepEqual(marc.Aliases, []string{"Marco", "M."}) {
		t.Errorf("Aliases = %v, want [Marco M.]", marc.Aliases)
	}
	if !reflect.DeepEqual(marc.Tags, []string{"college-friends", "lyon"}) {
		t.Errorf("Tags = %v, want [college-friends lyon]", marc.Tags)
	}
	if len(marc.Notes) != 1 || marc.Notes[0].Body != "100% Barolo fan_club" {
		t.Errorf("Notes = %+v", marc.Notes)
	}

	// Duplicate google_resource_name for user A triggers ErrPersonConflict.
	if _, err := st.CreatePerson(ctxA, a, store.Person{
		DisplayName:        "Duplicate Marc",
		GoogleResourceName: "people/c123",
	}); !errors.Is(err, store.ErrPersonConflict) {
		t.Errorf("duplicate google_resource_name err = %v, want ErrPersonConflict", err)
	}

	// User B can link the same google_resource_name independently and cannot see or modify A's data.
	bobMarc, err := st.CreatePerson(ctxB, b, store.Person{
		DisplayName:        "Ben's Marc",
		GoogleResourceName: "people/c123",
		Tags:               []string{"climbing"},
	})
	if err != nil {
		t.Fatalf("CreatePerson user B: %v", err)
	}

	if got, err := st.SearchPeople(ctxB, b, store.PersonFilter{}); err != nil || len(got) != 1 || got[0].ID != bobMarc.ID {
		t.Errorf("user B SearchPeople = (%+v, %v), want only Ben's Marc", got, err)
	}
	if gotTags, err := st.ListPersonTags(ctxB, b); err != nil || !reflect.DeepEqual(gotTags, []store.TagCount{{Tag: "climbing", Count: 1}}) {
		t.Errorf("user B ListPersonTags = (%+v, %v), want [climbing:1]", gotTags, err)
	}
	if _, err := st.GetPerson(ctxB, b, marc.ID); !errors.Is(err, store.ErrPersonNotFound) {
		t.Errorf("user B GetPerson(A) err = %v, want ErrPersonNotFound", err)
	}
	if _, err := st.UpdatePerson(ctxB, b, marc.ID, store.PersonUpdate{}); !errors.Is(err, store.ErrPersonNotFound) {
		t.Errorf("user B UpdatePerson(A) err = %v, want ErrPersonNotFound", err)
	}
	if _, err := st.UpdatePersonTags(ctxB, b, marc.ID, []string{"x"}, nil); !errors.Is(err, store.ErrPersonNotFound) {
		t.Errorf("user B UpdatePersonTags(A) err = %v, want ErrPersonNotFound", err)
	}
	if _, err := st.AddPersonNote(ctxB, b, marc.ID, "intruder"); !errors.Is(err, store.ErrPersonNotFound) {
		t.Errorf("user B AddPersonNote(A) err = %v, want ErrPersonNotFound", err)
	}
	if _, err := st.DeletePersonNote(ctxB, b, marc.Notes[0].ID); !errors.Is(err, store.ErrPersonNoteNotFound) {
		t.Errorf("user B DeletePersonNote(A) err = %v, want ErrPersonNoteNotFound", err)
	}
	if err := st.DeletePerson(ctxB, b, marc.ID); !errors.Is(err, store.ErrPersonNotFound) {
		t.Errorf("user B DeletePerson(A) err = %v, want ErrPersonNotFound", err)
	}
	if gotB, err := st.GetPersonByGoogleResource(ctxB, b, "people/c123"); err != nil || gotB.ID != bobMarc.ID {
		t.Errorf("user B GetPersonByGoogleResource = (%+v, %v), want ID %d", gotB, err, bobMarc.ID)
	}

	// Note accumulation, LIKE wildcard escaping, and soft deletion.
	n2, err := st.AddPersonNote(ctxA, a, marc.ID, "Lives in Croix-Rousse")
	if err != nil {
		t.Fatalf("AddPersonNote: %v", err)
	}
	reloaded, err := st.GetPerson(ctxA, a, marc.ID)
	if err != nil {
		t.Fatalf("GetPerson: %v", err)
	}
	if len(reloaded.Notes) != 2 || reloaded.Notes[0].ID != n2.ID {
		t.Errorf("Notes = %+v, want newest note #%d first", reloaded.Notes, n2.ID)
	}

	if hits, err := st.SearchPeople(ctxA, a, store.PersonFilter{Query: "100% Barolo fan_club"}); err != nil || len(hits) != 1 || hits[0].ID != marc.ID {
		t.Errorf("literal LIKE search = (%+v, %v)", hits, err)
	}
	if hits, err := st.SearchPeople(ctxA, a, store.PersonFilter{Query: "100_ Barolo"}); err != nil || len(hits) != 0 {
		t.Errorf("LIKE '_' matched unexpectedly: (%+v, %v)", hits, err)
	}
	if hits, err := st.SearchPeople(ctxA, a, store.PersonFilter{Tag: "lyon", Query: "marco"}); err != nil || len(hits) != 1 {
		t.Errorf("tag+alias search = (%+v, %v)", hits, err)
	}

	// Soft-delete first note.
	delNote, err := st.DeletePersonNote(ctxA, a, marc.Notes[0].ID)
	if err != nil {
		t.Fatalf("DeletePersonNote: %v", err)
	}
	if delNote.Body != "100% Barolo fan_club" || delNote.DeletedAt == nil {
		t.Errorf("deleted note = %+v", delNote)
	}
	if _, err := st.DeletePersonNote(ctxA, a, marc.Notes[0].ID); !errors.Is(err, store.ErrPersonNoteNotFound) {
		t.Errorf("second DeletePersonNote err = %v, want ErrPersonNoteNotFound", err)
	}
	if hits, err := st.SearchPeople(ctxA, a, store.PersonFilter{Query: "Barolo"}); err != nil || len(hits) != 0 {
		t.Errorf("soft-deleted note still matched search: (%+v, %v)", hits, err)
	}

	// Tag updates, listing, and profile field update + unlink.
	tags, err := st.UpdatePersonTags(ctxA, a, marc.ID, []string{"wine-lover"}, []string{"lyon"})
	if err != nil {
		t.Fatalf("UpdatePersonTags: %v", err)
	}
	if !reflect.DeepEqual(tags, []string{"college-friends", "wine-lover"}) {
		t.Errorf("tags = %v", tags)
	}
	tagCounts, err := st.ListPersonTags(ctxA, a)
	if err != nil {
		t.Fatalf("ListPersonTags: %v", err)
	}
	wantCounts := []store.TagCount{{Tag: "college-friends", Count: 1}, {Tag: "wine-lover", Count: 1}}
	if !reflect.DeepEqual(tagCounts, wantCounts) {
		t.Errorf("ListPersonTags = %+v, want %+v", tagCounts, wantCounts)
	}

	newName := "Marc Dupont"
	emptyAliases := []string{}
	emptyRes := ""
	addNote := "Prefers morning coffee"
	upd, err := st.UpdatePerson(ctxA, a, marc.ID, store.PersonUpdate{
		DisplayName:        &newName,
		Aliases:            &emptyAliases,
		GoogleResourceName: &emptyRes,
		AddTags:            []string{"lyon"},
		AddNote:            &addNote,
	})
	if err != nil {
		t.Fatalf("UpdatePerson: %v", err)
	}
	if upd.DisplayName != "Marc Dupont" || len(upd.Aliases) != 0 || upd.GoogleResourceName != "" {
		t.Errorf("updated person = %+v", upd)
	}
	if !reflect.DeepEqual(upd.Tags, []string{"college-friends", "lyon", "wine-lover"}) {
		t.Errorf("updated tags = %v", upd.Tags)
	}
	if len(upd.Notes) != 2 || upd.Notes[0].Body != "Prefers morning coffee" {
		t.Errorf("updated notes = %+v", upd.Notes)
	}
	if _, err := st.GetPersonByGoogleResource(ctxA, a, "people/c123"); !errors.Is(err, store.ErrPersonNotFound) {
		t.Errorf("GetPersonByGoogleResource after unlink err = %v, want ErrPersonNotFound", err)
	}

	// Unlinked Google resource can now be linked to another person of user A.
	claire, err := st.CreatePerson(ctxA, a, store.Person{
		DisplayName:        "Claire",
		GoogleResourceName: "people/c123",
	})
	if err != nil {
		t.Fatalf("CreatePerson Claire reusing unlinked resource: %v", err)
	}
	_ = claire

	// Hard delete cascades tags and all notes (including soft-deleted ones).
	if err := st.DeletePerson(ctxA, a, marc.ID); err != nil {
		t.Fatalf("DeletePerson: %v", err)
	}
	if _, err := st.GetPerson(ctxA, a, marc.ID); !errors.Is(err, store.ErrPersonNotFound) {
		t.Errorf("GetPerson after delete err = %v, want ErrPersonNotFound", err)
	}
	if _, err := st.GetPerson(ctxB, b, bobMarc.ID); err != nil {
		t.Errorf("user B record affected by user A delete: %v", err)
	}
}
