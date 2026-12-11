package query

import (
	"strings"
	"testing"

	"github.com/doketfire/doketfire/internal/schema"
)

func evalRecord() map[string]any {
	return map[string]any{
		"id":         "01JREC00000000000000000001",
		"title":      "Hello Go",
		"published":  true,
		"score":      int64(10),
		"ratio":      1.5,
		"status":     "draft",
		"tags":       []any{"go", "web"},
		"meta":       map[string]any{"city": "Lima", "visits": float64(3)},
		"created_at": int64(1700000000000), // 2023-11-14T22:13:20Z
	}
}

func TestEvalFilter(t *testing.T) {
	t.Parallel()
	record := evalRecord()
	cases := []struct {
		filter string
		want   bool
	}{
		{`published = true`, true},
		{`published = false`, false},
		{`published != false`, true},
		{`score >= 10`, true},
		{`score > 10`, false},
		{`score < 11`, true},
		{`ratio < 2`, true},
		{`ratio = 1.5`, true},
		{`title ~ "go"`, true},
		{`title ~ "GO"`, true},
		{`title ~ "rust"`, false},
		{`title starts_with "hello"`, true},
		{`status in ["draft", "live"]`, true},
		{`status in ["live"]`, false},
		{`score in [1, 10, 3]`, true},
		{`tags contains "go"`, true},
		{`tags contains "rust"`, false},
		{`meta.city = "Lima"`, true},
		{`meta.city = "Bogota"`, false},
		{`meta.visits >= 3`, true},
		{`deleted_at is_null`, true},
		{`title is_null`, false},
		{`published = true && score >= 10`, true},
		{`published = false || title ~ "go"`, true},
		{`published = false && title ~ "go"`, false},
		{`not published = true`, false},
		{`!(score > 100)`, true},
		{`created_at > "2023-11-14T00:00:00Z"`, true},
		{`created_at < "2023-11-14T00:00:00Z"`, false},
		// UNKNOWN semantics: missing fields never match, even under NOT.
		{`missing = 1`, false},
		{`!(missing = 1)`, false},
		{`missing != 1`, false},
		{`missing = 1 || title ~ "go"`, true},
		{`missing = 1 && title ~ "go"`, false},
		// Incomparable types fail closed instead of coercing.
		{`title = 10`, false},
		{`score = "10"`, false},
	}
	for _, tt := range cases {
		expr, err := ParseFilter(tt.filter)
		if err != nil {
			t.Fatalf("ParseFilter(%q): %v", tt.filter, err)
		}
		if got := EvalFilter(expr, record); got != tt.want {
			t.Errorf("EvalFilter(%q) = %v, want %v", tt.filter, got, tt.want)
		}
	}
}

// TestEvalFilterEndsWithAST covers OpEndsWith, which the SQL compiler
// supports but the filter lexer does not tokenize yet (pre-existing gap):
// programmatic trees (e.g. from policy compilation) can still contain it.
func TestEvalFilterEndsWithAST(t *testing.T) {
	t.Parallel()
	expr := &Binary{Op: OpEndsWith, Left: &Field{Path: "title"}, Right: &Literal{Value: "GO"}}
	if !EvalFilter(expr, evalRecord()) {
		t.Fatal("ends_with GO must match \"Hello Go\" (case-insensitive)")
	}
	expr.Right = &Literal{Value: "rust"}
	if EvalFilter(expr, evalRecord()) {
		t.Fatal("ends_with rust must not match \"Hello Go\"")
	}
}

func TestEvalFilterNilAndEmpty(t *testing.T) {
	t.Parallel()
	if !EvalFilter(nil, evalRecord()) {
		t.Fatal("nil filter must match everything")
	}
	expr, err := ParseFilter("")
	if err != nil {
		t.Fatalf("ParseFilter empty: %v", err)
	}
	if !EvalFilter(expr, evalRecord()) {
		t.Fatal("empty filter must match everything")
	}
}

func TestValidateExprFields(t *testing.T) {
	t.Parallel()
	sch, err := schema.Parse(strings.NewReader(`
version: 1
project: evaltest
tables:
  notes:
    fields:
      title: { type: text }
      meta: { type: json }
`))
	if err != nil {
		t.Fatalf("schema.Parse: %v", err)
	}
	table, ok := sch.Table("notes")
	if !ok {
		t.Fatal("notes table missing")
	}

	valid := []string{
		`title ~ "x"`,
		`meta.city = "Lima"`,
		`id != "x" && created_at >= 1`,
	}
	for _, filter := range valid {
		expr, err := ParseFilter(filter)
		if err != nil {
			t.Fatalf("ParseFilter(%q): %v", filter, err)
		}
		if err := ValidateExprFields(table, expr); err != nil {
			t.Errorf("ValidateExprFields(%q) = %v, want nil", filter, err)
		}
	}

	invalid := []string{
		`bogus = 1`,
		`title.sub = "x"`,
		`bogus.deep = 1`,
	}
	for _, filter := range invalid {
		expr, err := ParseFilter(filter)
		if err != nil {
			t.Fatalf("ParseFilter(%q): %v", filter, err)
		}
		if err := ValidateExprFields(table, expr); err == nil {
			t.Errorf("ValidateExprFields(%q) = nil, want error", filter)
		}
	}
}
