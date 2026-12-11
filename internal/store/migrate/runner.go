// Package migrate applies ordered, checksummed SQL migrations to a Doketfire
// database and records them in the _dk_migrations bookkeeping table.
package migrate

import (
	"cmp"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"slices"
	"strings"
	"time"
)

const (
	migrationsTable = "_dk_migrations"

	createTableSQL = `CREATE TABLE IF NOT EXISTS _dk_migrations (
	version    INTEGER PRIMARY KEY,
	name       TEXT NOT NULL,
	checksum   TEXT NOT NULL,
	applied_at INTEGER NOT NULL
) STRICT`
)

// DB is the subset of database/sql used by the migration runner. Both
// *sql.DB and *sql.Conn satisfy it.
type DB interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
	BeginTx(ctx context.Context, opts *sql.TxOptions) (*sql.Tx, error)
}

// Migration is a single versioned SQL migration. Version must be greater than
// zero and unique within a call to Apply.
//
// Down is the optional inverse SQL used by RollbackTo. It is not part of the
// recorded checksum (which pins SQL only), so migrations applied before Down
// existed stay valid; rolling back across a migration without Down fails.
type Migration struct {
	Version int64
	Name    string
	SQL     string
	Down    string
}

// Applied is a row of the _dk_migrations bookkeeping table. AppliedAt is a
// UTC timestamp in milliseconds.
type Applied struct {
	Version   int64
	Name      string
	Checksum  string
	AppliedAt int64
}

// EnsureTable creates the _dk_migrations bookkeeping table if it does not
// exist. It is safe to call multiple times.
func EnsureTable(ctx context.Context, db DB) error {
	if _, err := db.ExecContext(ctx, createTableSQL); err != nil {
		return fmt.Errorf("migrate: ensure %s table: %w", migrationsTable, err)
	}
	return nil
}

// AppliedMigrations returns the migrations recorded in _dk_migrations ordered
// by version ascending. It creates the bookkeeping table if needed.
func AppliedMigrations(ctx context.Context, db DB) ([]Applied, error) {
	if err := EnsureTable(ctx, db); err != nil {
		return nil, err
	}
	return appliedMigrations(ctx, db)
}

func appliedMigrations(ctx context.Context, db DB) ([]Applied, error) {
	rows, err := db.QueryContext(ctx,
		`SELECT version, name, checksum, applied_at FROM _dk_migrations ORDER BY version ASC`)
	if err != nil {
		return nil, fmt.Errorf("migrate: query applied migrations: %w", err)
	}
	defer rows.Close()

	applied := make([]Applied, 0)
	for rows.Next() {
		var a Applied
		if err := rows.Scan(&a.Version, &a.Name, &a.Checksum, &a.AppliedAt); err != nil {
			return nil, fmt.Errorf("migrate: scan applied migration: %w", err)
		}
		applied = append(applied, a)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("migrate: read applied migrations: %w", err)
	}
	return applied, nil
}

// Apply validates migrations, verifies the checksums of versions already
// applied and runs each pending migration in its own transaction, in ascending
// version order. It returns the migrations applied by this call. If a migration
// fails after earlier ones committed, the returned slice contains the ones that
// did commit.
func Apply(ctx context.Context, db DB, migrations []Migration) ([]Migration, error) {
	sorted, err := validate(migrations)
	if err != nil {
		return nil, err
	}

	if err := EnsureTable(ctx, db); err != nil {
		return nil, err
	}
	applied, err := appliedMigrations(ctx, db)
	if err != nil {
		return nil, err
	}

	appliedByVersion := make(map[int64]Applied, len(applied))
	for _, a := range applied {
		appliedByVersion[a.Version] = a
	}

	pending := make([]Migration, 0, len(sorted))
	for _, m := range sorted {
		sum := checksum(m.SQL)
		if a, ok := appliedByVersion[m.Version]; ok {
			if a.Checksum != sum {
				return nil, fmt.Errorf(
					"migrate: version %d (%q) was already applied with checksum %s, but its SQL now has checksum %s",
					m.Version, m.Name, a.Checksum, sum,
				)
			}
			continue
		}
		pending = append(pending, m)
	}

	done := make([]Migration, 0, len(pending))
	for _, m := range pending {
		if err := applyOne(ctx, db, m); err != nil {
			return done, err
		}
		done = append(done, m)
	}
	return done, nil
}

