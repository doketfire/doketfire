package api

import (
	"context"
	"fmt"
	"net/http"
	"runtime/debug"
	"strings"

	"github.com/doketfire/doketfire/internal/authn"
)

// recoverer converts panics into stable 500 responses without leaking the
// panic value or stack to clients. http.ErrAbortHandler is re-raised so the
// server can close the connection cleanly.
func (s *Server) recoverer(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			rec := recover()
			if rec == nil {
				return
			}
			if rec == http.ErrAbortHandler {
				panic(rec)
			}
			s.logger.Error("panic serving request",
				"method", r.Method,
				"path", r.URL.Path,
				"panic", fmt.Sprint(rec),
				"stack", string(debug.Stack()),
				"request_id", RequestID(r.Context()),
			)
			s.writeError(w, r, apperrInternal("panic", "internal server error", fmt.Errorf("%v", rec)))
		}()
		next.ServeHTTP(w, r)
	})
}

// requestID accepts a bounded, printable inbound ID or generates a ULID.
func (s *Server) requestID(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := r.Header.Get("X-Request-ID")
		if !validRequestID(id) {
			id = newRequestID()
		}
		w.Header().Set("X-Request-ID", id)
		ctx := context.WithValue(r.Context(), requestIDKey{}, id)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func validRequestID(id string) bool {
	if id == "" || len(id) > 128 {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		if c < 0x20 || c == 0x7f {
			return false
		}
	}
	return true
}

// SecurityHeaders sets the baseline browser security headers. It is exported
// so the application can apply the same policy to the embedded panel, which is
// served outside the API router.
func SecurityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Content-Security-Policy",
			"default-src 'self'; base-uri 'self'; frame-ancestors 'none'; object-src 'none'; "+
				"script-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data:; "+
				"font-src 'self'; connect-src 'self'; form-action 'self'")
		w.Header().Set("Permissions-Policy", "camera=(), microphone=(), geolocation=()")
		next.ServeHTTP(w, r)
	})
}

func (s *Server) securityHeaders(next http.Handler) http.Handler {
	return SecurityHeaders(next)
}

// cors answers preflight requests and echoes a permitted origin. When no
// origins are configured, no CORS headers are emitted.
func (s *Server) cors(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origin := r.Header.Get("Origin")
		if origin == "" || !s.originAllowed(origin) {
			if r.Method == http.MethodOptions {
				w.WriteHeader(http.StatusNoContent)
			} else {
				next.ServeHTTP(w, r)
			}
			return
		}

		w.Header().Add("Vary", "Origin")
		w.Header().Set("Access-Control-Allow-Origin", origin)
		if s.allowsAllOrigins() {
			w.Header().Set("Access-Control-Allow-Origin", "*")
		}
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PATCH, DELETE, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Authorization, Content-Type, If-Match, Last-Event-ID, X-Request-ID")
		w.Header().Set("Access-Control-Max-Age", "600")
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) originAllowed(origin string) bool {
	s.originsMu.RLock()
	defer s.originsMu.RUnlock()
	if s.allowAllOrigins {
		return true
	}
	_, ok := s.origins[origin]
	return ok
}

func (s *Server) allowsAllOrigins() bool {
	s.originsMu.RLock()
	defer s.originsMu.RUnlock()
	return s.allowAllOrigins
}

// applyOrigins replaces the CORS allowlist at runtime. Settings changes call
// it without restarting the server.
func (s *Server) applyOrigins(origins []string) {
	next := make(map[string]struct{}, len(origins))
	allowAll := false
	for _, origin := range origins {
		origin = strings.TrimSpace(origin)
		if origin == "*" {
			allowAll = true
			continue
		}
		if origin != "" {
			next[origin] = struct{}{}
		}
	}
	s.originsMu.Lock()
	s.origins = next
	s.allowAllOrigins = allowAll
	s.originsMu.Unlock()
}

// authenticate inserts a Principal in the request context. With no
// Authenticator configured requests stay anonymous; the policy engine then
// authorizes each route and collection access rule.
func (s *Server) authenticate(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.auth == nil || isPublicRequest(r) {
			next.ServeHTTP(w, r)
			return
		}
		principal, err := s.auth.Authenticate(r)
		if err != nil {
			s.writeError(w, r, apperrUnauthorized("invalid credentials", err))
			return
		}
		ctx := authn.WithPrincipal(r.Context(), principal)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// isPublicRequest lists routes reachable without credentials. The SSE stream
// is public because EventSource cannot send Authorization headers; its data
// stays empty until an authenticated POST installs subscriptions.
func isPublicRequest(r *http.Request) bool {
	if r.Method == http.MethodGet && r.URL.Path == "/api/realtime" {
		return true
	}
	return isPublicPath(r.URL.Path)
}

// isPublicPath lists routes that must be reachable without credentials.
func isPublicPath(path string) bool {
	switch path {
	case "/metrics", "/api/health", "/api/ready", "/api/openapi.json",
		"/api/auth/register", "/api/auth/login", "/api/auth/refresh",
		"/api/auth/anonymous", "/api/auth/custom-token/exchange", "/api/auth/methods",
		"/api/auth/password-reset/request", "/api/auth/password-reset/confirm",
		"/api/auth/verification/confirm", "/api/auth/email-change/confirm":
		return true
	}
	return strings.HasPrefix(path, "/api/auth/oauth/")
}
