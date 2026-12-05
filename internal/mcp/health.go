package mcp

import (
	"context"
	"log/slog"
	"slices"
	"time"

	"github.com/epierre/nestor/internal/mcp/config"
)

// Defaults for Supervisor fields left at zero.
const (
	defaultHealthInterval = 30 * time.Second
	defaultMinBackoff     = time.Second
	defaultMaxBackoff     = 5 * time.Minute
)

// Supervisor keeps one MCP server's tools in the registry only while the server answers. It
// connects, registers the approved tools (the pin check runs on every connect), pings at Interval,
// and on failure removes exactly the tools it registered, then reconnects with exponential backoff.
// Other servers and built-in tools are never touched.
type Supervisor struct {
	Registrar *Registrar
	Server    config.Server
	// Dial opens the session used for the tool list and the health check.
	Dial func(ctx context.Context) (*Session, error)
	// Users, when set, serves calls for a per_user server with header delivery. Its cached
	// sessions are dropped whenever the server is found down.
	Users *UserConnector

	Interval   time.Duration
	MinBackoff time.Duration
	MaxBackoff time.Duration
}

// Run supervises the server until ctx is cancelled.
func (s *Supervisor) Run(ctx context.Context) {
	failures := 0
	startup := true
	for {
		reached, synced := s.serve(ctx, startup)
		if synced {
			startup = false
		}
		if reached {
			failures = 0
		}
		if ctx.Err() != nil {
			return
		}
		failures++
		if !sleepCtx(ctx, s.backoff(failures)) {
			return
		}
	}
}

// serve connects once and keeps the tools registered until the server stops answering or ctx is
// cancelled. It reports whether the server was reached and whether initial registration succeeded.
func (s *Supervisor) serve(ctx context.Context, startup bool) (reached, synced bool) {
	log := slog.With("server", s.Server.Name)
	session, err := s.Dial(ctx)
	if err != nil {
		if ctx.Err() == nil {
			log.WarnContext(ctx, "mcp server unavailable", "error", err)
		}
		return false, false
	}
	defer s.drop(session)

	var conn connector = fixedSession{session}
	if s.Users != nil {
		conn = s.Users
	}
	timeout := orDefault(s.Server.Timeout, defaultTimeout)
	regCtx, cancelReg := context.WithTimeout(ctx, timeout)
	active, err := s.Registrar.register(regCtx, s.Server, session, conn, nil, startup)
	cancelReg()
	// A closure, so that the tools registered by later refreshes are removed too.
	defer func() { s.removeMap(active) }()
	if err != nil {
		log.ErrorContext(ctx, "mcp server tools not registered", "error", err)
		return false, false
	}
	log.InfoContext(ctx, "mcp server connected", "tools", len(active))

	ticker := time.NewTicker(orDefault(s.Interval, defaultHealthInterval))
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return true, true
		case <-ticker.C:
			if session.SupportsPing() {
				pingCtx, cancel := context.WithTimeout(ctx, timeout)
				err := session.Ping(pingCtx)
				cancel()
				if err != nil {
					if ctx.Err() == nil {
						log.WarnContext(ctx, "mcp server stopped answering; its tools are removed", "error", err)
					}
					return true, true
				}
			}
			// Re-check the pins, so an approval hot-reloads active tools and a revocation removes
			// disabled tools without waiting for a reconnect.
			prev := active
			refreshCtx, cancelRefresh := context.WithTimeout(ctx, timeout)
			next, err := s.Registrar.register(refreshCtx, s.Server, session, conn, prev, false)
			cancelRefresh()
			removed := withoutKeys(prev, next)
			s.remove(removed)
			if err == nil && len(removed) > 0 {
				log.WarnContext(ctx, "mcp tools disabled", "tools", removed)
			}
			if added := withoutKeys(next, prev); len(added) > 0 {
				log.InfoContext(ctx, "mcp tools enabled", "tools", added)
			}
			active = next
			if err != nil {
				log.ErrorContext(ctx, "mcp server tools not refreshed", "error", err)
				return true, true
			}
		}
	}
}

// withoutKeys returns the sorted keys in all that are not in keep.
func withoutKeys(all, keep map[string]registeredPin) []string {
	var out []string
	for name := range all {
		if _, ok := keep[name]; !ok {
			out = append(out, name)
		}
	}
	slices.Sort(out)
	return out
}

func (s *Supervisor) remove(names []string) {
	for _, name := range names {
		s.Registrar.Registry.Unregister(name)
	}
}

func (s *Supervisor) removeMap(active map[string]registeredPin) {
	for name := range active {
		s.Registrar.Registry.Unregister(name)
	}
}

func (s *Supervisor) drop(session *Session) {
	_ = session.Close()
	if s.Users != nil {
		s.Users.Close()
	}
}

// backoff doubles from MinBackoff with each consecutive failure, up to MaxBackoff.
func (s *Supervisor) backoff(failures int) time.Duration {
	d := orDefault(s.MinBackoff, defaultMinBackoff)
	limit := orDefault(s.MaxBackoff, defaultMaxBackoff)
	for i := 1; i < failures && d < limit; i++ {
		d *= 2
	}
	return min(d, limit)
}

func sleepCtx(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}
