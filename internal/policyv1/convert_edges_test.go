package policyv1

import (
	"math"
	"reflect"
	"strings"
	"testing"
	"time"

	exprpb "google.golang.org/genproto/googleapis/api/expr/v1alpha1"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/doketfire/doketfire/internal/authn"
	"github.com/doketfire/doketfire/internal/queryv1"
	"github.com/doketfire/doketfire/internal/schema"
)

func edgeConverter(t *testing.T, p authn.Principal, probe bool) *converter {
	t.Helper()
	s, err := schema.Parse(strings.NewReader(convertYAML))
	if err != nil {
		t.Fatalf("schema.Parse: %v", err)
	}
	return &converter{
		table: table(t, s, "posts"),
		auth:  authValue(p),
		now:   time.Date(2026, time.November, 30, 12, 0, 0, 0, time.UTC),
		probe: probe,
	}
}

func edgeConstValue(value *exprpb.Constant) *exprpb.Expr {
	return &exprpb.Expr{ExprKind: &exprpb.Expr_ConstExpr{ConstExpr: value}}
}

func edgeBool(v bool) *exprpb.Expr {
	return edgeConstValue(&exprpb.Constant{ConstantKind: &exprpb.Constant_BoolValue{BoolValue: v}})
}

func edgeInt(v int64) *exprpb.Expr {
	return edgeConstValue(&exprpb.Constant{ConstantKind: &exprpb.Constant_Int64Value{Int64Value: v}})
}

func edgeString(v string) *exprpb.Expr {
	return edgeConstValue(&exprpb.Constant{ConstantKind: &exprpb.Constant_StringValue{StringValue: v}})
}

func edgeNull() *exprpb.Expr {
	return edgeConstValue(&exprpb.Constant{ConstantKind: &exprpb.Constant_NullValue{NullValue: structpb.NullValue_NULL_VALUE}})
}

func edgeList(elements ...*exprpb.Expr) *exprpb.Expr {
	return &exprpb.Expr{ExprKind: &exprpb.Expr_ListExpr{ListExpr: &exprpb.Expr_CreateList{Elements: elements}}}
}

func edgeIdent(name string) *exprpb.Expr {
	return &exprpb.Expr{ExprKind: &exprpb.Expr_IdentExpr{IdentExpr: &exprpb.Expr_Ident{Name: name}}}
}

func edgeSelect(root string, path ...string) *exprpb.Expr {
	out := edgeIdent(root)
	for _, part := range path {
		out = &exprpb.Expr{ExprKind: &exprpb.Expr_SelectExpr{SelectExpr: &exprpb.Expr_Select{
			Operand: out,
			Field:   part,
		}}}
	}
	return out
}

func edgeCall(name string, args ...*exprpb.Expr) *exprpb.Expr {
	return &exprpb.Expr{ExprKind: &exprpb.Expr_CallExpr{CallExpr: &exprpb.Expr_Call{
		Function: name,
		Args:     args,
	}}}
}

func edgeMethod(target *exprpb.Expr, name string, args ...*exprpb.Expr) *exprpb.Expr {
	return &exprpb.Expr{ExprKind: &exprpb.Expr_CallExpr{CallExpr: &exprpb.Expr_Call{
		Target:   target,
		Function: name,
		Args:     args,
	}}}
}

func edgeLit(value any) *queryv1.Literal {
	return &queryv1.Literal{Value: value}
}

func isFieldExpr(e queryv1.Expr) bool {
	_, ok := e.(*queryv1.Field)
	return ok
}

func isLiteralTime(want time.Time) func(queryv1.Expr) bool {
	return func(e queryv1.Expr) bool {
		literal, ok := e.(*queryv1.Literal)
		if !ok {
			return false
		}
		value, ok := literal.Value.(time.Time)
		return ok && value.Equal(want)
	}
}

