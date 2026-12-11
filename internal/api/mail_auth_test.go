package api

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/doketfire/doketfire/internal/auth"
	"github.com/doketfire/doketfire/internal/query"
	"github.com/doketfire/doketfire/internal/schema"
	"github.com/doketfire/doketfire/internal/store/migrate"
	"github.com/doketfire/doketfire/internal/store/sqlite"
)

type capturedMailMessage struct {
	to, subject, body string
}

type fakeMailer struct {
	mu   sync.Mutex
	sent []capturedMailMessage
}

func (f *fakeMailer) Send(_ context.Context, to, subject, body string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sent = append(f.sent, capturedMailMessage{to: to, subject: subject, body: body})
	return nil
}

func (f *fakeMailer) messages() []capturedMailMessage {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]capturedMailMessage(nil), f.sent...)
}

func mailTokenFromBody(t *testing.T, body string) string {
	t.Helper()
	for _, line := range strings.Split(body, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "Token: ") {
			return strings.TrimSpace(strings.TrimPrefix(line, "Token: "))
		}
		if idx := strings.Index(line, "token="); idx >= 0 {
			rest := line[idx+len("token="):]
			if end := strings.IndexAny(rest, " \t\r&"); end >= 0 {
				rest = rest[:end]
			}
			return rest
		}
	}
	t.Fatalf("no token in mail body:\n%s", body)
	return ""
}

// newMailEnv builds an API env whose auth service has a capturing mailer,
// mirroring newExpandEnv's wiring pattern.
func newMailEnv(t *testing.T) (*testEnv, *fakeMailer) {
	t.Helper()
	ctx := context.Background()
	sch, err := schema.Parse(strings.NewReader(apiSchemaYAML))
	if err != nil {
		t.Fatalf("schema.Parse: %v", err)
	}
	db, err := sqlite.Open(ctx, sqlite.Options{Path: filepath.Join(t.TempDir(), "mail.db")})
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if _, err := migrate.Apply(ctx, db, migrate.SystemMigrations()); err != nil {
		t.Fatalf("Apply system: %v", err)
	}
	if _, err := migrate.ApplySchema(ctx, db, sch); err != nil {
		t.Fatalf("ApplySchema: %v", err)
	}
	q, err := query.New(db, sch, query.Options{})
	if err != nil {
		t.Fatalf("query.New: %v", err)
	}
	fake := &fakeMailer{}
	authSvc, err := auth.New(db, auth.Config{
		Secret:     []byte("0123456789abcdef0123456789abcdef"),
		Argon2:     auth.Argon2Params{Memory: 8 << 10, Iterations: 1, Parallelism: 1, SaltLength: 16, KeyLength: 32},
		Mailer:     fake,
		MailAppURL: "https://app.example.com",
	})
	if err != nil {
		t.Fatalf("auth.New: %v", err)
	}
	h, err := New(Deps{
		Schema:      sch,
		Query:       q,
		Auth:        authSvc,
		AuthService: authSvc,
		DB:          db,
		Logger:      slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return &testEnv{handler: h, db: db, schema: sch, query: q, auth: authSvc}, fake
}

func registerViaAPI(t *testing.T, env *testEnv, email, password string) string {
	t.Helper()
	body, _ := json.Marshal(map[string]string{"email": email, "password": password})
	rec := env.request(t, http.MethodPost, "/api/auth/register", string(body), nil)
	if rec.Code != http.StatusCreated {
		t.Fatalf("register status = %d, body %s", rec.Code, rec.Body.String())
	}
	result := decodeMap(t, rec)
	tokens, _ := result["tokens"].(map[string]any)
	access, _ := tokens["access_token"].(string)
	if access == "" {
		t.Fatalf("register response missing access token: %s", rec.Body.String())
	}
	return access
}

func TestMailAuthEndpoints(t *testing.T) {
	t.Parallel()
	env, fake := newMailEnv(t)
	access := registerViaAPI(t, env, "user@example.com", "old correct horse")

	// Verification request requires authentication.
	rec := env.request(t, http.MethodPost, "/api/auth/verification/request", "", nil)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("verification request without auth status = %d, want 401, body %s", rec.Code, rec.Body.String())
	}
	rec = env.request(t, http.MethodPost, "/api/auth/verification/request", "",
		map[string]string{"Authorization": "Bearer " + access})
	if rec.Code != http.StatusOK {
		t.Fatalf("verification request status = %d, body %s", rec.Code, rec.Body.String())
	}
	mails := fake.messages()
	if len(mails) != 1 {
		t.Fatalf("mails = %d, want 1 verification mail", len(mails))
	}
	verifyToken := mailTokenFromBody(t, mails[0].body)

	body, _ := json.Marshal(map[string]string{"token": verifyToken})
	rec = env.request(t, http.MethodPost, "/api/auth/verification/confirm", string(body), nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("verification confirm status = %d, body %s", rec.Code, rec.Body.String())
	}
	rec = env.request(t, http.MethodGet, "/api/auth/me", "",
		map[string]string{"Authorization": "Bearer " + access})
	if rec.Code != http.StatusOK {
		t.Fatalf("me status = %d, body %s", rec.Code, rec.Body.String())
	}
	me := decodeMap(t, rec)
	if user, _ := me["user"].(map[string]any); user["verified"] != true {
		t.Fatalf("user after verification = %+v, want verified=true", user)
	}

	// Password reset: request is enumeration-safe (unknown emails also 200).
	before := len(fake.messages())
	body, _ = json.Marshal(map[string]string{"email": "ghost@example.com"})
	rec = env.request(t, http.MethodPost, "/api/auth/password-reset/request", string(body), nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("reset request (unknown) status = %d, body %s", rec.Code, rec.Body.String())
	}
	if got := len(fake.messages()); got != before {
		t.Fatalf("unknown-email reset sent mail: before=%d after=%d", before, got)
	}

	body, _ = json.Marshal(map[string]string{"email": "user@example.com"})
	rec = env.request(t, http.MethodPost, "/api/auth/password-reset/request", string(body), nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("reset request status = %d, body %s", rec.Code, rec.Body.String())
	}
	mails = fake.messages()
	if len(mails) != before+1 {
		t.Fatalf("mails = %d, want %d after reset request", len(mails), before+1)
	}
	resetToken := mailTokenFromBody(t, mails[len(mails)-1].body)

	// Bad token is rejected.
	body, _ = json.Marshal(map[string]string{"token": "bogus", "password": "new correct horse"})
	rec = env.request(t, http.MethodPost, "/api/auth/password-reset/confirm", string(body), nil)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("reset confirm (bad token) status = %d, want 401, body %s", rec.Code, rec.Body.String())
	}

	body, _ = json.Marshal(map[string]string{"token": resetToken, "password": "new correct horse"})
	rec = env.request(t, http.MethodPost, "/api/auth/password-reset/confirm", string(body), nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("reset confirm status = %d, body %s", rec.Code, rec.Body.String())
	}

	// Old password no longer works; the new one does.
	body, _ = json.Marshal(map[string]string{"email": "user@example.com", "password": "old correct horse"})
	rec = env.request(t, http.MethodPost, "/api/auth/login", string(body), nil)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("login with old password status = %d, want 401", rec.Code)
	}
	body, _ = json.Marshal(map[string]string{"email": "user@example.com", "password": "new correct horse"})
	rec = env.request(t, http.MethodPost, "/api/auth/login", string(body), nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("login with new password status = %d, want 200, body %s", rec.Code, rec.Body.String())
	}
}

