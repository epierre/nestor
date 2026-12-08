package httpauth

import (
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"golang.org/x/time/rate"
)

const defaultMaxLimiterEntries = 4096

type limiterEntry struct {
	limiter  *rate.Limiter
	lastSeen time.Time
}

// KeyedLimiter enforces per-key token-bucket rate limits with bounded memory and oldest-entry eviction.
type KeyedLimiter struct {
	mu         sync.Mutex
	limit      rate.Limit
	burst      int
	maxEntries int
	entries    map[string]*limiterEntry
}

// NewKeyedLimiter creates a bounded per-key rate limiter.
func NewKeyedLimiter(limit rate.Limit, burst, maxEntries int) *KeyedLimiter {
	if maxEntries <= 0 {
		maxEntries = defaultMaxLimiterEntries
	}
	if burst <= 0 {
		burst = 1
	}
	return &KeyedLimiter{
		limit:      limit,
		burst:      burst,
		maxEntries: maxEntries,
		entries:    make(map[string]*limiterEntry),
	}
}

// Allow reports whether key is permitted an event at now.
func (l *KeyedLimiter) Allow(key string, now time.Time) bool {
	if key == "" {
		return true
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	entry, ok := l.entries[key]
	if !ok {
		if len(l.entries) >= l.maxEntries {
			l.evictOldestLocked()
		}
		entry = &limiterEntry{
			limiter: rate.NewLimiter(l.limit, l.burst),
		}
		l.entries[key] = entry
	}
	entry.lastSeen = now
	return entry.limiter.AllowN(now, 1)
}

func (l *KeyedLimiter) evictOldestLocked() {
	var (
		oldestKey  string
		oldestTime time.Time
		first      = true
	)
	for k, e := range l.entries {
		if first || e.lastSeen.Before(oldestTime) {
			oldestKey = k
			oldestTime = e.lastSeen
			first = false
		}
	}
	if oldestKey != "" {
		delete(l.entries, oldestKey)
	}
}

// ClientIP resolves the caller IP address. When trustProxyHeaders is true (behind the isolated
// internal Caddy proxy), it inspects the rightmost valid IP in X-Forwarded-For so client-supplied
// leftmost values cannot spoof the rate-limit key.
func ClientIP(r *http.Request, trustProxyHeaders bool) string {
	if trustProxyHeaders {
		if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
			parts := strings.Split(xff, ",")
			for i := len(parts) - 1; i >= 0; i-- {
				candidate := strings.TrimSpace(parts[i])
				if ip := net.ParseIP(candidate); ip != nil {
					return ip.String()
				}
			}
		}
	}
	host, _, err := net.SplitHostPort(strings.TrimSpace(r.RemoteAddr))
	if err == nil && host != "" {
		if ip := net.ParseIP(host); ip != nil {
			return ip.String()
		}
		return host
	}
	return strings.TrimSpace(r.RemoteAddr)
}