// RollbackTo rolls back every applied migration with a version greater than
// toVersion, newest first, each in its own transaction. It returns the
// migrations rolled back by this call, in rollback order. A version missing
// from migrations or without Down SQL aborts the rollback: versions already
// rolled back stay rolled back and the rest remain applied.
func RollbackTo(ctx context.Context, db DB, migrations []Migration, toVersion int64) ([]Migration, error) {
	if toVersion < 0 {
		return nil, fmt.Errorf("migrate: rollback target %d is invalid: must be >= 0", toVersion)
	}
	sorted, err := validate(migrations)
	if err != nil {
		return nil, err
	}

	if err := EnsureTable(ctx, db); err != nil {
		return nil, err
	}
	applied, err := appliedMigrations(ctx, db)
	if err != nil {
		return nil, err
	}

	byVersion := make(map[int64]Migration, len(sorted))
	for _, m := range sorted {
		byVersion[m.Version] = m
	}

	pending := make([]Applied, 0)
	for _, a := range applied {
		if a.Version > toVersion {
			pending = append(pending, a)
		}
	}
	slices.SortFunc(pending, func(a, b Applied) int {
		return cmp.Compare(b.Version, a.Version)
	})

	done := make([]Migration, 0, len(pending))
	for _, a := range pending {
		m, ok := byVersion[a.Version]
		if !ok {
			return done, fmt.Errorf("migrate: no definition for applied version %d (%q), cannot roll back", a.Version, a.Name)
		}
		if strings.TrimSpace(m.Down) == "" {
			return done, fmt.Errorf("migrate: version %d (%q) has no down migration", m.Version, m.Name)
		}
		if sum := checksum(m.SQL); a.Checksum != sum {
			return done, fmt.Errorf(
				"migrate: version %d (%q) was applied with checksum %s, but its SQL now has checksum %s",
				m.Version, m.Name, a.Checksum, sum,
			)
		}
		if err := rollbackOne(ctx, db, m); err != nil {
			return done, err
		}
		done = append(done, m)
	}
	return done, nil
}

func rollbackOne(ctx context.Context, db DB, m Migration) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("migrate: begin transaction for rollback of version %d (%q): %w", m.Version, m.Name, err)
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx, m.Down); err != nil {
		return fmt.Errorf("migrate: roll back version %d (%q): %w", m.Version, m.Name, err)
	}

	if _, err := tx.ExecContext(ctx,
		`DELETE FROM _dk_migrations WHERE version = ?`, m.Version,
	); err != nil {
		return fmt.Errorf("migrate: remove version %d from bookkeeping: %w", m.Version, err)
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("migrate: commit rollback of version %d (%q): %w", m.Version, m.Name, err)
	}
	return nil
}

func applyOne(ctx context.Context, db DB, m Migration) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("migrate: begin transaction for version %d (%q): %w", m.Version, m.Name, err)
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx, m.SQL); err != nil {
		return fmt.Errorf("migrate: apply version %d (%q): %w", m.Version, m.Name, err)
	}

	appliedAt := time.Now().UTC().UnixMilli()
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO _dk_migrations (version, name, checksum, applied_at) VALUES (?, ?, ?, ?)`,
		m.Version, m.Name, checksum(m.SQL), appliedAt,
	); err != nil {
		return fmt.Errorf("migrate: record version %d (%q): %w", m.Version, m.Name, err)
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("migrate: commit version %d (%q): %w", m.Version, m.Name, err)
	}
	return nil
}

func validate(migrations []Migration) ([]Migration, error) {
	sorted := slices.Clone(migrations)
	slices.SortFunc(sorted, func(a, b Migration) int {
		return cmp.Compare(a.Version, b.Version)
	})

	seen := make(map[int64]struct{}, len(sorted))
	for _, m := range sorted {
		if m.Version <= 0 {
			return nil, fmt.Errorf("migrate: invalid version %d: must be greater than zero", m.Version)
		}
		if _, ok := seen[m.Version]; ok {
			return nil, fmt.Errorf("migrate: duplicate migration version %d", m.Version)
		}
		seen[m.Version] = struct{}{}

		if strings.TrimSpace(m.Name) == "" {
			return nil, fmt.Errorf("migrate: migration version %d has an empty name", m.Version)
		}
		if strings.TrimSpace(m.SQL) == "" {
			return nil, fmt.Errorf("migrate: migration version %d has empty SQL", m.Version)
		}
	}
	return sorted, nil
}

// checksum returns the lowercase SHA-256 hex digest of sql after normalizing
// CRLF line endings to LF. No other normalization is applied.
func checksum(sql string) string {
	normalized := strings.ReplaceAll(sql, "\r\n", "\n")
	sum := sha256.Sum256([]byte(normalized))
	return hex.EncodeToString(sum[:])
}
