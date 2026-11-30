package migrate

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"github.com/doketfire/doketfire/internal/schema"
)

const schemaTable = "_dk_schema"

const createSchemaTableSQL = `CREATE TABLE IF NOT EXISTS _dk_schema (
	id         INTEGER PRIMARY KEY CHECK (id = 1),
	version    INTEGER NOT NULL,
	hash       TEXT NOT NULL,
	applied_at INTEGER NOT NULL
) STRICT`

// SchemaState is the single row stored in _dk_schema.
type SchemaState struct {
	Version   int
	Hash      string
	AppliedAt int64
	Exists    bool
}

// ApplyResult describes what ApplySchema did.
type ApplyResult struct {
	Created []string
	Updated bool
}

// DriftReport describes differences between the database and the expected schema.
type DriftReport struct {
	Drifted bool
	Reasons []string
}

type dbObject struct {
	kind string
	name string
	sql  string
}

// EnsureSchemaTable creates _dk_schema if needed.
func EnsureSchemaTable(ctx context.Context, db DB) error {
	if _, err := db.ExecContext(ctx, createSchemaTableSQL); err != nil {
		return fmt.Errorf("migrate: ensure %s table: %w", schemaTable, err)
	}
	return nil
}

// ReadSchemaState reads the single _dk_schema row.
func ReadSchemaState(ctx context.Context, db DB) (SchemaState, error) {
	if err := EnsureSchemaTable(ctx, db); err != nil {
		return SchemaState{}, err
	}
	var s SchemaState
	err := db.QueryRowContext(ctx,
		`SELECT version, hash, applied_at FROM _dk_schema WHERE id = 1`,
	).Scan(&s.Version, &s.Hash, &s.AppliedAt)
	if err == sql.ErrNoRows {
		return s, nil
	}
	if err != nil {
		return SchemaState{}, fmt.Errorf("migrate: read %s: %w", schemaTable, err)
	}
	s.Exists = true
	return s, nil
}

// WriteSchemaState upserts the single _dk_schema row.
func WriteSchemaState(ctx context.Context, db DB, state SchemaState) error {
	if err := EnsureSchemaTable(ctx, db); err != nil {
		return err
	}
	_, err := db.ExecContext(ctx,
		`INSERT INTO _dk_schema (id, version, hash, applied_at) VALUES (1, ?, ?, ?)
		 ON CONFLICT(id) DO UPDATE SET version = excluded.version, hash = excluded.hash, applied_at = excluded.applied_at`,
		state.Version, state.Hash, state.AppliedAt,
	)
	if err != nil {
		return fmt.Errorf("migrate: write %s: %w", schemaTable, err)
	}
	return nil
}

// expectedObjects pairs each IR-derived object with its generated statement.
// schema.Build emits, for every table, the CREATE TABLE followed by its
// indexes and, for realtime tables, its outbox triggers in order.
func expectedObjects(sch *schema.Schema, stmts []string) ([]dbObject, error) {
	var out []dbObject
	i := 0
	for _, t := range sch.Tables {
		out = append(out, dbObject{kind: "table", name: t.Name, sql: stmts[i]})
		i++
		for _, idx := range t.Indexes {
			out = append(out, dbObject{kind: "index", name: idx.Name, sql: stmts[i]})
			i++
		}
		for _, name := range schema.RealtimeTriggerNames(t) {
			out = append(out, dbObject{kind: "trigger", name: name, sql: stmts[i]})
			i++
		}
	}
	if i != len(stmts) {
		return nil, fmt.Errorf("migrate: %d objects but %d statements", i, len(stmts))
	}
	return out, nil
}

