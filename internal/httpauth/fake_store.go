package httpauth

import (
	"cmp"
	"context"
	"encoding/hex"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/epierre/nestor/internal/identity"
	"github.com/epierre/nestor/internal/store"
)

var (
	_ Store      = (*FakeStore)(nil)
	_ AdminStore = (*FakeStore)(nil)
)

type fakeUser struct {
	id          identity.UserID
	displayName string
	activeID    bool
	disabled    bool
}

type fakeCredential struct {
	userID       identity.UserID
	loginName    string
	passwordHash string
	disabled     bool
}

type fakeSession struct {
	tokenHash []byte
	userID    identity.UserID
	createdAt time.Time
	expiresAt time.Time
	lastSeen  time.Time
}

// FakeStore is an in-memory implementation of Store and AdminStore for unit tests.
type FakeStore struct {
	mu       sync.Mutex
	users    map[identity.UserID]fakeUser
	creds    map[identity.UserID]fakeCredential
	sessions map[string]fakeSession
	ForceErr error
}

// NewFakeStore creates an empty FakeStore.
func NewFakeStore() *FakeStore {
	return &FakeStore{
		users:    make(map[identity.UserID]fakeUser),
		creds:    make(map[identity.UserID]fakeCredential),
		sessions: make(map[string]fakeSession),
	}
}

// UpsertUser seeds or updates a test user and active platform identity state.
func (s *FakeStore) UpsertUser(id identity.UserID, displayName string, activeIdentity bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.users[id] = fakeUser{
		id:          id,
		displayName: displayName,
		activeID:    activeIdentity,
		disabled:    !activeIdentity,
	}
}

// SetUserDisabled toggles user-level disablement and clears active sessions when disabled.
func (s *FakeStore) SetUserDisabled(id identity.UserID, disabled bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	u, ok := s.users[id]
	if !ok {
		return
	}
	u.disabled = disabled
	u.activeID = !disabled
	s.users[id] = u
	if disabled {
		for k, sess := range s.sessions {
			if sess.userID == id {
				delete(s.sessions, k)
			}
		}
	}
}

// GetCredential inspects a stored credential in tests.
func (s *FakeStore) GetCredential(id identity.UserID) (store.WebCredentialRecord, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, ok := s.creds[id]
	if !ok {
		return store.WebCredentialRecord{}, false
	}
	u := s.users[id]
	return store.WebCredentialRecord{
		UserID:       c.userID,
		DisplayName:  u.displayName,
		LoginName:    c.loginName,
		PasswordHash: c.passwordHash,
		Active:       !u.disabled && u.activeID && !c.disabled,
	}, true
}

// SessionCount returns total stored sessions for id.
func (s *FakeStore) SessionCount(id identity.UserID) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, sess := range s.sessions {
		if sess.userID == id {
			n++
		}
	}
	return n
}

// TotalSessionCount returns total stored sessions across all users.
func (s *FakeStore) TotalSessionCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.sessions)
}

// HasSessionHash reports whether a session with SHA-256 tokenHash exists.
func (s *FakeStore) HasSessionHash(tokenHash []byte) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.sessions[hex.EncodeToString(tokenHash)]
	return ok
}

// HasRawToken reports whether rawToken was erroneously stored as a map key.
func (s *FakeStore) HasRawToken(rawToken string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.sessions[rawToken]
	return ok
}

func (s *FakeStore) GetWebCredentialByLogin(_ context.Context, loginName string) (store.WebCredentialRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ForceErr != nil {
		return store.WebCredentialRecord{}, s.ForceErr
	}
	for _, c := range s.creds {
		if c.loginName == loginName {
			u := s.users[c.userID]
			return store.WebCredentialRecord{
				UserID:       c.userID,
				DisplayName:  u.displayName,
				LoginName:    c.loginName,
				PasswordHash: c.passwordHash,
				Active:       !u.disabled && u.activeID && !c.disabled,
			}, nil
		}
	}
	return store.WebCredentialRecord{}, store.ErrWebCredentialNotFound
}

func (s *FakeStore) CreateHTTPSession(_ context.Context, tokenHash []byte, userID identity.UserID, createdAt, expiresAt time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ForceErr != nil {
		return s.ForceErr
	}
	k := hex.EncodeToString(tokenHash)
	s.sessions[k] = fakeSession{
		tokenHash: slices.Clone(tokenHash),
		userID:    userID,
		createdAt: createdAt,
		expiresAt: expiresAt,
		lastSeen:  createdAt,
	}
	return nil
}

