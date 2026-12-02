package auth

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/doketfire/doketfire/internal/apperr"
	"github.com/doketfire/doketfire/internal/store/migrate"
	"github.com/doketfire/doketfire/internal/store/sqlite"
)

func openAuthDB(t *testing.T) *sql.DB {
	t.Helper()
	ctx := context.Background()
	db, err := sqlite.Open(ctx, sqlite.Options{Path: filepath.Join(t.TempDir(), "auth.db")})
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if _, err := migrate.Apply(ctx, db, migrate.SystemMigrations()); err != nil {
		t.Fatalf("migrate.Apply: %v", err)
	}
	return db
}

func newTestService(t *testing.T, db *sql.DB, cfg Config) *Service {
	t.Helper()
	if cfg.Secret == nil {
		cfg.Secret = []byte("0123456789abcdef0123456789abcdef")
	}
	if cfg.Argon2 == (Argon2Params{}) {
		cfg.Argon2 = Argon2Params{Memory: 8 << 10, Iterations: 1, Parallelism: 1, SaltLength: 16, KeyLength: 32}
	}
	svc, err := New(db, cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return svc
}

func bearer(token string) *http.Request {
	req := httptest.NewRequest(http.MethodGet, "/api/auth/me", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	return req
}

func TestRegisterLoginAndAccessToken(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	svc := newTestService(t, openAuthDB(t), Config{})

	res, err := svc.Register(ctx, RegisterRequest{Email: " User@Example.test ", Password: "correct horse"})
	if err != nil {
		t.Fatalf("Register: %v", err)
	}
	if res.User.Email != "user@example.test" || res.User.Role != "user" || res.User.Version != 1 {
		t.Fatalf("user = %+v", res.User)
	}
	if res.Tokens.AccessToken == "" || res.Tokens.RefreshToken == "" || res.Tokens.TokenType != "Bearer" {
		t.Fatalf("tokens = %+v", res.Tokens)
	}

	p, err := svc.Authenticate(bearer(res.Tokens.AccessToken))
	if err != nil {
		t.Fatalf("Authenticate: %v", err)
	}
	if p.ID != res.User.ID || p.Role != "user" || p.Email != res.User.Email {
		t.Fatalf("principal = %+v", p)
	}

	login, err := svc.Login(ctx, LoginRequest{Email: "user@example.test", Password: "correct horse"})
	if err != nil {
		t.Fatalf("Login: %v", err)
	}
	if login.Tokens.AccessToken == "" || login.Tokens.RefreshToken == res.Tokens.RefreshToken {
		t.Fatal("login did not issue fresh tokens")
	}
}

func TestRegisterValidationAndConflict(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	svc := newTestService(t, openAuthDB(t), Config{})

	tests := []struct {
		name  string
		email string
		pass  string
		code  apperr.Code
	}{
		{"bad email", "nope", "long enough", apperr.CodeValidation},
		{"weak password", "a@example.test", "short", apperr.CodeValidation},
		{"blank password", "a@example.test", "        ", apperr.CodeValidation},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := svc.Register(ctx, RegisterRequest{Email: tt.email, Password: tt.pass})
			if !apperr.IsCode(err, tt.code) {
				t.Fatalf("Register error = %v, want %s", err, tt.code)
			}
		})
	}

	if _, err := svc.Register(ctx, RegisterRequest{Email: "a@example.test", Password: "correct horse"}); err != nil {
		t.Fatalf("Register: %v", err)
	}
	_, err := svc.Register(ctx, RegisterRequest{Email: "A@EXAMPLE.TEST", Password: "correct horse"})
	if !apperr.IsCode(err, apperr.CodeConflict) {
		t.Fatalf("duplicate Register error = %v, want conflict", err)
	}
	_, err = svc.Login(ctx, LoginRequest{Email: "a@example.test", Password: "wrong password"})
	if !apperr.IsCode(err, apperr.CodeUnauthorized) {
		t.Fatalf("bad Login error = %v, want unauthorized", err)
	}
}

func TestAccessTokenRejectsExpiredWrongSecretAndAlgorithm(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db := openAuthDB(t)
	svc := newTestService(t, db, Config{})
	res, err := svc.Register(ctx, RegisterRequest{Email: "token@example.test", Password: "correct horse"})
	if err != nil {
		t.Fatalf("Register: %v", err)
	}

	now := time.Now().UTC()
	svc.now = func() time.Time { return now.Add(2 * time.Hour) }
	if _, err := svc.Authenticate(bearer(res.Tokens.AccessToken)); !apperr.IsCode(err, apperr.CodeUnauthorized) {
		t.Fatalf("expired token error = %v", err)
	}
	svc.now = func() time.Time { return now }

	other := newTestService(t, db, Config{Secret: []byte("ffffffffffffffffffffffffffffffff")})
	if _, err := other.Authenticate(bearer(res.Tokens.AccessToken)); !apperr.IsCode(err, apperr.CodeUnauthorized) {
		t.Fatalf("wrong secret error = %v", err)
	}

	claims := jwt.MapClaims{
		"sub":   res.User.ID,
		"iss":   "doketfire",
		"aud":   "doketfire-api",
		"exp":   now.Add(time.Hour).Unix(),
		"role":  "admin",
		"email": "token@example.test",
	}
	raw, err := jwt.NewWithClaims(jwt.SigningMethodHS512, claims).SignedString(svc.cfg.Secret)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Authenticate(bearer(raw)); !apperr.IsCode(err, apperr.CodeUnauthorized) {
		t.Fatalf("algorithm substitution error = %v", err)
	}
}

