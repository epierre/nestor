package briefings

import (
	"context"
	"log/slog"
	"time"

	"github.com/epierre/nestor/internal/identity"
	"github.com/epierre/nestor/internal/obs"
	"github.com/epierre/nestor/internal/store"
)

const (
	defaultTickInterval = 30 * time.Second
	staleRunningAfter   = 10 * time.Minute
)

// Scheduler periodically evaluates per-user briefing schedules, enqueues due/coalesced runs,
// claims pending/retryable runs, and flushes unnotified failure alerts.
type Scheduler struct {
	runner       *Runner
	store        store.Store
	tickInterval time.Duration
	defaultLoc   *time.Location
	nowFn        func() time.Time
	wake         chan struct{}
}

// NewScheduler creates a Scheduler backed by runner and st.
func NewScheduler(runner *Runner, st store.Store, tickInterval time.Duration, defaultLoc *time.Location) *Scheduler {
	if tickInterval <= 0 {
		tickInterval = defaultTickInterval
	}
	if defaultLoc == nil {
		defaultLoc = time.UTC
	}
	return &Scheduler{
		runner:       runner,
		store:        st,
		tickInterval: tickInterval,
		defaultLoc:   defaultLoc,
		nowFn:        runner.nowFn,
		wake:         make(chan struct{}, 1),
	}
}

// Wake triggers an immediate scheduler sweep (e.g., when a manual briefing_run is queued).
func (s *Scheduler) Wake() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// Run executes ticks until ctx is cancelled, then returns cleanly after the current tick finishes.
func (s *Scheduler) Run(ctx context.Context) {
	ticker := time.NewTicker(s.tickInterval)
	defer ticker.Stop()

	s.Tick(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.Tick(ctx)
		case <-s.wake:
			s.Tick(ctx)
		}
	}
}

// Tick performs one full user-scoped sweep: enumerate active users, evaluate due schedules,
// execute ready runs, and flush unnotified failure alerts.
func (s *Scheduler) Tick(ctx context.Context) {
	if ctx.Err() != nil {
		return
	}
	users, err := s.store.ListActiveUsers(ctx)
	if err != nil {
		slog.WarnContext(ctx, "briefing scheduler list active users", "err", err)
		return
	}
	for _, user := range users {
		if ctx.Err() != nil {
			return
		}
		userCtx := identity.WithUser(obs.WithRequestID(ctx, obs.NewRequestID()), user)
		s.tickUser(userCtx, user)
	}
}

func (s *Scheduler) tickUser(ctx context.Context, user identity.UserID) {
	now := s.nowFn()
	schedules, err := s.store.ListBriefingSchedules(ctx, user)
	if err != nil {
		slog.WarnContext(ctx, "briefing scheduler list schedules", "user_id", user, "err", err)
	} else {
		for _, sched := range schedules {
			dec, err := EvaluateDueSchedule(sched, now, s.defaultLoc)
			if err != nil {
				slog.WarnContext(ctx, "evaluate briefing schedule", "user_id", user, "kind", sched.Kind, "err", err)
				continue
			}
			if !dec.Due {
				continue
			}
			if dec.Skipped > 0 {
				slog.InfoContext(ctx, "coalesced missed briefing slots",
					"user_id", user, "kind", sched.Kind, "skipped", dec.Skipped)
			}
			if _, inserted, err := s.store.EnqueueScheduledBriefingRun(ctx, user, dec.Run, sched.Kind, dec.NextRunAt); err != nil {
				slog.WarnContext(ctx, "enqueue scheduled briefing run", "user_id", user, "kind", sched.Kind, "err", err)
			} else if inserted {
				slog.InfoContext(ctx, "enqueued scheduled briefing run",
					"user_id", user, "kind", sched.Kind, "trigger", dec.Run.Trigger, "local_date", dec.Run.ScheduledLocalDate)
			}
		}
	}

	staleBefore := now.Add(-staleRunningAfter)
	for range 8 {
		if ctx.Err() != nil {
			return
		}
		run, ok, err := s.store.ClaimNextBriefingRun(ctx, user, now, staleBefore)
		if err != nil {
			slog.WarnContext(ctx, "claim briefing run", "user_id", user, "err", err)
			break
		}
		if !ok {
			break
		}
		s.runner.ExecuteRun(ctx, user, run)
	}

	s.runner.NotifyFailedRuns(ctx, user)
}
