package migrate

import (
	"context"
	"strings"
	"testing"

	"github.com/doketfire/doketfire/internal/schema"
)

func blogSchema(t *testing.T) *schema.Schema {
	t.Helper()
	s, err := schema.LoadFile("../../schema/testdata/valid/blog.yaml")
	if err != nil {
		t.Fatalf("LoadFile: %v", err)
	}
	return s
}

func tinySchema(names ...string) *schema.Schema {
	tables := make([]*schema.Table, 0, len(names))
	for _, name := range names {
		tables = append(tables, &schema.Table{
			Name:   name,
			Fields: []*schema.Field{{Name: "value", Type: schema.TypeText}},
		})
	}
	return &schema.Schema{Version: 1, Project: "tiny", Tables: tables}
}

func TestApplySchemaCreatesEverythingAndIsIdempotent(t *testing.T) {
	t.Parallel()
	db := openDB(t)
	ctx := context.Background()
	sch := blogSchema(t)

	result, err := ApplySchema(ctx, db, sch)
	if err != nil {
		t.Fatalf("ApplySchema: %v", err)
	}
	wantCreated := 10 // 3 tables + 4 indexes + 3 realtime triggers in the blog fixture
	if len(result.Created) != wantCreated {
		t.Fatalf("created %d objects, want %d: %v", len(result.Created), wantCreated, result.Created)
	}
	if !result.Updated {
		t.Fatal("Updated = false on first apply")
	}

	state, err := ReadSchemaState(ctx, db)
	if err != nil {
		t.Fatalf("ReadSchemaState: %v", err)
	}
	if !state.Exists {
		t.Fatal("schema state missing")
	}
	wantHash, _ := schema.Hash(sch)
	if state.Hash != wantHash {
		t.Fatalf("hash = %s, want %s", state.Hash, wantHash)
	}

	second, err := ApplySchema(ctx, db, sch)
	if err != nil {
		t.Fatalf("second ApplySchema: %v", err)
	}
	if len(second.Created) != 0 {
		t.Fatalf("second apply created %v, want none", second.Created)
	}

	report, err := CheckDrift(ctx, db, sch)
	if err != nil {
		t.Fatalf("CheckDrift: %v", err)
	}
	if report.Drifted {
		t.Fatalf("unexpected drift: %v", report.Reasons)
	}
}

func TestApplySchemaRejectsChangedObject(t *testing.T) {
	t.Parallel()
	db := openDB(t)
	ctx := context.Background()
	sch := blogSchema(t)

	if _, err := ApplySchema(ctx, db, sch); err != nil {
		t.Fatalf("ApplySchema: %v", err)
	}

	// Manual ALTER TABLE changes the stored definition.
	if _, err := db.ExecContext(ctx, `ALTER TABLE posts ADD COLUMN extra TEXT`); err != nil {
		t.Fatalf("ALTER: %v", err)
	}

	_, err := ApplySchema(ctx, db, sch)
	if err == nil {
		t.Fatal("ApplySchema accepted a changed object")
	}
	if !strings.Contains(err.Error(), "different definition") {
		t.Fatalf("error = %v, want definition mismatch", err)
	}
}

func TestCheckDriftDetectsMissingAndChangedObjects(t *testing.T) {
	t.Parallel()
	db := openDB(t)
	ctx := context.Background()
	sch := blogSchema(t)

	if _, err := ApplySchema(ctx, db, sch); err != nil {
		t.Fatalf("ApplySchema: %v", err)
	}
	if _, err := db.ExecContext(ctx, `DROP TABLE comments`); err != nil {
		t.Fatalf("DROP: %v", err)
	}

	report, err := CheckDrift(ctx, db, sch)
	if err != nil {
		t.Fatalf("CheckDrift: %v", err)
	}
	if !report.Drifted {
		t.Fatal("drift not detected after DROP TABLE")
	}
	found := false
	for _, r := range report.Reasons {
		if strings.Contains(r, "comments") {
			found = true
		}
	}
	if !found {
		t.Fatalf("reasons = %v, want a mention of comments", report.Reasons)
	}
}

func TestCheckDriftDetectsHashMismatch(t *testing.T) {
	t.Parallel()
	db := openDB(t)
	ctx := context.Background()
	sch := blogSchema(t)

	if _, err := ApplySchema(ctx, db, sch); err != nil {
		t.Fatalf("ApplySchema: %v", err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE _dk_schema SET hash = 'deadbeef' WHERE id = 1`); err != nil {
		t.Fatalf("UPDATE: %v", err)
	}

	report, err := CheckDrift(ctx, db, sch)
	if err != nil {
		t.Fatalf("CheckDrift: %v", err)
	}
	if !report.Drifted {
		t.Fatal("drift not detected after hash tampering")
	}
	found := false
	for _, r := range report.Reasons {
		if strings.Contains(r, "hash mismatch") {
			found = true
		}
	}
	if !found {
		t.Fatalf("reasons = %v, want hash mismatch", report.Reasons)
	}
}

func TestApplySchemaIsAdditive(t *testing.T) {
	t.Parallel()
	db := openDB(t)
	ctx := context.Background()

	first := tinySchema("alpha")
	if _, err := ApplySchema(ctx, db, first); err != nil {
		t.Fatalf("first ApplySchema: %v", err)
	}

	second := tinySchema("alpha", "beta")
	result, err := ApplySchema(ctx, db, second)
	if err != nil {
		t.Fatalf("second ApplySchema: %v", err)
	}
	if len(result.Created) != 1 || result.Created[0] != "beta" {
		t.Fatalf("created = %v, want [beta]", result.Created)
	}

	var count int
	if err := db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name IN ('alpha','beta')`,
	).Scan(&count); err != nil {
		t.Fatalf("count: %v", err)
	}
	if count != 2 {
		t.Fatalf("table count = %d, want 2", count)
	}
}

func TestApplySchemaRollsBackUnsupportedColumnExpansion(t *testing.T) {
	t.Parallel()
	db := openDB(t)
	ctx := context.Background()
	first := tinySchema("alpha")
	if _, err := ApplySchema(ctx, db, first); err != nil {
		t.Fatalf("first ApplySchema: %v", err)
	}
	next := tinySchema("alpha")
	next.Tables[0].Fields = append(next.Tables[0].Fields,
		&schema.Field{Name: "new_value", Type: schema.TypeText},
		&schema.Field{Name: "unique_value", Type: schema.TypeText, Unique: true},
	)
	if _, err := ApplySchema(ctx, db, next); err == nil {
		t.Fatal("ApplySchema accepted an unsupported unique additive column")
	}
	rows, err := db.QueryContext(ctx, `PRAGMA table_info("alpha")`)
	if err != nil {
		t.Fatalf("inspect alpha: %v", err)
	}
	defer rows.Close()
	var columns []string
	for rows.Next() {
		var cid, notNull, primaryKey int
		var name, columnType string
		var defaultValue any
		if err := rows.Scan(&cid, &name, &columnType, &notNull, &defaultValue, &primaryKey); err != nil {
			t.Fatal(err)
		}
		columns = append(columns, name)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if len(columns) != 5 || columns[len(columns)-1] != "value" {
		t.Fatalf("failed expansion left columns behind: %v", columns)
	}
}

func TestSchemaHelpersRejectNil(t *testing.T) {
	t.Parallel()
	db := openDB(t)
	ctx := context.Background()

	if _, err := ApplySchema(ctx, db, nil); err == nil {
		t.Fatal("ApplySchema(nil) succeeded")
	}
	if _, err := CheckDrift(ctx, db, nil); err == nil {
		t.Fatal("CheckDrift(nil) succeeded")
	}
}
