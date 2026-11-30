package testutil

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/epierre/nestor/internal/identity"
	"github.com/epierre/nestor/internal/store"
)

type trustedContactKey struct {
	user  identity.UserID
	email string
}

type trustedSendEntry struct {
	user      identity.UserID
	email     string
	threadKey string
	sentAt    time.Time
}

func normTrustedEmail(email string) string {
	return strings.ToLower(strings.TrimSpace(email))
}

func normTrustedThreadKey(contactEmail, threadKey string) string {
	full := "trusted:" + normTrustedEmail(contactEmail) + ":" + strings.TrimSpace(threadKey)
	if len(full) <= 512 {
		return full
	}
	sum := sha256.Sum256([]byte(full))
	return "trusted:sha256:" + hex.EncodeToString(sum[:])
}

// UpsertTrustedContact implements store.Store.
func (s *FakeStore) UpsertTrustedContact(ctx context.Context, user identity.UserID, contact store.TrustedEmailContact) (store.TrustedEmailContact, error) {
	if err := store.RequireUser(ctx, user); err != nil {
		return store.TrustedEmailContact{}, err
	}
	email := normTrustedEmail(contact.Email)
	if email == "" || !strings.Contains(email, "@") {
		return store.TrustedEmailContact{}, errors.New("trusted contact email must be valid")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.trustedContacts == nil {
		s.trustedContacts = make(map[trustedContactKey]store.TrustedEmailContact)
	}
	now := time.Now().UTC()
	key := trustedContactKey{user: user, email: email}
	if prev, ok := s.trustedContacts[key]; ok {
		contact.ID = prev.ID
		contact.CreatedAt = prev.CreatedAt
	} else {
		contact.ID = s.id()
		contact.CreatedAt = now
	}
	contact.UserID = user
	contact.Email = email
	contact.DisplayName = strings.TrimSpace(contact.DisplayName)
	if len(contact.Capabilities) == 0 {
		contact.Capabilities = []string{store.CapabilityScheduleMeeting, store.CapabilityIntakeRequest}
	} else {
		contact.Capabilities = slices.Clone(contact.Capabilities)
	}
	if contact.MaxRepliesPerDay <= 0 {
		contact.MaxRepliesPerDay = 10
	}
	contact.UpdatedAt = now
	s.trustedContacts[key] = contact
	return contact, nil
}

// GetTrustedContact implements store.Store.
func (s *FakeStore) GetTrustedContact(ctx context.Context, user identity.UserID, email string) (store.TrustedEmailContact, error) {
	if err := store.RequireUser(ctx, user); err != nil {
		return store.TrustedEmailContact{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	c, ok := s.trustedContacts[trustedContactKey{user: user, email: normTrustedEmail(email)}]
	if !ok {
		return store.TrustedEmailContact{}, store.ErrTrustedContactNotFound
	}
	c.Capabilities = slices.Clone(c.Capabilities)
	return c, nil
}

// ListTrustedContacts implements store.Store.
func (s *FakeStore) ListTrustedContacts(ctx context.Context, user identity.UserID) ([]store.TrustedEmailContact, error) {
	if err := store.RequireUser(ctx, user); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []store.TrustedEmailContact
	for k, c := range s.trustedContacts {
		if k.user == user {
			cp := c
			cp.Capabilities = slices.Clone(c.Capabilities)
			out = append(out, cp)
		}
	}
	slices.SortFunc(out, func(a, b store.TrustedEmailContact) int {
		return cmp.Compare(a.Email, b.Email)
	})
	return out, nil
}

// DeleteTrustedContact implements store.Store.
func (s *FakeStore) DeleteTrustedContact(ctx context.Context, user identity.UserID, email string) error {
	if err := store.RequireUser(ctx, user); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	key := trustedContactKey{user: user, email: normTrustedEmail(email)}
	if _, ok := s.trustedContacts[key]; !ok {
		return store.ErrTrustedContactNotFound
	}
	delete(s.trustedContacts, key)
	return nil
}

// TrustedEmailThreadConversation implements store.Store.
func (s *FakeStore) TrustedEmailThreadConversation(ctx context.Context, user identity.UserID, contactEmail, threadKey string) (store.Conversation, error) {
	if err := store.RequireUser(ctx, user); err != nil {
		return store.Conversation{}, err
	}
	if normTrustedEmail(contactEmail) == "" || strings.TrimSpace(threadKey) == "" {
		return store.Conversation{}, errors.New("trusted contact email and thread key must not be empty")
	}
	scopedKey := normTrustedThreadKey(contactEmail, threadKey)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.touchUser(user)
	for _, c := range s.conversations {
		if c.UserID == user && c.Channel == store.ChannelTrustedEmail && c.ThreadKey == scopedKey {
			return c, nil
		}
	}
	c := store.Conversation{
		ID:        s.id(),
		UserID:    user,
		Channel:   store.ChannelTrustedEmail,
		ThreadKey: scopedKey,
		StartedAt: time.Now(),
	}
	s.conversations = append(s.conversations, c)
	return c, nil
}

// CountTrustedContactSendsSince implements store.Store.
func (s *FakeStore) CountTrustedContactSendsSince(ctx context.Context, user identity.UserID, contactEmail string, since time.Time) (int, error) {
	if err := store.RequireUser(ctx, user); err != nil {
		return 0, err
	}
	norm := normTrustedEmail(contactEmail)
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, e := range s.trustedContactSendLog {
		if e.user == user && e.email == norm && !e.sentAt.Before(since) {
			n++
		}
	}
	return n, nil
}

// CountTrustedThreadReplies implements store.Store.
func (s *FakeStore) CountTrustedThreadReplies(ctx context.Context, user identity.UserID, contactEmail, threadKey string) (int, error) {
	if err := store.RequireUser(ctx, user); err != nil {
		return 0, err
	}
	norm := normTrustedEmail(contactEmail)
	tk := strings.TrimSpace(threadKey)
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, e := range s.trustedContactSendLog {
		if e.user == user && e.email == norm && e.threadKey == tk {
			n++
		}
	}
	return n, nil
}

// RecordTrustedContactSend implements store.Store.
func (s *FakeStore) RecordTrustedContactSend(ctx context.Context, user identity.UserID, contactEmail, threadKey string, sentAt time.Time) error {
	if err := store.RequireUser(ctx, user); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.trustedContactSendLog = append(s.trustedContactSendLog, trustedSendEntry{
		user:      user,
		email:     normTrustedEmail(contactEmail),
		threadKey: strings.TrimSpace(threadKey),
		sentAt:    sentAt,
	})
	return nil
}

// ListOpenTrustedIntakeTasks implements store.Store.
func (s *FakeStore) ListOpenTrustedIntakeTasks(ctx context.Context, user identity.UserID, limit int) ([]store.Task, error) {
	if err := store.RequireUser(ctx, user); err != nil {
		return nil, err
	}
	if limit <= 0 {
		limit = 5
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []store.Task
	for i := len(s.tasks) - 1; i >= 0; i-- {
		t := s.tasks[i]
		if t.UserID == user && t.DoneAt == nil && strings.HasPrefix(t.Title, store.TrustedIntakeTaskPrefix) {
			out = append(out, t)
			if len(out) >= limit {
				break
			}
		}
	}
	return out, nil
}
