package api

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/doketfire/doketfire/internal/admin"
	"github.com/doketfire/doketfire/internal/apperr"
	"github.com/doketfire/doketfire/internal/auth"
	"github.com/doketfire/doketfire/internal/query"
	"github.com/doketfire/doketfire/internal/schema"
	"github.com/doketfire/doketfire/internal/store/migrate"
	"github.com/doketfire/doketfire/internal/store/sqlite"
)

const apiSchemaYAML = `
version: 1
project: apitest
tables:
  items:
    realtime: true
    fields:
      title:  { type: text, required: true, max: 100 }
      score:  { type: integer, required: true }
      active: { type: boolean, default: false }
      meta:   { type: json }
      created: { type: timestamp, required: true }
`

type testEnv struct {
	handler    http.Handler
	db         *sql.DB
	schema     *schema.Schema
	query      *query.Service
	auth       *auth.Service
	admin      *admin.Service
	schemaPath string
}

func newTestEnv(t *testing.T, deps Deps) *testEnv {
	t.Helper()
	ctx := context.Background()
	sch, err := schema.Parse(strings.NewReader(apiSchemaYAML))
	if err != nil {
		t.Fatalf("schema.Parse: %v", err)
	}
	db, err := sqlite.Open(ctx, sqlite.Options{Path: filepath.Join(t.TempDir(), "api.db")})
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	schemaPath := filepath.Join(t.TempDir(), "doketfire.yaml")
	if err := os.WriteFile(schemaPath, []byte(apiSchemaYAML), 0o600); err != nil {
		t.Fatalf("write schema: %v", err)
	}
	if _, err := migrate.Apply(ctx, db, migrate.SystemMigrations()); err != nil {
		t.Fatalf("Apply system migrations: %v", err)
	}
	if _, err := migrate.ApplySchema(ctx, db, sch); err != nil {
		t.Fatalf("ApplySchema: %v", err)
	}
	q, err := query.New(db, sch, query.Options{})
	if err != nil {
		t.Fatalf("query.New: %v", err)
	}
	authSvc, err := auth.New(db, auth.Config{
		Secret: []byte("0123456789abcdef0123456789abcdef"),
		Argon2: auth.Argon2Params{Memory: 8 << 10, Iterations: 1, Parallelism: 1, SaltLength: 16, KeyLength: 32},
	})
	if err != nil {
		t.Fatalf("auth.New: %v", err)
	}

	deps.Schema = sch
	deps.SchemaPath = schemaPath
	deps.Query = q
	if deps.DB == nil {
		deps.DB = db
	}
	if deps.AuthService == nil {
		deps.AuthService = authSvc
	}
	if deps.Logger == nil {
		deps.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	h, err := New(deps)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return &testEnv{handler: h, db: db, schema: sch, query: q, auth: authSvc, schemaPath: schemaPath}
}

// useAuth rebuilds the handler with real token authentication enabled.
func (e *testEnv) useAuth(t *testing.T) {
	t.Helper()
	adminSvc, err := admin.New(context.Background(), e.db, e.schema, e.query, e.auth, nil, admin.Options{})
	if err != nil {
		t.Fatalf("admin.New: %v", err)
	}
	h, err := New(Deps{
		Schema:      e.schema,
		SchemaPath:  e.schemaPath,
		Query:       e.query,
		Auth:        e.auth,
		AuthService: e.auth,
		Admin:       adminSvc,
		DB:          e.db,
		Logger:      slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatalf("New with auth: %v", err)
	}
	e.handler = h
	e.admin = adminSvc
}

func (e *testEnv) request(t *testing.T, method, path, body string, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	var reader io.Reader
	if body != "" {
		reader = strings.NewReader(body)
	}
	req := httptest.NewRequest(method, path, reader)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	e.handler.ServeHTTP(rec, req)
	return rec
}

func decodeMap(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode %q: %v", rec.Body.String(), err)
	}
	return out
}

func decodeError(t *testing.T, rec *httptest.ResponseRecorder) errorPayload {
	t.Helper()
	body := decodeMap(t, rec)
	raw, ok := body["error"].(map[string]any)
	if !ok {
		t.Fatalf("error envelope missing: %s", rec.Body.String())
	}
	data, err := json.Marshal(raw)
	if err != nil {
		t.Fatal(err)
	}
	var payload errorPayload
	if err := json.Unmarshal(data, &payload); err != nil {
		t.Fatal(err)
	}
	return payload
}

func TestHealthAndRequestID(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t, Deps{})
	rec := env.request(t, http.MethodGet, "/api/health", "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("health status = %d, want 200", rec.Code)
	}
	if got := decodeMap(t, rec)["status"]; got != "ok" {
		t.Fatalf("health body = %v", got)
	}
	if rec.Header().Get("X-Request-ID") == "" {
		t.Fatal("missing X-Request-ID header")
	}

	rec = env.request(t, http.MethodGet, "/api/health", "", map[string]string{
		"X-Request-ID": "req-123",
	})
	if rec.Header().Get("X-Request-ID") != "req-123" {
		t.Fatalf("request id = %q, want req-123", rec.Header().Get("X-Request-ID"))
	}
}

