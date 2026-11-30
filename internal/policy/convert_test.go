package policy

import (
	"strings"
	"testing"
	"time"

	"cel.dev/cel-go/cel"

	"github.com/doketfire/doketfire/internal/authn"
	"github.com/doketfire/doketfire/internal/query"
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

func convertSource(t *testing.T, src string, p authn.Principal) (query.Expr, error) {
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
		want func(query.Expr) bool
	}{
		{"eq", `resource.title == 'x'`, isBinary(query.OpEq)},
		{"ne", `resource.title != 'x'`, isBinary(query.OpNe)},
		{"lt", `resource.score < 1`, isBinary(query.OpLt)},
		{"lte", `resource.score <= 1`, isBinary(query.OpLte)},
		{"gt", `resource.score > 1`, isBinary(query.OpGt)},
		{"gte", `resource.score >= 1`, isBinary(query.OpGte)},
		{"and", `resource.published && resource.score > 1`, isBinary(query.OpAnd)},
		{"or", `resource.published || resource.score > 1`, isBinary(query.OpOr)},
		{"not", `!resource.published`, isUnary(query.OpNot)},
		{"in", `resource.score in [1, 2, 3]`, isBinary(query.OpIn)},
		{"in empty", `resource.score in []`, isLiteral(false)},
		{"contains json", `'go' in resource.tags`, isBinary(query.OpContains)},
		{"contains string", `resource.title.contains('o')`, isBinary(query.OpLike)},
		{"startsWith", `resource.title.startsWith('Go')`, isBinary(query.OpStartsWith)},
		{"endsWith", `resource.title.endsWith('s')`, isBinary(query.OpEndsWith)},
		{"null eq", `resource.title == null`, isUnary(query.OpIsNull)},
		{"null ne", `resource.title != null`, isUnary(query.OpNot)},
		{"auth present", `request.auth != null`, isLiteral(true)},
		{"auth absent", `request.auth == null`, isLiteral(false)},
		{"auth role", `request.auth.role == 'admin'`, isLiteral(false)},
		{"auth id swapped", `request.auth.id == resource.author_id`, isBinary(query.OpEq)},
		{"auth order swapped", `request.auth.id < resource.author_id`, isBinary(query.OpGt)},
		{"scope in", `'admin' in request.auth.scopes`, isLiteral(true)},
		{"json field", `resource.meta.author == 'Ada'`, isBinary(query.OpEq)},
		{"json index", `resource.meta['author'] == 'Ada'`, isBinary(query.OpEq)},
		{"now", `resource.created_at <= now`, isBinary(query.OpLte)},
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
	if got, err := compareValues(query.OpLt, 1, 2); err != nil || !got {
		t.Fatalf("compareValues lt = %v, %v", got, err)
	}
	if got, err := compareValues(query.OpGte, "b", "a"); err != nil || !got {
		t.Fatalf("compareValues gte = %v, %v", got, err)
	}
	if _, err := compareValues(query.OpLt, "a", 1); err == nil {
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
	if flipComparison(query.OpLt) != query.OpGt || flipComparison(query.OpLte) != query.OpGte ||
		flipComparison(query.OpGt) != query.OpLt || flipComparison(query.OpGte) != query.OpLte ||
		flipComparison(query.OpEq) != query.OpEq {
		t.Fatal("flipComparison wrong")
	}
}

func isBinary(op query.Op) func(query.Expr) bool {
	return func(e query.Expr) bool {
		n, ok := e.(*query.Binary)
		return ok && n.Op == op
	}
}

func isUnary(op query.Op) func(query.Expr) bool {
	return func(e query.Expr) bool {
		n, ok := e.(*query.Unary)
		return ok && n.Op == op
	}
}

func isLiteral(want any) func(query.Expr) bool {
	return func(e query.Expr) bool {
		n, ok := e.(*query.Literal)
		if !ok {
			return false
		}
		return n.Value == want
	}
}
