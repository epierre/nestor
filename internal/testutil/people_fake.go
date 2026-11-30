package testutil

import (
	"cmp"
	"context"
	"slices"
	"strings"
	"time"

	"github.com/epierre/nestor/internal/identity"
	"github.com/epierre/nestor/internal/store"
)

// CreatePerson implements store.Store.
func (s *FakeStore) CreatePerson(ctx context.Context, user identity.UserID, person store.Person) (store.Person, error) {
	if err := store.RequireUser(ctx, user); err != nil {
		return store.Person{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if person.GoogleResourceName != "" && s.hasGoogleResource(user, person.GoogleResourceName, 0) {
		return store.Person{}, store.ErrPersonConflict
	}
	s.touchUser(user)
	now := time.Now()
	p := store.Person{
		ID:                 s.id(),
		UserID:             user,
		DisplayName:        person.DisplayName,
		Aliases:            cloneAliases(person.Aliases),
		GoogleResourceName: person.GoogleResourceName,
		CreatedAt:          now,
		UpdatedAt:          now,
	}
	s.people = append(s.people, p)
	for _, tag := range person.Tags {
		s.addPersonTag(p.ID, tag)
	}
	for _, n := range person.Notes {
		s.personNotes = append(s.personNotes, store.PersonNote{
			ID:        s.id(),
			UserID:    user,
			PersonID:  p.ID,
			Body:      n.Body,
			CreatedAt: time.Now(),
		})
	}
	return s.hydratePerson(p), nil
}

// UpdatePerson implements store.Store.
func (s *FakeStore) UpdatePerson(ctx context.Context, user identity.UserID, id int64, upd store.PersonUpdate) (store.Person, error) {
	if err := store.RequireUser(ctx, user); err != nil {
		return store.Person{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	idx := s.personIndex(user, id)
	if idx < 0 {
		return store.Person{}, store.ErrPersonNotFound
	}
	if upd.GoogleResourceName != nil && *upd.GoogleResourceName != "" && s.hasGoogleResource(user, *upd.GoogleResourceName, id) {
		return store.Person{}, store.ErrPersonConflict
	}
	p := &s.people[idx]
	if upd.DisplayName != nil {
		p.DisplayName = *upd.DisplayName
	}
	if upd.Aliases != nil {
		p.Aliases = cloneAliases(*upd.Aliases)
	}
	if upd.GoogleResourceName != nil {
		p.GoogleResourceName = *upd.GoogleResourceName
	}
	for _, tag := range upd.AddTags {
		s.addPersonTag(p.ID, tag)
	}
	if upd.AddNote != nil {
		s.personNotes = append(s.personNotes, store.PersonNote{
			ID:        s.id(),
			UserID:    user,
			PersonID:  p.ID,
			Body:      *upd.AddNote,
			CreatedAt: time.Now(),
		})
	}
	p.UpdatedAt = time.Now()
	return s.hydratePerson(*p), nil
}

// GetPerson implements store.Store.
func (s *FakeStore) GetPerson(ctx context.Context, user identity.UserID, id int64) (store.Person, error) {
	if err := store.RequireUser(ctx, user); err != nil {
		return store.Person{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	idx := s.personIndex(user, id)
	if idx < 0 {
		return store.Person{}, store.ErrPersonNotFound
	}
	return s.hydratePerson(s.people[idx]), nil
}

// GetPersonByGoogleResource implements store.Store.
func (s *FakeStore) GetPersonByGoogleResource(ctx context.Context, user identity.UserID, resourceName string) (store.Person, error) {
	if err := store.RequireUser(ctx, user); err != nil {
		return store.Person{}, err
	}
	if resourceName == "" {
		return store.Person{}, store.ErrPersonNotFound
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, p := range s.people {
		if p.UserID == user && p.GoogleResourceName == resourceName {
			return s.hydratePerson(p), nil
		}
	}
	return store.Person{}, store.ErrPersonNotFound
}

// SearchPeople implements store.Store.
func (s *FakeStore) SearchPeople(ctx context.Context, user identity.UserID, filter store.PersonFilter) ([]store.Person, error) {
	if err := store.RequireUser(ctx, user); err != nil {
		return nil, err
	}
	limit := filter.Limit
	if limit <= 0 {
		limit = 20
	}
	if limit > 50 {
		limit = 50
	}
	query := strings.ToLower(strings.TrimSpace(filter.Query))

	s.mu.Lock()
	defer s.mu.Unlock()
	var matched []store.Person
	for _, p := range s.people {
		if p.UserID != user {
			continue
		}
		hp := s.hydratePerson(p)
		if filter.Tag != "" && !slices.Contains(hp.Tags, filter.Tag) {
			continue
		}
		if query != "" && !personMatchesQuery(hp, query) {
			continue
		}
		matched = append(matched, hp)
	}
	slices.SortStableFunc(matched, func(a, b store.Person) int {
		if c := b.UpdatedAt.Compare(a.UpdatedAt); c != 0 {
			return c
		}
		return cmp.Compare(a.ID, b.ID)
	})
	if len(matched) > limit {
		matched = matched[:limit]
	}
	return matched, nil
}

// ListPersonTags implements store.Store.
func (s *FakeStore) ListPersonTags(ctx context.Context, user identity.UserID) ([]store.TagCount, error) {
	if err := store.RequireUser(ctx, user); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	counts := make(map[string]int)
	for _, p := range s.people {
		if p.UserID != user {
			continue
		}
		for tag := range s.personTags[p.ID] {
			counts[tag]++
		}
	}
	out := make([]store.TagCount, 0, len(counts))
	for tag, count := range counts {
		out = append(out, store.TagCount{Tag: tag, Count: count})
	}
	slices.SortFunc(out, func(a, b store.TagCount) int {
		if c := cmp.Compare(b.Count, a.Count); c != 0 {
			return c
		}
		return cmp.Compare(a.Tag, b.Tag)
	})
	return out, nil
}

// UpdatePersonTags implements store.Store.
func (s *FakeStore) UpdatePersonTags(ctx context.Context, user identity.UserID, personID int64, add, remove []string) ([]string, error) {
	if err := store.RequireUser(ctx, user); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	idx := s.personIndex(user, personID)
	if idx < 0 {
		return nil, store.ErrPersonNotFound
	}
	for _, tag := range add {
		s.addPersonTag(personID, tag)
	}
	if set := s.personTags[personID]; set != nil {
		for _, tag := range remove {
			delete(set, tag)
		}
	}
	s.people[idx].UpdatedAt = time.Now()
	return s.sortedTagsFor(personID), nil
}

// AddPersonNote implements store.Store.
func (s *FakeStore) AddPersonNote(ctx context.Context, user identity.UserID, personID int64, body string) (store.PersonNote, error) {
	if err := store.RequireUser(ctx, user); err != nil {
		return store.PersonNote{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	idx := s.personIndex(user, personID)
	if idx < 0 {
		return store.PersonNote{}, store.ErrPersonNotFound
	}
	now := time.Now()
	note := store.PersonNote{
		ID:        s.id(),
		UserID:    user,
		PersonID:  personID,
		Body:      body,
		CreatedAt: now,
	}
	s.personNotes = append(s.personNotes, note)
	s.people[idx].UpdatedAt = now
	return note, nil
}

// DeletePersonNote implements store.Store.
func (s *FakeStore) DeletePersonNote(ctx context.Context, user identity.UserID, noteID int64) (store.PersonNote, error) {
	if err := store.RequireUser(ctx, user); err != nil {
		return store.PersonNote{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.personNotes {
		n := &s.personNotes[i]
		if n.ID == noteID && n.UserID == user && n.DeletedAt == nil {
			now := time.Now()
			n.DeletedAt = &now
			if idx := s.personIndex(user, n.PersonID); idx >= 0 {
				s.people[idx].UpdatedAt = now
			}
			return cloneNote(*n), nil
		}
	}
	return store.PersonNote{}, store.ErrPersonNoteNotFound
}

// DeletePerson implements store.Store.
func (s *FakeStore) DeletePerson(ctx context.Context, user identity.UserID, id int64) error {
	if err := store.RequireUser(ctx, user); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	idx := s.personIndex(user, id)
	if idx < 0 {
		return store.ErrPersonNotFound
	}
	s.people = slices.Delete(s.people, idx, idx+1)
	delete(s.personTags, id)
	s.personNotes = slices.DeleteFunc(s.personNotes, func(n store.PersonNote) bool {
		return n.UserID == user && n.PersonID == id
	})
	return nil
}

func (s *FakeStore) personIndex(user identity.UserID, id int64) int {
	for i, p := range s.people {
		if p.ID == id && p.UserID == user {
			return i
		}
	}
	return -1
}

func (s *FakeStore) hasGoogleResource(user identity.UserID, resourceName string, excludeID int64) bool {
	for _, p := range s.people {
		if p.UserID == user && p.GoogleResourceName == resourceName && p.ID != excludeID {
			return true
		}
	}
	return false
}

func (s *FakeStore) addPersonTag(personID int64, tag string) {
	if s.personTags == nil {
		s.personTags = make(map[int64]map[string]struct{})
	}
	set := s.personTags[personID]
	if set == nil {
		set = make(map[string]struct{})
		s.personTags[personID] = set
	}
	set[tag] = struct{}{}
}

func (s *FakeStore) sortedTagsFor(personID int64) []string {
	set := s.personTags[personID]
	if len(set) == 0 {
		return nil
	}
	tags := make([]string, 0, len(set))
	for tag := range set {
		tags = append(tags, tag)
	}
	slices.Sort(tags)
	return tags
}

func (s *FakeStore) hydratePerson(p store.Person) store.Person {
	out := p
	out.Aliases = cloneAliases(p.Aliases)
	out.Tags = s.sortedTagsFor(p.ID)
	var notes []store.PersonNote
	for _, n := range s.personNotes {
		if n.UserID == p.UserID && n.PersonID == p.ID && n.DeletedAt == nil {
			notes = append(notes, cloneNote(n))
		}
	}
	slices.SortStableFunc(notes, func(a, b store.PersonNote) int {
		if c := b.CreatedAt.Compare(a.CreatedAt); c != 0 {
			return c
		}
		return cmp.Compare(b.ID, a.ID)
	})
	out.Notes = notes
	return out
}

func cloneAliases(in []string) []string {
	if in == nil {
		return []string{}
	}
	return slices.Clone(in)
}

func cloneNote(n store.PersonNote) store.PersonNote {
	if n.DeletedAt != nil {
		t := *n.DeletedAt
		n.DeletedAt = &t
	}
	return n
}

func personMatchesQuery(p store.Person, lowerQuery string) bool {
	if strings.Contains(strings.ToLower(p.DisplayName), lowerQuery) {
		return true
	}
	for _, a := range p.Aliases {
		if strings.Contains(strings.ToLower(a), lowerQuery) {
			return true
		}
	}
	for _, tag := range p.Tags {
		if strings.Contains(strings.ToLower(tag), lowerQuery) {
			return true
		}
	}
	for _, n := range p.Notes {
		if strings.Contains(strings.ToLower(n.Body), lowerQuery) {
			return true
		}
	}
	return false
}
