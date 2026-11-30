package testutil

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/epierre/nestor/internal/identity"
	"github.com/epierre/nestor/internal/model"
	"github.com/epierre/nestor/internal/store"
)

func TestFakeStoreUnscopedCallReturnsError(t *testing.T) {
	s := NewFakeStore()
	ctx := context.Background()

	if _, err := s.ActiveConversation(ctx, 1); !errors.Is(err, identity.ErrNoUser) {
		t.Errorf("ActiveConversation: got error %v, want ErrNoUser", err)
	}
	if err := s.CloseConversation(ctx, 1); !errors.Is(err, identity.ErrNoUser) {
		t.Errorf("CloseConversation: got error %v, want ErrNoUser", err)
	}
	if _, err := s.AppendMessage(ctx, 1, 1, model.RoleUser, "hi"); !errors.Is(err, identity.ErrNoUser) {
		t.Errorf("AppendMessage: got error %v, want ErrNoUser", err)
	}
	if _, err := s.RecentMessages(ctx, 1, 1, 10); !errors.Is(err, identity.ErrNoUser) {
		t.Errorf("RecentMessages: got error %v, want ErrNoUser", err)
	}
	if _, err := s.RecordModelCall(ctx, 1, store.ModelCall{}); !errors.Is(err, identity.ErrNoUser) {
		t.Errorf("RecordModelCall: got error %v, want ErrNoUser", err)
	}
}

func TestFakeStoreKeepsUsersApart(t *testing.T) {
	s := NewFakeStore()
	alice := identity.WithUser(context.Background(), 1)
	bob := identity.WithUser(context.Background(), 2)

	conv, err := s.ActiveConversation(alice, 1)
	if err != nil {
		t.Fatalf("ActiveConversation: %v", err)
	}
	if _, err := s.AppendMessage(alice, 1, conv.ID, model.RoleUser, "falcon"); err != nil {
		t.Fatalf("AppendMessage: %v", err)
	}

	if _, err := s.AppendMessage(bob, 2, conv.ID, model.RoleUser, "intruder"); err == nil {
		t.Error("user 2 appended to user 1's conversation")
	}
	got, err := s.RecentMessages(bob, 2, conv.ID, 10)
	if err != nil {
		t.Fatalf("RecentMessages: %v", err)
	}
	if len(got) != 0 {
		t.Errorf("user 2 read %d of user 1's messages", len(got))
	}
}

func TestFakeStoreRecentMessagesKeepsNewestInOrder(t *testing.T) {
	s := NewFakeStore()
	ctx := identity.WithUser(context.Background(), 1)
	conv, err := s.ActiveConversation(ctx, 1)
	if err != nil {
		t.Fatalf("ActiveConversation: %v", err)
	}
	for _, text := range []string{"one", "two", "three"} {
		if _, err := s.AppendMessage(ctx, 1, conv.ID, model.RoleUser, text); err != nil {
			t.Fatalf("AppendMessage: %v", err)
		}
	}

	got, err := s.RecentMessages(ctx, 1, conv.ID, 2)
	if err != nil {
		t.Fatalf("RecentMessages: %v", err)
	}
	if len(got) != 2 || got[0].Content != "two" || got[1].Content != "three" {
		t.Errorf("got %+v, want two then three", got)
	}
}

func TestFakeStoreCloseConversationStartsFresh(t *testing.T) {
	s := NewFakeStore()
	ctx := identity.WithUser(context.Background(), 1)
	first, err := s.ActiveConversation(ctx, 1)
	if err != nil {
		t.Fatalf("ActiveConversation: %v", err)
	}
	if err := s.CloseConversation(ctx, 1); err != nil {
		t.Fatalf("CloseConversation: %v", err)
	}

	second, err := s.ActiveConversation(ctx, 1)
	if err != nil {
		t.Fatalf("ActiveConversation: %v", err)
	}
	if second.ID == first.ID {
		t.Errorf("conversation %d was reused after close", first.ID)
	}
}

