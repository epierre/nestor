package testutil

import (
	"cmp"
	"context"
	"slices"
	"time"

	"github.com/epierre/nestor/internal/identity"
	"github.com/epierre/nestor/internal/store"
)

type mailAccountKey struct {
	user    identity.UserID
	account string
}

type mailSendEntry struct {
	user    identity.UserID
	account string
	sentAt  time.Time
}

// UpsertMailAccount implements store.Store.
func (s *FakeStore) UpsertMailAccount(ctx context.Context, user identity.UserID, acct store.MailAccount) (store.MailAccount, error) {
	if err := store.RequireUser(ctx, user); err != nil {
		return store.MailAccount{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.mailAccounts == nil {
		s.mailAccounts = make(map[mailAccountKey]store.MailAccount)
	}
	now := time.Now().UTC()
	key := mailAccountKey{user: user, account: acct.Account}
	if prev, ok := s.mailAccounts[key]; ok {
		acct.CreatedAt = prev.CreatedAt
	} else {
		acct.CreatedAt = now
	}
	acct.UserID = user
	acct.UpdatedAt = now
	if acct.Provider == "" {
		acct.Provider = store.MailProviderIMAPSMTP
	}
	if acct.SMTPPort == 0 {
		acct.SMTPPort = 465
	}
	if acct.SMTPTLS == "" {
		acct.SMTPTLS = store.SMTPTLSImplicit
	}
	if acct.MaxSendsPerHour == 0 {
		acct.MaxSendsPerHour = 10
	}
	if acct.MaxSendsPerDay == 0 {
		acct.MaxSendsPerDay = 20
	}
	acct.OwnerAddresses = slices.Clone(acct.OwnerAddresses)
	s.mailAccounts[key] = acct
	return acct, nil
}

// GetMailAccount implements store.Store.
func (s *FakeStore) GetMailAccount(ctx context.Context, user identity.UserID, account string) (store.MailAccount, error) {
	if err := store.RequireUser(ctx, user); err != nil {
		return store.MailAccount{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	acct, ok := s.mailAccounts[mailAccountKey{user: user, account: account}]
	if !ok {
		return store.MailAccount{}, store.ErrMailAccountNotFound
	}
	return acct, nil
}

// ListMailAccounts implements store.Store.
func (s *FakeStore) ListMailAccounts(ctx context.Context, user identity.UserID) ([]store.MailAccount, error) {
	if err := store.RequireUser(ctx, user); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []store.MailAccount
	for k, acct := range s.mailAccounts {
		if k.user == user {
			out = append(out, acct)
		}
	}
	slices.SortFunc(out, func(a, b store.MailAccount) int {
		return cmp.Compare(a.Account, b.Account)
	})
	return out, nil
}

// DeleteMailAccount implements store.Store.
func (s *FakeStore) DeleteMailAccount(ctx context.Context, user identity.UserID, account string) error {
	if err := store.RequireUser(ctx, user); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	key := mailAccountKey{user: user, account: account}
	if _, ok := s.mailAccounts[key]; !ok {
		return store.ErrMailAccountNotFound
	}
	delete(s.mailAccounts, key)
	delete(s.briefingMailCursors, key)
	delete(s.credentials, credentialKey{user: user, key: "mail_imap_" + account})
	delete(s.credentials, credentialKey{user: user, key: "mail_smtp_" + account})
	s.mailSendLog = slices.DeleteFunc(s.mailSendLog, func(e mailSendEntry) bool {
		return e.user == user && e.account == account
	})
	s.indexedMail = slices.DeleteFunc(s.indexedMail, func(m fakeIndexedEmail) bool {
		return m.user == user && m.msg.Account == account
	})
	for sk := range s.emailSyncStates {
		if sk.user == user && sk.account == account {
			delete(s.emailSyncStates, sk)
		}
	}
	s.emailInboxEvents = slices.DeleteFunc(s.emailInboxEvents, func(ev store.EmailInboxEvent) bool {
		return ev.UserID == user && ev.Account == account
	})
	return nil
}

// CountMailSendsSince implements store.Store.
func (s *FakeStore) CountMailSendsSince(ctx context.Context, user identity.UserID, account string, since time.Time) (int, error) {
	if err := store.RequireUser(ctx, user); err != nil {
		return 0, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	count := 0
	for _, e := range s.mailSendLog {
		if e.user == user && e.account == account && !e.sentAt.Before(since) {
			count++
		}
	}
	return count, nil
}

// RecordMailSend implements store.Store.
func (s *FakeStore) RecordMailSend(ctx context.Context, user identity.UserID, account string, sentAt time.Time) error {
	if err := store.RequireUser(ctx, user); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.mailSendLog = append(s.mailSendLog, mailSendEntry{
		user:    user,
		account: account,
		sentAt:  sentAt,
	})
	return nil
}