func TestConverterConstantsAndIdentifiers(t *testing.T) {
	t.Parallel()
	c := edgeConverter(t, authn.Principal{ID: "01USER"}, false)

	constantCases := []struct {
		name     string
		constant *exprpb.Constant
		want     any
		wantErr  bool
	}{
		{name: "bool", constant: &exprpb.Constant{ConstantKind: &exprpb.Constant_BoolValue{BoolValue: true}}, want: true},
		{name: "int", constant: &exprpb.Constant{ConstantKind: &exprpb.Constant_Int64Value{Int64Value: 42}}, want: int64(42)},
		{name: "uint", constant: &exprpb.Constant{ConstantKind: &exprpb.Constant_Uint64Value{Uint64Value: 7}}, want: int64(7)},
		{name: "uint overflow", constant: &exprpb.Constant{ConstantKind: &exprpb.Constant_Uint64Value{Uint64Value: math.MaxUint64}}, want: float64(math.MaxUint64)},
		{name: "double", constant: &exprpb.Constant{ConstantKind: &exprpb.Constant_DoubleValue{DoubleValue: 1.5}}, want: 1.5},
		{name: "string", constant: &exprpb.Constant{ConstantKind: &exprpb.Constant_StringValue{StringValue: "x"}}, want: "x"},
		{name: "null", constant: &exprpb.Constant{ConstantKind: &exprpb.Constant_NullValue{NullValue: structpb.NullValue_NULL_VALUE}}, want: nil},
		{name: "bytes", constant: &exprpb.Constant{ConstantKind: &exprpb.Constant_BytesValue{BytesValue: []byte("x")}}, wantErr: true},
		{name: "missing kind", constant: &exprpb.Constant{}, wantErr: true},
	}
	for _, tt := range constantCases {
		t.Run(tt.name, func(t *testing.T) {
			got, err := c.constant(tt.constant)
			if tt.wantErr {
				if err == nil {
					t.Fatal("expected error")
				}
				return
			}
			if err != nil {
				t.Fatalf("constant: %v", err)
			}
			literal, ok := got.(*queryv1.Literal)
			if !ok || !reflect.DeepEqual(literal.Value, tt.want) {
				t.Fatalf("constant = %#v, want %#v", got, tt.want)
			}
		})
	}

	got, err := c.ident("now")
	if err != nil {
		t.Fatalf("ident now: %v", err)
	}
	if !isLiteralTime(c.now.UTC())(got) {
		t.Fatalf("ident now = %#v", got)
	}
	for _, name := range []string{"request", "resource", "input", "unknown"} {
		if _, err := c.ident(name); err == nil {
			t.Fatalf("ident %q accepted", name)
		}
	}
	if _, err := c.expr(nil); err == nil {
		t.Fatal("nil expression accepted")
	}
	if _, err := convert(edgeList(edgeInt(1)), c.table, authn.Principal{}, c.now, false); err == nil {
		t.Fatal("bare list accepted as predicate")
	}
}

func TestConverterExpressionKindErrors(t *testing.T) {
	t.Parallel()
	c := edgeConverter(t, authn.Principal{ID: "01USER"}, false)

	cases := []struct {
		name string
		expr *exprpb.Expr
	}{
		{name: "empty expression", expr: &exprpb.Expr{}},
		{name: "map literal", expr: &exprpb.Expr{ExprKind: &exprpb.Expr_StructExpr{StructExpr: &exprpb.Expr_CreateStruct{}}}},
		{name: "comprehension", expr: &exprpb.Expr{ExprKind: &exprpb.Expr_ComprehensionExpr{ComprehensionExpr: &exprpb.Expr_Comprehension{}}}},
		{name: "list with invalid element", expr: edgeList(edgeInt(1), edgeSelect("request"))},
		{name: "bare selection", expr: edgeSelect("resource")},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := c.expr(tt.expr); err == nil {
				t.Fatal("expected error")
			}
		})
	}
}