func TestReadyIsPublic(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t, Deps{})
	env.useAuth(t)
	rec := env.request(t, http.MethodGet, "/api/ready", "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("ready status = %d, body %s", rec.Code, rec.Body.String())
	}
	if got := decodeMap(t, rec)["status"]; got != "ready" {
		t.Fatalf("ready body = %v", decodeMap(t, rec))
	}
}

func TestReadyReportsUnavailable(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t, Deps{})
	if err := env.db.Close(); err != nil {
		t.Fatalf("close db: %v", err)
	}
	rec := env.request(t, http.MethodGet, "/api/ready", "", nil)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("ready status = %d, want 503; body %s", rec.Code, rec.Body.String())
	}
	if got := decodeError(t, rec); got.Code != apperr.CodeUnavailable {
		t.Fatalf("ready error code = %q, want %q", got.Code, apperr.CodeUnavailable)
	}
}

func TestCollections(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t, Deps{})
	rec := env.request(t, http.MethodGet, "/api/collections", "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("collections status = %d, body %s", rec.Code, rec.Body.String())
	}
	body := decodeMap(t, rec)
	raw, ok := body["collections"].([]any)
	if !ok || len(raw) == 0 {
		t.Fatalf("collections = %v", body["collections"])
	}
}

func TestCRUDLifecycle(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t, Deps{})
	body := `{"title":"first","score":7,"meta":{"tags":["go"]},"created":"2026-11-29T00:00:00Z"}`

	rec := env.request(t, http.MethodPost, "/api/collections/items/records", body, nil)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create status = %d, body %s", rec.Code, rec.Body.String())
	}
	created := decodeMap(t, rec)
	id, ok := created["id"].(string)
	if !ok || id == "" {
		t.Fatalf("created id = %v", created["id"])
	}
	if created["version"] != float64(1) {
		t.Fatalf("created version = %v, want 1", created["version"])
	}

	rec = env.request(t, http.MethodGet, "/api/collections/items/records/"+id, "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("get status = %d, body %s", rec.Code, rec.Body.String())
	}
	if decodeMap(t, rec)["title"] != "first" {
		t.Fatalf("get body = %s", rec.Body.String())
	}

	rec = env.request(t, http.MethodGet, "/api/collections/items/records?limit=10", "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("list status = %d, body %s", rec.Code, rec.Body.String())
	}
	page := decodeMap(t, rec)
	records, ok := page["records"].([]any)
	if !ok || len(records) != 1 {
		t.Fatalf("list records = %v", page["records"])
	}

	rec = env.request(t, http.MethodPatch, "/api/collections/items/records/"+id,
		`{"title":"second","version":1}`, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("patch status = %d, body %s", rec.Code, rec.Body.String())
	}
	updated := decodeMap(t, rec)
	if updated["title"] != "second" || updated["version"] != float64(2) {
		t.Fatalf("patched record = %v", updated)
	}

	rec = env.request(t, http.MethodPatch, "/api/collections/items/records/"+id,
		`{"title":"stale","version":1}`, nil)
	if rec.Code != http.StatusConflict {
		t.Fatalf("stale patch status = %d, body %s", rec.Code, rec.Body.String())
	}
	apiErr := decodeError(t, rec)
	if apiErr.Code != apperr.CodeConflict || apiErr.RequestID == "" {
		t.Fatalf("error envelope = %+v", apiErr)
	}

	rec = env.request(t, http.MethodDelete, "/api/collections/items/records/"+id, "",
		map[string]string{"If-Match": `"2"`})
	if rec.Code != http.StatusNoContent {
		t.Fatalf("delete status = %d, body %s", rec.Code, rec.Body.String())
	}
	rec = env.request(t, http.MethodGet, "/api/collections/items/records/"+id, "", nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("get after delete status = %d, want 404", rec.Code)
	}
}

