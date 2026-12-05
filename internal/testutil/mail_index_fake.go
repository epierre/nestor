package testutil

import (
	"cmp"
	"context"
	"slices"
	"strings"

	"github.com/epierre/nestor/internal/identity"
	"github.com/epierre/nestor/internal/store"
)

type syncStateKey struct {
	user    identity.UserID
	account string
	folder  string
}

type fakeIndexedAttachment struct {
	id  int64
	att store.IndexedAttachmentInput
}

type fakeIndexedEmail struct {
	id          int64
	user        identity.UserID
	msg         store.IndexedEmailInput
	attachments []fakeIndexedAttachment
}

var fakeAccentReplacer = strings.NewReplacer(
	"à", "a", "â", "a", "ä", "a", "á", "a",
	"ç", "c",
	"é", "e", "è", "e", "ê", "e", "ë", "e",
	"î", "i", "ï", "i", "í", "i",
	"ô", "o", "ö", "o", "ó", "o",
	"ù", "u", "û", "u", "ü", "u", "ú", "u",
	"ÿ", "y",
	"œ", "oe", "æ", "ae", "ß", "ss",
)

// foldASCII folds FR/DE diacritics and lowercases s so FakeStore approximates Postgres unaccent()
// + case-insensitive matching in unit tests without external imports.
func foldASCII(s string) string {
	return fakeAccentReplacer.Replace(strings.ToLower(s))
}

// SeedIndexedMail inserts or updates an indexed message in FakeStore for unit tests.
func (s *FakeStore) SeedIndexedMail(user identity.UserID, msg store.IndexedEmailInput) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.upsertIndexedEmailLocked(user, msg)
}

func (s *FakeStore) upsertIndexedEmailLocked(user identity.UserID, msg store.IndexedEmailInput) int64 {
	atts := make([]fakeIndexedAttachment, len(msg.Attachments))
	for i, a := range msg.Attachments {
		s.nextAttID++
		atts[i] = fakeIndexedAttachment{id: s.nextAttID, att: a}
	}
	for i := range s.indexedMail {
		cur := &s.indexedMail[i]
		if cur.user == user && cur.msg.Account == msg.Account && cur.msg.Folder == msg.Folder &&
			cur.msg.UIDValidity == msg.UIDValidity && cur.msg.UID == msg.UID {
			cur.msg = msg
			cur.attachments = atts
			return cur.id
		}
	}
	id := s.id()
	s.indexedMail = append(s.indexedMail, fakeIndexedEmail{
		id:          id,
		user:        user,
		msg:         msg,
		attachments: atts,
	})
	return id
}

