package migrate

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/doketfire/doketfire/internal/schema"
	"github.com/doketfire/doketfire/internal/store/sqlite"
)

func TestSystemMigrationsApplyOnce(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db, err := sqlite.Open(ctx, sqlite.Options{Path: filepath.Join(t.TempDir(), "system.db")})
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	defer db.Close()

	first, err := Apply(ctx, db, SystemMigrations())
	if err != nil {
		t.Fatalf("first Apply: %v", err)
	}
	if len(first) != 5 || first[0].Version != 1 || first[1].Version != 2 || first[2].Version != 3 || first[3].Version != 4 || first[4].Version != 5 {
		t.Fatalf("applied = %+v", first)
	}
	second, err := Apply(ctx, db, SystemMigrations())
	if err != nil {
		t.Fatalf("second Apply: %v", err)
	}
	if len(second) != 0 {
		t.Fatalf("second applied = %+v, want none", second)
	}

	for _, table := range []string{"_dk_users", "_dk_sessions", "_dk_api_keys", "_dk_audit", "_dk_changes", "_dk_files", "_dk_settings"} {
		var name string
		if err := db.QueryRowContext(ctx,
			`SELECT name FROM sqlite_master WHERE type = 'table' AND name = ?`, table,
		).Scan(&name); err != nil {
			t.Fatalf("missing table %s: %v", table, err)
		}
	}
}

func TestSystemObjectsDoNotCauseSchemaDrift(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db, err := sqlite.Open(ctx, sqlite.Options{Path: filepath.Join(t.TempDir(), "drift.db")})
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	defer db.Close()

	if _, err := Apply(ctx, db, SystemMigrations()); err != nil {
		t.Fatalf("Apply system: %v", err)
	}
	sch, err := schema.Parse(strings.NewReader(`
version: 1
project: drift
tables:
  posts:
    fields:
      title: { type: text, required: true }
`))
	if err != nil {
		t.Fatalf("schema.Parse: %v", err)
	}
	if _, err := ApplySchema(ctx, db, sch); err != nil {
		t.Fatalf("ApplySchema: %v", err)
	}
	report, err := CheckDrift(ctx, db, sch)
	if err != nil {
		t.Fatalf("CheckDrift: %v", err)
	}
	if report.Drifted {
		t.Fatalf("unexpected drift: %v", report.Reasons)
	}
}
