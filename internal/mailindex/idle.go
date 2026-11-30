package mailindex

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/epierre/nestor/internal/identity"
	"github.com/epierre/nestor/internal/mail"
	"github.com/epierre/nestor/internal/store"
)

const (
	defaultIdleMinBackoff = time.Second
	defaultIdleMaxBackoff = time.Minute
)

type idleTargetKey struct {
	user    identity.UserID
	account string
}

type idleWorkerEntry struct {
	cancel context.CancelFunc
	done   chan struct{}
}

// IdleManager manages one read-only IMAP IDLE goroutine per active user's assistant INBOX,
// triggering immediate Worker.SyncFolder calls on unilateral mailbox updates.
type IdleManager struct {
	Worker        *Worker
	CycleInterval time.Duration
	MinBackoff    time.Duration
	MaxBackoff    time.Duration

	mu      sync.Mutex
	workers map[idleTargetKey]*idleWorkerEntry
}

// Reconcile ensures IDLE watchers are running for all active users' assistant accounts and stops
// watchers for disabled or removed accounts.
func (m *IdleManager) Reconcile(ctx context.Context) error {
	if m.Worker == nil || m.Worker.Sealer == nil {
		return nil
	}
	watcher, ok := m.Worker.Provider.(mail.IdleWatcher)
	if !ok {
		return nil
	}
	users, err := m.Worker.Store.ListActiveUsers(ctx)
	if err != nil {
		return err
	}

	desired := make(map[idleTargetKey]mail.IMAPConfig)
	for _, user := range users {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		userCtx := identity.WithUser(ctx, user)
		accounts, err := m.Worker.Store.ListIMAPAccountsForUser(userCtx, user)
		if err != nil {
			m.log().Warn("idle reconcile list accounts failed", "user_id", user, "error", err)
			continue
		}
		for _, acct := range accounts {
			if !strings.EqualFold(acct.Role, store.MailRoleAssistant) {
				continue
			}
			if acct.IMAPHost == "" || acct.IMAPPort <= 0 || acct.IMAPUsername == "" {
				continue
			}
			plain, err := m.Worker.Sealer.Open(user, acct.CredentialKey, acct.Ciphertext, acct.Nonce)
			if err != nil || len(plain) == 0 {
				continue
			}
			desired[idleTargetKey{user: user, account: acct.Account}] = mail.IMAPConfig{
				Host:       acct.IMAPHost,
				Port:       acct.IMAPPort,
				Username:   acct.IMAPUsername,
				Secret:     string(plain),
				AuthMethod: mail.AuthPlain,
				TLSConfig:  m.Worker.TLSConfig,
			}
		}
	}

	m.mu.Lock()
	if m.workers == nil {
		m.workers = make(map[idleTargetKey]*idleWorkerEntry)
	}
	var toStop []*idleWorkerEntry
	for k, entry := range m.workers {
		if _, ok := desired[k]; !ok {
			entry.cancel()
			toStop = append(toStop, entry)
			delete(m.workers, k)
		}
	}
	for k, cfg := range desired {
		if _, exists := m.workers[k]; exists {
			continue
		}
		wCtx, cancel := context.WithCancel(ctx)
		entry := &idleWorkerEntry{cancel: cancel, done: make(chan struct{})}
		m.workers[k] = entry
		go m.runWatcher(wCtx, watcher, k.user, k.account, cfg, entry.done)
	}
	m.mu.Unlock()

	for _, e := range toStop {
		<-e.done
	}
	return nil
}

// Stop cancels all active IDLE watchers and waits for them to exit.
func (m *IdleManager) Stop() {
	m.mu.Lock()
	entries := make([]*idleWorkerEntry, 0, len(m.workers))
	for k, entry := range m.workers {
		entry.cancel()
		entries = append(entries, entry)
		delete(m.workers, k)
	}
	m.mu.Unlock()
	for _, e := range entries {
		<-e.done
	}
}

func (m *IdleManager) runWatcher(
	ctx context.Context,
	watcher mail.IdleWatcher,
	user identity.UserID,
	account string,
	cfg mail.IMAPConfig,
	done chan struct{},
) {
	defer close(done)
	userCtx := identity.WithUser(ctx, user)
	backoff := m.minBackoff()
	maxBackoff := m.maxBackoff()

	for ctx.Err() == nil {
		started := time.Now()
		err := watcher.WatchInbox(ctx, cfg, "INBOX", m.CycleInterval, func() {
			if syncErr := m.Worker.SyncFolder(userCtx, user, account, store.MailRoleAssistant, "INBOX", cfg); syncErr != nil && ctx.Err() == nil {
				m.log().Warn("idle-triggered inbox sync failed", "user_id", user, "account", account, "error", syncErr)
			}
		})
		if ctx.Err() != nil {
			return
		}
		if errors.Is(err, mail.ErrIdleUnsupported) {
			m.log().Info("imap server lacks IDLE; using fallback polling", "user_id", user, "account", account)
			return
		}
		if time.Since(started) > time.Minute {
			backoff = m.minBackoff()
		}
		m.log().Warn("imap idle disconnected; reconnecting", "user_id", user, "account", account, "error", err, "retry_in", backoff.String())
		timer := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		backoff *= 2
		if backoff > maxBackoff {
			backoff = maxBackoff
		}
	}
}

func (m *IdleManager) minBackoff() time.Duration {
	if m.MinBackoff > 0 {
		return m.MinBackoff
	}
	return defaultIdleMinBackoff
}

func (m *IdleManager) maxBackoff() time.Duration {
	if m.MaxBackoff > 0 {
		return m.MaxBackoff
	}
	return defaultIdleMaxBackoff
}

func (m *IdleManager) log() *slog.Logger {
	if m.Worker != nil && m.Worker.Log != nil {
		return m.Worker.Log
	}
	return slog.Default()
}
