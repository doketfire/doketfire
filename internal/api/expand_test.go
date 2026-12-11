package api

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"github.com/doketfire/doketfire/internal/auth"
	"github.com/doketfire/doketfire/internal/authn"
	"github.com/doketfire/doketfire/internal/policy"
	"github.com/doketfire/doketfire/internal/query"
	"github.com/doketfire/doketfire/internal/schema"
	"github.com/doketfire/doketfire/internal/store/migrate"
	"github.com/doketfire/doketfire/internal/store/sqlite"
)

const expandSchemaYAML = `
version: 1
project: expand
tables:
  authors:
    fields:
      name: { type: text, required: true }
      secret: { type: text, permissions: { read: "request.auth != null && request.auth.role == 'admin'" } }
    permissions:
      list: "true"
      read: "true"
      create: "true"
      update: "true"
      delete: "true"
      count: "true"
      aggregate: "true"
  drafts:
    fields:
      title: { type: text }
    permissions:
      list: "false"
      read: "false"
      create: "true"
      update: "true"
      delete: "true"
      count: "false"
      aggregate: "false"
  posts:
    fields:
      title: { type: text, required: true }
      author_id: { type: uuid, references: authors.id }
      editor_id: { type: uuid, references: users.id }
    permissions:
      list: "true"
      read: "true"
      create: "true"
      update: "true"
      delete: "true"
      count: "true"
      aggregate: "true"
  notes:
    fields:
      body: { type: text }
      post_id: { type: uuid, references: posts.id }
      draft_id: { type: uuid, references: drafts.id }
    permissions:
      list: "true"
      read: "true"
      create: "true"
      update: "true"
      delete: "true"
      count: "true"
      aggregate: "true"
`