func TestRequestValidationErrors(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t, Deps{})
	tests := []struct {
		name   string
		method string
		path   string
		body   string
		status int
		code   apperr.Code
	}{
		{"missing required", http.MethodPost, "/api/collections/items/records", `{"score":1,"created":"2026-11-29T00:00:00Z"}`, 400, apperr.CodeValidation},
		{"unknown field", http.MethodPost, "/api/collections/items/records", `{"title":"x","score":1,"created":"2026-11-29T00:00:00Z","nope":1}`, 400, apperr.CodeValidation},
		{"malformed json", http.MethodPost, "/api/collections/items/records", `{"title":`, 400, apperr.CodeValidation},
		{"trailing json", http.MethodPost, "/api/collections/items/records", `{} {}`, 400, apperr.CodeValidation},
		{"bad limit", http.MethodGet, "/api/collections/items/records?limit=-1", "", 400, apperr.CodeValidation},
		{"bad filter", http.MethodGet, "/api/collections/items/records?filter=title%20%3D", "", 400, apperr.CodeValidation},
		{"unknown collection", http.MethodGet, "/api/collections/missing/records", "", 404, apperr.CodeNotFound},
		{"bad if-match", http.MethodDelete, "/api/collections/items/records/01A", "", 400, apperr.CodeValidation},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			headers := map[string]string{}
			if tt.name == "bad if-match" {
				headers["If-Match"] = "not-a-version"
			}
			rec := env.request(t, tt.method, tt.path, tt.body, headers)
			if rec.Code != tt.status {
				t.Fatalf("status = %d, want %d; body %s", rec.Code, tt.status, rec.Body.String())
			}
			apiErr := decodeError(t, rec)
			if apiErr.Code != tt.code || apiErr.Message == "" || apiErr.RequestID == "" {
				t.Fatalf("error envelope = %+v", apiErr)
			}
		})
	}
}

func TestBodyLimit(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t, Deps{Config: Config{MaxBodyBytes: 32}})
	rec := env.request(t, http.MethodPost, "/api/collections/items/records",
		`{"title":"a very long title that exceeds the body limit"}`, nil)
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d, want 413; body %s", rec.Code, rec.Body.String())
	}
	if decodeError(t, rec).Code != apperr.CodePayloadLarge {
		t.Fatalf("error = %s", rec.Body.String())
	}
}

func TestBatchIsTransactional(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t, Deps{})
	valid := `{"title":"first","score":1,"created":"2026-11-29T00:00:00Z"}`
	rec := env.request(t, http.MethodPost, "/api/collections/items/records/batch",
		`{"operations":[{"method":"POST","record":`+valid+`},{"method":"PATCH","id":"01MISSING","record":{"title":"x"}}]}`, nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("failed batch status = %d, body %s", rec.Code, rec.Body.String())
	}
	rec = env.request(t, http.MethodGet, "/api/collections/items/records", "", nil)
	if got := len(decodeMap(t, rec)["records"].([]any)); got != 0 {
		t.Fatalf("records after failed batch = %d, want 0", got)
	}

	rec = env.request(t, http.MethodPost, "/api/collections/items/records/batch",
		`{"operations":[{"method":"POST","record":`+valid+`},{"method":"POST","record":`+valid+`}]}`, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("batch status = %d, body %s", rec.Code, rec.Body.String())
	}
	results := decodeMap(t, rec)["results"].([]any)
	if len(results) != 2 {
		t.Fatalf("batch results = %v", results)
	}
	rec = env.request(t, http.MethodGet, "/api/collections/items/records", "", nil)
	if got := len(decodeMap(t, rec)["records"].([]any)); got != 2 {
		t.Fatalf("records after batch = %d, want 2", got)
	}
}