func (s *FakeStore) ResolveHTTPSession(_ context.Context, tokenHash []byte, now time.Time) (store.HTTPSessionUser, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ForceErr != nil {
		return store.HTTPSessionUser{}, s.ForceErr
	}
	k := hex.EncodeToString(tokenHash)
	sess, ok := s.sessions[k]
	if !ok || !sess.expiresAt.After(now) {
		return store.HTTPSessionUser{}, store.ErrHTTPSessionNotFound
	}
	u, ok := s.users[sess.userID]
	if !ok || u.disabled || !u.activeID {
		return store.HTTPSessionUser{}, store.ErrHTTPSessionNotFound
	}
	c, ok := s.creds[sess.userID]
	if !ok || c.disabled {
		return store.HTTPSessionUser{}, store.ErrHTTPSessionNotFound
	}
	if now.Sub(sess.lastSeen) >= 5*time.Minute {
		sess.lastSeen = now
		s.sessions[k] = sess
	}
	return store.HTTPSessionUser{
		UserID:      u.id,
		DisplayName: u.displayName,
		LoginName:   c.loginName,
	}, nil
}

func (s *FakeStore) DeleteHTTPSession(_ context.Context, tokenHash []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ForceErr != nil {
		return s.ForceErr
	}
	delete(s.sessions, hex.EncodeToString(tokenHash))
	return nil
}

func (s *FakeStore) DeleteUserHTTPSessions(_ context.Context, userID identity.UserID) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ForceErr != nil {
		return 0, s.ForceErr
	}
	var count int64
	for k, sess := range s.sessions {
		if sess.userID == userID {
			delete(s.sessions, k)
			count++
		}
	}
	return count, nil
}

func (s *FakeStore) DeleteExpiredHTTPSessions(_ context.Context, now time.Time) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ForceErr != nil {
		return 0, s.ForceErr
	}
	var count int64
	for k, sess := range s.sessions {
		if !sess.expiresAt.After(now) {
			delete(s.sessions, k)
			count++
		}
	}
	return count, nil
}

func (s *FakeStore) ListAuthUsers(_ context.Context, now time.Time) ([]store.AuthUserSummary, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ForceErr != nil {
		return nil, s.ForceErr
	}
	users := slices.SortedFunc(maps.Values(s.users), func(a, b fakeUser) int {
		return cmp.Compare(a.id, b.id)
	})
	out := make([]store.AuthUserSummary, 0, len(users))
	for _, u := range users {
		item := store.AuthUserSummary{
			UserID:       u.id,
			DisplayName:  u.displayName,
			UserDisabled: u.disabled || !u.activeID,
		}
		if c, ok := s.creds[u.id]; ok {
			item.HasCredential = true
			item.LoginName = c.loginName
			item.WebDisabled = c.disabled
		}
		for _, sess := range s.sessions {
			if sess.userID == u.id && sess.expiresAt.After(now) {
				item.ActiveSessions++
			}
		}
		out = append(out, item)
	}
	return out, nil
}

func (s *FakeStore) UpsertWebCredential(_ context.Context, userID identity.UserID, loginName, passwordHash string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ForceErr != nil {
		return s.ForceErr
	}
	if _, ok := s.users[userID]; !ok {
		return store.ErrUserNotFound
	}
	for uid, c := range s.creds {
		if uid != userID && c.loginName == loginName {
			return store.ErrLoginNameTaken
		}
	}
	s.creds[userID] = fakeCredential{
		userID:       userID,
		loginName:    loginName,
		passwordHash: passwordHash,
		disabled:     false,
	}
	for k, sess := range s.sessions {
		if sess.userID == userID {
			delete(s.sessions, k)
		}
	}
	return nil
}

func (s *FakeStore) DisableWebCredential(_ context.Context, userID identity.UserID) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ForceErr != nil {
		return 0, s.ForceErr
	}
	if _, ok := s.users[userID]; !ok {
		return 0, store.ErrUserNotFound
	}
	c, ok := s.creds[userID]
	if !ok {
		return 0, store.ErrWebCredentialNotFound
	}
	c.disabled = true
	s.creds[userID] = c
	var count int64
	for k, sess := range s.sessions {
		if sess.userID == userID {
			delete(s.sessions, k)
			count++
		}
	}
	return count, nil
}