func TestRefreshRotatesAndDetectsReuse(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	svc := newTestService(t, openAuthDB(t), Config{})
	res, err := svc.Register(ctx, RegisterRequest{Email: "refresh@example.test", Password: "correct horse"})
	if err != nil {
		t.Fatalf("Register: %v", err)
	}

	first, err := svc.Refresh(ctx, res.Tokens.RefreshToken)
	if err != nil {
		t.Fatalf("Refresh: %v", err)
	}
	if first.RefreshToken == res.Tokens.RefreshToken {
		t.Fatal("refresh token did not rotate")
	}
	second, err := svc.Refresh(ctx, first.RefreshToken)
	if err != nil {
		t.Fatalf("second Refresh: %v", err)
	}
	if second.RefreshToken == first.RefreshToken {
		t.Fatal("second refresh token did not rotate")
	}

	_, err = svc.Refresh(ctx, res.Tokens.RefreshToken)
	if !apperr.IsCode(err, apperr.CodeUnauthorized) {
		t.Fatalf("reuse error = %v, want unauthorized", err)
	}
	if _, err := svc.Refresh(ctx, second.RefreshToken); !apperr.IsCode(err, apperr.CodeUnauthorized) {
		t.Fatalf("family should be revoked, got %v", err)
	}
	if _, err := svc.Refresh(ctx, ""); !apperr.IsCode(err, apperr.CodeUnauthorized) {
		t.Fatalf("empty refresh error = %v", err)
	}
}

func TestLogoutRevokesRefreshToken(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	svc := newTestService(t, openAuthDB(t), Config{})
	res, err := svc.Register(ctx, RegisterRequest{Email: "logout@example.test", Password: "correct horse"})
	if err != nil {
		t.Fatalf("Register: %v", err)
	}

	if err := svc.Logout(ctx, res.Tokens.RefreshToken); err != nil {
		t.Fatalf("Logout: %v", err)
	}
	if _, err := svc.Refresh(ctx, res.Tokens.RefreshToken); !apperr.IsCode(err, apperr.CodeUnauthorized) {
		t.Fatalf("refresh after logout = %v, want unauthorized", err)
	}
	// Idempotent: unknown/empty tokens do not error.
	if err := svc.Logout(ctx, res.Tokens.RefreshToken); err != nil {
		t.Fatalf("second Logout: %v", err)
	}
	if err := svc.Logout(ctx, ""); err != nil {
		t.Fatalf("empty Logout: %v", err)
	}
	if err := svc.Logout(ctx, "not-a-token"); err != nil {
		t.Fatalf("unknown Logout: %v", err)
	}
}

func TestAPIKeyLifecycle(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	svc := newTestService(t, openAuthDB(t), Config{})
	res, err := svc.Register(ctx, RegisterRequest{Email: "keys@example.test", Password: "correct horse"})
	if err != nil {
		t.Fatalf("Register: %v", err)
	}

	created, err := svc.CreateAPIKey(ctx, res.User.ID, CreateAPIKeyRequest{
		Name: "ci", Scopes: []string{"records:read", "records:write", "records:read"},
	})
	if err != nil {
		t.Fatalf("CreateAPIKey: %v", err)
	}
	if created.Token == "" || created.Prefix == "" || strings.HasSuffix(created.Token, created.Prefix) {
		t.Fatalf("created key = %+v", created)
	}
	if len(created.Scopes) != 2 || created.Scopes[0] != "records:read" {
		t.Fatalf("scopes = %v", created.Scopes)
	}

	p, err := svc.Authenticate(bearer(created.Token))
	if err != nil {
		t.Fatalf("Authenticate api key: %v", err)
	}
	if p.ID != res.User.ID || p.KeyID != created.ID || len(p.Scopes) != 2 {
		t.Fatalf("principal = %+v", p)
	}

	keys, err := svc.ListAPIKeys(ctx, res.User.ID)
	if err != nil {
		t.Fatalf("ListAPIKeys: %v", err)
	}
	if len(keys) != 1 || keys[0].ID != created.ID || keys[0].LastUsedAt == nil {
		t.Fatalf("keys = %+v", keys)
	}

	if err := svc.RevokeAPIKey(ctx, res.User.ID, created.ID); err != nil {
		t.Fatalf("RevokeAPIKey: %v", err)
	}
	if _, err := svc.Authenticate(bearer(created.Token)); !apperr.IsCode(err, apperr.CodeUnauthorized) {
		t.Fatalf("revoked key error = %v", err)
	}
	if err := svc.RevokeAPIKey(ctx, res.User.ID, created.ID); !apperr.IsCode(err, apperr.CodeNotFound) {
		t.Fatalf("second revoke error = %v", err)
	}
	if _, err := svc.Authenticate(bearer("dk1_bad.key")); !apperr.IsCode(err, apperr.CodeUnauthorized) {
		t.Fatalf("bad key error = %v", err)
	}
}