func TestConverterPathAndAuthLookup(t *testing.T) {
	t.Parallel()
	p := authn.Principal{
		ID:     "01USER",
		KeyID:  "key-1",
		Role:   "admin",
		Claims: map[string]any{"tenant": "acme"},
	}
	c := edgeConverter(t, p, false)

	valueCases := []struct {
		name string
		root string
		path []string
		want any
	}{
		{name: "resource field", root: "resource", path: []string{"title"}, want: &queryv1.Field{Path: "title"}},
		{name: "resource json", root: "resource", path: []string{"meta", "author"}, want: &queryv1.Field{Path: "meta.author"}},
		{name: "auth object", root: "request", path: []string{"auth"}, want: edgeLit(authValue(p))},
		{name: "auth role", root: "request", path: []string{"auth", "role"}, want: edgeLit("admin")},
		{name: "auth key id", root: "request", path: []string{"auth", "key_id"}, want: edgeLit("key-1")},
		{name: "auth claim", root: "request", path: []string{"auth", "claims", "tenant"}, want: edgeLit("acme")},
	}
	for _, tt := range valueCases {
		t.Run(tt.name, func(t *testing.T) {
			got, err := c.pathExpr(tt.root, tt.path)
			if err != nil {
				t.Fatalf("pathExpr: %v", err)
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("pathExpr = %#v, want %#v", got, tt.want)
			}
		})
	}

	errorCases := []struct {
		name string
		root string
		path []string
	}{
		{name: "resource bare", root: "resource"},
		{name: "request bare", root: "request"},
		{name: "request method", root: "request", path: []string{"method"}},
		{name: "input", root: "input", path: []string{"title"}},
		{name: "unknown variable", root: "context", path: []string{"x"}},
		{name: "missing auth field", root: "request", path: []string{"auth", "missing"}},
		{name: "auth field is not object", root: "request", path: []string{"auth", "role", "missing"}},
	}
	for _, tt := range errorCases {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := c.pathExpr(tt.root, tt.path); err == nil {
				t.Fatal("expected error")
			}
		})
	}

	anon := edgeConverter(t, authn.Principal{}, false)
	if _, err := anon.pathExpr("request", []string{"auth", "role"}); err == nil {
		t.Fatal("anonymous request.auth should fail")
	}

	probe := edgeConverter(t, authn.Principal{}, true)
	probeCases := []struct {
		name string
		path []string
		want any
	}{
		{name: "auth", path: []string{"auth"}, want: nil},
		{name: "role", path: []string{"auth", "role"}, want: "probe"},
		{name: "scopes", path: []string{"auth", "scopes"}, want: []any{"probe"}},
		{name: "claims", path: []string{"auth", "claims"}, want: map[string]any{}},
		{name: "claim value", path: []string{"auth", "claims", "tenant"}, want: "probe"},
	}
	for _, tt := range probeCases {
		t.Run("probe "+tt.name, func(t *testing.T) {
			got, err := probe.pathExpr("request", tt.path)
			if err != nil {
				t.Fatalf("pathExpr: %v", err)
			}
			literal, ok := got.(*queryv1.Literal)
			if !ok || !reflect.DeepEqual(literal.Value, tt.want) {
				t.Fatalf("probe value = %#v, want %#v", got, tt.want)
			}
		})
	}
	if got := probeValue([]string{"auth", "role"}); got != "probe" {
		t.Fatalf("probeValue = %#v", got)
	}
}

func TestConverterCallArityAndUnsupported(t *testing.T) {
	t.Parallel()
	c := edgeConverter(t, authn.Principal{ID: "01USER"}, false)

	calls := []struct {
		name string
		call *exprpb.Expr_Call
	}{
		{name: "and", call: &exprpb.Expr_Call{Function: "_&&_", Args: []*exprpb.Expr{edgeBool(true)}}},
		{name: "or", call: &exprpb.Expr_Call{Function: "_||_", Args: []*exprpb.Expr{edgeBool(true)}}},
		{name: "not", call: &exprpb.Expr_Call{Function: "!_", Args: []*exprpb.Expr{edgeBool(true), edgeBool(false)}}},
		{name: "comparison", call: &exprpb.Expr_Call{Function: "_==_", Args: []*exprpb.Expr{edgeInt(1)}}},
		{name: "membership", call: &exprpb.Expr_Call{Function: "@in", Args: []*exprpb.Expr{edgeInt(1)}}},
		{name: "index", call: &exprpb.Expr_Call{Function: "_[_]", Args: []*exprpb.Expr{edgeString("x")}}},
		{name: "startsWith", call: &exprpb.Expr_Call{Function: "startsWith", Args: []*exprpb.Expr{edgeString("x")}}},
		{name: "contains", call: &exprpb.Expr_Call{Function: "contains", Args: []*exprpb.Expr{edgeString("x")}}},
		{name: "timestamp", call: &exprpb.Expr_Call{Function: "timestamp"}},
		{name: "unknown", call: &exprpb.Expr_Call{Function: "size", Args: []*exprpb.Expr{edgeString("x")}}},
	}
	for _, tt := range calls {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := c.call(tt.call); err == nil {
				t.Fatal("expected error")
			}
		})
	}
	if _, err := c.comparison("_??_", []*exprpb.Expr{edgeInt(1), edgeInt(1)}); err == nil {
		t.Fatal("unsupported comparison accepted")
	}
}

