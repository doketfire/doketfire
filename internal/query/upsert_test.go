package query

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/doketfire/doketfire/internal/apperr"
)

func upsertData(id, title string) map[string]any {
	data := validItemData(title)
	if id != "" {
		data["id"] = id
	}
	return data
}

func TestUpsertCreatesWithCallerID(t *testing.T) {
	t.Parallel()
	sch := serviceTestSchema(t)
	db := openServiceDB(t, sch)
	svc := newService(t, db, sch)

	result, err := svc.Upsert(context.Background(), UpsertRequest{
		Collection: "items",
		Data:       upsertData("01CUSTOM1", "first"),
	})
	if err != nil {
		t.Fatalf("Upsert create: %v", err)
	}
	if !result.Created {
		t.Fatal("Upsert with new id: Created = false, want true")
	}
	if result.Record["id"] != "01CUSTOM1" {
		t.Fatalf("created id = %v, want 01CUSTOM1", result.Record["id"])
	}
	if result.Record["title"] != "first" || result.Record["version"] != int64(1) {
		t.Fatalf("created record = %v", result.Record)
	}
}

func TestUpsertUpdatesExisting(t *testing.T) {
	t.Parallel()
	sch := serviceTestSchema(t)
	db := openServiceDB(t, sch)
	svc := newService(t, db, sch)

	if _, err := svc.Upsert(context.Background(), UpsertRequest{
		Collection: "items",
		Data:       upsertData("01CUSTOM2", "first"),
	}); err != nil {
		t.Fatalf("Upsert create: %v", err)
	}

	// Update via data id + data version.
	result, err := svc.Upsert(context.Background(), UpsertRequest{
		Collection: "items",
		Data: map[string]any{
			"id":      "01CUSTOM2",
			"title":   "second",
			"version": json.Number("1"),
		},
	})
	if err != nil {
		t.Fatalf("Upsert update: %v", err)
	}
	if result.Created {
		t.Fatal("Upsert existing id: Created = true, want false")
	}
	if result.Record["id"] != "01CUSTOM2" || result.Record["title"] != "second" {
		t.Fatalf("updated record = %v", result.Record)
	}
	if result.Record["version"] != int64(2) {
		t.Fatalf("updated version = %v, want 2", result.Record["version"])
	}

	// A stale data version conflicts, like PATCH.
	if _, err := svc.Upsert(context.Background(), UpsertRequest{
		Collection: "items",
		Data: map[string]any{
			"id":      "01CUSTOM2",
			"title":   "stale",
			"version": json.Number("1"),
		},
	}); !apperr.IsCode(err, apperr.CodeConflict) {
		t.Fatalf("stale upsert error = %v, want conflict", err)
	}

	// An explicit Version field is honored the same way.
	current := int64(2)
	result, err = svc.Upsert(context.Background(), UpsertRequest{
		Collection: "items",
		Data:       map[string]any{"id": "01CUSTOM2", "title": "third"},
		Version:    &current,
	})
	if err != nil {
		t.Fatalf("Upsert with explicit version: %v", err)
	}
	if result.Created || result.Record["title"] != "third" || result.Record["version"] != int64(3) {
		t.Fatalf("explicit-version upsert = %+v", result)
	}
}

func TestUpsertWithoutIDCreates(t *testing.T) {
	t.Parallel()
	sch := serviceTestSchema(t)
	db := openServiceDB(t, sch)
	svc := newService(t, db, sch)

	result, err := svc.Upsert(context.Background(), UpsertRequest{
		Collection: "items",
		Data:       validItemData("generated"),
	})
	if err != nil {
		t.Fatalf("Upsert without id: %v", err)
	}
	if !result.Created {
		t.Fatal("Upsert without id: Created = false, want true")
	}
	id, ok := result.Record["id"].(string)
	if !ok || id == "" || id == "01CUSTOM1" {
		t.Fatalf("generated id = %v", result.Record["id"])
	}
	if result.Record["version"] != int64(1) {
		t.Fatalf("version = %v, want 1", result.Record["version"])
	}

	// An empty-string id also falls back to a normal create.
	data := validItemData("empty id")
	data["id"] = ""
	result, err = svc.Upsert(context.Background(), UpsertRequest{Collection: "items", Data: data})
	if err != nil {
		t.Fatalf("Upsert with empty id: %v", err)
	}
	if !result.Created || result.Record["id"] == "" || result.Record["id"] == id {
		t.Fatalf("empty-id upsert = %+v", result)
	}
}

func TestUpsertAuthorizers(t *testing.T) {
	t.Parallel()
	sch := serviceTestSchema(t)
	db := openServiceDB(t, sch)
	svc := newService(t, db, sch)
	deny := errors.New("denied")

	// Create authorizer denial rolls back the insert.
	if _, err := svc.Upsert(context.Background(), UpsertRequest{
		Collection:      "items",
		Data:            upsertData("01DENIED1", "nope"),
		CreateAuthorize: func(existing, input, record map[string]any) error { return deny },
	}); !errors.Is(err, deny) {
		t.Fatalf("create-denied upsert error = %v, want deny", err)
	}
	if _, err := svc.Get(context.Background(), GetRequest{Collection: "items", ID: "01DENIED1"}); !apperr.IsCode(err, apperr.CodeNotFound) {
		t.Fatalf("Get after denied create = %v, want not found", err)
	}

	if _, err := svc.Upsert(context.Background(), UpsertRequest{
		Collection: "items",
		Data:       upsertData("01DENIED2", "original"),
	}); err != nil {
		t.Fatalf("Upsert seed: %v", err)
	}

	// Update authorizer denial rolls back the update; the create authorizer
	// must not be consulted on the update path.
	result, err := svc.Upsert(context.Background(), UpsertRequest{
		Collection: "items",
		Data:       map[string]any{"id": "01DENIED2", "title": "changed"},
		CreateAuthorize: func(existing, input, record map[string]any) error {
			return errors.New("create authorizer must not run on update")
		},
		UpdateAuthorize: func(existing, input, record map[string]any) error { return deny },
	})
	if !errors.Is(err, deny) {
		t.Fatalf("update-denied upsert error = %v, want deny", err)
	}
	if result.Record != nil || result.Created {
		t.Fatalf("denied upsert result = %+v, want zero value", result)
	}
	rec, err := svc.Get(context.Background(), GetRequest{Collection: "items", ID: "01DENIED2"})
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if rec["title"] != "original" || rec["version"] != int64(1) {
		t.Fatalf("record after denied update = %v", rec)
	}
}