func TestOpenAPIEndpoint(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t, Deps{})
	rec := env.request(t, http.MethodGet, "/api/openapi.json", "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("openapi status = %d", rec.Code)
	}
	if got := rec.Header().Get("Content-Type"); got != "application/json" {
		t.Fatalf("content type = %q", got)
	}
	var doc map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &doc); err != nil {
		t.Fatalf("invalid openapi json: %v", err)
	}
	if doc["openapi"] == nil || doc["paths"] == nil {
		t.Fatalf("openapi document missing openapi/paths: %v", doc)
	}
	paths, _ := doc["paths"].(map[string]any)
	for _, path := range []string{"/api/auth/logout", "/api/ready", "/api/collections"} {
		if _, ok := paths[path]; !ok {
			t.Fatalf("openapi missing path %s", path)
		}
	}
}

func TestSecurityHeaders(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t, Deps{})
	rec := env.request(t, http.MethodGet, "/api/health", "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("health status = %d", rec.Code)
	}
	headers := map[string]string{
		"X-Content-Type-Options": "nosniff",
		"Referrer-Policy":        "no-referrer",
		"X-Frame-Options":        "DENY",
		"Permissions-Policy":     "camera=(), microphone=(), geolocation=()",
	}
	for name, want := range headers {
		if got := rec.Header().Get(name); got != want {
			t.Fatalf("%s = %q, want %q", name, got, want)
		}
	}
	csp := rec.Header().Get("Content-Security-Policy")
	for _, directive := range []string{
		"default-src 'self'",
		"frame-ancestors 'none'",
		"object-src 'none'",
		"script-src 'self'",
		"connect-src 'self'",
	} {
		if !strings.Contains(csp, directive) {
			t.Fatalf("Content-Security-Policy missing %q: %q", directive, csp)
		}
	}
}

func TestCORSAndAuthMiddleware(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t, Deps{Config: Config{AllowedOrigins: []string{"https://example.test"}}})

	req := httptest.NewRequest(http.MethodOptions, "/api/collections/items/records", nil)
	req.Header.Set("Origin", "https://example.test")
	req.Header.Set("Access-Control-Request-Method", http.MethodPost)
	rec := httptest.NewRecorder()
	env.handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("preflight status = %d, want 204", rec.Code)
	}
	if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "https://example.test" {
		t.Fatalf("allow origin = %q", got)
	}

	req = httptest.NewRequest(http.MethodGet, "/api/health", nil)
	req.Header.Set("Origin", "https://other.test")
	rec = httptest.NewRecorder()
	env.handler.ServeHTTP(rec, req)
	if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "" {
		t.Fatalf("allow origin for unknown origin = %q, want empty", got)
	}
}

type staticAuthenticator struct {
	principal Principal
	err       error
	called    bool
}

func (a *staticAuthenticator) Authenticate(*http.Request) (Principal, error) {
	a.called = true
	return a.principal, a.err
}

type panicAuthenticator struct{}

func (panicAuthenticator) Authenticate(*http.Request) (Principal, error) {
	panic("boom")
}

func TestAuthMiddlewareAndRecoverer(t *testing.T) {
	t.Parallel()
	// Health and auth endpoints are public, so use a protected route here.
	protected := "/api/collections/items/records"
	auth := &staticAuthenticator{principal: Principal{ID: "01USER", Role: "admin"}}
	env := newTestEnv(t, Deps{Auth: auth})
	rec := env.request(t, http.MethodGet, protected, "", nil)
	if rec.Code != http.StatusOK || !auth.called {
		t.Fatalf("status = %d, auth called = %v", rec.Code, auth.called)
	}

	failing := &staticAuthenticator{err: errors.New("bad token")}
	env = newTestEnv(t, Deps{Auth: failing})
	rec = env.request(t, http.MethodGet, protected, "", nil)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", rec.Code)
	}
	if decodeError(t, rec).Code != apperr.CodeUnauthorized {
		t.Fatalf("error = %s", rec.Body.String())
	}

	env = newTestEnv(t, Deps{Auth: panicAuthenticator{}})
	rec = env.request(t, http.MethodGet, protected, "", nil)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("panic status = %d, want 500", rec.Code)
	}
	apiErr := decodeError(t, rec)
	if apiErr.Code != apperr.CodeInternal || apiErr.Message != "internal server error" {
		t.Fatalf("panic error = %+v", apiErr)
	}
	if !bytes.Contains(rec.Body.Bytes(), []byte("request_id")) {
		t.Fatalf("panic error missing request id: %s", rec.Body.String())
	}
}