// SearchIndexedMail implements store.Store.
func (s *FakeStore) SearchIndexedMail(ctx context.Context, user identity.UserID, filter store.MailSearchFilter) ([]store.MailSearchHit, error) {
	if err := store.RequireUser(ctx, user); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	limit := filter.Limit
	if limit <= 0 {
		limit = 10
	}
	if limit > 30 {
		limit = 30
	}

	var hits []store.MailSearchHit
	for _, entry := range s.indexedMail {
		if entry.user != user {
			continue
		}
		m := entry.msg
		if filter.Account != "" && m.Account != filter.Account {
			continue
		}
		if filter.Folder != "" && m.Folder != filter.Folder {
			continue
		}
		if filter.From != "" && !strings.Contains(foldASCII(m.From), foldASCII(filter.From)) {
			continue
		}
		if filter.To != "" && !strings.Contains(foldASCII(strings.Join(m.To, " ")), foldASCII(filter.To)) {
			continue
		}
		if filter.After != nil && m.SentAt.Before(*filter.After) {
			continue
		}
		if filter.Before != nil && !m.SentAt.Before(*filter.Before) {
			continue
		}
		if filter.HasAttachment != nil {
			has := len(entry.attachments) > 0
			if has != *filter.HasAttachment {
				continue
			}
		}
		if filter.Filename != "" {
			fnFold := foldASCII(filter.Filename)
			found := false
			for _, a := range entry.attachments {
				if strings.Contains(foldASCII(a.att.Filename), fnFold) {
					found = true
					break
				}
			}
			if !found {
				continue
			}
		}
		if len(filter.Labels) > 0 {
			allMatch := true
			for _, lbl := range filter.Labels {
				if !slices.Contains(m.Flags, lbl) {
					allMatch = false
					break
				}
			}
			if !allMatch {
				continue
			}
		}

		rank := 0.0
		bodySnippet := m.BodyText
		if len(bodySnippet) > 240 {
			bodySnippet = bodySnippet[:240]
		}
		attHits := make([]store.MailAttachmentHit, 0, len(entry.attachments))

		if len(filter.Queries) > 0 {
			msgHaystack := foldASCII(m.Subject + " " + m.From + " " + strings.Join(m.To, " ") + " " + m.BodyText)
			msgMatched := false
			attAnyMatched := false
			for _, q := range filter.Queries {
				if matchQueryTokens(msgHaystack, q.Query) {
					msgMatched = true
					rank += 1.0
				}
			}
			for _, a := range entry.attachments {
				attHaystack := foldASCII(a.att.Filename + " " + a.att.ExtractedText)
				matched := false
				for _, q := range filter.Queries {
					if matchQueryTokens(attHaystack, q.Query) {
						matched = true
						attAnyMatched = true
						rank += 0.8
						break
					}
				}
				if !matched && filter.Filename != "" && strings.Contains(foldASCII(a.att.Filename), foldASCII(filter.Filename)) {
					matched = true
				}
				snip := ""
				if matched && a.att.ExtractedText != "" {
					snip = a.att.ExtractedText
					if len(snip) > 240 {
						snip = snip[:240]
					}
				}
				attHits = append(attHits, store.MailAttachmentHit{
					PartID:           a.att.PartID,
					Filename:         a.att.Filename,
					MIMEType:         a.att.MIMEType,
					SizeBytes:        a.att.SizeBytes,
					ExtractionStatus: a.att.ExtractionStatus,
					Snippet:          snip,
					Matched:          matched,
				})
			}
			if !msgMatched && !attAnyMatched {
				continue
			}
		} else {
			for _, a := range entry.attachments {
				matched := filter.Filename != "" && strings.Contains(foldASCII(a.att.Filename), foldASCII(filter.Filename))
				attHits = append(attHits, store.MailAttachmentHit{
					PartID:           a.att.PartID,
					Filename:         a.att.Filename,
					MIMEType:         a.att.MIMEType,
					SizeBytes:        a.att.SizeBytes,
					ExtractionStatus: a.att.ExtractionStatus,
					Matched:          matched,
				})
			}
		}

		hits = append(hits, store.MailSearchHit{
			Account:     m.Account,
			Folder:      m.Folder,
			UID:         m.UID,
			MessageID:   m.MessageID,
			From:        m.From,
			To:          slices.Clone(m.To),
			Cc:          slices.Clone(m.Cc),
			Subject:     m.Subject,
			SentAt:      m.SentAt,
			Flags:       slices.Clone(m.Flags),
			BodySnippet: bodySnippet,
			Attachments: attHits,
			Rank:        rank,
		})
	}

	slices.SortFunc(hits, func(a, b store.MailSearchHit) int {
		if a.Rank != b.Rank {
			return cmp.Compare(b.Rank, a.Rank)
		}
		if !a.SentAt.Equal(b.SentAt) {
			if a.SentAt.After(b.SentAt) {
				return -1
			}
			return 1
		}
		return cmp.Compare(b.UID, a.UID)
	})
	if len(hits) > limit {
		hits = hits[:limit]
	}
	return hits, nil
}

func matchQueryTokens(haystack, query string) bool {
	tokens := strings.Fields(foldASCII(query))
	if len(tokens) == 0 {
		return false
	}
	for _, tok := range tokens {
		if !strings.Contains(haystack, tok) {
			return false
		}
	}
	return true
}

// FakeMailIndexStore exposes the mailindex store surface backed by a FakeStore with strict
// store.RequireUser checks on every user-scoped method.
type FakeMailIndexStore struct {
	Base *FakeStore
}

