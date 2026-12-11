package testutil

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/epierre/nestor/internal/identity"
	"github.com/epierre/nestor/internal/store"
)

func (s *FakeStore) enqueueInboxEventLocked(user identity.UserID, msg store.IndexedEmailInput, emailMsgID int64) {
	ev := msg.InboxEvent
	rfcID := strings.TrimSpace(ev.RFCMessageID)
	if rfcID == "" {
		rfcID = strings.TrimSpace(msg.MessageID)
	}
	for _, existing := range s.emailInboxEvents {
		if existing.UserID != user || existing.Account != msg.Account {
			continue
		}
		if existing.UIDValidity == msg.UIDValidity && existing.UID == msg.UID {
			return
		}
		if rfcID != "" && existing.RFCMessageID == rfcID {
			return
		}
	}
	var raw []byte
	if !ev.RawTooLarge && len(ev.RawMessage) > 0 {
		raw = slices.Clone(ev.RawMessage)
	}
	msgIDCopy := emailMsgID
	s.emailInboxEvents = append(s.emailInboxEvents, store.EmailInboxEvent{
		ID:             s.id(),
		UserID:         user,
		Account:        msg.Account,
		Folder:         msg.Folder,
		UIDValidity:    msg.UIDValidity,
		UID:            msg.UID,
		RFCMessageID:   rfcID,
		EmailMessageID: &msgIDCopy,
		RawMessage:     raw,
		RawTooLarge:    ev.RawTooLarge,
		Status:         store.InboxEventStatusPending,
		CreatedAt:      time.Now().UTC(),
	})
}

// EmailInboxEvents returns a snapshot of user's queued inbox events for test assertions.
func (s *FakeStore) EmailInboxEvents(user identity.UserID) []store.EmailInboxEvent {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []store.EmailInboxEvent
	for _, ev := range s.emailInboxEvents {
		if ev.UserID == user {
			cp := ev
			cp.RawMessage = slices.Clone(ev.RawMessage)
			out = append(out, cp)
		}
	}
	return out
}

// EmailThreadConversation implements store.Store.
func (s *FakeStore) EmailThreadConversation(ctx context.Context, user identity.UserID, threadKey string) (store.Conversation, error) {
	if err := store.RequireUser(ctx, user); err != nil {
		return store.Conversation{}, err
	}
	key := strings.TrimSpace(threadKey)
	if key == "" {
		return store.Conversation{}, errors.New("email thread key must not be empty")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.touchUser(user)
	for _, c := range s.conversations {
		if c.UserID == user && c.Channel == store.ChannelEmail && c.ThreadKey == key {
			return c, nil
		}
	}
	c := store.Conversation{
		ID:        s.id(),
		UserID:    user,
		Channel:   store.ChannelEmail,
		ThreadKey: key,
		StartedAt: time.Now(),
	}
	s.conversations = append(s.conversations, c)
	return c, nil
}

// ClaimNextEmailInboxEvent implements store.Store.
func (s *FakeStore) ClaimNextEmailInboxEvent(ctx context.Context, user identity.UserID, now, _ time.Time) (store.EmailInboxEvent, bool, error) {
	if err := store.RequireUser(ctx, user); err != nil {
		return store.EmailInboxEvent{}, false, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, ev := range s.emailInboxEvents {
		if ev.UserID != user || ev.ProcessedAt != nil {
			continue
		}
		if ev.NextRetryAt != nil && ev.NextRetryAt.After(now) {
			continue
		}
		cp := ev
		cp.RawMessage = slices.Clone(ev.RawMessage)
		return cp, true, nil
	}
	return store.EmailInboxEvent{}, false, nil
}

// MarkEmailInboxEventSending implements store.Store.
func (s *FakeStore) MarkEmailInboxEventSending(ctx context.Context, user identity.UserID, eventID int64, at time.Time) error {
	if err := store.RequireUser(ctx, user); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.emailInboxEvents {
		ev := &s.emailInboxEvents[i]
		if ev.ID == eventID && ev.UserID == user && ev.ProcessedAt == nil {
			t := at
			ev.ReplySendingAt = &t
			return nil
		}
	}
	return store.ErrEmailInboxEventNotFound
}

// RequeueEmailInboxEvent implements store.Store.
func (s *FakeStore) RequeueEmailInboxEvent(ctx context.Context, user identity.UserID, eventID int64, nextRetryAt time.Time, reason string) error {
	if err := store.RequireUser(ctx, user); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.emailInboxEvents {
		ev := &s.emailInboxEvents[i]
		if ev.ID == eventID && ev.UserID == user && ev.ProcessedAt == nil {
			ev.Attempts++
			t := nextRetryAt
			ev.NextRetryAt = &t
			ev.ReplySendingAt = nil
			ev.RejectionReason = reason
			return nil
		}
	}
	return store.ErrEmailInboxEventNotFound
}

// CompleteEmailInboxEvent implements store.Store.
func (s *FakeStore) CompleteEmailInboxEvent(ctx context.Context, user identity.UserID, eventID int64, status, reason string, at time.Time) error {
	if err := store.RequireUser(ctx, user); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.emailInboxEvents {
		ev := &s.emailInboxEvents[i]
		if ev.ID == eventID && ev.UserID == user {
			t := at
			ev.Status = status
			ev.RejectionReason = reason
			ev.ProcessedAt = &t
			ev.ReplySendingAt = nil
			ev.RawMessage = nil
			return nil
		}
	}
	return store.ErrEmailInboxEventNotFound
}

// GetIndexedEmailWithAttachments implements store.Store.
func (s *FakeStore) GetIndexedEmailWithAttachments(ctx context.Context, user identity.UserID, emailMessageID int64) (store.IndexedEmailDetail, error) {
	if err := store.RequireUser(ctx, user); err != nil {
		return store.IndexedEmailDetail{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, entry := range s.indexedMail {
		if entry.user == user && entry.id == emailMessageID {
			atts := make([]store.MailAttachmentDetail, 0, len(entry.attachments))
			for _, a := range entry.attachments {
				atts = append(atts, store.MailAttachmentDetail{
					PartID:           a.att.PartID,
					Filename:         a.att.Filename,
					MIMEType:         a.att.MIMEType,
					SizeBytes:        a.att.SizeBytes,
					ContentSHA256:    a.att.ContentSHA256,
					ExtractionStatus: a.att.ExtractionStatus,
					ExtractedText:    a.att.ExtractedText,
					TextTruncated:    a.att.TextTruncated,
				})
			}
			return store.IndexedEmailDetail{
				ID:            entry.id,
				Account:       entry.msg.Account,
				Folder:        entry.msg.Folder,
				UIDValidity:   entry.msg.UIDValidity,
				UID:           entry.msg.UID,
				MessageID:     entry.msg.MessageID,
				InReplyTo:     entry.msg.InReplyTo,
				ReferencesIDs: slices.Clone(entry.msg.ReferencesIDs),
				From:          entry.msg.From,
				To:            slices.Clone(entry.msg.To),
				Cc:            slices.Clone(entry.msg.Cc),
				Subject:       entry.msg.Subject,
				SentAt:        entry.msg.SentAt,
				BodyText:      entry.msg.BodyText,
				Attachments:   atts,
			}, nil
		}
	}
	return store.IndexedEmailDetail{}, store.ErrIndexedEmailNotFound
}
