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

	"github.com/doketfire/doketfire/internal/authn"
	"github.com/doketfire/doketfire/internal/policy"
	"github.com/doketfire/doketfire/internal/query"
	"github.com/doketfire/doketfire/internal/schema"
	"github.com/doketfire/doketfire/internal/store/migrate"
	"github.com/doketfire/doketfire/internal/store/sqlite"
)

const policySchemaYAML = `
version: 1
project: policy
tables:
  posts:
    fields:
      title: { type: text, required: true }
      author_id: { type: uuid }
      published: { type: boolean, default: false }
      score: { type: integer, default: 0 }
      secret: { type: text, permissions: { read: "request.auth != null && request.auth.role == 'admin'", write: "request.auth != null && request.auth.role == 'admin'" } }
    permissions:
      list: "resource.published == true || (request.auth != null && request.auth.id == resource.author_id)"
      read: "resource.published == true || (request.auth != null && request.auth.id == resource.author_id)"
      create: "request.auth != null && request.auth.id == resource.author_id"
      update: "request.auth != null && request.auth.id == resource.author_id"
      delete: "request.auth != null && request.auth.role == 'admin'"
      count: "resource.published == true || (request.auth != null && request.auth.id == resource.author_id)"
      aggregate: "resource.published == true || (request.auth != null && request.auth.id == resource.author_id)"
  locked:
    fields:
      title: { type: text }
  hidden:
    fields:
      title: { type: text }
    permissions:
      list: "false"
`

func newPolicyEnv(t *testing.T, principal authn.Principal) *testEnv {
	t.Helper()
	ctx := context.Background()
	sch, err := schema.Parse(strings.NewReader(policySchemaYAML))
	if err != nil {
		t.Fatalf("schema.Parse: %v", err)
	}
	db, err := sqlite.Open(ctx, sqlite.Options{Path: filepath.Join(t.TempDir(), "policy.db")})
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
	h, err := New(Deps{
		Schema: sch,
		Query:  q,
		Auth:   &staticAuthenticator{principal: principal},
		Policy: engine,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return &testEnv{handler: h, db: db, schema: sch, query: q}
}

func insertPost(t *testing.T, env *testEnv, data map[string]any) map[string]any {
	t.Helper()
	rec, err := env.query.Create(context.Background(), query.CreateRequest{Collection: "posts", Data: data})
	if err != nil {
		t.Fatalf("seed insert: %v", err)
	}
	return rec
}

func TestPolicyDeniesUnknownTableAndMissingRules(t *testing.T) {
	t.Parallel()
	env := newPolicyEnv(t, authn.Principal{ID: "01USER", Role: "user"})

	rec := env.request(t, http.MethodGet, "/api/collections/locked/records", "", nil)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("list without rule status = %d, body %s", rec.Code, rec.Body.String())
	}
	rec = env.request(t, http.MethodGet, "/api/collections/locked/records/count", "", nil)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("count without rule status = %d", rec.Code)
	}
	rec = env.request(t, http.MethodGet, "/api/collections/locked/records/aggregate", "", nil)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("aggregate without rule status = %d", rec.Code)
	}
	rec = env.request(t, http.MethodGet, "/api/collections/nope/records", "", nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("unknown table status = %d", rec.Code)
	}
}

func TestCollectionsRespectListPolicy(t *testing.T) {
	t.Parallel()
	env := newPolicyEnv(t, authn.Principal{ID: "01USER", Role: "user"})

	rec := env.request(t, http.MethodGet, "/api/collections", "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("collections status = %d, body %s", rec.Code, rec.Body.String())
	}
	var body struct {
		Collections []struct {
			Name string `json:"name"`
		} `json:"collections"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode collections: %v", err)
	}
	names := make(map[string]bool, len(body.Collections))
	for _, c := range body.Collections {
		names[c.Name] = true
	}
	if !names["posts"] {
		t.Fatalf("posts missing from %v", names)
	}
	if names["locked"] {
		t.Fatalf("collection without a list rule was exposed: %v", names)
	}
	if names["hidden"] {
		t.Fatalf("collection with list=false was exposed: %v", names)
	}
}

func TestPolicyRowVisibilityAndColumnMasking(t *testing.T) {
	t.Parallel()
	user := authn.Principal{ID: "01USER", Role: "user"}
	env := newPolicyEnv(t, user)

	owned := insertPost(t, env, map[string]any{"title": "mine", "author_id": user.ID, "published": false, "score": 5, "secret": "s"})
	insertPost(t, env, map[string]any{"title": "private", "author_id": "01OTHER", "published": false, "score": 100, "secret": "x"})
	insertPost(t, env, map[string]any{"title": "public", "author_id": "01OTHER", "published": true, "score": 3, "secret": "x"})

	rec := env.request(t, http.MethodGet, "/api/collections/posts/records", "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("list status = %d, body %s", rec.Code, rec.Body.String())
	}
	var page struct {
		Records []map[string]any `json:"records"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil {
		t.Fatal(err)
	}
	if len(page.Records) != 2 {
		t.Fatalf("visible records = %d, body %s", len(page.Records), rec.Body.String())
	}
	for _, record := range page.Records {
		if _, ok := record["secret"]; ok {
			t.Fatalf("secret column leaked: %v", record)
		}
	}

	rec = env.request(t, http.MethodGet, "/api/collections/posts/records?filter="+urlQuery("secret = 's'"), "", nil)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("filter by secret status = %d, body %s", rec.Code, rec.Body.String())
	}
	rec = env.request(t, http.MethodGet, "/api/collections/posts/records?sort=secret", "", nil)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("sort by secret status = %d", rec.Code)
	}

	rec = env.request(t, http.MethodGet, "/api/collections/posts/records/"+owned["id"].(string), "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("owned get status = %d", rec.Code)
	}
	rec = env.request(t, http.MethodGet, "/api/collections/posts/records/01OTHER", "", nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("hidden get status = %d", rec.Code)
	}

	rec = env.request(t, http.MethodGet, "/api/collections/posts/records?include=author", "", nil)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("include status = %d", rec.Code)
	}
}