func TestConverterLogicalFolding(t *testing.T) {
	t.Parallel()
	c := edgeConverter(t, authn.Principal{ID: "01USER"}, false)
	field := edgeSelect("resource", "published")

	cases := []struct {
		name string
		expr *exprpb.Expr
		want func(queryv1.Expr) bool
	}{
		{name: "false and field", expr: edgeCall("_&&_", edgeBool(false), field), want: isLiteral(false)},
		{name: "true and field", expr: edgeCall("_&&_", edgeBool(true), field), want: isFieldExpr},
		{name: "field and false", expr: edgeCall("_&&_", field, edgeBool(false)), want: isLiteral(false)},
		{name: "field and true", expr: edgeCall("_&&_", field, edgeBool(true)), want: isFieldExpr},
		{name: "true or field", expr: edgeCall("_||_", edgeBool(true), field), want: isLiteral(true)},
		{name: "false or field", expr: edgeCall("_||_", edgeBool(false), field), want: isFieldExpr},
		{name: "field or true", expr: edgeCall("_||_", field, edgeBool(true)), want: isLiteral(true)},
		{name: "field or false", expr: edgeCall("_||_", field, edgeBool(false)), want: isFieldExpr},
		{name: "not true", expr: edgeCall("!_", edgeBool(true)), want: isLiteral(false)},
		{name: "not false", expr: edgeCall("!_", edgeBool(false)), want: isLiteral(true)},
		{name: "not field", expr: edgeCall("!_", field), want: isUnary(queryv1.OpNot)},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			got, err := c.expr(tt.expr)
			if err != nil {
				t.Fatalf("expr: %v", err)
			}
			if !tt.want(got) {
				t.Fatalf("expr = %#v (%s)", got, got)
			}
		})
	}
}

func TestConverterComparisonFoldingAndErrors(t *testing.T) {
	t.Parallel()
	c := edgeConverter(t, authn.Principal{ID: "01USER"}, false)
	early := edgeCall("timestamp", edgeString("2020-01-01T00:00:00Z"))
	late := edgeCall("timestamp", edgeString("2021-01-01T00:00:00Z"))

	cases := []struct {
		name    string
		expr    *exprpb.Expr
		want    func(queryv1.Expr) bool
		wantErr bool
	}{
		{name: "eq literals", expr: edgeCall("_==_", edgeInt(1), edgeInt(1)), want: isLiteral(true)},
		{name: "ne literals", expr: edgeCall("_!=_", edgeInt(1), edgeInt(1)), want: isLiteral(false)},
		{name: "lt literals", expr: edgeCall("_<_", edgeInt(1), edgeInt(2)), want: isLiteral(true)},
		{name: "lte literals", expr: edgeCall("_<=_", edgeInt(2), edgeInt(2)), want: isLiteral(true)},
		{name: "gt literals", expr: edgeCall("_>_", edgeString("b"), edgeString("a")), want: isLiteral(true)},
		{name: "gte literals", expr: edgeCall("_>=_", edgeString("a"), edgeString("b")), want: isLiteral(false)},
		{name: "time lt", expr: edgeCall("_<_", early, late), want: isLiteral(true)},
		{name: "time eq", expr: edgeCall("_==_", early, edgeCall("timestamp", edgeString("2020-01-01T00:00:00Z"))), want: isLiteral(true)},
		{name: "null eq literals", expr: edgeCall("_==_", edgeNull(), edgeNull()), want: isLiteral(true)},
		{name: "field lt null", expr: edgeCall("_<_", edgeSelect("resource", "title"), edgeNull()), wantErr: true},
		{name: "incomparable types", expr: edgeCall("_<_", edgeString("a"), edgeInt(1)), wantErr: true},
		{name: "literal operand unsupported", expr: edgeCall("_==_", edgeCall("@in", edgeSelect("resource", "title"), edgeString("title")), edgeInt(1)), wantErr: true},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			got, err := c.expr(tt.expr)
			if tt.wantErr {
				if err == nil {
					t.Fatal("expected error")
				}
				return
			}
			if err != nil {
				t.Fatalf("expr: %v", err)
			}
			if !tt.want(got) {
				t.Fatalf("expr = %#v (%s)", got, got)
			}
		})
	}
}