func loadObjects(ctx context.Context, db DB) (map[string]string, error) {
	rows, err := db.QueryContext(ctx,
		`SELECT name, sql FROM sqlite_master WHERE type IN ('table','index','trigger') AND name NOT LIKE 'sqlite_%'`)
	if err != nil {
		return nil, fmt.Errorf("migrate: read sqlite_master: %w", err)
	}
	defer rows.Close()

	out := make(map[string]string)
	for rows.Next() {
		var name string
		var sqlText *string
		if err := rows.Scan(&name, &sqlText); err != nil {
			return nil, fmt.Errorf("migrate: scan sqlite_master: %w", err)
		}
		if sqlText != nil {
			out[name] = *sqlText
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("migrate: read sqlite_master: %w", err)
	}
	return out, nil
}

// ApplySchema applies the schema additively: missing tables and indexes are
// created, existing objects whose SQL differs are rejected (no destructive
// changes), and _dk_schema is updated with the new hash.
func ApplySchema(ctx context.Context, db DB, sch *schema.Schema) (ApplyResult, error) {
	if sch == nil {
		return ApplyResult{}, fmt.Errorf("migrate: nil schema")
	}
	stmts, err := schema.Build(sch)
	if err != nil {
		return ApplyResult{}, fmt.Errorf("migrate: build schema: %w", err)
	}
	objs, err := expectedObjects(sch, stmts)
	if err != nil {
		return ApplyResult{}, err
	}
	expectedHash, err := schema.Hash(sch)
	if err != nil {
		return ApplyResult{}, fmt.Errorf("migrate: hash schema: %w", err)
	}

	if err := EnsureSchemaTable(ctx, db); err != nil {
		return ApplyResult{}, err
	}
	existing, err := loadObjects(ctx, db)
	if err != nil {
		return ApplyResult{}, err
	}

	result := ApplyResult{Created: []string{}}
	for _, o := range objs {
		stored, ok := existing[o.name]
		if !ok {
			if _, err := db.ExecContext(ctx, o.sql); err != nil {
				return result, fmt.Errorf("migrate: create %s %q: %w", o.kind, o.name, err)
			}
			result.Created = append(result.Created, o.name)
			continue
		}
		if normalizeSQL(stored) != normalizeSQL(o.sql) {
			return result, fmt.Errorf("migrate: %s %q exists with a different definition (drift or destructive change)", o.kind, o.name)
		}
	}

	state := SchemaState{
		Version:   sch.Version,
		Hash:      expectedHash,
		AppliedAt: time.Now().UTC().UnixMilli(),
	}
	if err := WriteSchemaState(ctx, db, state); err != nil {
		return result, err
	}
	result.Updated = true
	return result, nil
}

// CheckDrift compares the database with the expected schema without modifying
// it. It never creates or drops objects.
func CheckDrift(ctx context.Context, db DB, sch *schema.Schema) (DriftReport, error) {
	report := DriftReport{}
	if sch == nil {
		return report, fmt.Errorf("migrate: nil schema")
	}
	stmts, err := schema.Build(sch)
	if err != nil {
		return report, fmt.Errorf("migrate: build schema: %w", err)
	}
	objs, err := expectedObjects(sch, stmts)
	if err != nil {
		return report, err
	}
	expectedHash, err := schema.Hash(sch)
	if err != nil {
		return report, fmt.Errorf("migrate: hash schema: %w", err)
	}

	if err := EnsureSchemaTable(ctx, db); err != nil {
		return report, err
	}
	state, err := ReadSchemaState(ctx, db)
	if err != nil {
		return report, err
	}
	if !state.Exists {
		report.Reasons = append(report.Reasons, "no schema state recorded")
	} else if state.Hash != expectedHash {
		report.Reasons = append(report.Reasons,
			fmt.Sprintf("schema hash mismatch: recorded %s, expected %s", state.Hash, expectedHash))
	}

	existing, err := loadObjects(ctx, db)
	if err != nil {
		return report, err
	}
	expectedNames := make(map[string]struct{}, len(objs))
	for _, o := range objs {
		expectedNames[o.name] = struct{}{}
		stored, ok := existing[o.name]
		if !ok {
			report.Reasons = append(report.Reasons, fmt.Sprintf("missing %s %q", o.kind, o.name))
			continue
		}
		if normalizeSQL(stored) != normalizeSQL(o.sql) {
			report.Reasons = append(report.Reasons, fmt.Sprintf("changed %s %q", o.kind, o.name))
		}
	}
	for name := range existing {
		if _, ok := expectedNames[name]; !ok && !isSystemObject(name) {
			report.Reasons = append(report.Reasons, fmt.Sprintf("extra object %q", name))
		}
	}

	report.Drifted = len(report.Reasons) > 0
	return report, nil
}

// isSystemObject reports whether name belongs to Doketfire's own tables and
// indexes, which are managed by versioned migrations instead of the IR.
func isSystemObject(name string) bool {
	return strings.HasPrefix(name, "_dk_")
}

func normalizeSQL(s string) string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.TrimSpace(s)
	for strings.HasSuffix(s, ";") {
		s = strings.TrimSpace(strings.TrimSuffix(s, ";"))
	}
	return s
}
