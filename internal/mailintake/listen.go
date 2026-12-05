package mailintake

import (
	"context"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/epierre/nestor/internal/approval"
	"github.com/epierre/nestor/internal/store"
)

const (
	defaultIntakeSweepInterval = 30 * time.Second
	listenMinBackoff           = time.Second
	listenMaxBackoff           = 30 * time.Second
)

// RunListenerAndSweeper runs an immediate startup sweep, listens on PostgreSQL's
// `email_inbox_events` channel for real-time wakeups, and falls back to periodic sweeps every
// sweepInterval (also retrying undelivered Telegram approval cards).
func RunListenerAndSweeper(
	ctx context.Context,
	dbURL string,
	w *Worker,
	st store.Store,
	cards approval.CardSender,
	dmCtx DMContextProvider,
	sweepInterval time.Duration,
	log *slog.Logger,
) {
	if sweepInterval <= 0 {
		sweepInterval = defaultIntakeSweepInterval
	}
	if log == nil {
		log = slog.Default()
	}

	wakeCh := make(chan struct{}, 1)
	if dbURL != "" {
		go listenLoop(ctx, dbURL, wakeCh, log)
	}

	runSweep := func() {
		if err := w.SweepAll(ctx); err != nil && ctx.Err() == nil {
			log.Warn("mail intake sweep failed", "error", err)
		}
		if cards != nil && dmCtx != nil {
			if err := approval.RetryUnsentCards(ctx, st, cards, dmCtx, w.now()); err != nil && ctx.Err() == nil {
				log.Warn("retry unsent approval cards failed", "error", err)
			}
		}
	}

	runSweep()
	ticker := time.NewTicker(sweepInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-wakeCh:
			if err := w.SweepAll(ctx); err != nil && ctx.Err() == nil {
				log.Warn("mail intake notify sweep failed", "error", err)
			}
		case <-ticker.C:
			runSweep()
		}
	}
}

func listenLoop(ctx context.Context, dbURL string, wakeCh chan<- struct{}, log *slog.Logger) {
	backoff := listenMinBackoff
	for ctx.Err() == nil {
		started := time.Now()
		err := listenOnce(ctx, dbURL, wakeCh)
		if ctx.Err() != nil {
			return
		}
		if time.Since(started) > time.Minute {
			backoff = listenMinBackoff
		}
		log.Warn("postgres email_inbox_events LISTEN disconnected; reconnecting", "error", err, "retry_in", backoff.String())
		timer := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		backoff = min(backoff*2, listenMaxBackoff)
	}
}

func listenOnce(ctx context.Context, dbURL string, wakeCh chan<- struct{}) error {
	conn, err := pgx.Connect(ctx, dbURL)
	if err != nil {
		return err
	}
	defer func() {
		closeCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = conn.Close(closeCtx)
	}()

	if _, err := conn.Exec(ctx, "LISTEN email_inbox_events"); err != nil {
		return err
	}
	for ctx.Err() == nil {
		if _, err := conn.WaitForNotification(ctx); err != nil {
			return err
		}
		select {
		case wakeCh <- struct{}{}:
		default:
		}
	}
	return ctx.Err()
}