func TestConverterMembershipFoldingAndErrors(t *testing.T) {
	t.Parallel()
	p := authn.Principal{
		ID:     "01USER",
		Role:   "user",
		Scopes: []string{"admin"},
		Claims: map[string]any{"tenant": "acme"},
	}
	c := edgeConverter(t, p, false)
	score := edgeSelect("resource", "score")

	cases := []struct {
		name    string
		expr    *exprpb.Expr
		want    func(queryv1.Expr) bool
		wantErr bool
	}{
		{name: "literal list true", expr: edgeCall("@in", edgeString("a"), edgeList(edgeString("a"), edgeString("b"))), want: isLiteral(true)},
		{name: "literal list false", expr: edgeCall("@in", edgeString("z"), edgeList(edgeString("a"))), want: isLiteral(false)},
		{name: "literal map true", expr: edgeCall("@in", edgeString("tenant"), edgeSelect("request", "auth", "claims")), want: isLiteral(true)},
		{name: "literal string contains", expr: edgeCall("@in", edgeString("ell"), edgeString("hello")), want: isLiteral(true)},
		{name: "string contains wrong type", expr: edgeCall("@in", edgeInt(1), edgeString("hello")), wantErr: true},
		{name: "scalar container", expr: edgeCall("@in", edgeInt(1), edgeInt(2)), wantErr: true},
		{name: "field in string", expr: edgeCall("@in", edgeSelect("resource", "title"), edgeString("title")), want: isBinary(queryv1.OpLike)},
		{name: "field in auth scopes", expr: edgeCall("@in", score, edgeSelect("request", "auth", "scopes")), want: isBinary(queryv1.OpIn)},
		{name: "field in list", expr: edgeCall("@in", score, edgeList(edgeInt(1))), want: isBinary(queryv1.OpIn)},
		{name: "list with field item", expr: edgeCall("@in", score, edgeList(edgeInt(1), score)), wantErr: true},
		{name: "literal in list with field", expr: edgeCall("@in", edgeInt(1), edgeList(score)), wantErr: true},
		{name: "field in scalar", expr: edgeCall("@in", score, edgeInt(1)), wantErr: true},
		{name: "field in map", expr: edgeCall("@in", edgeSelect("resource", "title"), edgeSelect("request", "auth", "claims")), wantErr: true},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			got, err := c.expr(tt.expr)
			if tt.wantErr {
				if err == nil {
					t.Fatal("expected error")
				}
				return
			}
			if err != nil {
				t.Fatalf("expr: %v", err)
			}
			if !tt.want(got) {
				t.Fatalf("expr = %#v (%s)", got, got)
			}
		})
	}

	if _, err := c.membership([]*exprpb.Expr{score, score}); err == nil {
		t.Fatal("membership with field container accepted")
	}
	if got, supported := membershipValue("a", []string{"a", "b"}); !got || !supported {
		t.Fatalf("membershipValue []string = %v, %v", got, supported)
	}
	if _, supported := membershipValue(1, map[string]any{"1": true}); supported {
		t.Fatal("membershipValue accepted non-string map key")
	}
}