// NewFakeMailIndexStore returns a FakeMailIndexStore backed by base (or a fresh FakeStore if nil).
func NewFakeMailIndexStore(base *FakeStore) *FakeMailIndexStore {
	if base == nil {
		base = NewFakeStore()
	}
	return &FakeMailIndexStore{Base: base}
}

func (s *FakeMailIndexStore) ListActiveUsers(ctx context.Context) ([]identity.UserID, error) {
	return s.Base.ListActiveUsers(ctx)
}

func (s *FakeMailIndexStore) ListIMAPAccountsForUser(ctx context.Context, user identity.UserID) ([]store.IndexedMailAccount, error) {
	if err := store.RequireUser(ctx, user); err != nil {
		return nil, err
	}
	accounts, err := s.Base.ListMailAccounts(ctx, user)
	if err != nil {
		return nil, err
	}
	var out []store.IndexedMailAccount
	for _, a := range accounts {
		key := "mail_imap_" + a.Account
		cred, err := s.Base.GetCredential(ctx, user, key)
		if err != nil {
			continue
		}
		out = append(out, store.IndexedMailAccount{
			UserID:        user,
			Account:       a.Account,
			Role:          a.Role,
			Address:       a.Address,
			DisplayName:   a.DisplayName,
			Provider:      a.Provider,
			IMAPHost:      a.IMAPHost,
			IMAPPort:      a.IMAPPort,
			IMAPUsername:  a.IMAPUsername,
			CredentialKey: key,
			Ciphertext:    slices.Clone(cred.Ciphertext),
			Nonce:         slices.Clone(cred.Nonce),
		})
	}
	return out, nil
}

func (s *FakeMailIndexStore) GetSyncState(ctx context.Context, user identity.UserID, account, folder string) (store.EmailSyncState, error) {
	if err := store.RequireUser(ctx, user); err != nil {
		return store.EmailSyncState{}, err
	}
	s.Base.mu.Lock()
	defer s.Base.mu.Unlock()
	st, ok := s.Base.emailSyncStates[syncStateKey{user: user, account: account, folder: folder}]
	if !ok {
		return store.EmailSyncState{}, store.ErrSyncStateNotFound
	}
	return st, nil
}

func (s *FakeMailIndexStore) ResetFolderIndex(ctx context.Context, user identity.UserID, account, folder string, newUIDValidity uint32) error {
	if err := store.RequireUser(ctx, user); err != nil {
		return err
	}
	s.Base.mu.Lock()
	defer s.Base.mu.Unlock()
	s.Base.indexedMail = slices.DeleteFunc(s.Base.indexedMail, func(m fakeIndexedEmail) bool {
		return m.user == user && m.msg.Account == account && m.msg.Folder == folder
	})
	if s.Base.emailSyncStates == nil {
		s.Base.emailSyncStates = make(map[syncStateKey]store.EmailSyncState)
	}
	s.Base.emailSyncStates[syncStateKey{user: user, account: account, folder: folder}] = store.EmailSyncState{
		UserID:      user,
		Account:     account,
		Folder:      folder,
		UIDValidity: newUIDValidity,
	}
	return nil
}

func (s *FakeMailIndexStore) UpsertIndexedBatch(ctx context.Context, user identity.UserID, state store.EmailSyncState, msgs []store.IndexedEmailInput) error {
	if err := store.RequireUser(ctx, user); err != nil {
		return err
	}
	s.Base.mu.Lock()
	defer s.Base.mu.Unlock()
	for _, msg := range msgs {
		msgID := s.Base.upsertIndexedEmailLocked(user, msg)
		if msg.InboxEvent != nil {
			s.Base.enqueueInboxEventLocked(user, msg, msgID)
		}
	}
	if s.Base.emailSyncStates == nil {
		s.Base.emailSyncStates = make(map[syncStateKey]store.EmailSyncState)
	}
	key := syncStateKey{user: user, account: state.Account, folder: state.Folder}
	prev := s.Base.emailSyncStates[key]
	if prev.UIDValidity == state.UIDValidity {
		if prev.LastUID > state.LastUID {
			state.LastUID = prev.LastUID
		}
		if prev.HighestModSeq > state.HighestModSeq {
			state.HighestModSeq = prev.HighestModSeq
		}
	}
	state.UserID = user
	s.Base.emailSyncStates[key] = state
	return nil
}