func newExpandEnv(t *testing.T, principal authn.Principal) *testEnv {
	t.Helper()
	ctx := context.Background()
	sch, err := schema.Parse(strings.NewReader(expandSchemaYAML))
	if err != nil {
		t.Fatalf("schema.Parse: %v", err)
	}
	db, err := sqlite.Open(ctx, sqlite.Options{Path: filepath.Join(t.TempDir(), "expand.db")})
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
	engine, err := policy.New(sch)
	if err != nil {
		t.Fatalf("policy.New: %v", err)
	}
	authSvc, err := auth.New(db, auth.Config{
		Secret: []byte("0123456789abcdef0123456789abcdef"),
		Argon2: auth.Argon2Params{Memory: 8 << 10, Iterations: 1, Parallelism: 1, SaltLength: 16, KeyLength: 32},
	})
	if err != nil {
		t.Fatalf("auth.New: %v", err)
	}
	h, err := New(Deps{
		Schema:      sch,
		Query:       q,
		Auth:        &staticAuthenticator{principal: principal},
		AuthService: authSvc,
		Policy:      engine,
		DB:          db,
		Logger:      slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return &testEnv{handler: h, db: db, schema: sch, query: q, auth: authSvc}
}

func seedRecord(t *testing.T, env *testEnv, collection string, data map[string]any) map[string]any {
	t.Helper()
	rec, err := env.query.Create(context.Background(), query.CreateRequest{Collection: collection, Data: data})
	if err != nil {
		t.Fatalf("seed %s: %v", collection, err)
	}
	return rec
}

func expandOf(t *testing.T, rec map[string]any) map[string]any {
	t.Helper()
	raw, ok := rec["expand"].(map[string]any)
	if !ok {
		t.Fatalf("record has no expand object: %+v", rec)
	}
	return raw
}

func TestExpandListGetAndNested(t *testing.T) {
	t.Parallel()
	env := newExpandEnv(t, authn.Principal{ID: "01USER", Role: "user"})

	author := seedRecord(t, env, "authors", map[string]any{"name": "Octavia", "secret": "hidden"})
	editor, err := env.auth.Register(context.Background(), auth.RegisterRequest{
		Email: "editor@example.com", Password: "correct horse battery",
	})
	if err != nil {
		t.Fatalf("register editor: %v", err)
	}
	post := seedRecord(t, env, "posts", map[string]any{
		"title": "Hello", "author_id": author["id"], "editor_id": editor.User.ID,
	})
	seedRecord(t, env, "notes", map[string]any{"body": "n1", "post_id": post["id"]})

	// List with expand: FK stays a string, related record lands under expand,
	// and the author field-level secret rule still applies.
	rec := env.request(t, http.MethodGet, "/api/collections/posts/records?expand=author_id", "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("list status = %d, body %s", rec.Code, rec.Body.String())
	}
	var page struct {
		Records []map[string]any `json:"records"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil {
		t.Fatalf("decode page: %v", err)
	}
	if len(page.Records) != 1 {
		t.Fatalf("records = %d, want 1", len(page.Records))
	}
	record := page.Records[0]
	if record["author_id"] != author["id"] {
		t.Fatalf("author_id = %v, want untouched FK %v", record["author_id"], author["id"])
	}
	expandedAuthor, ok := expandOf(t, record)["author_id"].(map[string]any)
	if !ok {
		t.Fatalf("expand.author_id missing: %+v", record)
	}
	if expandedAuthor["name"] != "Octavia" {
		t.Fatalf("expanded author = %+v", expandedAuthor)
	}
	if _, leaked := expandedAuthor["secret"]; leaked {
		t.Fatalf("field-level secret leaked through expand: %+v", expandedAuthor)
	}

	// Get with expand onto the system users collection: public fields only.
	rec = env.request(t, http.MethodGet,
		"/api/collections/posts/records/"+post["id"].(string)+"?expand=author_id,editor_id", "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("get status = %d, body %s", rec.Code, rec.Body.String())
	}
	got := decodeMap(t, rec)
	expanded := expandOf(t, got)
	expandedEditor, ok := expanded["editor_id"].(map[string]any)
	if !ok {
		t.Fatalf("expand.editor_id missing: %+v", got)
	}
	if expandedEditor["email"] != "editor@example.com" {
		t.Fatalf("expanded editor = %+v", expandedEditor)
	}
	if _, leaked := expandedEditor["password_hash"]; leaked {
		t.Fatalf("password hash leaked through expand: %+v", expandedEditor)
	}

	// Nested expand across two relations.
	rec = env.request(t, http.MethodGet, "/api/collections/notes/records?expand=post_id.author_id", "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("nested list status = %d, body %s", rec.Code, rec.Body.String())
	}
	var notePage struct {
		Records []map[string]any `json:"records"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &notePage); err != nil {
		t.Fatalf("decode note page: %v", err)
	}
	expandedPost, ok := expandOf(t, notePage.Records[0])["post_id"].(map[string]any)
	if !ok {
		t.Fatalf("expand.post_id missing: %+v", notePage.Records[0])
	}
	nestedAuthor, ok := expandOf(t, expandedPost)["author_id"].(map[string]any)
	if !ok || nestedAuthor["name"] != "Octavia" {
		t.Fatalf("nested expand.author_id = %+v", expandedPost)
	}

	// Expand survives an explicit fields projection that omits the FK.
	rec = env.request(t, http.MethodGet, "/api/collections/posts/records?fields=title&expand=author_id", "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("fields+expand status = %d, body %s", rec.Code, rec.Body.String())
	}
	var fieldsPage struct {
		Records []map[string]any `json:"records"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &fieldsPage); err != nil {
		t.Fatalf("decode fields page: %v", err)
	}
	if _, ok := expandOf(t, fieldsPage.Records[0])["author_id"]; !ok {
		t.Fatalf("expand missing with fields projection: %+v", fieldsPage.Records[0])
	}
}

func TestExpandRespectsTargetReadRule(t *testing.T) {
	t.Parallel()
	env := newExpandEnv(t, authn.Principal{ID: "01USER", Role: "user"})

	draft := seedRecord(t, env, "drafts", map[string]any{"title": "secret draft"})
	seedRecord(t, env, "notes", map[string]any{"body": "n1", "draft_id": draft["id"]})

	rec := env.request(t, http.MethodGet, "/api/collections/notes/records?expand=draft_id", "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body %s", rec.Code, rec.Body.String())
	}
	var page struct {
		Records []map[string]any `json:"records"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil {
		t.Fatalf("decode page: %v", err)
	}
	if _, present := page.Records[0]["expand"]; present {
		t.Fatalf("denied relation expanded: %+v", page.Records[0])
	}
}

func TestExpandValidation(t *testing.T) {
	t.Parallel()
	env := newExpandEnv(t, authn.Principal{ID: "01USER", Role: "user"})
	seedRecord(t, env, "posts", map[string]any{"title": "Hello"})

	for _, raw := range []string{
		"title",               // not a relation
		"bogus",               // unknown field
		"author_id.bogus",     // unknown nested field
		"editor_id.email",     // crosses the system users collection
		"author_id.author_id", // authors has no such relation
		"a.b.c.d",             // too deep
		",,",                  // malformed
	} {
		rec := env.request(t, http.MethodGet, "/api/collections/posts/records?expand="+raw, "", nil)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("expand=%q status = %d, want 400 (body %s)", raw, rec.Code, rec.Body.String())
		}
	}
}
