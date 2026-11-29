// Package store is the SQL port used by Doketfire. It exposes a small DB
// interface, a WithTx helper and row scanning utilities so repositories and
// services never depend on a concrete driver.
package store

import (
	"context"
	"database/sql"
	"fmt"
)

// DB is the subset of *sql.DB / *sql.Tx used by the application. Declaring it
// here (in the consumer) keeps the store package driver-agnostic.
type DB interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
	BeginTx(ctx context.Context, opts *sql.TxOptions) (*sql.Tx, error)
	PingContext(ctx context.Context) error
	Close() error
}

// WithTx runs fn inside a transaction. The DSN is expected to use
// _txlock=immediate so BEGIN IMMEDIATE avoids upgrade deadlocks.
func WithTx(ctx context.Context, db DB, fn func(*sql.Tx) error) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin: %w", err)
	}
	if err := fn(tx); err != nil {
		_ = tx.Rollback()
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit: %w", err)
	}
	return nil
}

// ScanRows reads all rows into a slice of maps. []byte values (TEXT/BLOB) are
// converted to strings so callers do not handle driver-specific types.
func ScanRows(rows *sql.Rows) ([]map[string]any, error) {
	defer rows.Close()

	cols, err := rows.Columns()
	if err != nil {
		return nil, err
	}

	out := make([]map[string]any, 0, 16)
	for rows.Next() {
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return nil, err
		}

		rec := make(map[string]any, len(cols))
		for i, c := range cols {
			switch v := vals[i].(type) {
			case []byte:
				rec[c] = string(v)
			default:
				rec[c] = v
			}
		}
		out = append(out, rec)
	}
	return out, rows.Err()
}
