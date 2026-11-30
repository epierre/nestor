package mailindex

import (
	"bytes"
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/epierre/nestor/internal/credentials"
	"github.com/epierre/nestor/internal/identity"
	"github.com/epierre/nestor/internal/mail"
	"github.com/epierre/nestor/internal/store"
	"github.com/epierre/nestor/internal/testutil"
)

type fakeIdleSyncProvider struct {
	fakeSyncProvider
	watchCalls atomic.Int32
	onWatch    func(ctx context.Context, call int32, onUpdate func()) error
}

func (f *fakeIdleSyncProvider) WatchInbox(ctx context.Context, _ mail.IMAPConfig, _ string, _ time.Duration, onUpdate func()) error {
	n := f.watchCalls.Add(1)
	if f.onWatch != nil {
		return f.onWatch(ctx, n, onUpdate)
	}
	<-ctx.Done()
	return ctx.Err()
}

func (f *fakeIdleSyncProvider) FetchRawMessages(_ context.Context, _ mail.IMAPConfig, folder string, uids []uint32, _ int64) (map[uint32]mail.RawMessageResult, error) {
	out := make(map[uint32]mail.RawMessageResult, len(uids))
	for _, u := range uids {
		out[u] = mail.RawMessageResult{Raw: []byte("From: owner@example.com\r\nMessage-ID: <raw-" + folder + ">\r\n\r\nhello")}
	}
	return out, nil
}

func TestIMAPIdleWatcherReconnectsAndSignalsArrival(t *testing.T) {
	st := testutil.NewFakeStore()
	idx := testutil.NewFakeMailIndexStore(st)
	sealer, _ := credentials.NewSealer(bytes.Repeat([]byte{4}, credentials.KeySize))

	const user identity.UserID = 1
	ctx := identity.WithUser(context.Background(), user)
	st.AddIdentity("telegram", "100", user)
	_, _ = st.UpsertMailAccount(ctx, user, store.MailAccount{
		Account: "nestor", Role: store.MailRoleAssistant, Address: "nestor@example.com",
		IMAPHost: "imap.example.com", IMAPPort: 993, IMAPUsername: "nestor@example.com",
	})
	ct, nonce, _ := sealer.Seal(user, "mail_imap_nestor", []byte("pw"))
	_ = st.SetCredential(ctx, user, "mail_imap_nestor", ct, nonce)

	prov := &fakeIdleSyncProvider{
		fakeSyncProvider: fakeSyncProvider{
			folders: map[string]*fakeSyncFolder{
				"INBOX": {uidvalidity: 1, msgs: map[uint32]mail.SyncMessage{}},
			},
		},
	}
	synced := make(chan struct{}, 2)
	prov.onWatch = func(wCtx context.Context, call int32, onUpdate func()) error {
		if call == 1 {
			return errors.New("simulated drop")
		}
		prov.folders["INBOX"].msgs[1] = mail.SyncMessage{
			UID: 1, Date: time.Now(), MessageID: "<m1@example.com>", From: "owner@example.com", Subject: "Hi", Body: "Test",
		}
		onUpdate()
		select {
		case synced <- struct{}{}:
		default:
		}
		<-wCtx.Done()
		return wCtx.Err()
	}

	w := &Worker{Store: idx, Sealer: sealer, Provider: prov}
	if err := w.SyncOnce(context.Background()); err != nil {
		t.Fatalf("initial SyncOnce: %v", err)
	}
	mgr := &IdleManager{
		Worker:        w,
		CycleInterval: time.Minute,
		MinBackoff:    10 * time.Millisecond,
		MaxBackoff:    30 * time.Millisecond,
	}
	if err := mgr.Reconcile(context.Background()); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	defer mgr.Stop()

	select {
	case <-synced:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for reconnect + IDLE signal")
	}
	if prov.watchCalls.Load() < 2 {
		t.Fatalf("watchCalls = %d, want >= 2 after reconnect", prov.watchCalls.Load())
	}
	if events := st.EmailInboxEvents(user); len(events) != 1 || events[0].UID != 1 {
		t.Fatalf("EmailInboxEvents = %+v, want 1 event for UID 1", events)
	}
}

func TestWorkerEnqueuesAssistantInboxEventsIdempotentlyAndSkipsOldBackfill(t *testing.T) {
	st := testutil.NewFakeStore()
	idx := testutil.NewFakeMailIndexStore(st)
	sealer, _ := credentials.NewSealer(bytes.Repeat([]byte{5}, credentials.KeySize))

	const user identity.UserID = 1
	ctx := identity.WithUser(context.Background(), user)
	st.AddIdentity("telegram", "100", user)
	_, _ = st.UpsertMailAccount(ctx, user, store.MailAccount{
		Account: "nestor", Role: store.MailRoleAssistant, Address: "nestor@example.com",
		IMAPHost: "imap.example.com", IMAPPort: 993, IMAPUsername: "nestor@example.com",
	})
	ct, nonce, _ := sealer.Seal(user, "mail_imap_nestor", []byte("pw"))
	_ = st.SetCredential(ctx, user, "mail_imap_nestor", ct, nonce)

	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	prov := &fakeIdleSyncProvider{
		fakeSyncProvider: fakeSyncProvider{
			folders: map[string]*fakeSyncFolder{
				"INBOX": {
					uidvalidity: 1,
					msgs: map[uint32]mail.SyncMessage{
						1: {UID: 1, Date: now.Add(-2 * time.Hour), MessageID: "<old@example.com>", From: "owner@example.com", Body: "old"},
						2: {UID: 2, Date: now.Add(-2 * time.Minute), MessageID: "<recent@example.com>", From: "owner@example.com", Body: "recent"},
					},
				},
			},
		},
	}

	w := &Worker{Store: idx, Sealer: sealer, Provider: prov, Now: func() time.Time { return now }}
	if err := w.SyncOnce(context.Background()); err != nil {
		t.Fatalf("SyncOnce 1: %v", err)
	}
	events := st.EmailInboxEvents(user)
	if len(events) != 1 || events[0].RFCMessageID != "<recent@example.com>" {
		t.Fatalf("after initial backfill: events = %+v, want only <recent@example.com>", events)
	}

	// Re-running SyncOnce is idempotent; a newly arriving UID 3 enqueues even if dated earlier.
	prov.folders["INBOX"].msgs[3] = mail.SyncMessage{
		UID: 3, Date: now.Add(-time.Hour), MessageID: "<uid3@example.com>", From: "owner@example.com", Body: "new arrival",
	}
	if err := w.SyncOnce(context.Background()); err != nil {
		t.Fatalf("SyncOnce 2: %v", err)
	}
	events = st.EmailInboxEvents(user)
	if len(events) != 2 || events[1].RFCMessageID != "<uid3@example.com>" {
		t.Fatalf("after arrival: events = %+v, want 2 events", events)
	}
}