func TestOAuthFlow(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/token":
			if err := r.ParseForm(); err != nil {
				t.Errorf("ParseForm: %v", err)
			}
			if r.Form.Get("code") != "good-code" {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":"bad_code"}`))
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"access_token":"provider-token"}`))
		case "/user":
			if r.Header.Get("Authorization") != "Bearer provider-token" {
				t.Errorf("provider Authorization = %q", r.Header.Get("Authorization"))
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"email":"oauth@example.test","login":"oauth-user"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	svc := newTestService(t, openAuthDB(t), Config{
		OAuth: map[string]OAuthProviderConfig{
			"github": {
				ClientID: "client", ClientSecret: "secret", RedirectURL: "http://localhost/callback",
				AuthorizeURL: server.URL + "/authorize", TokenURL: server.URL + "/token", UserURL: server.URL + "/user",
			},
		},
	})

	start, err := svc.BeginOAuth("GitHub")
	if err != nil {
		t.Fatalf("BeginOAuth: %v", err)
	}
	parsed, err := url.Parse(start.URL)
	if err != nil {
		t.Fatalf("parse auth url: %v", err)
	}
	if parsed.Query().Get("state") != start.State || parsed.Query().Get("client_id") != "client" {
		t.Fatalf("auth url = %s", start.URL)
	}
	result, err := svc.CompleteOAuth(ctx, "github", "good-code", start.State)
	if err != nil {
		t.Fatalf("CompleteOAuth: %v", err)
	}
	if result.User.Email != "oauth@example.test" || !result.User.Verified || result.Tokens.AccessToken == "" {
		t.Fatalf("oauth result = %+v", result)
	}

	again, err := svc.CompleteOAuth(ctx, "github", "good-code", start.State)
	if err != nil {
		t.Fatalf("second CompleteOAuth: %v", err)
	}
	if again.User.ID != result.User.ID {
		t.Fatalf("oauth created duplicate user: %s vs %s", again.User.ID, result.User.ID)
	}

	if _, err := svc.CompleteOAuth(ctx, "github", "good-code", "bad.state.value"); !apperr.IsCode(err, apperr.CodeUnauthorized) {
		t.Fatalf("bad state error = %v", err)
	}
	if _, err := svc.CompleteOAuth(ctx, "gitlab", "good-code", start.State); !apperr.IsCode(err, apperr.CodeValidation) {
		t.Fatalf("unknown provider error = %v", err)
	}
}

func TestNewRejectsShortSecret(t *testing.T) {
	t.Parallel()
	db := openAuthDB(t)
	if _, err := New(db, Config{Secret: []byte("short")}); err == nil {
		t.Fatal("New accepted a short signing secret")
	}
}

func TestAuditRowsAreWritten(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db := openAuthDB(t)
	svc := newTestService(t, db, Config{})
	res, err := svc.Register(ctx, RegisterRequest{Email: "audit@example.test", Password: "correct horse"})
	if err != nil {
		t.Fatalf("Register: %v", err)
	}
	var actions string
	if err := db.QueryRowContext(ctx,
		`SELECT group_concat(action, ',') FROM (SELECT action FROM _dk_audit ORDER BY created_at, id)`,
	).Scan(&actions); err != nil {
		t.Fatalf("query audit: %v", err)
	}
	if !strings.Contains(actions, "user.register") {
		t.Fatalf("audit actions = %q", actions)
	}
	var metadata sql.NullString
	if err := db.QueryRowContext(ctx, `SELECT metadata FROM _dk_audit WHERE action = 'user.register'`).Scan(&metadata); err != nil {
		t.Fatalf("query metadata: %v", err)
	}
	var payload map[string]any
	if err := json.Unmarshal([]byte(metadata.String), &payload); err != nil {
		t.Fatalf("decode metadata: %v", err)
	}
	if payload["email"] != res.User.Email {
		t.Fatalf("metadata = %v", payload)
	}
}