func TestConverterStringFunctionsAndContains(t *testing.T) {
	t.Parallel()
	c := edgeConverter(t, authn.Principal{ID: "01USER"}, false)
	title := edgeSelect("resource", "title")

	cases := []struct {
		name    string
		expr    *exprpb.Expr
		want    func(queryv1.Expr) bool
		wantErr bool
	}{
		{name: "starts literal true", expr: edgeMethod(edgeString("hello"), "startsWith", edgeString("he")), want: isLiteral(true)},
		{name: "ends literal false", expr: edgeMethod(edgeString("hello"), "endsWith", edgeString("x")), want: isLiteral(false)},
		{name: "starts field", expr: edgeMethod(title, "startsWith", edgeString("Go")), want: isBinary(queryv1.OpStartsWith)},
		{name: "ends field", expr: edgeMethod(title, "endsWith", edgeString("s")), want: isBinary(queryv1.OpEndsWith)},
		{name: "argument field", expr: edgeMethod(title, "startsWith", edgeSelect("resource", "author_id")), wantErr: true},
		{name: "argument not string", expr: edgeMethod(title, "startsWith", edgeInt(1)), wantErr: true},
		{name: "target not string", expr: edgeMethod(edgeInt(1), "startsWith", edgeString("x")), wantErr: true},
		{name: "non text field", expr: edgeMethod(edgeSelect("resource", "score"), "startsWith", edgeString("x")), wantErr: true},
		{name: "unknown field", expr: edgeMethod(edgeSelect("resource", "unknown"), "startsWith", edgeString("x")), wantErr: true},
		{name: "contains literal true", expr: edgeMethod(edgeString("abc"), "contains", edgeString("b")), want: isLiteral(true)},
		{name: "contains list literal", expr: edgeMethod(edgeList(edgeString("a")), "contains", edgeString("a")), wantErr: true},
		{name: "contains json field", expr: edgeMethod(edgeSelect("resource", "tags"), "contains", edgeString("go")), want: isBinary(queryv1.OpContains)},
		{name: "contains text field", expr: edgeMethod(title, "contains", edgeString("o")), want: isBinary(queryv1.OpLike)},
		{name: "contains non text field", expr: edgeMethod(edgeSelect("resource", "score"), "contains", edgeString("o")), wantErr: true},
		{name: "contains unknown field", expr: edgeMethod(edgeSelect("resource", "unknown"), "contains", edgeString("o")), wantErr: true},
		{name: "contains argument field", expr: edgeMethod(title, "contains", edgeSelect("resource", "author_id")), wantErr: true},
		{name: "contains wrong argument type", expr: edgeMethod(title, "contains", edgeInt(1)), wantErr: true},
		{name: "contains unsupported literal", expr: edgeMethod(edgeInt(1), "contains", edgeString("x")), wantErr: true},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			got, err := c.expr(tt.expr)
			if tt.wantErr {
				if err == nil {
					t.Fatal("expected error")
				}
				return
			}
			if err != nil {
				t.Fatalf("expr: %v", err)
			}
			if !tt.want(got) {
				t.Fatalf("expr = %#v (%s)", got, got)
			}
		})
	}

	if _, err := c.stringBinary(queryv1.OpEq, []*exprpb.Expr{edgeString("a"), edgeString("a")}); err == nil {
		t.Fatal("unsupported string binary accepted")
	}
}