func (s *FakeMailIndexStore) UpdateMessageFlags(ctx context.Context, user identity.UserID, account, folder string, uidvalidity, uid uint32, flags []string) error {
	if err := store.RequireUser(ctx, user); err != nil {
		return err
	}
	s.Base.mu.Lock()
	defer s.Base.mu.Unlock()
	for i := range s.Base.indexedMail {
		m := &s.Base.indexedMail[i]
		if m.user == user && m.msg.Account == account && m.msg.Folder == folder &&
			m.msg.UIDValidity == uidvalidity && m.msg.UID == uid {
			m.msg.Flags = slices.Clone(flags)
		}
	}
	return nil
}

func (s *FakeMailIndexStore) UpdateFolderModSeq(ctx context.Context, user identity.UserID, account, folder string, uidvalidity uint32, highestModSeq uint64) error {
	if err := store.RequireUser(ctx, user); err != nil {
		return err
	}
	s.Base.mu.Lock()
	defer s.Base.mu.Unlock()
	key := syncStateKey{user: user, account: account, folder: folder}
	if st, ok := s.Base.emailSyncStates[key]; ok && st.UIDValidity == uidvalidity {
		if highestModSeq > st.HighestModSeq {
			st.HighestModSeq = highestModSeq
			s.Base.emailSyncStates[key] = st
		}
	}
	return nil
}

func (s *FakeMailIndexStore) PruneDeletedUIDs(ctx context.Context, user identity.UserID, account, folder string, uidvalidity uint32, liveUIDs []uint32) error {
	if err := store.RequireUser(ctx, user); err != nil {
		return err
	}
	s.Base.mu.Lock()
	defer s.Base.mu.Unlock()
	s.Base.indexedMail = slices.DeleteFunc(s.Base.indexedMail, func(m fakeIndexedEmail) bool {
		if m.user != user || m.msg.Account != account || m.msg.Folder != folder || m.msg.UIDValidity != uidvalidity {
			return false
		}
		return !slices.Contains(liveUIDs, m.msg.UID)
	})
	return nil
}

func (s *FakeMailIndexStore) ListPendingAttachments(ctx context.Context, user identity.UserID, limit int) ([]store.PendingAttachment, error) {
	if err := store.RequireUser(ctx, user); err != nil {
		return nil, err
	}
	if limit <= 0 {
		limit = 20
	}
	s.Base.mu.Lock()
	defer s.Base.mu.Unlock()
	var out []store.PendingAttachment
	for _, m := range s.Base.indexedMail {
		if m.user != user {
			continue
		}
		for _, a := range m.attachments {
			if a.att.ExtractionStatus == store.AttachmentStatusPending {
				out = append(out, store.PendingAttachment{
					ID:          a.id,
					UserID:      user,
					Account:     m.msg.Account,
					Folder:      m.msg.Folder,
					UIDValidity: m.msg.UIDValidity,
					UID:         m.msg.UID,
					PartID:      a.att.PartID,
					Filename:    a.att.Filename,
					MIMEType:    a.att.MIMEType,
					SizeBytes:   a.att.SizeBytes,
				})
				if len(out) >= limit {
					return out, nil
				}
			}
		}
	}
	return out, nil
}

func (s *FakeMailIndexStore) UpdateAttachmentExtraction(ctx context.Context, user identity.UserID, attachmentID int64, status, text, lang string) error {
	if err := store.RequireUser(ctx, user); err != nil {
		return err
	}
	s.Base.mu.Lock()
	defer s.Base.mu.Unlock()
	for i := range s.Base.indexedMail {
		m := &s.Base.indexedMail[i]
		if m.user != user {
			continue
		}
		for j := range m.attachments {
			if m.attachments[j].id == attachmentID {
				m.attachments[j].att.ExtractionStatus = status
				m.attachments[j].att.ExtractedText = text
				m.attachments[j].att.DetectedLang = lang
				return nil
			}
		}
	}
	return nil
}
