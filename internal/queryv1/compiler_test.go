package queryv1

import (
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/doketfire/doketfire/internal/schema"
)

const testSchemaYAML = `
version: 1
project: test
tables:
  items:
    fields:
      title:
        type: text
        required: true
      score:
        type: integer
        required: true
      active:
        type: boolean
        default: false
      meta:
        type: json
      data:
        type: blob
      created:
        type: timestamp
        required: true
      note:
        type: text
`

func testTable(t *testing.T) *schema.Table {
	t.Helper()
	s, err := schema.Parse(strings.NewReader(testSchemaYAML))
	if err != nil {
		t.Fatalf("schema.Parse: %v", err)
	}
	table, ok := s.Table("items")
	if !ok {
		t.Fatal("items table missing")
	}
	return table
}

func mustFilter(t *testing.T, input string) Expr {
	t.Helper()
	e, err := ParseFilter(input)
	if err != nil {
		t.Fatalf("ParseFilter(%q): %v", input, err)
	}
	return e
}

func TestCompileListGolden(t *testing.T) {
	t.Parallel()
	table := testTable(t)

	tests := []struct {
		name string
		opts ListOptions
		sql  string
		args []any
	}{
		{
			name: "filter and default sort",
			opts: ListOptions{Filter: mustFilter(t, `active = true && title ~ "go"`), Limit: 2},
			sql: `SELECT "id", "created_at", "updated_at", "version", "title", "score", "active", "meta", "data", "created", "note"` +
				` FROM "items" WHERE (("active" = ?) AND ("title" LIKE ? ESCAPE '\'))` +
				` ORDER BY "created_at" DESC, "id" ASC LIMIT ?`,
			args: []any{int64(1), "%go%", 3},
		},
		{
			name: "projection and descending sort",
			opts: ListOptions{Filter: mustFilter(t, ""), Sort: []Sort{{Field: "score", Desc: true}}, Projection: []string{"title"}, Limit: 10},
			sql:  `SELECT "id", "title" FROM "items" ORDER BY "score" DESC, "id" ASC LIMIT ?`,
			args: []any{11},
		},
		{
			name: "in list",
			opts: ListOptions{Filter: mustFilter(t, `score in [1, 2]`), Limit: 5},
			sql: `SELECT "id", "created_at", "updated_at", "version", "title", "score", "active", "meta", "data", "created", "note"` +
				` FROM "items" WHERE ("score" IN (?, ?)) ORDER BY "created_at" DESC, "id" ASC LIMIT ?`,
			args: []any{int64(1), int64(2), 6},
		},
		{
			name: "contains",
			opts: ListOptions{Filter: mustFilter(t, `meta contains "go"`), Limit: 5},
			sql: `SELECT "id", "created_at", "updated_at", "version", "title", "score", "active", "meta", "data", "created", "note"` +
				` FROM "items" WHERE (EXISTS (SELECT 1 FROM json_each("meta") WHERE value = ?))` +
				` ORDER BY "created_at" DESC, "id" ASC LIMIT ?`,
			args: []any{"go", 6},
		},
		{
			name: "is null",
			opts: ListOptions{Filter: mustFilter(t, `meta is_null`), Limit: 5},
			sql: `SELECT "id", "created_at", "updated_at", "version", "title", "score", "active", "meta", "data", "created", "note"` +
				` FROM "items" WHERE ("meta" IS NULL) ORDER BY "created_at" DESC, "id" ASC LIMIT ?`,
			args: []any{6},
		},
		{
			name: "starts with",
			opts: ListOptions{Filter: mustFilter(t, `title starts_with "Go"`), Limit: 5},
			sql: `SELECT "id", "created_at", "updated_at", "version", "title", "score", "active", "meta", "data", "created", "note"` +
				` FROM "items" WHERE ("title" LIKE ? ESCAPE '\') ORDER BY "created_at" DESC, "id" ASC LIMIT ?`,
			args: []any{"Go%", 6},
		},
		{
			name: "not",
			opts: ListOptions{Filter: mustFilter(t, `not active = true`), Limit: 5},
			sql: `SELECT "id", "created_at", "updated_at", "version", "title", "score", "active", "meta", "data", "created", "note"` +
				` FROM "items" WHERE (NOT ("active" = ?)) ORDER BY "created_at" DESC, "id" ASC LIMIT ?`,
			args: []any{int64(1), 6},
		},
		{
			name: "json path",
			opts: ListOptions{Filter: mustFilter(t, `meta.author = "Ada"`), Limit: 5},
			sql: `SELECT "id", "created_at", "updated_at", "version", "title", "score", "active", "meta", "data", "created", "note"` +
				` FROM "items" WHERE (json_extract("meta", '$.author') = ?) ORDER BY "created_at" DESC, "id" ASC LIMIT ?`,
			args: []any{"Ada", 6},
		},
	}

	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			plan, err := CompileList(table, tt.opts)
			if err != nil {
				t.Fatalf("CompileList: %v", err)
			}
			if plan.SQL != tt.sql {
				t.Fatalf("SQL:\n got: %s\nwant: %s", plan.SQL, tt.sql)
			}
			if !reflect.DeepEqual(plan.Args, tt.args) {
				t.Fatalf("args = %#v, want %#v", plan.Args, tt.args)
			}
		})
	}
}

