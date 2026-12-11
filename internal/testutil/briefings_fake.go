package testutil

import (
	"cmp"
	"context"
	"slices"
	"time"

	"github.com/epierre/nestor/internal/identity"
	"github.com/epierre/nestor/internal/store"
)

type briefingScheduleKey struct {
	user identity.UserID
	kind string
}

func cloneTimePtr(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	v := *t
	return &v
}

func cloneInt64Ptr(v *int64) *int64 {
	if v == nil {
		return nil
	}
	cp := *v
	return &cp
}

func cloneBriefingSchedule(s store.BriefingSchedule) store.BriefingSchedule {
	s.DaysOfWeek = slices.Clone(s.DaysOfWeek)
	s.CalendarIDs = slices.Clone(s.CalendarIDs)
	if s.CalendarIDs == nil {
		s.CalendarIDs = []string{}
	}
	s.NextRunAt = cloneTimePtr(s.NextRunAt)
	return s
}

func cloneBriefingRun(r store.BriefingRun) store.BriefingRun {
	r.ScheduledAt = cloneTimePtr(r.ScheduledAt)
	r.NextRetryAt = cloneTimePtr(r.NextRetryAt)
	r.StartedAt = cloneTimePtr(r.StartedAt)
	r.WindowStart = cloneTimePtr(r.WindowStart)
	r.WindowEnd = cloneTimePtr(r.WindowEnd)
	r.ConversationID = cloneInt64Ptr(r.ConversationID)
	r.DeliveredAt = cloneTimePtr(r.DeliveredAt)
	r.FailureNoticeSentAt = cloneTimePtr(r.FailureNoticeSentAt)
	return r
}

