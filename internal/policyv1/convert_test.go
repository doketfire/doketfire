package policyv1

import (
	"strings"
	"testing"
	"time"

	"cel.dev/cel-go/cel"

	"github.com/doketfire/doketfire/internal/authn"
	"github.com/doketfire/doketfire/internal/queryv1"
	"github.com/doketfire/doketfire/internal/schema"
)

const convertYAML = `
version: 1
project: convert
tables:
  posts:
    fields:
      title: { type: text }
      author_id: { type: uuid }
      published: { type: boolean }
      score: { type: integer }
      tags: { type: json }
      meta: { type: json }
    permissions:
      list: "true"
`

func convertSource(t *testing.T, src string, p authn.Principal) (queryv1.Expr, error) {
	t.Helper()
	s, err := schema.Parse(strings.NewReader(convertYAML))
	if err != nil {
		t.Fatalf("schema.Parse: %v", err)
	}
	e, err := New(s)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ast, issues := e.env.Compile(src)
	if issues != nil && issues.Err() != nil {
		return nil, issues.Err()
	}
	checked, err := cel.AstToCheckedExpr(ast)
	if err != nil {
		return nil, err
	}
	posts := table(t, s, "posts")
	return convert(checked.GetExpr(), posts, p, time.Now().UTC(), false)
}

func TestCELConversionSupportedSubset(t *testing.T) {
	t.Parallel()
	user := authn.Principal{ID: "01USER", Email: "u@example.test", Role: "user", Scopes: []string{"admin", "user"}}

	cases := []struct {
		name string
		src  string
		want func(queryv1.Expr) bool
	}{
		{"eq", `resource.title == 'x'`, isBinary(queryv1.OpEq)},
		{"ne", `resource.title != 'x'`, isBinary(queryv1.OpNe)},
		{"lt", `resource.score < 1`, isBinary(queryv1.OpLt)},
		{"lte", `resource.score <= 1`, isBinary(queryv1.OpLte)},
		{"gt", `resource.score > 1`, isBinary(queryv1.OpGt)},
		{"gte", `resource.score >= 1`, isBinary(queryv1.OpGte)},
		{"and", `resource.published && resource.score > 1`, isBinary(queryv1.OpAnd)},
		{"or", `resource.published || resource.score > 1`, isBinary(queryv1.OpOr)},
		{"not", `!resource.published`, isUnary(queryv1.OpNot)},
		{"in", `resource.score in [1, 2, 3]`, isBinary(queryv1.OpIn)},
		{"in empty", `resource.score in []`, isLiteral(false)},
		{"contains json", `'go' in resource.tags`, isBinary(queryv1.OpContains)},
		{"contains string", `resource.title.contains('o')`, isBinary(queryv1.OpLike)},
		{"startsWith", `resource.title.startsWith('Go')`, isBinary(queryv1.OpStartsWith)},
		{"endsWith", `resource.title.endsWith('s')`, isBinary(queryv1.OpEndsWith)},
		{"null eq", `resource.title == null`, isUnary(queryv1.OpIsNull)},
		{"null ne", `resource.title != null`, isUnary(queryv1.OpNot)},
		{"auth present", `request.auth != null`, isLiteral(true)},
		{"auth absent", `request.auth == null`, isLiteral(false)},
		{"auth role", `request.auth.role == 'admin'`, isLiteral(false)},
		{"auth id swapped", `request.auth.id == resource.author_id`, isBinary(queryv1.OpEq)},
		{"auth order swapped", `request.auth.id < resource.author_id`, isBinary(queryv1.OpGt)},
		{"scope in", `'admin' in request.auth.scopes`, isLiteral(true)},
		{"json field", `resource.meta.author == 'Ada'`, isBinary(queryv1.OpEq)},
		{"json index", `resource.meta['author'] == 'Ada'`, isBinary(queryv1.OpEq)},
		{"now", `resource.created_at <= now`, isBinary(queryv1.OpLte)},
		{"literal fold", `1 == 1 || resource.published`, isLiteral(true)},
	}

	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			got, err := convertSource(t, tt.src, user)
			if err != nil {
				t.Fatalf("convert %q: %v", tt.src, err)
			}
			if !tt.want(got) {
				t.Fatalf("convert %q = %#v (%s)", tt.src, got, got)
			}
		})
	}
}

