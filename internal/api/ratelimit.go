package api

import (
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/doketfire/doketfire/internal/apperr"
)

// defaultAuthRateLimit is used when neither the panel settings nor the API
// config provide a positive limit.
const defaultAuthRateLimit = 10

// authRateLimiter is a per-client fixed-window counter for the costly
// authentication endpoints (login and registration). It is intentionally
// in-memory: the single-writer v1 deployment does not share state between
// instances, and limits reset on restart.
type authRateLimiter struct {
	mu      sync.Mutex
	window  time.Duration
	clients map[string]*authRateWindow
}

type authRateWindow struct {
	start time.Time
	count int
}

func newAuthRateLimiter(window time.Duration) *authRateLimiter {
	if window <= 0 {
		window = time.Minute
	}
	return &authRateLimiter{window: window, clients: make(map[string]*authRateWindow)}
}

// allow records an attempt for key and reports whether it is within limit.
// When the limit is exhausted it returns the time remaining in the window.
func (l *authRateLimiter) allow(key string, limit int, now time.Time) (bool, time.Duration) {
	if limit <= 0 {
		return true, 0
	}

	l.mu.Lock()
	defer l.mu.Unlock()

	entry, ok := l.clients[key]
	if !ok || now.Sub(entry.start) >= l.window {
		entry = &authRateWindow{start: now}
		l.clients[key] = entry
		if len(l.clients) > 4096 {
			l.prune(now)
		}
	}
	if entry.count >= limit {
		return false, l.window - now.Sub(entry.start)
	}
	entry.count++
	return true, 0
}

// prune drops expired windows. It runs only when the map grows past a bound,
// keeping the common path O(1).
func (l *authRateLimiter) prune(now time.Time) {
	for key, entry := range l.clients {
		if now.Sub(entry.start) >= l.window {
			delete(l.clients, key)
		}
	}
}

// authRateLimit returns the live panel setting, falling back to the API
// config so tests and embedded deployments without the admin service still
// get a limit.
func (s *Server) authRateLimit() int {
	if s.admin != nil {
		if limit := s.admin.Settings().AuthRateLimit; limit > 0 {
			return limit
		}
	}
	if s.cfg.AuthRateLimit > 0 {
		return s.cfg.AuthRateLimit
	}
	return defaultAuthRateLimit
}

// rateLimit protects login and registration from password-guessing and
// Argon2id cost amplification. Other routes are untouched.
func (s *Server) rateLimit(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !isAuthRateLimited(r) {
			next.ServeHTTP(w, r)
			return
		}
		allowed, retryAfter := s.authLimiter.allow(s.clientIP(r), s.authRateLimit(), time.Now())
		if !allowed {
			seconds := int(retryAfter / time.Second)
			if seconds < 1 {
				seconds = 1
			}
			w.Header().Set("Retry-After", strconv.Itoa(seconds))
			s.writeError(w, r, apperr.E("api.ratelimit", apperr.CodeRateLimited,
				"too many authentication attempts; retry later", nil).
				WithDetail("retry_after_seconds", seconds))
			return
		}
		next.ServeHTTP(w, r)
	})
}

func isAuthRateLimited(r *http.Request) bool {
	if r.Method != http.MethodPost {
		return false
	}
	switch r.URL.Path {
	case "/api/auth/login", "/api/auth/register",
		"/api/auth/anonymous", "/api/auth/custom-token/exchange",
		"/api/auth/password-reset/request", "/api/auth/password-reset/confirm",
		"/api/auth/verification/confirm",
		"/api/auth/email-change/request", "/api/auth/email-change/confirm":
		return true
	default:
		return false
	}
}
