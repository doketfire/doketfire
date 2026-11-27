package migrate

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"testing"

	"github.com/doketfire/doketfire/internal/store/sqlite"
)

func openDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := sqlite.Open(context.Background(), sqlite.Options{Path: t.TempDir() + "/migrate.db"})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func TestEnsureTable(t *testing.T) {
	t.Parallel()
	db := openDB(t)
	ctx := context.Background()

	if err := EnsureTable(ctx, db); err != nil {
		t.Fatalf("EnsureTable: %v", err)
	}
	if err := EnsureTable(ctx, db); err != nil {
		t.Fatalf("EnsureTable second: %v", err)
	}

	var n int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM _dk_migrations`).Scan(&n); err != nil {
		t.Fatalf("count: %v", err)
	}
	if n != 0 {
		t.Fatalf("count = %d, want 0", n)
	}
}

func TestApplyBasic(t *testing.T) {
	t.Parallel()
	db := openDB(t)
	ctx := context.Background()

	migrations := []Migration{
		{Version: 1, Name: "create posts", SQL: `CREATE TABLE posts (id INTEGER PRIMARY KEY, title TEXT)`},
		{Version: 2, Name: "create comments", SQL: `CREATE TABLE comments (id INTEGER PRIMARY KEY, post_id INTEGER)`},
	}

	applied, err := Apply(ctx, db, migrations)
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if len(applied) != 2 {
		t.Fatalf("applied = %d, want 2", len(applied))
	}

	for _, table := range []string{"posts", "comments"} {
		var n int
		q := fmt.Sprintf(`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='%s'`, table)
		if err := db.QueryRowContext(ctx, q).Scan(&n); err != nil {
			t.Fatalf("query: %v", err)
		}
		if n != 1 {
			t.Fatalf("table %s missing", table)
		}
	}

	got, err := AppliedMigrations(ctx, db)
	if err != nil {
		t.Fatalf("AppliedMigrations: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("applied rows = %d, want 2", len(got))
	}
	if got[0].Version != 1 || got[1].Version != 2 {
		t.Fatalf("versions = %d,%d", got[0].Version, got[1].Version)
	}
	for _, a := range got {
		if len(a.Checksum) != 64 {
			t.Fatalf("checksum len = %d", len(a.Checksum))
		}
		if a.AppliedAt == 0 {
			t.Fatal("applied_at zero")
		}
	}
}

func TestApplyIdempotent(t *testing.T) {
	t.Parallel()
	db := openDB(t)
	ctx := context.Background()

	migrations := []Migration{
		{Version: 1, Name: "create posts", SQL: `CREATE TABLE posts (id INTEGER PRIMARY KEY)`},
	}
	if _, err := Apply(ctx, db, migrations); err != nil {
		t.Fatalf("first Apply: %v", err)
	}

	applied, err := Apply(ctx, db, migrations)
	if err != nil {
		t.Fatalf("second Apply: %v", err)
	}
	if len(applied) != 0 {
		t.Fatalf("second apply returned %d, want 0", len(applied))
	}

	got, _ := AppliedMigrations(ctx, db)
	if len(got) != 1 {
		t.Fatalf("applied rows = %d, want 1", len(got))
	}
}

func TestApplyChecksumMismatch(t *testing.T) {
	t.Parallel()
	db := openDB(t)
	ctx := context.Background()

	orig := []Migration{{Version: 1, Name: "create posts", SQL: `CREATE TABLE posts (id INTEGER PRIMARY KEY)`}}
	if _, err := Apply(ctx, db, orig); err != nil {
		t.Fatalf("Apply: %v", err)
	}

	changed := []Migration{{Version: 1, Name: "create posts", SQL: `CREATE TABLE posts (id INTEGER PRIMARY KEY, title TEXT)`}}
	_, err := Apply(ctx, db, changed)
	if err == nil {
		t.Fatal("expected checksum mismatch error")
	}
	if !strings.Contains(err.Error(), "checksum") {
		t.Fatalf("error = %v, want checksum mention", err)
	}
}

func TestApplyFailureRollback(t *testing.T) {
	t.Parallel()
	db := openDB(t)
	ctx := context.Background()

	migrations := []Migration{
		{Version: 1, Name: "bad", SQL: `CREATE TABLE posts (id INTEGER PRIMARY KEY); INSERT INTO nope (x) VALUES (1);`},
	}
	_, err := Apply(ctx, db, migrations)
	if err == nil {
		t.Fatal("expected error")
	}

	var n int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='posts'`).Scan(&n); err != nil {
		t.Fatalf("query: %v", err)
	}
	if n != 0 {
		t.Fatalf("posts table exists after failed migration")
	}

	got, _ := AppliedMigrations(ctx, db)
	if len(got) != 0 {
		t.Fatalf("applied rows = %d, want 0", len(got))
	}
}