func TestEmailChangeEndpoints(t *testing.T) {
	t.Parallel()
	env, fake := newMailEnv(t)
	access := registerViaAPI(t, env, "before@example.com", "correct horse battery")

	// Request requires authentication.
	body, _ := json.Marshal(map[string]string{"email": "after@example.com"})
	rec := env.request(t, http.MethodPost, "/api/auth/email-change/request", string(body), nil)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("email-change request without auth status = %d, want 401, body %s", rec.Code, rec.Body.String())
	}

	// Confirm with a bogus token is rejected (public route, still 401).
	body, _ = json.Marshal(map[string]string{"token": "bogus"})
	rec = env.request(t, http.MethodPost, "/api/auth/email-change/confirm", string(body), nil)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("email-change confirm (bogus) status = %d, want 401, body %s", rec.Code, rec.Body.String())
	}

	// Authenticated request mails only the new address.
	body, _ = json.Marshal(map[string]string{"email": "after@example.com"})
	rec = env.request(t, http.MethodPost, "/api/auth/email-change/request", string(body),
		map[string]string{"Authorization": "Bearer " + access})
	if rec.Code != http.StatusOK {
		t.Fatalf("email-change request status = %d, body %s", rec.Code, rec.Body.String())
	}
	mails := fake.messages()
	if len(mails) != 1 || mails[0].to != "after@example.com" || mails[0].subject != "Doketfire email change" {
		t.Fatalf("mails = %+v, want one email-change mail to the new address", mails)
	}
	if !strings.Contains(mails[0].body, "https://app.example.com/change-email?token=") {
		t.Fatalf("mail body missing change-email link:\n%s", mails[0].body)
	}
	token := mailTokenFromBody(t, mails[0].body)

	// Confirm is public: no Authorization header.
	body, _ = json.Marshal(map[string]string{"token": token})
	rec = env.request(t, http.MethodPost, "/api/auth/email-change/confirm", string(body), nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("email-change confirm status = %d, body %s", rec.Code, rec.Body.String())
	}

	// /me reflects the new email (the pre-change access token still
	// identifies the account; /me loads the user from the store).
	rec = env.request(t, http.MethodGet, "/api/auth/me", "",
		map[string]string{"Authorization": "Bearer " + access})
	if rec.Code != http.StatusOK {
		t.Fatalf("me status = %d, body %s", rec.Code, rec.Body.String())
	}
	me := decodeMap(t, rec)
	user, _ := me["user"].(map[string]any)
	if user["email"] != "after@example.com" || user["verified"] != true {
		t.Fatalf("user after email change = %+v, want after@example.com verified=true", user)
	}
}
