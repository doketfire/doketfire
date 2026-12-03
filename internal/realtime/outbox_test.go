package realtime

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/oklog/ulid/v2"

	"github.com/doketfire/doketfire/internal/schema"
	"github.com/doketfire/doketfire/internal/store/migrate"
	"github.com/doketfire/doketfire/internal/store/sqlite"
)

func openOutboxStore(t *testing.T) (context.Context, *Store) {
	t.Helper()
	ctx := context.Background()
	db, err := sqlite.Open(ctx, sqlite.Options{Path: filepath.Join(t.TempDir(), "outbox.db")})
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if _, err := migrate.Apply(ctx, db, migrate.SystemMigrations()); err != nil {
		t.Fatalf("migrate.Apply: %v", err)
	}
	sch, err := schema.Parse(strings.NewReader(`
version: 1
project: realtime_store
tables:
  posts:
    fields:
      title: { type: text, required: true }
      active: { type: boolean }
      views: { type: integer }
      published_at: { type: timestamp }
      meta: { type: json }
      raw: { type: blob }
    realtime: true
`))
	if err != nil {
		t.Fatalf("schema.Parse: %v", err)
	}
	if _, err := migrate.ApplySchema(ctx, db, sch); err != nil {
		t.Fatalf("migrate.ApplySchema: %v", err)
	}
	store, err := NewStore(db, sch)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	return ctx, store
}

func TestStoreChangesAfterDecodesOutboxPayload(t *testing.T) {
	ctx, store := openOutboxStore(t)
	db := store.db

	id := ulid.Make().String()
	now := time.Now().UTC().UnixMilli()
	published := now - 1000
	meta := `{"k":1}`
	raw := []byte{0x00, 0x01, 0xff}
	_, err := db.ExecContext(ctx,
		`INSERT INTO "posts"
		   ("id", "created_at", "updated_at", "version", "title", "active", "views", "published_at", "meta", "raw")
		 VALUES (?, ?, ?, 1, ?, 1, ?, ?, ?, ?)`,
		id, now, now, "hello", 7, published, meta, raw)
	if err != nil {
		t.Fatalf("insert: %v", err)
	}

	events, err := store.ChangesAfter(ctx, 0, 10)
	if err != nil {
		t.Fatalf("ChangesAfter: %v", err)
	}
	if len(events) != 1 {
		t.Fatalf("got %d events, want 1", len(events))
	}
	ev := events[0]
	if ev.Seq != 1 || ev.Collection != "posts" || ev.ID != id || ev.Action != "create" {
		t.Fatalf("event = %+v", ev)
	}
	if ev.CreatedAt <= 0 {
		t.Fatalf("created_at = %d", ev.CreatedAt)
	}
	if ev.Record["title"] != "hello" {
		t.Errorf("title = %v", ev.Record["title"])
	}
	if ev.Record["active"] != true {
		t.Errorf("active = %T(%v), want true", ev.Record["active"], ev.Record["active"])
	}
	if ev.Record["views"] != int64(7) {
		t.Errorf("views = %T(%v), want int64(7)", ev.Record["views"], ev.Record["views"])
	}
	if ts, ok := ev.Record["published_at"].(time.Time); !ok || ts.UnixMilli() != published {
		t.Errorf("published_at = %T(%v), want time.Time(%d)", ev.Record["published_at"], ev.Record["published_at"], published)
	}
	if obj, ok := ev.Record["meta"].(map[string]any); !ok || obj["k"] == nil {
		t.Errorf("meta = %T(%v), want decoded JSON object", ev.Record["meta"], ev.Record["meta"])
	} else if _, err := json.Marshal(obj); err != nil {
		t.Errorf("meta is not serializable: %v", err)
	}
	if got, ok := ev.Record["raw"].([]byte); !ok || string(got) != string(raw) {
		t.Errorf("raw = %T(%v), want %v", ev.Record["raw"], ev.Record["raw"], raw)
	}
}

func TestStoreSequenceBounds(t *testing.T) {
	ctx, store := openOutboxStore(t)
	latest, err := store.LatestSeq(ctx)
	if err != nil || latest != 0 {
		t.Fatalf("LatestSeq on empty outbox = %d, %v", latest, err)
	}
	earliest, err := store.EarliestSeq(ctx)
	if err != nil || earliest != 0 {
		t.Fatalf("EarliestSeq on empty outbox = %d, %v", earliest, err)
	}
}