func TestConverterIndexTimestampAndColumns(t *testing.T) {
	t.Parallel()
	p := authn.Principal{ID: "01USER", Claims: map[string]any{"tenant": "acme"}}
	c := edgeConverter(t, p, false)

	cases := []struct {
		name    string
		expr    *exprpb.Expr
		want    func(queryv1.Expr) bool
		wantErr bool
	}{
		{
			name: "resource index",
			expr: edgeCall("_==_", edgeCall("_[_]", edgeSelect("resource", "meta"), edgeString("author")), edgeString("Ada")),
			want: isBinary(queryv1.OpEq),
		},
		{
			name: "auth index",
			expr: edgeCall("_==_", edgeCall("_[_]", edgeSelect("request", "auth", "claims"), edgeString("tenant")), edgeString("acme")),
			want: isLiteral(true),
		},
		{name: "index bad target", expr: edgeCall("_[_]", edgeString("x"), edgeString("a")), wantErr: true},
		{name: "index non literal key", expr: edgeCall("_[_]", edgeSelect("resource", "meta"), edgeSelect("resource", "title")), wantErr: true},
		{name: "index non string key", expr: edgeCall("_[_]", edgeSelect("resource", "meta"), edgeInt(1)), wantErr: true},
		{name: "timestamp valid", expr: edgeCall("timestamp", edgeString("2024-01-01T00:00:00Z")), want: isLiteralTime(time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC))},
		{name: "timestamp invalid", expr: edgeCall("timestamp", edgeString("bad")), wantErr: true},
		{name: "timestamp non string", expr: edgeCall("timestamp", edgeInt(1)), wantErr: true},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			got, err := c.expr(tt.expr)
			if tt.wantErr {
				if err == nil {
					t.Fatal("expected error")
				}
				return
			}
			if err != nil {
				t.Fatalf("expr: %v", err)
			}
			if !tt.want(got) {
				t.Fatalf("expr = %#v (%s)", got, got)
			}
		})
	}

	if _, err := (&converter{}).columnType("title"); err == nil {
		t.Fatal("columnType with nil table accepted")
	}
	columnTypes := map[string]schema.FieldType{
		"id":         schema.TypeText,
		"created_at": schema.TypeTimestamp,
		"updated_at": schema.TypeTimestamp,
		"version":    schema.TypeInteger,
		"title":      schema.TypeText,
		"score":      schema.TypeInteger,
	}
	for path, want := range columnTypes {
		got, err := c.columnType(path)
		if err != nil || got != want {
			t.Fatalf("columnType(%q) = %q, %v; want %q", path, got, err, want)
		}
	}
	if _, err := c.columnType("unknown"); err == nil {
		t.Fatal("unknown column accepted")
	}
}

func TestValueHelpers(t *testing.T) {
	t.Parallel()
	if _, ok := boolLiteral(edgeLit(true)); !ok {
		t.Fatal("boolLiteral rejected bool")
	}
	if value, ok := boolLiteral(edgeLit(false)); !ok || value {
		t.Fatalf("boolLiteral false = %v, %v", value, ok)
	}
	if _, ok := boolLiteral(edgeLit(1)); ok {
		t.Fatal("boolLiteral accepted int")
	}
	if _, ok := boolLiteral(&queryv1.Field{Path: "title"}); ok {
		t.Fatal("boolLiteral accepted field")
	}
	if _, ok := literalValue(&queryv1.Field{Path: "title"}); ok {
		t.Fatal("literalValue accepted field")
	}
	if value, ok := literalValue(edgeLit(nil)); !ok || value != nil {
		t.Fatalf("literalValue nil = %v, %v", value, ok)
	}
	if isNullLiteral(&queryv1.Field{Path: "title"}) {
		t.Fatal("isNullLiteral accepted field")
	}
	if !valuesEqual(map[string]any{"a": 1}, map[string]any{"a": 1}) {
		t.Fatal("valuesEqual maps")
	}
	if valuesEqual(time.Unix(0, 0), time.Unix(1, 0)) {
		t.Fatal("valuesEqual times")
	}
	if valuesEqual([]any{1}, []any{1, 2}) {
		t.Fatal("valuesEqual slice lengths")
	}
	if valuesEqual(1, "1") {
		t.Fatal("valuesEqual number and string")
	}
	if cmp, ok := orderValues(time.Unix(0, 0), time.Unix(0, 0)); !ok || cmp != 0 {
		t.Fatalf("orderValues equal times = %d, %v", cmp, ok)
	}
	if _, ok := orderValues(1, "1"); ok {
		t.Fatal("orderValues accepted number and string")
	}
	if _, ok := orderValues("a", 1); ok {
		t.Fatal("orderValues accepted string and number")
	}
	if _, ok := orderValues(true, false); ok {
		t.Fatal("orderValues accepted bool")
	}
	if _, err := compareValues(queryv1.OpContains, 1, 2); err == nil {
		t.Fatal("compareValues accepted unsupported op")
	}
	if _, ok := numberValue(1); !ok {
		t.Fatal("numberValue int")
	}
	if _, ok := numberValue(int64(1)); !ok {
		t.Fatal("numberValue int64")
	}
	if _, ok := numberValue(uint64(1)); !ok {
		t.Fatal("numberValue uint64")
	}
	if _, ok := numberValue(1.5); !ok {
		t.Fatal("numberValue float64")
	}
	if _, ok := numberValue("1"); ok {
		t.Fatal("numberValue string")
	}
}