func TestCELConversionRejectsUnsupported(t *testing.T) {
	t.Parallel()
	cases := []string{
		`size(resource.title) > 1`,
		`resource.title.matches('x.*')`,
		`resource.title + 'x' == 'y'`,
		`resource.title == resource.author_id`,
		`resource.title in resource.title`,
		`request.method == 'GET'`,
		`input.title == 'x'`,
	}
	for _, src := range cases {
		if _, err := convertSource(t, src, authn.Principal{ID: "01USER", Role: "user"}); err == nil {
			t.Fatalf("convert accepted unsupported %q", src)
		}
	}
}

func TestCompareHelpers(t *testing.T) {
	t.Parallel()
	if !valuesEqual(1, int64(1)) || valuesEqual(1, 2) || valuesEqual(nil, 1) || !valuesEqual(nil, nil) {
		t.Fatal("valuesEqual numeric/null behavior wrong")
	}
	if !valuesEqual("a", "a") || valuesEqual("a", "b") {
		t.Fatal("valuesEqual string wrong")
	}
	if !valuesEqual([]any{1, "x"}, []any{int64(1), "x"}) {
		t.Fatal("valuesEqual slice wrong")
	}
	if got, err := compareValues(queryv1.OpLt, 1, 2); err != nil || !got {
		t.Fatalf("compareValues lt = %v, %v", got, err)
	}
	if got, err := compareValues(queryv1.OpGte, "b", "a"); err != nil || !got {
		t.Fatalf("compareValues gte = %v, %v", got, err)
	}
	if _, err := compareValues(queryv1.OpLt, "a", 1); err == nil {
		t.Fatal("compareValues allowed incomparable types")
	}
	if cmp, ok := orderValues(time.Unix(0, 0), time.Unix(1, 0)); !ok || cmp != -1 {
		t.Fatalf("orderValues time = %d, %v", cmp, ok)
	}
	if got, supported := membershipValue("a", []any{"a", "b"}); !got || !supported {
		t.Fatalf("membershipValue slice = %v %v", got, supported)
	}
	if got, supported := membershipValue("ell", "hello"); !got || !supported {
		t.Fatalf("membershipValue string = %v %v", got, supported)
	}
	if got, supported := membershipValue("k", map[string]any{"k": 1}); !got || !supported {
		t.Fatalf("membershipValue map = %v %v", got, supported)
	}
	if _, supported := membershipValue("a", 1); supported {
		t.Fatal("membershipValue supported scalar right")
	}
	if flipComparison(queryv1.OpLt) != queryv1.OpGt || flipComparison(queryv1.OpLte) != queryv1.OpGte ||
		flipComparison(queryv1.OpGt) != queryv1.OpLt || flipComparison(queryv1.OpGte) != queryv1.OpLte ||
		flipComparison(queryv1.OpEq) != queryv1.OpEq {
		t.Fatal("flipComparison wrong")
	}
}

func isBinary(op queryv1.Op) func(queryv1.Expr) bool {
	return func(e queryv1.Expr) bool {
		n, ok := e.(*queryv1.Binary)
		return ok && n.Op == op
	}
}

func isUnary(op queryv1.Op) func(queryv1.Expr) bool {
	return func(e queryv1.Expr) bool {
		n, ok := e.(*queryv1.Unary)
		return ok && n.Op == op
	}
}

func isLiteral(want any) func(queryv1.Expr) bool {
	return func(e queryv1.Expr) bool {
		n, ok := e.(*queryv1.Literal)
		if !ok {
			return false
		}
		return n.Value == want
	}
}