func TestApplyValidation(t *testing.T) {
	t.Parallel()
	db := openDB(t)
	ctx := context.Background()

	cases := []struct {
		name string
		m    []Migration
	}{
		{"zero version", []Migration{{Version: 0, Name: "x", SQL: "SELECT 1"}}},
		{"negative version", []Migration{{Version: -1, Name: "x", SQL: "SELECT 1"}}},
		{"duplicate", []Migration{
			{Version: 1, Name: "a", SQL: "SELECT 1"},
			{Version: 1, Name: "b", SQL: "SELECT 2"},
		}},
		{"empty name", []Migration{{Version: 1, Name: "   ", SQL: "SELECT 1"}}},
		{"empty sql", []Migration{{Version: 1, Name: "x", SQL: "   "}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, err := Apply(ctx, db, tc.m)
			if err == nil {
				t.Fatal("expected validation error")
			}
		})
	}
}

func TestApplyDoesNotMutateInput(t *testing.T) {
	t.Parallel()
	db := openDB(t)
	ctx := context.Background()

	migrations := []Migration{
		{Version: 2, Name: "second", SQL: `CREATE TABLE second (id INTEGER PRIMARY KEY)`},
		{Version: 1, Name: "first", SQL: `CREATE TABLE first (id INTEGER PRIMARY KEY)`},
	}
	origOrder := []int64{migrations[0].Version, migrations[1].Version}

	if _, err := Apply(ctx, db, migrations); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if migrations[0].Version != origOrder[0] || migrations[1].Version != origOrder[1] {
		t.Fatal("Apply mutated input slice")
	}
}

func TestAppliedMigrationsOrder(t *testing.T) {
	t.Parallel()
	db := openDB(t)
	ctx := context.Background()

	migrations := []Migration{
		{Version: 3, Name: "third", SQL: `CREATE TABLE third (id INTEGER PRIMARY KEY)`},
		{Version: 1, Name: "first", SQL: `CREATE TABLE first (id INTEGER PRIMARY KEY)`},
		{Version: 2, Name: "second", SQL: `CREATE TABLE second (id INTEGER PRIMARY KEY)`},
	}
	if _, err := Apply(ctx, db, migrations); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	got, err := AppliedMigrations(ctx, db)
	if err != nil {
		t.Fatalf("AppliedMigrations: %v", err)
	}
	for i, want := range []int64{1, 2, 3} {
		if got[i].Version != want {
			t.Fatalf("got[%d].Version = %d, want %d", i, got[i].Version, want)
		}
	}
}

func TestChecksumNormalization(t *testing.T) {
	t.Parallel()
	a := checksum("CREATE TABLE t (id INTEGER);\r\n")
	b := checksum("CREATE TABLE t (id INTEGER);\n")
	if a != b {
		t.Fatalf("CRLF vs LF checksums differ: %s vs %s", a, b)
	}
	c := checksum("CREATE TABLE t (id INTEGER);")
	if c == a {
		t.Fatal("trailing newline should change checksum")
	}
}