func TestPolicyWriteRules(t *testing.T) {
	t.Parallel()
	user := authn.Principal{ID: "01USER", Role: "user"}
	env := newPolicyEnv(t, user)

	rec := env.request(t, http.MethodPost, "/api/collections/posts/records",
		`{"title":"x","author_id":"01OTHER","published":true}`, nil)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("create for other author status = %d, body %s", rec.Code, rec.Body.String())
	}
	rec = env.request(t, http.MethodPost, "/api/collections/posts/records",
		`{"title":"x","author_id":"01USER","published":true}`, nil)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create own status = %d, body %s", rec.Code, rec.Body.String())
	}
	created := decodeMap(t, rec)
	id := created["id"].(string)

	rec = env.request(t, http.MethodPost, "/api/collections/posts/records",
		`{"title":"y","author_id":"01USER","secret":"nope"}`, nil)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("create secret status = %d, body %s", rec.Code, rec.Body.String())
	}

	rec = env.request(t, http.MethodPatch, "/api/collections/posts/records/"+id, `{"title":"new"}`, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("update owner status = %d, body %s", rec.Code, rec.Body.String())
	}
	rec = env.request(t, http.MethodPatch, "/api/collections/posts/records/"+id, `{"secret":"x"}`, nil)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("update secret status = %d", rec.Code)
	}

	rec = env.request(t, http.MethodDelete, "/api/collections/posts/records/"+id, "", nil)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("delete user status = %d", rec.Code)
	}
}

func TestPolicyDeleteAdmin(t *testing.T) {
	t.Parallel()
	admin := authn.Principal{ID: "01ADMIN", Role: "admin"}
	env := newPolicyEnv(t, admin)
	seed := insertPost(t, env, map[string]any{"title": "x", "author_id": "01USER", "published": true})
	rec := env.request(t, http.MethodDelete, "/api/collections/posts/records/"+seed["id"].(string), "", nil)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("admin delete status = %d, body %s", rec.Code, rec.Body.String())
	}
	rec = env.request(t, http.MethodPatch, "/api/collections/posts/records/"+seed["id"].(string), `{"title":"x"}`, nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("update deleted status = %d", rec.Code)
	}
}

func TestPolicyCountAndAggregateCannotLeak(t *testing.T) {
	t.Parallel()
	user := authn.Principal{ID: "01USER", Role: "user"}
	env := newPolicyEnv(t, user)

	insertPost(t, env, map[string]any{"title": "public", "author_id": "01OTHER", "published": true, "score": 4})
	insertPost(t, env, map[string]any{"title": "private", "author_id": "01OTHER", "published": false, "score": 100})
	insertPost(t, env, map[string]any{"title": "mine", "author_id": user.ID, "published": false, "score": 6})

	rec := env.request(t, http.MethodGet, "/api/collections/posts/records/count", "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("count status = %d, body %s", rec.Code, rec.Body.String())
	}
	var countBody struct {
		Count int `json:"count"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &countBody); err != nil {
		t.Fatal(err)
	}
	if countBody.Count != 2 {
		t.Fatalf("count = %d, want 2 (private excluded); body %s", countBody.Count, rec.Body.String())
	}

	rec = env.request(t, http.MethodGet, "/api/collections/posts/records/aggregate?function=sum&field=score", "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("aggregate status = %d, body %s", rec.Code, rec.Body.String())
	}
	var agg struct {
		Value any `json:"value"`
		Count int `json:"count"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &agg); err != nil {
		t.Fatal(err)
	}
	if agg.Value.(float64) != 10 || agg.Count != 2 {
		t.Fatalf("aggregate = %+v, body %s", agg, rec.Body.String())
	}

	// filtering on a policy-hidden column is rejected; no inference through count
	rec = env.request(t, http.MethodGet, "/api/collections/posts/records/count?filter="+urlQuery("secret = 'x'"), "", nil)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("count filter on hidden column status = %d, body %s", rec.Code, rec.Body.String())
	}
}

func urlQuery(value string) string {
	replacer := strings.NewReplacer(
		" ", "%20", "'", "%27", "\"", "%22", "=", "%3D", "&", "%26",
	)
	return replacer.Replace(value)
}
