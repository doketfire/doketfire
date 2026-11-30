package migrate

import (
	"context"
	"database/sql"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/doketfire/doketfire/internal/schema"
	"github.com/doketfire/doketfire/internal/store/sqlite"
)

const realtimeTestSchema = `
version: 1
project: realtime_test
tables:
  posts:
    fields:
      title: { type: text, required: true }
      metadata: { type: json }
    realtime: true
  notes:
    fields:
      body: { type: text, required: true }
`

func openRealtimeDB(t *testing.T) (context.Context, *sql.DB) {
	t.Helper()
	ctx := context.Background()
	db, err := sqlite.Open(ctx, sqlite.Options{Path: filepath.Join(t.TempDir(), "outbox.db")})
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if _, err := Apply(ctx, db, SystemMigrations()); err != nil {
		t.Fatalf("Apply system migrations: %v", err)
	}
	return ctx, db
}

func applyRealtimeSchema(t *testing.T, ctx context.Context, db *sql.DB) *schema.Schema {
	t.Helper()
	sch, err := schema.Parse(strings.NewReader(realtimeTestSchema))
	if err != nil {
		t.Fatalf("schema.Parse: %v", err)
	}
	if _, err := ApplySchema(ctx, db, sch); err != nil {
		t.Fatalf("ApplySchema: %v", err)
	}
	return sch
}

func TestRealtimeTriggersWriteOutboxAtomically(t *testing.T) {
	t.Parallel()
	ctx, db := openRealtimeDB(t)
	applyRealtimeSchema(t, ctx, db)

	id := "01JREALTIME00000000000000001"
	now := time.Now().UTC().UnixMilli()
	mustExec(t, ctx, db,
		`INSERT INTO "posts" ("id", "created_at", "updated_at", "version", "title") VALUES (?, ?, ?, 1, ?)`,
		id, now, now, "first")
	mustExec(t, ctx, db,
		`UPDATE "posts" SET "title" = ?, "updated_at" = ?, "version" = "version" + 1 WHERE "id" = ?`,
		"second", now+1, id)
	mustExec(t, ctx, db, `DELETE FROM "posts" WHERE "id" = ?`, id)

	// A non-realtime collection must not produce an outbox row.
	mustExec(t, ctx, db,
		`INSERT INTO "notes" ("id", "created_at", "updated_at", "version", "body") VALUES (?, ?, ?, 1, ?)`,
		"01JREALTIME00000000000000002", now, now, "ignored")

	rows, err := db.QueryContext(ctx,
		`SELECT "seq", "action", "record_id", "payload" FROM "_dk_changes" ORDER BY "seq"`)
	if err != nil {
		t.Fatalf("query outbox: %v", err)
	}
	defer rows.Close()

	type change struct {
		seq     int64
		action  string
		record  string
		payload map[string]any
	}
	var got []change
	for rows.Next() {
		var c change
		var raw string
		if err := rows.Scan(&c.seq, &c.action, &c.record, &raw); err != nil {
			t.Fatalf("scan outbox: %v", err)
		}
		if err := json.Unmarshal([]byte(raw), &c.payload); err != nil {
			t.Fatalf("decode payload %q: %v", raw, err)
		}
		got = append(got, c)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("read outbox: %v", err)
	}
	if len(got) != 3 {
		t.Fatalf("got %d changes, want 3: %+v", len(got), got)
	}
	for i, want := range []struct {
		action string
		title  string
		seq    int64
	}{
		{"create", "first", 1},
		{"update", "second", 2},
		{"delete", "second", 3},
	} {
		if got[i].seq != want.seq || got[i].action != want.action || got[i].record != id {
			t.Errorf("change %d = (%d, %s, %s), want (%d, %s, %s)",
				i, got[i].seq, got[i].action, got[i].record, want.seq, want.action, id)
		}
		if got[i].payload["title"] != want.title {
			t.Errorf("change %d title = %v, want %s", i, got[i].payload["title"], want.title)
		}
		if got[i].payload["id"] != id {
			t.Errorf("change %d payload id = %v, want %s", i, got[i].payload["id"], id)
		}
		if got[i].payload["version"] == nil {
			t.Errorf("change %d payload has no version: %v", i, got[i].payload)
		}
	}
}

func TestRealtimeTriggerRollsBackWithTransaction(t *testing.T) {
	t.Parallel()
	ctx, db := openRealtimeDB(t)
	applyRealtimeSchema(t, ctx, db)

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("BeginTx: %v", err)
	}
	now := time.Now().UTC().UnixMilli()
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO "posts" ("id", "created_at", "updated_at", "version", "title") VALUES (?, ?, ?, 1, ?)`,
		"01JREALTIME00000000000000003", now, now, "rolled back"); err != nil {
		t.Fatalf("insert in tx: %v", err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatalf("Rollback: %v", err)
	}

	var count int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM "_dk_changes"`).Scan(&count); err != nil {
		t.Fatalf("count outbox: %v", err)
	}
	if count != 0 {
		t.Fatalf("outbox has %d rows after rollback, want 0", count)
	}
}

func TestRealtimeTriggerDriftIsDetected(t *testing.T) {
	t.Parallel()
	ctx, db := openRealtimeDB(t)
	sch := applyRealtimeSchema(t, ctx, db)

	report, err := CheckDrift(ctx, db, sch)
	if err != nil {
		t.Fatalf("CheckDrift: %v", err)
	}
	if report.Drifted {
		t.Fatalf("unexpected drift: %v", report.Reasons)
	}

	mustExec(t, ctx, db, `DROP TRIGGER "posts_dk_changes_ai"`)
	report, err = CheckDrift(ctx, db, sch)
	if err != nil {
		t.Fatalf("CheckDrift after drop: %v", err)
	}
	if !report.Drifted {
		t.Fatal("missing trigger was not detected as drift")
	}
	found := false
	for _, reason := range report.Reasons {
		if strings.Contains(reason, `missing trigger "posts_dk_changes_ai"`) {
			found = true
		}
	}
	if !found {
		t.Fatalf("drift reasons do not mention the trigger: %v", report.Reasons)
	}
}

func mustExec(t *testing.T, ctx context.Context, db *sql.DB, query string, args ...any) {
	t.Helper()
	if _, err := db.ExecContext(ctx, query, args...); err != nil {
		t.Fatalf("exec %q: %v", query, err)
	}
}
