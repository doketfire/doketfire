package api

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/doketfire/doketfire/internal/admin"
	"github.com/doketfire/doketfire/internal/apperr"
)

func TestAuthRateLimiterWindow(t *testing.T) {
	t.Parallel()
	limiter := newAuthRateLimiter(time.Minute)
	now := time.Unix(1_700_000_000, 0)

	for i := 0; i < 2; i++ {
		allowed, _ := limiter.allow("client", 2, now)
		if !allowed {
			t.Fatalf("attempt %d rejected before limit", i+1)
		}
	}
	allowed, retryAfter := limiter.allow("client", 2, now.Add(10*time.Second))
	if allowed {
		t.Fatal("attempt over the limit was allowed")
	}
	if retryAfter != 50*time.Second {
		t.Fatalf("retry after = %s, want 50s", retryAfter)
	}
	if allowed, _ := limiter.allow("other", 2, now); !allowed {
		t.Fatal("one client's limit leaked to another client")
	}
	if allowed, _ := limiter.allow("client", 2, now.Add(time.Minute)); !allowed {
		t.Fatal("window did not reset after one minute")
	}
}

func TestAuthRateLimitUsesPanelSetting(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t, Deps{})
	env.useAuth(t)

	limit := 2
	if _, err := env.admin.UpdateSettings(context.Background(), admin.SettingsPatch{
		AuthRateLimit: &limit,
	}); err != nil {
		t.Fatalf("update settings: %v", err)
	}

	for i := 0; i < 2; i++ {
		rec := env.request(t, http.MethodPost, "/api/auth/login",
			`{"email":"nobody@example.com","password":"wrong"}`, nil)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("attempt %d status = %d, want 401: %s", i+1, rec.Code, rec.Body.String())
		}
	}

	rec := env.request(t, http.MethodPost, "/api/auth/login",
		`{"email":"nobody@example.com","password":"wrong"}`, nil)
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("limited status = %d, want 429: %s", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("Retry-After") == "" {
		t.Fatal("429 response is missing Retry-After")
	}
	if code := decodeError(t, rec).Code; code != apperr.CodeRateLimited {
		t.Fatalf("error code = %s, want %s", code, apperr.CodeRateLimited)
	}

	rec = env.request(t, http.MethodGet, "/api/health", "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("health was rate limited: %d", rec.Code)
	}
}

func TestAuthRateLimitFallback(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t, Deps{Config: Config{AuthRateLimit: 1}})

	rec := env.request(t, http.MethodPost, "/api/auth/register",
		`{"email":"rate@example.test","password":"password123"}`, nil)
	if rec.Code != http.StatusCreated {
		t.Fatalf("first register status = %d: %s", rec.Code, rec.Body.String())
	}
	rec = env.request(t, http.MethodPost, "/api/auth/register",
		`{"email":"rate2@example.test","password":"password123"}`, nil)
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("second register status = %d, want 429: %s", rec.Code, rec.Body.String())
	}
}

func TestAuthRateLimitDoesNotTrustForwardedForByDefault(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t, Deps{Config: Config{AuthRateLimit: 1}})

	rec := env.request(t, http.MethodPost, "/api/auth/login",
		`{"email":"nobody@example.com","password":"wrong"}`,
		map[string]string{"X-Forwarded-For": "203.0.113.10"})
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("first login status = %d: %s", rec.Code, rec.Body.String())
	}
	rec = env.request(t, http.MethodPost, "/api/auth/login",
		`{"email":"nobody@example.com","password":"wrong"}`,
		map[string]string{"X-Forwarded-For": "203.0.113.11"})
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("spoofed X-Forwarded-For bypassed the limit: %d %s", rec.Code, rec.Body.String())
	}
}

func TestAuthRateLimitTrustsForwardedForWhenConfigured(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t, Deps{Config: Config{AuthRateLimit: 1, TrustProxy: true}})

	rec := env.request(t, http.MethodPost, "/api/auth/login",
		`{"email":"nobody@example.com","password":"wrong"}`,
		map[string]string{"X-Forwarded-For": "203.0.113.10"})
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("first login status = %d: %s", rec.Code, rec.Body.String())
	}
	rec = env.request(t, http.MethodPost, "/api/auth/login",
		`{"email":"nobody@example.com","password":"wrong"}`,
		map[string]string{"X-Forwarded-For": "203.0.113.11"})
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("second proxy client status = %d, want 401: %s", rec.Code, rec.Body.String())
	}
}

func TestHealthIncludesPanelTitle(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t, Deps{})
	env.useAuth(t)

	title := "Panel de Acme"
	if _, err := env.admin.UpdateSettings(context.Background(), admin.SettingsPatch{Title: &title}); err != nil {
		t.Fatalf("update settings: %v", err)
	}
	rec := env.request(t, http.MethodGet, "/api/health", "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("health status = %d: %s", rec.Code, rec.Body.String())
	}
	if got := decodeMap(t, rec)["title"]; got != title {
		t.Fatalf("health title = %v, want %q", got, title)
	}
}