func TestCompileListCursor(t *testing.T) {
	t.Parallel()
	table := testTable(t)

	plan, err := CompileList(table, ListOptions{
		Filter: mustFilter(t, `active = true`),
		Sort:   []Sort{{Field: "score"}},
		Limit:  2,
		Cursor: &Cursor{
			SortField: "score",
			Values:    []any{int64(10), "id2"},
		},
	})
	if err != nil {
		t.Fatalf("CompileList: %v", err)
	}
	wantSQL := `SELECT "id", "created_at", "updated_at", "version", "title", "score", "active", "meta", "data", "created", "note"` +
		` FROM "items" WHERE (("active" = ?)) AND (("score" > ? OR ("score" = ? AND "id" > ?)))` +
		` ORDER BY "score" ASC, "id" ASC LIMIT ?`
	if plan.SQL != wantSQL {
		t.Fatalf("SQL:\n got: %s\nwant: %s", plan.SQL, wantSQL)
	}
	wantArgs := []any{int64(1), int64(10), int64(10), "id2", 3}
	if !reflect.DeepEqual(plan.Args, wantArgs) {
		t.Fatalf("args = %#v, want %#v", plan.Args, wantArgs)
	}

	desc, err := CompileList(table, ListOptions{
		Sort:   []Sort{{Field: "score", Desc: true}},
		Limit:  2,
		Cursor: &Cursor{SortField: "score", Desc: true, Values: []any{int64(10), "id2"}},
	})
	if err != nil {
		t.Fatalf("CompileList desc: %v", err)
	}
	wantDesc := `SELECT "id", "created_at", "updated_at", "version", "title", "score", "active", "meta", "data", "created", "note"` +
		` FROM "items" WHERE ("score" < ? OR ("score" = ? AND "id" > ?))` +
		` ORDER BY "score" DESC, "id" ASC LIMIT ?`
	if desc.SQL != wantDesc {
		t.Fatalf("desc SQL:\n got: %s\nwant: %s", desc.SQL, wantDesc)
	}

	byID, err := CompileList(table, ListOptions{
		Sort:   []Sort{{Field: "id"}},
		Limit:  2,
		Cursor: &Cursor{SortField: "id", Values: []any{"id2"}},
	})
	if err != nil {
		t.Fatalf("CompileList id: %v", err)
	}
	if !strings.Contains(byID.SQL, `WHERE ("id" > ?) ORDER BY "id" ASC LIMIT ?`) {
		t.Fatalf("id cursor SQL = %s", byID.SQL)
	}
}

func TestCompileListTimestampLiteral(t *testing.T) {
	t.Parallel()
	table := testTable(t)
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

	plan, err := CompileList(table, ListOptions{
		Filter: mustFilter(t, `created >= "`+at.Format(time.RFC3339)+`"`),
		Limit:  1,
	})
	if err != nil {
		t.Fatalf("CompileList: %v", err)
	}
	want := at.UnixMilli()
	if got := plan.Args[0]; got != want {
		t.Fatalf("timestamp arg = %#v, want %d", got, want)
	}
}

