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

type schemaDB interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// EnsureSchemaTable creates _dk_schema if needed.
func EnsureSchemaTable(ctx context.Context, db schemaDB) error {
	if _, err := db.ExecContext(ctx, createSchemaTableSQL); err != nil {
		return fmt.Errorf("migrate: ensure %s table: %w", schemaTable, err)
	}
	return nil
}

// ReadSchemaState reads the single _dk_schema row.
func ReadSchemaState(ctx context.Context, db schemaDB) (SchemaState, error) {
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
func WriteSchemaState(ctx context.Context, db schemaDB, state SchemaState) error {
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

func loadObjects(ctx context.Context, db schemaDB) (map[string]string, error) {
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

// ApplySchema creates missing tables and indexes and adds safe columns to
// existing tables. Other definition changes are rejected without modifying
// the database, and _dk_schema is updated with the new hash.
func ApplySchema(ctx context.Context, db DB, sch *schema.Schema) (ApplyResult, error) {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return ApplyResult{}, fmt.Errorf("migrate: begin schema transaction: %w", err)
	}
	result, err := applySchema(ctx, tx, sch)
	if err != nil {
		_ = tx.Rollback()
		return result, err
	}
	if err := tx.Commit(); err != nil {
		return result, fmt.Errorf("migrate: commit schema transaction: %w", err)
	}
	return result, nil
}

func applySchema(ctx context.Context, db schemaDB, sch *schema.Schema) (ApplyResult, error) {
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
	additiveTables := make(map[string]*schema.Schema)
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
			if o.kind == "table" {
				prior, added, err := addMissingColumns(ctx, db, sch, o.name, stored)
				if err != nil {
					return result, err
				}
				if added {
					additiveTables[o.name] = prior
					continue
				}
			}
			if o.kind == "trigger" {
				if prior, ok := additiveTables[triggerTableName(sch, o.name)]; ok {
					priorObjects, err := buildObjects(prior)
					if err != nil {
						return result, err
					}
					matchedPrior := false
					for _, priorObject := range priorObjects {
						if priorObject.kind == "trigger" && priorObject.name == o.name &&
							normalizeSQL(stored) == normalizeSQL(priorObject.sql) {
							matchedPrior = true
							break
						}
					}
					if matchedPrior {
						if _, err := db.ExecContext(ctx, "DROP TRIGGER "+schema.QuoteIdent(o.name)); err != nil {
							return result, fmt.Errorf("migrate: replace trigger %q: %w", o.name, err)
						}
						if _, err := db.ExecContext(ctx, o.sql); err != nil {
							return result, fmt.Errorf("migrate: create trigger %q: %w", o.name, err)
						}
						continue
					}
				}
			}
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

func buildObjects(sch *schema.Schema) ([]dbObject, error) {
	stmts, err := schema.Build(sch)
	if err != nil {
		return nil, fmt.Errorf("migrate: build schema: %w", err)
	}
	return expectedObjects(sch, stmts)
}

func triggerTableName(sch *schema.Schema, trigger string) string {
	for _, table := range sch.Tables {
		for _, name := range schema.RealtimeTriggerNames(table) {
			if name == trigger {
				return table.Name
			}
		}
	}
	return ""
}

func addMissingColumns(ctx context.Context, db schemaDB, sch *schema.Schema, tableName, storedSQL string) (*schema.Schema, bool, error) {
	table, ok := sch.Table(tableName)
	if !ok {
		return nil, false, nil
	}
	rows, err := db.QueryContext(ctx, "PRAGMA table_info("+schema.QuoteIdent(tableName)+")")
	if err != nil {
		return nil, false, fmt.Errorf("migrate: inspect table %q: %w", tableName, err)
	}
	existingColumns := make(map[string]struct{})
	var order []string
	for rows.Next() {
		var cid, notNull, primaryKey int
		var name, columnType string
		var defaultValue any
		if err := rows.Scan(&cid, &name, &columnType, &notNull, &defaultValue, &primaryKey); err != nil {
			rows.Close()
			return nil, false, fmt.Errorf("migrate: inspect table %q: %w", tableName, err)
		}
		existingColumns[name] = struct{}{}
		order = append(order, name)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, false, fmt.Errorf("migrate: inspect table %q: %w", tableName, err)
	}
	rows.Close()
	if len(existingColumns) == 0 {
		return nil, false, nil
	}
	fields := make([]*schema.Field, 0, len(table.Fields))
	for _, field := range table.Fields {
		if _, ok := existingColumns[field.Name]; ok {
			fields = append(fields, field)
		}
	}
	known := map[string]struct{}{"id": {}, "created_at": {}, "updated_at": {}, "version": {}}
	for _, field := range table.Fields {
		known[field.Name] = struct{}{}
	}
	for _, column := range order {
		if _, ok := known[column]; !ok {
			return nil, false, nil
		}
	}
	if len(fields) == len(table.Fields) {
		return nil, false, nil
	}
	prior := projectSchema(sch, tableName, fields)
	priorStmts, err := schema.Build(prior)
	if err != nil {
		return nil, false, fmt.Errorf("migrate: validate previous definition for %q: %w", tableName, err)
	}
	priorTableSQL := ""
	for _, object := range priorStmts {
		if strings.HasPrefix(object, "CREATE TABLE "+schema.QuoteIdent(tableName)+" ") {
			priorTableSQL = object
			break
		}
	}
	if priorTableSQL == "" || normalizeSQL(storedSQL) != normalizeSQL(priorTableSQL) {
		return nil, false, nil
	}

	for _, field := range table.Fields {
		if _, ok := existingColumns[field.Name]; ok {
			continue
		}
		if field.Unique || field.Ref != nil {
			return nil, false, fmt.Errorf("migrate: cannot add field %q to %q: unique constraints and references are unsupported for additive columns", field.Name, tableName)
		}
		if field.Required && field.Default == nil {
			return nil, false, fmt.Errorf("migrate: cannot add required field %q to %q without a default", field.Name, tableName)
		}
		definition, err := schema.ColumnDefinition(field)
		if err != nil {
			return nil, false, fmt.Errorf("migrate: add field %q to %q: %w", field.Name, tableName, err)
		}
		if _, err := db.ExecContext(ctx, "ALTER TABLE "+schema.QuoteIdent(tableName)+" ADD COLUMN "+definition); err != nil {
			return nil, false, fmt.Errorf("migrate: add field %q to %q: %w", field.Name, tableName, err)
		}
	}
	return prior, true, nil
}

func projectSchema(sch *schema.Schema, tableName string, fields []*schema.Field) *schema.Schema {
	projected := &schema.Schema{Version: sch.Version, Project: sch.Project, Tables: make([]*schema.Table, 0, len(sch.Tables))}
	for _, table := range sch.Tables {
		if table.Name != tableName {
			projected.Tables = append(projected.Tables, table)
			continue
		}
		copy := *table
		copy.Fields = fields
		projected.Tables = append(projected.Tables, &copy)
	}
	return projected
}

// CheckDrift compares the database with the expected schema without modifying
// it. It never creates or drops objects.
func CheckDrift(ctx context.Context, db schemaDB, sch *schema.Schema) (DriftReport, error) {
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
	var out strings.Builder
	var quote byte
	pendingSpace := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if quote != 0 {
			out.WriteByte(c)
			if c == quote {
				if i+1 < len(s) && s[i+1] == quote {
					i++
					out.WriteByte(s[i])
				} else {
					quote = 0
				}
			}
			continue
		}
		if c == '\'' || c == '"' || c == '`' {
			if pendingSpace && out.Len() > 0 {
				out.WriteByte(' ')
			}
			pendingSpace = false
			quote = c
			out.WriteByte(c)
			continue
		}
		if c == ' ' || c == '\n' || c == '\t' || c == '\r' {
			pendingSpace = true
			continue
		}
		if pendingSpace && out.Len() > 0 && c != ',' && c != ')' {
			out.WriteByte(' ')
		}
		pendingSpace = false
		out.WriteByte(c)
	}
	return strings.TrimSpace(out.String())
}