// UpsertBriefingSchedule implements store.Store.
func (s *FakeStore) UpsertBriefingSchedule(ctx context.Context, user identity.UserID, sched store.BriefingSchedule) (store.BriefingSchedule, error) {
	if err := store.RequireUser(ctx, user); err != nil {
		return store.BriefingSchedule{}, err
	}
	calIDs, err := store.NormalizeBriefingCalendarIDs(sched.Kind, sched.CalendarIDs)
	if err != nil {
		return store.BriefingSchedule{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.briefingSchedules == nil {
		s.briefingSchedules = make(map[briefingScheduleKey]store.BriefingSchedule)
	}
	now := time.Now().UTC()
	key := briefingScheduleKey{user: user, kind: sched.Kind}
	if prev, ok := s.briefingSchedules[key]; ok {
		sched.CreatedAt = prev.CreatedAt
	} else {
		sched.CreatedAt = now
	}
	sched.UserID = user
	if len(sched.DaysOfWeek) == 0 {
		sched.DaysOfWeek = []int{1, 2, 3, 4, 5}
	} else {
		cp := slices.Clone(sched.DaysOfWeek)
		slices.Sort(cp)
		sched.DaysOfWeek = slices.Compact(cp)
	}
	sched.CalendarIDs = calIDs
	sched.NextRunAt = cloneTimePtr(sched.NextRunAt)
	sched.UpdatedAt = now
	s.briefingSchedules[key] = sched
	return cloneBriefingSchedule(sched), nil
}

// GetBriefingSchedule implements store.Store.
func (s *FakeStore) GetBriefingSchedule(ctx context.Context, user identity.UserID, kind string) (store.BriefingSchedule, error) {
	if err := store.RequireUser(ctx, user); err != nil {
		return store.BriefingSchedule{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	sc, ok := s.briefingSchedules[briefingScheduleKey{user: user, kind: kind}]
	if !ok {
		return store.BriefingSchedule{}, store.ErrBriefingScheduleNotFound
	}
	return cloneBriefingSchedule(sc), nil
}

// ListBriefingSchedules implements store.Store.
func (s *FakeStore) ListBriefingSchedules(ctx context.Context, user identity.UserID) ([]store.BriefingSchedule, error) {
	if err := store.RequireUser(ctx, user); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []store.BriefingSchedule
	for k, sc := range s.briefingSchedules {
		if k.user == user {
			out = append(out, cloneBriefingSchedule(sc))
		}
	}
	slices.SortFunc(out, func(a, b store.BriefingSchedule) int {
		return cmp.Compare(a.Kind, b.Kind)
	})
	return out, nil
}

// EnqueueScheduledBriefingRun implements store.Store.
func (s *FakeStore) EnqueueScheduledBriefingRun(ctx context.Context, user identity.UserID, run *store.BriefingRun, kind string, nextRunAt *time.Time) (store.BriefingRun, bool, error) {
	if err := store.RequireUser(ctx, user); err != nil {
		return store.BriefingRun{}, false, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	key := briefingScheduleKey{user: user, kind: kind}
	sc, ok := s.briefingSchedules[key]
	if !ok {
		return store.BriefingRun{}, false, store.ErrBriefingScheduleNotFound
	}
	var (
		created  store.BriefingRun
		inserted bool
	)
	if run != nil {
		duplicate := false
		if (run.Trigger == store.BriefingTriggerScheduled || run.Trigger == store.BriefingTriggerCatchup) && run.ScheduledLocalDate != "" {
			for _, existing := range s.briefingRuns {
				if existing.UserID == user && existing.Kind == run.Kind &&
					(existing.Trigger == store.BriefingTriggerScheduled || existing.Trigger == store.BriefingTriggerCatchup) &&
					existing.ScheduledLocalDate == run.ScheduledLocalDate {
					duplicate = true
					break
				}
			}
		}
		if !duplicate {
			r := cloneBriefingRun(*run)
			r.ID = s.id()
			r.UserID = user
			if r.Status == "" {
				r.Status = store.BriefingStatusPending
			}
			r.CreatedAt = time.Now().UTC()
			s.briefingRuns = append(s.briefingRuns, r)
			created = cloneBriefingRun(r)
			inserted = true
		}
	}
	sc.NextRunAt = cloneTimePtr(nextRunAt)
	sc.UpdatedAt = time.Now().UTC()
	s.briefingSchedules[key] = sc
	return created, inserted, nil
}

// EnqueueManualBriefingRun implements store.Store.
func (s *FakeStore) EnqueueManualBriefingRun(ctx context.Context, user identity.UserID, kind string) (store.BriefingRun, error) {
	if err := store.RequireUser(ctx, user); err != nil {
		return store.BriefingRun{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, existing := range s.briefingRuns {
		if existing.UserID == user && existing.Kind == kind && existing.Trigger == store.BriefingTriggerManual {
			switch existing.Status {
			case store.BriefingStatusPending, store.BriefingStatusRunning, store.BriefingStatusRetrying, store.BriefingStatusGenerated:
				return store.BriefingRun{}, store.ErrBriefingRunAlreadyActive
			}
		}
	}
	r := store.BriefingRun{
		ID:             s.id(),
		UserID:         user,
		Kind:           kind,
		Trigger:        store.BriefingTriggerManual,
		AdvancesCursor: false,
		Status:         store.BriefingStatusPending,
		CreatedAt:      time.Now().UTC(),
	}
	s.briefingRuns = append(s.briefingRuns, r)
	return cloneBriefingRun(r), nil
}

// ClaimNextBriefingRun implements store.Store.
func (s *FakeStore) ClaimNextBriefingRun(ctx context.Context, user identity.UserID, now, staleRunningBefore time.Time) (store.BriefingRun, bool, error) {
	if err := store.RequireUser(ctx, user); err != nil {
		return store.BriefingRun{}, false, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.briefingRuns {
		r := &s.briefingRuns[i]
		if r.UserID != user {
			continue
		}
		ready := false
		switch r.Status {
		case store.BriefingStatusPending:
			ready = true
		case store.BriefingStatusRetrying, store.BriefingStatusGenerated:
			ready = r.NextRetryAt == nil || !r.NextRetryAt.After(now)
		case store.BriefingStatusRunning:
			ready = r.StartedAt == nil || !r.StartedAt.After(staleRunningBefore)
		}
		if !ready {
			continue
		}
		r.Status = store.BriefingStatusRunning
		started := now
		r.StartedAt = &started
		return cloneBriefingRun(*r), true, nil
	}
	return store.BriefingRun{}, false, nil
}

// MarkBriefingRunGenerated implements store.Store.
func (s *FakeStore) MarkBriefingRunGenerated(ctx context.Context, user identity.UserID, runID int64, update store.BriefingRun) error {
	if err := store.RequireUser(ctx, user); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.briefingRuns {
		r := &s.briefingRuns[i]
		if r.ID == runID && r.UserID == user {
			r.Status = store.BriefingStatusGenerated
			r.RenderedText = update.RenderedText
			r.WindowStart = cloneTimePtr(update.WindowStart)
			r.WindowEnd = cloneTimePtr(update.WindowEnd)
			r.ItemsScanned = update.ItemsScanned
			r.ItemsIncluded = update.ItemsIncluded
			r.Truncated = update.Truncated
			if update.ConversationID != nil {
				r.ConversationID = cloneInt64Ptr(update.ConversationID)
			}
			r.NextRetryAt = nil
			r.FailureStage = ""
			r.ErrorCode = ""
			return nil
		}
	}
	return store.ErrBriefingRunNotFound
}

// MarkBriefingRunDelivered implements store.Store.
func (s *FakeStore) MarkBriefingRunDelivered(ctx context.Context, user identity.UserID, runID int64, conversationID *int64, deliveredAt time.Time) error {
	if err := store.RequireUser(ctx, user); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.briefingRuns {
		r := &s.briefingRuns[i]
		if r.ID == runID && r.UserID == user {
			r.Status = store.BriefingStatusDelivered
			if conversationID != nil {
				r.ConversationID = cloneInt64Ptr(conversationID)
			}
			t := deliveredAt
			r.DeliveredAt = &t
			r.NextRetryAt = nil
			r.FailureStage = ""
			r.ErrorCode = ""
			return nil
		}
	}
	return store.ErrBriefingRunNotFound
}

// RequeueBriefingRun implements store.Store.
func (s *FakeStore) RequeueBriefingRun(ctx context.Context, user identity.UserID, runID int64, status string, nextRetryAt time.Time, failureStage, errorCode string) error {
	if err := store.RequireUser(ctx, user); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.briefingRuns {
		r := &s.briefingRuns[i]
		if r.ID == runID && r.UserID == user {
			r.Attempts++
			r.Status = status
			t := nextRetryAt
			r.NextRetryAt = &t
			r.FailureStage = failureStage
			r.ErrorCode = errorCode
			return nil
		}
	}
	return store.ErrBriefingRunNotFound
}

// FailBriefingRun implements store.Store.
func (s *FakeStore) FailBriefingRun(ctx context.Context, user identity.UserID, runID int64, failureStage, errorCode string) error {
	if err := store.RequireUser(ctx, user); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.briefingRuns {
		r := &s.briefingRuns[i]
		if r.ID == runID && r.UserID == user {
			r.Status = store.BriefingStatusFailed
			r.NextRetryAt = nil
			r.FailureStage = failureStage
			r.ErrorCode = errorCode
			return nil
		}
	}
	return store.ErrBriefingRunNotFound
}

// CancelPendingBriefingRetries implements store.Store.
func (s *FakeStore) CancelPendingBriefingRetries(ctx context.Context, user identity.UserID, kind string) (int64, error) {
	if err := store.RequireUser(ctx, user); err != nil {
		return 0, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var n int64
	for i := range s.briefingRuns {
		r := &s.briefingRuns[i]
		if r.UserID == user && r.Kind == kind &&
			(r.Trigger == store.BriefingTriggerScheduled || r.Trigger == store.BriefingTriggerCatchup) &&
			(r.Status == store.BriefingStatusPending || r.Status == store.BriefingStatusRetrying) {
			r.Status = store.BriefingStatusSkippedStale
			r.NextRetryAt = nil
			n++
		}
	}
	return n, nil
}

// ListUnnotifiedFailedBriefingRuns implements store.Store.
func (s *FakeStore) ListUnnotifiedFailedBriefingRuns(ctx context.Context, user identity.UserID, since time.Time) ([]store.BriefingRun, error) {
	if err := store.RequireUser(ctx, user); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []store.BriefingRun
	for _, r := range s.briefingRuns {
		if r.UserID == user && r.Status == store.BriefingStatusFailed && r.FailureNoticeSentAt == nil && !r.CreatedAt.Before(since) {
			out = append(out, cloneBriefingRun(r))
		}
	}
	return out, nil
}

// MarkBriefingFailureNoticed implements store.Store.
func (s *FakeStore) MarkBriefingFailureNoticed(ctx context.Context, user identity.UserID, runID int64, at time.Time) error {
	if err := store.RequireUser(ctx, user); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.briefingRuns {
		r := &s.briefingRuns[i]
		if r.ID == runID && r.UserID == user {
			if r.FailureNoticeSentAt == nil {
				t := at
				r.FailureNoticeSentAt = &t
			}
			return nil
		}
	}
	return store.ErrBriefingRunNotFound
}

// LatestBriefingRun implements store.Store.
func (s *FakeStore) LatestBriefingRun(ctx context.Context, user identity.UserID, kind string) (store.BriefingRun, error) {
	if err := store.RequireUser(ctx, user); err != nil {
		return store.BriefingRun{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := len(s.briefingRuns) - 1; i >= 0; i-- {
		r := s.briefingRuns[i]
		if r.UserID == user && r.Kind == kind {
			return cloneBriefingRun(r), nil
		}
	}
	return store.BriefingRun{}, store.ErrBriefingRunNotFound
}

// GetBriefingMailCursor implements store.Store.
func (s *FakeStore) GetBriefingMailCursor(ctx context.Context, user identity.UserID, account string) (store.BriefingMailCursor, error) {
	if err := store.RequireUser(ctx, user); err != nil {
		return store.BriefingMailCursor{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	c, ok := s.briefingMailCursors[mailAccountKey{user: user, account: account}]
	if !ok {
		return store.BriefingMailCursor{}, store.ErrBriefingCursorNotFound
	}
	return c, nil
}

// ListBriefingMailCursors implements store.Store.
func (s *FakeStore) ListBriefingMailCursors(ctx context.Context, user identity.UserID) ([]store.BriefingMailCursor, error) {
	if err := store.RequireUser(ctx, user); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []store.BriefingMailCursor
	for k, c := range s.briefingMailCursors {
		if k.user == user {
			out = append(out, c)
		}
	}
	slices.SortFunc(out, func(a, b store.BriefingMailCursor) int {
		return cmp.Compare(a.Account, b.Account)
	})
	return out, nil
}

// UpsertBriefingMailCursor implements store.Store.
func (s *FakeStore) UpsertBriefingMailCursor(ctx context.Context, user identity.UserID, cursor store.BriefingMailCursor) (store.BriefingMailCursor, error) {
	if err := store.RequireUser(ctx, user); err != nil {
		return store.BriefingMailCursor{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.briefingMailCursors == nil {
		s.briefingMailCursors = make(map[mailAccountKey]store.BriefingMailCursor)
	}
	cursor.UserID = user
	cursor.UpdatedAt = time.Now().UTC()
	s.briefingMailCursors[mailAccountKey{user: user, account: cursor.Account}] = cursor
	return cursor, nil
}

// GetIndexedEmailsByUIDs implements store.Store.
func (s *FakeStore) GetIndexedEmailsByUIDs(ctx context.Context, user identity.UserID, account, folder string, uidvalidity uint32, uids []uint32) ([]store.IndexedEmailDetail, error) {
	if err := store.RequireUser(ctx, user); err != nil {
		return nil, err
	}
	if len(uids) == 0 {
		return nil, nil
	}
	uidSet := make(map[uint32]struct{}, len(uids))
	for _, u := range uids {
		uidSet[u] = struct{}{}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []store.IndexedEmailDetail
	for _, m := range s.indexedMail {
		if m.user != user || m.msg.Account != account || m.msg.Folder != folder || m.msg.UIDValidity != uidvalidity {
			continue
		}
		if _, ok := uidSet[m.msg.UID]; !ok {
			continue
		}
		detail := store.IndexedEmailDetail{
			ID:            m.id,
			Account:       m.msg.Account,
			Folder:        m.msg.Folder,
			UIDValidity:   m.msg.UIDValidity,
			UID:           m.msg.UID,
			MessageID:     m.msg.MessageID,
			InReplyTo:     m.msg.InReplyTo,
			ReferencesIDs: slices.Clone(m.msg.ReferencesIDs),
			From:          m.msg.From,
			To:            slices.Clone(m.msg.To),
			Cc:            slices.Clone(m.msg.Cc),
			Subject:       m.msg.Subject,
			SentAt:        m.msg.SentAt,
			BodyText:      m.msg.BodyText,
		}
		for _, a := range m.attachments {
			detail.Attachments = append(detail.Attachments, store.MailAttachmentDetail{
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
		out = append(out, detail)
	}
	slices.SortFunc(out, func(a, b store.IndexedEmailDetail) int {
		return cmp.Compare(b.UID, a.UID)
	})
	return out, nil
}