func TestCompileListRejectsUnsafeInput(t *testing.T) {
	t.Parallel()
	table := testTable(t)

	tests := []struct {
		name string
		opts ListOptions
		want string
	}{
		{"zero limit", ListOptions{Limit: 0}, "limit must be positive"},
		{"unknown field", ListOptions{Filter: mustFilter(t, `nope = 1`), Limit: 1}, "unknown field"},
		{"unknown sort", ListOptions{Sort: []Sort{{Field: "nope"}}, Limit: 1}, "unknown field"},
		{"json sort", ListOptions{Sort: []Sort{{Field: "meta"}}, Limit: 1}, "cannot sort"},
		{"blob sort", ListOptions{Sort: []Sort{{Field: "data"}}, Limit: 1}, "cannot sort"},
		{"optional sort", ListOptions{Sort: []Sort{{Field: "note"}}, Limit: 1}, "must be required"},
		{"projection path", ListOptions{Projection: []string{"meta.author"}, Limit: 1}, "top-level"},
		{"projection unknown", ListOptions{Projection: []string{"nope"}, Limit: 1}, "unknown field"},
		{"contains non-json", ListOptions{Filter: mustFilter(t, `title contains "x"`), Limit: 1}, "requires a json"},
		{"in non-list", ListOptions{Filter: &Binary{Op: OpIn, Left: &Field{Path: "score"}, Right: &Literal{Value: 1}}, Limit: 1}, "requires a list"},
		{"cursor sort mismatch", ListOptions{Sort: []Sort{{Field: "score"}}, Limit: 1, Cursor: &Cursor{SortField: "title", Values: []any{"x", "id"}}}, "sort does not match"},
	}

	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			_, err := CompileList(table, tt.opts)
			if err == nil {
				t.Fatalf("CompileList succeeded, want error")
			}
			if !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("error = %v, want %q", err, tt.want)
			}
		})
	}

	if _, err := CompileList(nil, ListOptions{Limit: 1}); err == nil {
		t.Fatal("CompileList(nil) succeeded")
	}
}

func TestCompileListDoesNotInlineLiterals(t *testing.T) {
	t.Parallel()
	table := testTable(t)
	payload := `x' OR 1=1 --`
	plan, err := CompileList(table, ListOptions{
		Filter: mustFilter(t, `title = "`+payload+`"`),
		Limit:  1,
	})
	if err != nil {
		t.Fatalf("CompileList: %v", err)
	}
	if strings.Contains(plan.SQL, payload) {
		t.Fatalf("payload leaked into SQL: %s", plan.SQL)
	}
	if len(plan.Args) != 2 || plan.Args[0] != payload {
		t.Fatalf("args = %#v, want payload as parameter", plan.Args)
	}
}

func TestCompileListBooleanPredicates(t *testing.T) {
	t.Parallel()
	table := testTable(t)

	combined, err := CompileList(table, ListOptions{
		Filter: &Binary{Op: OpAnd, Left: &Literal{Value: true}, Right: mustFilter(t, `active = true`)},
		Limit:  1,
	})
	if err != nil {
		t.Fatalf("CompileList: %v", err)
	}
	if !strings.Contains(combined.SQL, `WHERE (1 AND ("active" = ?))`) {
		t.Fatalf("SQL = %s", combined.SQL)
	}
	if !reflect.DeepEqual(combined.Args, []any{int64(1), 2}) {
		t.Fatalf("args = %#v", combined.Args)
	}

	never, err := CompileList(table, ListOptions{Filter: &Literal{Value: false}, Limit: 1})
	if err != nil {
		t.Fatalf("CompileList false: %v", err)
	}
	if !strings.Contains(never.SQL, "WHERE 1 = 0") {
		t.Fatalf("false SQL = %s", never.SQL)
	}
	if !reflect.DeepEqual(never.Args, []any{2}) {
		t.Fatalf("false args = %#v", never.Args)
	}
}

func TestCompileGet(t *testing.T) {
	t.Parallel()
	table := testTable(t)

	plan, err := CompileGet(table, []string{"title"}, "id1")
	if err != nil {
		t.Fatalf("CompileGet: %v", err)
	}
	want := `SELECT "id", "title" FROM "items" WHERE "id" = ? LIMIT 1`
	if plan.SQL != want {
		t.Fatalf("SQL = %s, want %s", plan.SQL, want)
	}
	if !reflect.DeepEqual(plan.Args, []any{"id1"}) {
		t.Fatalf("args = %#v", plan.Args)
	}
}