func TestFakePeopleStore(t *testing.T) {
	s := NewFakeStore()
	alice := identity.WithUser(context.Background(), 1)
	bob := identity.WithUser(context.Background(), 2)

	// Unscoped call rejected.
	if _, err := s.CreatePerson(context.Background(), 1, store.Person{DisplayName: "Marc"}); !errors.Is(err, identity.ErrNoUser) {
		t.Fatalf("CreatePerson unscoped err = %v, want ErrNoUser", err)
	}

	// Create person for Alice with aliases, Google link, tags, and initial note.
	marc, err := s.CreatePerson(alice, 1, store.Person{
		DisplayName:        "Marc",
		Aliases:            []string{"Marco"},
		GoogleResourceName: "people/c123",
		Tags:               []string{"lyon", "college-friends"},
		Notes:              []store.PersonNote{{Body: "100% Barolo fan_club"}},
	})
	if err != nil {
		t.Fatalf("CreatePerson Marc: %v", err)
	}
	if !reflect.DeepEqual(marc.Tags, []string{"college-friends", "lyon"}) {
		t.Errorf("Tags = %v, want sorted [college-friends lyon]", marc.Tags)
	}
	if len(marc.Notes) != 1 || marc.Notes[0].Body != "100% Barolo fan_club" {
		t.Errorf("Notes = %+v", marc.Notes)
	}

	// Duplicate Google resource name for Alice fails with ErrPersonConflict.
	if _, err := s.CreatePerson(alice, 1, store.Person{
		DisplayName:        "Other Marc",
		GoogleResourceName: "people/c123",
	}); !errors.Is(err, store.ErrPersonConflict) {
		t.Errorf("duplicate google_resource_name err = %v, want ErrPersonConflict", err)
	}

	// Same Google resource name for Bob succeeds independently and stays isolated.
	bobMarc, err := s.CreatePerson(bob, 2, store.Person{
		DisplayName:        "Bob Marc",
		GoogleResourceName: "people/c123",
		Tags:               []string{"bob-only"},
	})
	if err != nil {
		t.Fatalf("CreatePerson Bob: %v", err)
	}

	if _, err := s.GetPerson(bob, 2, marc.ID); !errors.Is(err, store.ErrPersonNotFound) {
		t.Errorf("Bob GetPerson Alice's ID err = %v, want ErrPersonNotFound", err)
	}
	if _, err := s.UpdatePerson(bob, 2, marc.ID, store.PersonUpdate{}); !errors.Is(err, store.ErrPersonNotFound) {
		t.Errorf("Bob UpdatePerson Alice's ID err = %v, want ErrPersonNotFound", err)
	}
	if _, err := s.UpdatePersonTags(bob, 2, marc.ID, []string{"x"}, nil); !errors.Is(err, store.ErrPersonNotFound) {
		t.Errorf("Bob UpdatePersonTags Alice's ID err = %v, want ErrPersonNotFound", err)
	}
	if _, err := s.AddPersonNote(bob, 2, marc.ID, "intrude"); !errors.Is(err, store.ErrPersonNotFound) {
		t.Errorf("Bob AddPersonNote Alice's ID err = %v, want ErrPersonNotFound", err)
	}
	if _, err := s.DeletePersonNote(bob, 2, marc.Notes[0].ID); !errors.Is(err, store.ErrPersonNoteNotFound) {
		t.Errorf("Bob DeletePersonNote Alice's note err = %v, want ErrPersonNoteNotFound", err)
	}
	if err := s.DeletePerson(bob, 2, marc.ID); !errors.Is(err, store.ErrPersonNotFound) {
		t.Errorf("Bob DeletePerson Alice's ID err = %v, want ErrPersonNotFound", err)
	}

	// Bob's GetPersonByGoogleResource returns Bob's record, not Alice's.
	gotBob, err := s.GetPersonByGoogleResource(bob, 2, "people/c123")
	if err != nil || gotBob.ID != bobMarc.ID {
		t.Errorf("Bob GetPersonByGoogleResource = (%+v, %v), want ID %d", gotBob, err, bobMarc.ID)
	}

	// Note accumulation, ordering (newest first), soft-delete, and search wildcard escaping.
	n2, err := s.AddPersonNote(alice, 1, marc.ID, "Lives in Croix-Rousse")
	if err != nil {
		t.Fatalf("AddPersonNote: %v", err)
	}
	gotMarc, err := s.GetPerson(alice, 1, marc.ID)
	if err != nil {
		t.Fatalf("GetPerson: %v", err)
	}
	if len(gotMarc.Notes) != 2 || gotMarc.Notes[0].ID != n2.ID {
		t.Errorf("Notes order = %+v, want newest note #%d first", gotMarc.Notes, n2.ID)
	}

	// Literal % and _ in SearchPeople.
	matches, err := s.SearchPeople(alice, 1, store.PersonFilter{Query: "100% Barolo fan_club"})
	if err != nil || len(matches) != 1 || matches[0].ID != marc.ID {
		t.Errorf("SearchPeople literal wildcard = (%+v, %v)", matches, err)
	}
	noWildcard, err := s.SearchPeople(alice, 1, store.PersonFilter{Query: "100_ Barolo"})
	if err != nil || len(noWildcard) != 0 {
		t.Errorf("SearchPeople '_' acted as wildcard: (%+v, %v)", noWildcard, err)
	}

	// Soft-delete first note: returns removed note, hides from Get/Search, rejects second delete.
	deletedNote, err := s.DeletePersonNote(alice, 1, marc.Notes[0].ID)
	if err != nil {
		t.Fatalf("DeletePersonNote: %v", err)
	}
	if deletedNote.ID != marc.Notes[0].ID || deletedNote.Body != "100% Barolo fan_club" || deletedNote.DeletedAt == nil {
		t.Errorf("deletedNote = %+v", deletedNote)
	}
	if _, err := s.DeletePersonNote(alice, 1, marc.Notes[0].ID); !errors.Is(err, store.ErrPersonNoteNotFound) {
		t.Errorf("second DeletePersonNote err = %v, want ErrPersonNoteNotFound", err)
	}
	afterSoftDel, err := s.SearchPeople(alice, 1, store.PersonFilter{Query: "Barolo"})
	if err != nil || len(afterSoftDel) != 0 {
		t.Errorf("soft-deleted note still matched SearchPeople: (%+v, %v)", afterSoftDel, err)
	}

	// UpdatePersonTags, ListPersonTags, UpdatePerson (clear aliases & unlink google_resource_name).
	tags, err := s.UpdatePersonTags(alice, 1, marc.ID, []string{"wine-lover"}, []string{"lyon"})
	if err != nil {
		t.Fatalf("UpdatePersonTags: %v", err)
	}
	if !reflect.DeepEqual(tags, []string{"college-friends", "wine-lover"}) {
		t.Errorf("updated tags = %v", tags)
	}
	tagCounts, err := s.ListPersonTags(alice, 1)
	if err != nil {
		t.Fatalf("ListPersonTags: %v", err)
	}
	wantCounts := []store.TagCount{{Tag: "college-friends", Count: 1}, {Tag: "wine-lover", Count: 1}}
	if !reflect.DeepEqual(tagCounts, wantCounts) {
		t.Errorf("ListPersonTags = %+v, want %+v", tagCounts, wantCounts)
	}

	emptyAliases := []string{}
	emptyRes := ""
	newName := "Marc D."
	updated, err := s.UpdatePerson(alice, 1, marc.ID, store.PersonUpdate{
		DisplayName:        &newName,
		Aliases:            &emptyAliases,
		GoogleResourceName: &emptyRes,
	})
	if err != nil {
		t.Fatalf("UpdatePerson: %v", err)
	}
	if updated.DisplayName != "Marc D." || len(updated.Aliases) != 0 || updated.GoogleResourceName != "" {
		t.Errorf("updated = %+v", updated)
	}
	if _, err := s.GetPersonByGoogleResource(alice, 1, "people/c123"); !errors.Is(err, store.ErrPersonNotFound) {
		t.Errorf("unlinked GetPersonByGoogleResource err = %v, want ErrPersonNotFound", err)
	}

	// Deep copy check: mutating returned slices must not corrupt stored state.
	updated.Tags[0] = "mutated"
	reloaded, _ := s.GetPerson(alice, 1, marc.ID)
	if reloaded.Tags[0] == "mutated" {
		t.Error("GetPerson returned shared slice backing store state")
	}

	// DeletePerson removes Alice's record cleanly while Bob's stays intact.
	if err := s.DeletePerson(alice, 1, marc.ID); err != nil {
		t.Fatalf("DeletePerson: %v", err)
	}
	if _, err := s.GetPerson(alice, 1, marc.ID); !errors.Is(err, store.ErrPersonNotFound) {
		t.Errorf("GetPerson after delete err = %v, want ErrPersonNotFound", err)
	}
	if _, err := s.GetPerson(bob, 2, bobMarc.ID); err != nil {
		t.Errorf("Bob lost record after Alice deleted hers: %v", err)
	}
}

