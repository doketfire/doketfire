package store

import (
	"context"
	"database/sql"
	"errors"
	"testing"

	"github.com/doketfire/doketfire/internal/store/sqlite"
)

func TestWithTxCommitAndRollback(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	db, err := sqlite.Open(ctx, sqlite.Options{Path: t.TempDir() + "/tx.db"})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	if _, err := db.ExecContext(ctx, `CREATE TABLE t (id INTEGER PRIMARY KEY, v TEXT) STRICT`); err != nil {
		t.Fatalf("CREATE: %v", err)
	}

	if err := WithTx(ctx, db, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO t (id, v) VALUES (1, 'a')`)
		return err
	}); err != nil {
		t.Fatalf("WithTx commit: %v", err)
	}
	var n int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM t`).Scan(&n); err != nil {
		t.Fatalf("count: %v", err)
	}
	if n != 1 {
		t.Fatalf("count after commit = %d, want 1", n)
	}

	sentinel := errors.New("boom")
	err = WithTx(ctx, db, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO t (id, v) VALUES (2, 'b')`)
		if err != nil {
			return err
		}
		return sentinel
	})
	if !errors.Is(err, sentinel) {
		t.Fatalf("WithTx error = %v, want %v", err, sentinel)
	}
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM t`).Scan(&n); err != nil {
		t.Fatalf("count: %v", err)
	}
	if n != 1 {
		t.Fatalf("count after rollback = %d, want 1", n)
	}
}

func TestScanRows(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	db, err := sqlite.Open(ctx, sqlite.Options{Path: t.TempDir() + "/scan.db"})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	if _, err := db.ExecContext(ctx, `CREATE TABLE t (id INTEGER PRIMARY KEY, name TEXT, blob BLOB) STRICT`); err != nil {
		t.Fatalf("CREATE: %v", err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO t (id, name, blob) VALUES (1, 'a', X'0102')`); err != nil {
		t.Fatalf("INSERT: %v", err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO t (id, name, blob) VALUES (2, NULL, NULL)`); err != nil {
		t.Fatalf("INSERT: %v", err)
	}

	rows, err := db.QueryContext(ctx, `SELECT id, name, blob FROM t ORDER BY id`)
	if err != nil {
		t.Fatalf("Query: %v", err)
	}
	got, err := ScanRows(rows)
	if err != nil {
		t.Fatalf("ScanRows: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("len = %d, want 2", len(got))
	}
	if got[0]["id"] != int64(1) {
		t.Fatalf("id[0] = %v (%T), want int64(1)", got[0]["id"], got[0]["id"])
	}
	if got[0]["name"] != "a" {
		t.Fatalf("name[0] = %v, want a", got[0]["name"])
	}
	if got[0]["blob"] != "\x01\x02" {
		t.Fatalf("blob[0] = %q, want %q", got[0]["blob"], "\x01\x02")
	}
	if got[1]["name"] != nil {
		t.Fatalf("name[1] = %v, want nil", got[1]["name"])
	}
	if got[1]["blob"] != nil {
		t.Fatalf("blob[1] = %v, want nil", got[1]["blob"])
	}
}

func TestScanRowsClosed(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	db, err := sqlite.Open(ctx, sqlite.Options{Path: t.TempDir() + "/closed.db"})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	if _, err := db.ExecContext(ctx, `CREATE TABLE t (id INTEGER PRIMARY KEY) STRICT`); err != nil {
		t.Fatalf("CREATE: %v", err)
	}

	rows, err := db.QueryContext(ctx, `SELECT id FROM t`)
	if err != nil {
		t.Fatalf("Query: %v", err)
	}
	if _, err := ScanRows(rows); err != nil {
		t.Fatalf("ScanRows: %v", err)
	}
	if rows.Next() {
		t.Fatal("ScanRows did not close rows")
	}
}
