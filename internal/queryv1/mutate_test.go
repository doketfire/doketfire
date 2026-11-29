package queryv1

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/oklog/ulid/v2"

	"github.com/doketfire/doketfire/internal/apperr"
	"github.com/doketfire/doketfire/internal/schema"
)

func validItemData(title string) map[string]any {
	return map[string]any{
		"title":   title,
		"score":   json.Number("1"),
		"created": "2026-11-29T00:00:00Z",
	}
}

func TestCreatePopulatesSystemFields(t *testing.T) {
	t.Parallel()
	sch := serviceTestSchema(t)
	db := openServiceDB(t, sch)
	svc := newService(t, db, sch)

	rec, err := svc.Create(context.Background(), CreateRequest{
		Collection: "items",
		Data: map[string]any{
			"title":   "Go basics",
			"score":   json.Number("7"),
			"meta":    map[string]any{"tags": []any{"go", "db"}},
			"data":    base64.StdEncoding.EncodeToString([]byte("payload")),
			"created": time.Date(2026, 11, 29, 10, 0, 0, 0, time.UTC).Format(time.RFC3339),
		},
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	id, ok := rec["id"].(string)
	if !ok {
		t.Fatalf("id = %T, want string", rec["id"])
	}
	if _, err := ulid.Parse(id); err != nil {
		t.Fatalf("id %q is not a ULID: %v", id, err)
	}
	if rec["version"] != int64(1) {
		t.Fatalf("version = %v, want 1", rec["version"])
	}
	for _, field := range []string{"created_at", "updated_at"} {
		ts, ok := rec[field].(time.Time)
		if !ok || !ts.After(time.UnixMilli(0)) {
			t.Fatalf("%s = %v, want a positive timestamp", field, rec[field])
		}
	}
	if rec["active"] != false {
		t.Fatalf("active = %v, want default false", rec["active"])
	}
	if rec["score"] != int64(7) {
		t.Fatalf("score = %v, want 7", rec["score"])
	}
	if got, ok := rec["created"].(time.Time); !ok || got.Year() != 2026 {
		t.Fatalf("created = %v, want a 2026 timestamp", rec["created"])
	}
	data, ok := rec["data"].([]byte)
	if !ok || string(data) != "payload" {
		t.Fatalf("data = %v, want payload", rec["data"])
	}
	meta, ok := rec["meta"].(map[string]any)
	if !ok {
		t.Fatalf("meta = %T, want map", rec["meta"])
	}
	tags, ok := meta["tags"].([]any)
	if !ok || len(tags) != 2 {
		t.Fatalf("meta.tags = %v, want two entries", meta["tags"])
	}

	fetched, err := svc.Get(context.Background(), GetRequest{Collection: "items", ID: id})
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if fetched["title"] != "Go basics" {
		t.Fatalf("fetched title = %v", fetched["title"])
	}
}

func TestCreateRejectsInvalidPayload(t *testing.T) {
	t.Parallel()
	sch := serviceTestSchema(t)
	db := openServiceDB(t, sch)
	svc := newService(t, db, sch)

	tests := []struct {
		name  string
		data  map[string]any
		field string
	}{
		{"missing required", map[string]any{"score": json.Number("1"), "created": "2026-11-29T00:00:00Z"}, "title"},
		{"unknown field", map[string]any{"title": "x", "score": json.Number("1"), "created": "2026-11-29T00:00:00Z", "nope": 1}, "nope"},
		{"system field", map[string]any{"title": "x", "score": json.Number("1"), "created": "2026-11-29T00:00:00Z", "id": "ABC"}, "id"},
		{"wrong type", map[string]any{"title": "x", "score": "many", "created": "2026-11-29T00:00:00Z"}, "score"},
		{"null required", map[string]any{"title": nil, "score": json.Number("1"), "created": "2026-11-29T00:00:00Z"}, "title"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := svc.Create(context.Background(), CreateRequest{Collection: "items", Data: tt.data})
			if !apperr.IsCode(err, apperr.CodeValidation) {
				t.Fatalf("Create error = %v, want validation", err)
			}
			var ae *apperr.Error
			if !errors.As(err, &ae) || ae.Details["field"] != tt.field {
				t.Fatalf("error details = %v, want field %q", ae, tt.field)
			}
		})
	}
}

func TestUpdateUsesOptimisticVersion(t *testing.T) {
	t.Parallel()
	sch := serviceTestSchema(t)
	db := openServiceDB(t, sch)
	svc := newService(t, db, sch)

	created, err := svc.Create(context.Background(), CreateRequest{
		Collection: "items",
		Data:       validItemData("before"),
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	id := created["id"].(string)

	stale := int64(0)
	_, err = svc.Update(context.Background(), UpdateRequest{
		Collection: "items", ID: id, Data: map[string]any{"title": "stale"}, Version: &stale,
	})
	if !apperr.IsCode(err, apperr.CodeConflict) {
		t.Fatalf("stale update error = %v, want conflict", err)
	}

	fresh := int64(1)
	updated, err := svc.Update(context.Background(), UpdateRequest{
		Collection: "items", ID: id, Data: map[string]any{"title": "after"}, Version: &fresh,
	})
	if err != nil {
		t.Fatalf("Update: %v", err)
	}
	if updated["title"] != "after" || updated["version"] != int64(2) {
		t.Fatalf("updated record = %v", updated)
	}

	_, err = svc.Update(context.Background(), UpdateRequest{
		Collection: "items", ID: "01NOTFOUND", Data: map[string]any{"title": "x"}, Version: &fresh,
	})
	if !apperr.IsCode(err, apperr.CodeNotFound) {
		t.Fatalf("missing update error = %v, want not found", err)
	}
}

func TestDeleteUsesOptimisticVersion(t *testing.T) {
	t.Parallel()
	sch := serviceTestSchema(t)
	db := openServiceDB(t, sch)
	svc := newService(t, db, sch)

	created, err := svc.Create(context.Background(), CreateRequest{
		Collection: "items",
		Data:       validItemData("delete me"),
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	id := created["id"].(string)
	wrong := int64(9)
	if err := svc.Delete(context.Background(), DeleteRequest{
		Collection: "items", ID: id, Version: &wrong,
	}); !apperr.IsCode(err, apperr.CodeConflict) {
		t.Fatalf("stale delete error = %v, want conflict", err)
	}

	right := int64(1)
	if err := svc.Delete(context.Background(), DeleteRequest{
		Collection: "items", ID: id, Version: &right,
	}); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if err := svc.Delete(context.Background(), DeleteRequest{
		Collection: "items", ID: id, Version: &right,
	}); !apperr.IsCode(err, apperr.CodeNotFound) {
		t.Fatalf("second delete error = %v, want not found", err)
	}
}

func TestBatchIsAtomic(t *testing.T) {
	t.Parallel()
	sch := serviceTestSchema(t)
	db := openServiceDB(t, sch)
	svc := newService(t, db, sch)

	ops := []Operation{
		{Method: "POST", Collection: "items", Data: validItemData("first")},
		{Method: "PATCH", Collection: "items", ID: "01MISSING", Data: map[string]any{
			"title": "second",
		}},
	}
	if _, err := svc.Batch(context.Background(), ops); !apperr.IsCode(err, apperr.CodeNotFound) {
		t.Fatalf("Batch error = %v, want not found", err)
	}

	page, err := svc.List(context.Background(), ListRequest{Collection: "items"})
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(page.Records) != 0 {
		t.Fatalf("records after failed batch = %d, want 0", len(page.Records))
	}
}

func TestBatchAppliesAllOperations(t *testing.T) {
	t.Parallel()
	sch := serviceTestSchema(t)
	db := openServiceDB(t, sch)
	svc := newService(t, db, sch)

	results, err := svc.Batch(context.Background(), []Operation{
		{Method: "post", Collection: "items", Data: validItemData("created")},
		{Method: "DELETE", Collection: "items", ID: "01MISSING"},
	})
	if err == nil {
		t.Fatal("Batch unexpectedly succeeded")
	}
	if len(results) != 0 {
		t.Fatalf("results after failure = %v, want none", results)
	}

	results, err = svc.Batch(context.Background(), []Operation{
		{Method: "POST", Collection: "items", Data: validItemData("created")},
	})
	if err != nil {
		t.Fatalf("Batch: %v", err)
	}
	if len(results) != 1 || results[0].Status != 201 || results[0].ID == "" {
		t.Fatalf("batch results = %v", results)
	}

	id := results[0].ID
	version := int64(1)
	results, err = svc.Batch(context.Background(), []Operation{
		{Method: "PATCH", Collection: "items", ID: id, Version: &version, Data: map[string]any{
			"title": "updated",
		}},
		{Method: "DELETE", Collection: "items", ID: id},
	})
	if err != nil {
		t.Fatalf("Batch: %v", err)
	}
	if len(results) != 2 || results[0].Record["title"] != "updated" || results[1].Status != 204 {
		t.Fatalf("batch results = %v", results)
	}
	if _, err := svc.Get(context.Background(), GetRequest{Collection: "items", ID: id}); !apperr.IsCode(err, apperr.CodeNotFound) {
		t.Fatalf("Get after batch delete = %v, want not found", err)
	}
}

func TestBatchRejectsEmptyAndOversized(t *testing.T) {
	t.Parallel()
	sch := serviceTestSchema(t)
	db := openServiceDB(t, sch)
	svc := newService(t, db, sch)

	if _, err := svc.Batch(context.Background(), nil); !apperr.IsCode(err, apperr.CodeValidation) {
		t.Fatalf("empty batch error = %v, want validation", err)
	}
	ops := make([]Operation, MaxBatchOperations+1)
	if _, err := svc.Batch(context.Background(), ops); !apperr.IsCode(err, apperr.CodeValidation) {
		t.Fatalf("oversized batch error = %v, want validation", err)
	}
}

func TestCreateUniqueConflict(t *testing.T) {
	t.Parallel()
	const yaml = `
version: 1
project: test
tables:
  links:
    fields:
      slug: { type: text, required: true, unique: true }
`
	sch, err := schema.Parse(strings.NewReader(yaml))
	if err != nil {
		t.Fatalf("schema.Parse: %v", err)
	}
	db := openServiceDB(t, sch)
	svc := newService(t, db, sch)
	data := map[string]any{"slug": "same"}
	if _, err := svc.Create(context.Background(), CreateRequest{Collection: "links", Data: data}); err != nil {
		t.Fatalf("first Create: %v", err)
	}
	if _, err := svc.Create(context.Background(), CreateRequest{Collection: "links", Data: data}); !apperr.IsCode(err, apperr.CodeConflict) {
		t.Fatalf("duplicate Create error = %v, want conflict", err)
	}
}