func TestFakeStoreMailAccountsAndSendLog(t *testing.T) {
	s := NewFakeStore()
	alice := identity.WithUser(context.Background(), 1)
	bob := identity.WithUser(context.Background(), 2)

	acctA, err := s.UpsertMailAccount(alice, 1, store.MailAccount{
		Account:      "primary",
		Role:         store.MailRolePersonal,
		Address:      "alice@example.com",
		DisplayName:  "Alice",
		IMAPHost:     "imap.migadu.com",
		IMAPPort:     993,
		IMAPUsername: "alice+imap@example.com",
		SMTPHost:     "smtp.migadu.com",
		SMTPPort:     465,
		SMTPTLS:      store.SMTPTLSImplicit,
		SMTPUsername: "alice@example.com",
	})
	if err != nil {
		t.Fatalf("UpsertMailAccount Alice: %v", err)
	}
	if acctA.MaxSendsPerHour != 10 || acctA.MaxSendsPerDay != 20 || acctA.Provider != store.MailProviderIMAPSMTP {
		t.Fatalf("unexpected defaults: %+v", acctA)
	}
	if _, err := s.UpsertMailAccount(alice, 1, store.MailAccount{
		Account:      "work",
		Role:         store.MailRolePersonal,
		Address:      "alice@work.example",
		IMAPHost:     "imap.work.example",
		IMAPPort:     993,
		IMAPUsername: "alice@work.example",
	}); err != nil {
		t.Fatalf("UpsertMailAccount Alice work: %v", err)
	}
	if _, err := s.UpsertMailAccount(bob, 2, store.MailAccount{
		Account:      "primary",
		Role:         store.MailRolePersonal,
		Address:      "bob@example.com",
		IMAPHost:     "imap.migadu.com",
		IMAPPort:     993,
		IMAPUsername: "bob@example.com",
	}); err != nil {
		t.Fatalf("UpsertMailAccount Bob: %v", err)
	}

	_ = s.SetCredential(alice, 1, "mail_imap_primary", []byte("a-imap"), []byte("n1"))
	_ = s.SetCredential(alice, 1, "mail_smtp_primary", []byte("a-smtp"), []byte("n2"))
	_ = s.SetCredential(bob, 2, "mail_imap_primary", []byte("b-imap"), []byte("n3"))

	listA, err := s.ListMailAccounts(alice, 1)
	if err != nil || len(listA) != 2 || listA[0].Account != "primary" || listA[1].Account != "work" {
		t.Fatalf("ListMailAccounts Alice = (%+v, %v)", listA, err)
	}
	if _, err := s.GetMailAccount(bob, 2, "work"); !errors.Is(err, store.ErrMailAccountNotFound) {
		t.Errorf("Bob GetMailAccount(work) = %v, want ErrMailAccountNotFound", err)
	}

	now := time.Now().UTC()
	_ = s.RecordMailSend(alice, 1, "primary", now.Add(-2*time.Hour))
	_ = s.RecordMailSend(alice, 1, "primary", now.Add(-10*time.Minute))
	_ = s.RecordMailSend(alice, 1, "work", now.Add(-5*time.Minute))
	_ = s.RecordMailSend(bob, 2, "primary", now.Add(-5*time.Minute))

	if n, err := s.CountMailSendsSince(alice, 1, "primary", now.Add(-time.Hour)); err != nil || n != 1 {
		t.Errorf("Alice primary 1h = (%d, %v), want 1", n, err)
	}
	if n, err := s.CountMailSendsSince(alice, 1, "primary", now.Add(-24*time.Hour)); err != nil || n != 2 {
		t.Errorf("Alice primary 24h = (%d, %v), want 2", n, err)
	}
	if n, err := s.CountMailSendsSince(alice, 1, "work", now.Add(-24*time.Hour)); err != nil || n != 1 {
		t.Errorf("Alice work 24h = (%d, %v), want 1", n, err)
	}

	if err := s.DeleteMailAccount(alice, 1, "primary"); err != nil {
		t.Fatalf("DeleteMailAccount Alice primary: %v", err)
	}
	if _, err := s.GetCredential(alice, 1, "mail_imap_primary"); !errors.Is(err, store.ErrCredentialNotFound) {
		t.Errorf("Alice mail_imap_primary after delete = %v, want ErrCredentialNotFound", err)
	}
	if _, err := s.GetCredential(alice, 1, "mail_smtp_primary"); !errors.Is(err, store.ErrCredentialNotFound) {
		t.Errorf("Alice mail_smtp_primary after delete = %v, want ErrCredentialNotFound", err)
	}
	if n, err := s.CountMailSendsSince(alice, 1, "primary", now.Add(-24*time.Hour)); err != nil || n != 0 {
		t.Errorf("Alice primary send log after delete = (%d, %v), want 0", n, err)
	}
	if _, err := s.GetMailAccount(bob, 2, "primary"); err != nil {
		t.Errorf("Bob primary after Alice delete = %v", err)
	}
	if _, err := s.GetCredential(bob, 2, "mail_imap_primary"); err != nil {
		t.Errorf("Bob mail_imap_primary after Alice delete = %v", err)
	}
	if n, err := s.CountMailSendsSince(bob, 2, "primary", now.Add(-24*time.Hour)); err != nil || n != 1 {
		t.Errorf("Bob primary send log after Alice delete = (%d, %v), want 1", n, err)
	}
}
