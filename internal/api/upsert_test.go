package api

import (
	"context"
	"net/http"
	"testing"

	"github.com/doketfire/doketfire/internal/authn"
	"github.com/doketfire/doketfire/internal/query"
)

func TestUpsertRecordLifecycle(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t, Deps{})
	path := "/api/collections/items/records/upsert"

	// New caller-supplied id creates with 201.
	rec := env.request(t, http.MethodPost, path,
		`{"id":"custom-1","title":"first","score":1,"created":"2026-11-29T00:00:00Z"}`, nil)
	if rec.Code != http.StatusCreated {
		t.Fatalf("upsert create status = %d, body %s", rec.Code, rec.Body.String())
	}
	created := decodeMap(t, rec)
	if created["id"] != "custom-1" || created["title"] != "first" || created["version"] != float64(1) {
		t.Fatalf("created record = %v", created)
	}

	// Same id updates with 200 and bumps the version (version taken from body).
	rec = env.request(t, http.MethodPost, path,
		`{"id":"custom-1","title":"second","score":2,"version":1}`, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("upsert update status = %d, body %s", rec.Code, rec.Body.String())
	}
	updated := decodeMap(t, rec)
	if updated["id"] != "custom-1" || updated["title"] != "second" || updated["version"] != float64(2) {
		t.Fatalf("updated record = %v", updated)
	}

	// A stale version conflicts without writing.
	rec = env.request(t, http.MethodPost, path,
		`{"id":"custom-1","title":"stale","version":1}`, nil)
	if rec.Code != http.StatusConflict {
		t.Fatalf("stale upsert status = %d, body %s", rec.Code, rec.Body.String())
	}

	// Without an id it is a normal create with a generated id.
	rec = env.request(t, http.MethodPost, path,
		`{"title":"third","score":3,"created":"2026-11-29T00:00:00Z"}`, nil)
	if rec.Code != http.StatusCreated {
		t.Fatalf("upsert without id status = %d, body %s", rec.Code, rec.Body.String())
	}
	generated := decodeMap(t, rec)
	id, ok := generated["id"].(string)
	if !ok || id == "" || id == "custom-1" {
		t.Fatalf("generated id = %v", generated["id"])
	}
	if generated["title"] != "third" || generated["version"] != float64(1) {
		t.Fatalf("generated record = %v", generated)
	}

	// The updated record kept its fields from before the stale attempt.
	rec = env.request(t, http.MethodGet, "/api/collections/items/records/custom-1", "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("get upserted status = %d, body %s", rec.Code, rec.Body.String())
	}
	if got := decodeMap(t, rec); got["title"] != "second" || got["version"] != float64(2) {
		t.Fatalf("record after stale upsert = %v", got)
	}
}

func TestUpsertRecordPolicyAuthorizers(t *testing.T) {
	t.Parallel()
	user := authn.Principal{ID: "01USER", Role: "user"}
	env := newPolicyEnv(t, user)
	path := "/api/collections/posts/records/upsert"

	// Create rule denies inserting a record owned by someone else; the
	// create authorizer must be the one consulted on the create branch.
	rec := env.request(t, http.MethodPost, path,
		`{"id":"upsert-other","title":"x","author_id":"01OTHER","published":true}`, nil)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("upsert create for other author status = %d, body %s", rec.Code, rec.Body.String())
	}
	rec = env.request(t, http.MethodGet, "/api/collections/posts/records/upsert-other", "", nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("get denied upsert-create status = %d, want 404; body %s", rec.Code, rec.Body.String())
	}

	// Own new id creates (201) under the create rule.
	rec = env.request(t, http.MethodPost, path,
		`{"id":"upsert-own","title":"mine","author_id":"01USER","published":true}`, nil)
	if rec.Code != http.StatusCreated {
		t.Fatalf("upsert own create status = %d, body %s", rec.Code, rec.Body.String())
	}

	// Same id updates (200) under the update rule.
	rec = env.request(t, http.MethodPost, path,
		`{"id":"upsert-own","title":"mine2"}`, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("upsert own update status = %d, body %s", rec.Code, rec.Body.String())
	}
	if got := decodeMap(t, rec); got["title"] != "mine2" || got["version"] != float64(2) {
		t.Fatalf("updated own record = %v", got)
	}

	// Update rule denies patching someone else's record; the update
	// authorizer must be the one consulted on the update branch.
	seed := insertPost(t, env, map[string]any{"title": "theirs", "author_id": "01OTHER", "published": true})
	seedID := seed["id"].(string)
	rec = env.request(t, http.MethodPost, path,
		`{"id":"`+seedID+`","title":"hijacked"}`, nil)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("upsert update of other's record status = %d, body %s", rec.Code, rec.Body.String())
	}
	stored, err := env.query.Get(context.Background(), query.GetRequest{Collection: "posts", ID: seedID})
	if err != nil {
		t.Fatalf("Get after denied upsert-update: %v", err)
	}
	if stored["title"] != "theirs" || stored["version"] != int64(1) {
		t.Fatalf("record after denied upsert-update = %v", stored)
	}
}
