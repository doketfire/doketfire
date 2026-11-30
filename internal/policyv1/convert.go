package policyv1

import (
	"fmt"
	"math"
	"reflect"
	"strings"
	"time"

	exprpb "google.golang.org/genproto/googleapis/api/expr/v1alpha1"

	"github.com/doketfire/doketfire/internal/authn"
	"github.com/doketfire/doketfire/internal/queryv1"
	"github.com/doketfire/doketfire/internal/schema"
)

// converter translates the supported subset of CEL into a queryv1 predicate.
// It is intentionally strict: unsupported nodes fail instead of falling back
// to post-pagination evaluation.
type converter struct {
	table *schema.Table
	auth  any
	now   time.Time
	probe bool
}

func convert(expr *exprpb.Expr, table *schema.Table, p authn.Principal, now time.Time, probe bool) (queryv1.Expr, error) {
	c := &converter{table: table, auth: authValue(p), now: now, probe: probe}
	out, err := c.expr(expr)
	if err != nil {
		return nil, err
	}
	if list, ok := out.(*queryv1.List); ok {
		// A bare list is not a predicate.
		return nil, fmt.Errorf("list %s cannot be used as a predicate", list)
	}
	return out, nil
}

func (c *converter) expr(e *exprpb.Expr) (queryv1.Expr, error) {
	if e == nil {
		return nil, fmt.Errorf("nil expression")
	}
	switch kind := e.GetExprKind().(type) {
	case *exprpb.Expr_ConstExpr:
		return c.constant(kind.ConstExpr)
	case *exprpb.Expr_IdentExpr:
		return c.ident(kind.IdentExpr.GetName())
	case *exprpb.Expr_SelectExpr:
		return c.selectExpr(e)
	case *exprpb.Expr_CallExpr:
		return c.call(kind.CallExpr)
	case *exprpb.Expr_ListExpr:
		values, err := c.list(kind.ListExpr)
		if err != nil {
			return nil, err
		}
		return &queryv1.List{Values: values}, nil
	case *exprpb.Expr_StructExpr:
		return nil, fmt.Errorf("map and object literals are not supported")
	case *exprpb.Expr_ComprehensionExpr:
		return nil, fmt.Errorf("comprehensions are not supported")
	default:
		return nil, fmt.Errorf("unsupported expression %T", kind)
	}
}

func (c *converter) constant(k *exprpb.Constant) (queryv1.Expr, error) {
	switch value := k.GetConstantKind().(type) {
	case *exprpb.Constant_BoolValue:
		return &queryv1.Literal{Value: value.BoolValue}, nil
	case *exprpb.Constant_Int64Value:
		return &queryv1.Literal{Value: value.Int64Value}, nil
	case *exprpb.Constant_Uint64Value:
		if value.Uint64Value > math.MaxInt64 {
			return &queryv1.Literal{Value: float64(value.Uint64Value)}, nil
		}
		return &queryv1.Literal{Value: int64(value.Uint64Value)}, nil
	case *exprpb.Constant_DoubleValue:
		return &queryv1.Literal{Value: value.DoubleValue}, nil
	case *exprpb.Constant_StringValue:
		return &queryv1.Literal{Value: value.StringValue}, nil
	case *exprpb.Constant_NullValue:
		return &queryv1.Literal{Value: nil}, nil
	case *exprpb.Constant_DurationValue:
		return nil, fmt.Errorf("duration literals are not supported")
	case *exprpb.Constant_BytesValue:
		return nil, fmt.Errorf("bytes literals are not supported")
	default:
		return nil, fmt.Errorf("unsupported constant %T", value)
	}
}

func (c *converter) ident(name string) (queryv1.Expr, error) {
	switch name {
	case "now":
		return &queryv1.Literal{Value: c.now.UTC()}, nil
	case "request", "resource", "input":
		return nil, fmt.Errorf("%s must be used through a field", name)
	default:
		return nil, fmt.Errorf("unsupported identifier %q", name)
	}
}

func (c *converter) selectExpr(e *exprpb.Expr) (queryv1.Expr, error) {
	root, path, err := selectPath(e)
	if err != nil {
		return nil, err
	}
	return c.pathExpr(root, path)
}

func (c *converter) pathExpr(root string, path []string) (queryv1.Expr, error) {
	switch root {
	case "resource":
		if len(path) == 0 {
			return nil, fmt.Errorf("resource must be used through a field")
		}
		return &queryv1.Field{Path: strings.Join(path, ".")}, nil
	case "request":
		if len(path) == 0 || path[0] != "auth" {
			return nil, fmt.Errorf("only request.auth is supported")
		}
		if len(path) == 1 {
			return &queryv1.Literal{Value: c.auth}, nil
		}
		value, err := c.authLookup(path[1:])
		if err != nil {
			return nil, err
		}
		return &queryv1.Literal{Value: value}, nil
	case "input":
		return nil, fmt.Errorf("input is not available in list, count or aggregate rules")
	default:
		return nil, fmt.Errorf("unsupported variable %q", root)
	}
}

func (c *converter) authLookup(path []string) (any, error) {
	if c.auth == nil {
		if c.probe {
			return probeValue(path), nil
		}
		return nil, fmt.Errorf("request.auth is null")
	}
	current := c.auth
	for _, part := range path {
		object, ok := current.(map[string]any)
		if !ok {
			if c.probe {
				return probeValue(path), nil
			}
			return nil, fmt.Errorf("request.auth.%s is not an object", part)
		}
		value, ok := object[part]
		if !ok {
			if c.probe {
				return probeValue(path), nil
			}
			return nil, fmt.Errorf("request.auth.%s is not available", strings.Join(path, "."))
		}
		current = value
	}
	return current, nil
}

func probeValue(path []string) any {
	if len(path) > 0 {
		switch path[len(path)-1] {
		case "scopes":
			return []any{"probe"}
		case "claims":
			return map[string]any{}
		}
	}
	return "probe"
}

func (c *converter) list(list *exprpb.Expr_CreateList) ([]queryv1.Expr, error) {
	out := make([]queryv1.Expr, 0, len(list.GetElements()))
	for _, element := range list.GetElements() {
		expr, err := c.expr(element)
		if err != nil {
			return nil, err
		}
		out = append(out, expr)
	}
	return out, nil
}

func (c *converter) call(call *exprpb.Expr_Call) (queryv1.Expr, error) {
	name := call.GetFunction()
	args := call.GetArgs()
	if target := call.GetTarget(); target != nil {
		args = append([]*exprpb.Expr{target}, args...)
	}

	switch name {
	case "_&&_":
		return c.logicalAnd(args)
	case "_||_":
		return c.logicalOr(args)
	case "!_":
		return c.logicalNot(args)
	case "_==_", "_!=_", "_<_", "_<=_", "_>_", "_>=_":
		return c.comparison(name, args)
	case "@in":
		return c.membership(args)
	case "_[_]":
		return c.index(args)
	case "startsWith":
		return c.stringBinary(queryv1.OpStartsWith, args)
	case "endsWith":
		return c.stringBinary(queryv1.OpEndsWith, args)
	case "contains":
		return c.contains(args)
	case "timestamp":
		return c.timestamp(args)
	default:
		return nil, fmt.Errorf("unsupported function %q", name)
	}
}

func (c *converter) logicalAnd(args []*exprpb.Expr) (queryv1.Expr, error) {
	if len(args) != 2 {
		return nil, fmt.Errorf("_&&_ expects two arguments")
	}
	left, err := c.expr(args[0])
	if err != nil {
		return nil, err
	}
	if value, ok := boolLiteral(left); ok && !value {
		return &queryv1.Literal{Value: false}, nil
	}
	right, err := c.expr(args[1])
	if err != nil {
		return nil, err
	}
	if lv, ok := boolLiteral(left); ok {
		if !lv {
			return &queryv1.Literal{Value: false}, nil
		}
		return right, nil
	}
	if rv, ok := boolLiteral(right); ok {
		if !rv {
			return &queryv1.Literal{Value: false}, nil
		}
		return left, nil
	}
	return &queryv1.Binary{Op: queryv1.OpAnd, Left: left, Right: right}, nil
}

func (c *converter) logicalOr(args []*exprpb.Expr) (queryv1.Expr, error) {
	if len(args) != 2 {
		return nil, fmt.Errorf("_||_ expects two arguments")
	}
	left, err := c.expr(args[0])
	if err != nil {
		return nil, err
	}
	if value, ok := boolLiteral(left); ok && value {
		return &queryv1.Literal{Value: true}, nil
	}
	right, err := c.expr(args[1])
	if err != nil {
		return nil, err
	}
	if lv, ok := boolLiteral(left); ok {
		if lv {
			return &queryv1.Literal{Value: true}, nil
		}
		return right, nil
	}
	if rv, ok := boolLiteral(right); ok {
		if rv {
			return &queryv1.Literal{Value: true}, nil
		}
		return left, nil
	}
	return &queryv1.Binary{Op: queryv1.OpOr, Left: left, Right: right}, nil
}

func (c *converter) logicalNot(args []*exprpb.Expr) (queryv1.Expr, error) {
	if len(args) != 1 {
		return nil, fmt.Errorf("!_ expects one argument")
	}
	inner, err := c.expr(args[0])
	if err != nil {
		return nil, err
	}
	if value, ok := boolLiteral(inner); ok {
		return &queryv1.Literal{Value: !value}, nil
	}
	return &queryv1.Unary{Op: queryv1.OpNot, Expr: inner}, nil
}

func (c *converter) comparison(name string, args []*exprpb.Expr) (queryv1.Expr, error) {
	if len(args) != 2 {
		return nil, fmt.Errorf("%s expects two arguments", name)
	}
	op, ok := map[string]queryv1.Op{
		"_==_": queryv1.OpEq,
		"_!=_": queryv1.OpNe,
		"_<_":  queryv1.OpLt,
		"_<=_": queryv1.OpLte,
		"_>_":  queryv1.OpGt,
		"_>=_": queryv1.OpGte,
	}[name]
	if !ok {
		return nil, fmt.Errorf("unsupported comparison %q", name)
	}
	left, err := c.expr(args[0])
	if err != nil {
		return nil, err
	}
	right, err := c.expr(args[1])
	if err != nil {
		return nil, err
	}

	leftField := isField(left)
	rightField := isField(right)
	if leftField || rightField {
		if leftField && rightField {
			return nil, fmt.Errorf("column-to-column comparisons are not supported")
		}
		if rightField {
			left, right = right, left
			op = flipComparison(op)
		}
		if !isField(left) {
			return nil, fmt.Errorf("comparison must reference a column on one side")
		}
		// SQL NULL is unknown; CEL null checks must use IS NULL.
		if isNullLiteral(right) {
			switch op {
			case queryv1.OpEq:
				return &queryv1.Unary{Op: queryv1.OpIsNull, Expr: left}, nil
			case queryv1.OpNe:
				return &queryv1.Unary{Op: queryv1.OpNot, Expr: &queryv1.Unary{Op: queryv1.OpIsNull, Expr: left}}, nil
			default:
				return nil, fmt.Errorf("null can only be compared with == or !=")
			}
		}
		return &queryv1.Binary{Op: op, Left: left, Right: right}, nil
	}

	leftValue, ok := literalValue(left)
	if !ok {
		return nil, fmt.Errorf("comparison operand is not a literal")
	}
	rightValue, ok := literalValue(right)
	if !ok {
		return nil, fmt.Errorf("comparison operand is not a literal")
	}
	allowed, err := compareValues(op, leftValue, rightValue)
	if err != nil {
		return nil, err
	}
	return &queryv1.Literal{Value: allowed}, nil
}

func flipComparison(op queryv1.Op) queryv1.Op {
	switch op {
	case queryv1.OpLt:
		return queryv1.OpGt
	case queryv1.OpLte:
		return queryv1.OpGte
	case queryv1.OpGt:
		return queryv1.OpLt
	case queryv1.OpGte:
		return queryv1.OpLte
	default:
		return op
	}
}

func (c *converter) membership(args []*exprpb.Expr) (queryv1.Expr, error) {
	if len(args) != 2 {
		return nil, fmt.Errorf("@in expects two arguments")
	}
	left, err := c.expr(args[0])
	if err != nil {
		return nil, err
	}
	right, err := c.expr(args[1])
	if err != nil {
		return nil, err
	}

	if list, ok := right.(*queryv1.List); ok {
		if len(list.Values) == 0 {
			return &queryv1.Literal{Value: false}, nil
		}
		if value, ok := literalValue(left); ok {
			for _, item := range list.Values {
				candidate, ok := literalValue(item)
				if !ok {
					return nil, fmt.Errorf("in list values must be literals")
				}
				if valuesEqual(value, candidate) {
					return &queryv1.Literal{Value: true}, nil
				}
			}
			return &queryv1.Literal{Value: false}, nil
		}
		if !isField(left) {
			return nil, fmt.Errorf("in left side must be a column or literal")
		}
		for _, item := range list.Values {
			if _, ok := literalValue(item); !ok {
				return nil, fmt.Errorf("in list values must be literals")
			}
		}
		return &queryv1.Binary{Op: queryv1.OpIn, Left: left, Right: list}, nil
	}

	if value, ok := literalValue(right); ok {
		if leftValue, ok := literalValue(left); ok {
			found, supported := membershipValue(leftValue, value)
			if !supported {
				return nil, fmt.Errorf("in comparison is not supported")
			}
			return &queryv1.Literal{Value: found}, nil
		}
		if !isField(left) {
			return nil, fmt.Errorf("in left side must be a column or literal")
		}
		switch value := value.(type) {
		case []any:
			list := &queryv1.List{Values: make([]queryv1.Expr, 0, len(value))}
			for _, item := range value {
				list.Values = append(list.Values, &queryv1.Literal{Value: item})
			}
			return &queryv1.Binary{Op: queryv1.OpIn, Left: left, Right: list}, nil
		case string:
			return &queryv1.Binary{Op: queryv1.OpLike, Left: left, Right: &queryv1.Literal{Value: value}}, nil
		default:
			return nil, fmt.Errorf("in right side is not a list or string")
		}
	}

	if field, ok := right.(*queryv1.Field); ok {
		value, ok := literalValue(left)
		if !ok {
			return nil, fmt.Errorf("in left side must be a literal")
		}
		fieldType, err := c.columnType(field.Path)
		if err != nil {
			return nil, err
		}
		op := queryv1.OpContains
		if fieldType != schema.TypeJSON {
			op = queryv1.OpLike
		}
		return &queryv1.Binary{Op: op, Left: field, Right: &queryv1.Literal{Value: value}}, nil
	}
	return nil, fmt.Errorf("unsupported in expression")
}

func membershipValue(left, right any) (bool, bool) {
	switch container := right.(type) {
	case []any:
		for _, item := range container {
			if valuesEqual(left, item) {
				return true, true
			}
		}
		return false, true
	case []string:
		for _, item := range container {
			if valuesEqual(left, item) {
				return true, true
			}
		}
		return false, true
	case string:
		needle, ok := left.(string)
		if !ok {
			return false, false
		}
		return strings.Contains(container, needle), true
	case map[string]any:
		key, ok := left.(string)
		if !ok {
			return false, false
		}
		_, found := container[key]
		return found, true
	default:
		return false, false
	}
}

func (c *converter) stringBinary(op queryv1.Op, args []*exprpb.Expr) (queryv1.Expr, error) {
	if len(args) != 2 {
		return nil, fmt.Errorf("%s expects two arguments", op)
	}
	target, err := c.expr(args[0])
	if err != nil {
		return nil, err
	}
	argument, err := c.expr(args[1])
	if err != nil {
		return nil, err
	}
	needle, ok := literalValue(argument)
	if !ok {
		return nil, fmt.Errorf("%s argument must be a literal", op)
	}
	needleString, ok := needle.(string)
	if !ok {
		return nil, fmt.Errorf("%s argument must be a string", op)
	}
	if field, ok := target.(*queryv1.Field); ok {
		fieldType, err := c.columnType(field.Path)
		if err != nil {
			return nil, err
		}
		if fieldType != schema.TypeText && fieldType != schema.TypeUUID && fieldType != schema.TypeEnum {
			return nil, fmt.Errorf("%s requires a text field", op)
		}
		return &queryv1.Binary{Op: op, Left: field, Right: &queryv1.Literal{Value: needleString}}, nil
	}
	value, ok := literalValue(target)
	if !ok {
		return nil, fmt.Errorf("%s target must be a column or literal", op)
	}
	text, ok := value.(string)
	if !ok {
		return nil, fmt.Errorf("%s target must be a string", op)
	}
	switch op {
	case queryv1.OpStartsWith:
		return &queryv1.Literal{Value: strings.HasPrefix(text, needleString)}, nil
	case queryv1.OpEndsWith:
		return &queryv1.Literal{Value: strings.HasSuffix(text, needleString)}, nil
	default:
		return nil, fmt.Errorf("unsupported string comparison %q", op)
	}
}

func (c *converter) contains(args []*exprpb.Expr) (queryv1.Expr, error) {
	if len(args) != 2 {
		return nil, fmt.Errorf("contains expects two arguments")
	}
	target, err := c.expr(args[0])
	if err != nil {
		return nil, err
	}
	argument, err := c.expr(args[1])
	if err != nil {
		return nil, err
	}
	value, ok := literalValue(argument)
	if !ok {
		return nil, fmt.Errorf("contains argument must be a literal")
	}

	if field, ok := target.(*queryv1.Field); ok {
		fieldType, err := c.columnType(field.Path)
		if err != nil {
			return nil, err
		}
		switch fieldType {
		case schema.TypeJSON:
			return &queryv1.Binary{Op: queryv1.OpContains, Left: field, Right: &queryv1.Literal{Value: value}}, nil
		case schema.TypeText, schema.TypeUUID, schema.TypeEnum:
			text, ok := value.(string)
			if !ok {
				return nil, fmt.Errorf("contains argument must be a string")
			}
			return &queryv1.Binary{Op: queryv1.OpLike, Left: field, Right: &queryv1.Literal{Value: text}}, nil
		default:
			return nil, fmt.Errorf("contains does not support field type %q", fieldType)
		}
	}

	container, ok := literalValue(target)
	if !ok {
		return nil, fmt.Errorf("contains target must be a column or literal")
	}
	found, supported := membershipValue(value, container)
	if !supported {
		return nil, fmt.Errorf("contains is not supported for this literal")
	}
	return &queryv1.Literal{Value: found}, nil
}

func (c *converter) index(args []*exprpb.Expr) (queryv1.Expr, error) {
	if len(args) != 2 {
		return nil, fmt.Errorf("index expects two arguments")
	}
	root, path, err := selectPath(args[0])
	if err != nil {
		return nil, err
	}
	indexExpr, err := c.expr(args[1])
	if err != nil {
		return nil, err
	}
	key, ok := literalValue(indexExpr)
	if !ok {
		return nil, fmt.Errorf("index key must be a literal")
	}
	keyString, ok := key.(string)
	if !ok {
		return nil, fmt.Errorf("index key must be a string")
	}
	return c.pathExpr(root, append(path, keyString))
}

func (c *converter) timestamp(args []*exprpb.Expr) (queryv1.Expr, error) {
	if len(args) != 1 {
		return nil, fmt.Errorf("timestamp expects one argument")
	}
	argument, err := c.expr(args[0])
	if err != nil {
		return nil, err
	}
	value, ok := literalValue(argument)
	if !ok {
		return nil, fmt.Errorf("timestamp argument must be a literal")
	}
	text, ok := value.(string)
	if !ok {
		return nil, fmt.Errorf("timestamp argument must be a string")
	}
	parsed, err := time.Parse(time.RFC3339Nano, text)
	if err != nil {
		return nil, fmt.Errorf("invalid timestamp: %w", err)
	}
	return &queryv1.Literal{Value: parsed.UTC()}, nil
}

func (c *converter) columnType(path string) (schema.FieldType, error) {
	if c.table == nil {
		return "", fmt.Errorf("nil table")
	}
	top, _, _ := strings.Cut(path, ".")
	switch top {
	case "id":
		return schema.TypeText, nil
	case "created_at", "updated_at":
		return schema.TypeTimestamp, nil
	case "version":
		return schema.TypeInteger, nil
	}
	field, ok := c.table.Field(top)
	if !ok {
		return "", fmt.Errorf("unknown field %q", path)
	}
	return field.Type, nil
}

func selectPath(e *exprpb.Expr) (string, []string, error) {
	switch kind := e.GetExprKind().(type) {
	case *exprpb.Expr_IdentExpr:
		return kind.IdentExpr.GetName(), nil, nil
	case *exprpb.Expr_SelectExpr:
		root, path, err := selectPath(kind.SelectExpr.GetOperand())
		if err != nil {
			return "", nil, err
		}
		return root, append(path, kind.SelectExpr.GetField()), nil
	default:
		return "", nil, fmt.Errorf("expected a variable or field selection")
	}
}

func isField(e queryv1.Expr) bool {
	_, ok := e.(*queryv1.Field)
	return ok
}

func isNullLiteral(e queryv1.Expr) bool {
	literal, ok := e.(*queryv1.Literal)
	return ok && literal.Value == nil
}

func boolLiteral(e queryv1.Expr) (bool, bool) {
	literal, ok := e.(*queryv1.Literal)
	if !ok {
		return false, false
	}
	value, ok := literal.Value.(bool)
	return value, ok
}

func literalValue(e queryv1.Expr) (any, bool) {
	literal, ok := e.(*queryv1.Literal)
	if !ok {
		return nil, false
	}
	return literal.Value, true
}

func compareValues(op queryv1.Op, left, right any) (bool, error) {
	switch op {
	case queryv1.OpEq:
		return valuesEqual(left, right), nil
	case queryv1.OpNe:
		return !valuesEqual(left, right), nil
	}
	cmp, ok := orderValues(left, right)
	if !ok {
		return false, fmt.Errorf("values %T and %T are not comparable", left, right)
	}
	switch op {
	case queryv1.OpLt:
		return cmp < 0, nil
	case queryv1.OpLte:
		return cmp <= 0, nil
	case queryv1.OpGt:
		return cmp > 0, nil
	case queryv1.OpGte:
		return cmp >= 0, nil
	default:
		return false, fmt.Errorf("unsupported comparison %q", op)
	}
}

func valuesEqual(left, right any) bool {
	if left == nil || right == nil {
		return left == nil && right == nil
	}
	if l, ok := numberValue(left); ok {
		if r, ok := numberValue(right); ok {
			return l == r
		}
		return false
	}
	if l, ok := left.(time.Time); ok {
		if r, ok := right.(time.Time); ok {
			return l.Equal(r)
		}
		return false
	}
	if l, ok := left.([]any); ok {
		if r, ok := right.([]any); ok {
			if len(l) != len(r) {
				return false
			}
			for i := range l {
				if !valuesEqual(l[i], r[i]) {
					return false
				}
			}
			return true
		}
	}
	return reflect.DeepEqual(left, right)
}

func orderValues(left, right any) (int, bool) {
	if l, ok := numberValue(left); ok {
		if r, ok := numberValue(right); ok {
			switch {
			case l < r:
				return -1, true
			case l > r:
				return 1, true
			default:
				return 0, true
			}
		}
		return 0, false
	}
	if l, ok := left.(string); ok {
		if r, ok := right.(string); ok {
			return strings.Compare(l, r), true
		}
		return 0, false
	}
	if l, ok := left.(time.Time); ok {
		if r, ok := right.(time.Time); ok {
			switch {
			case l.Before(r):
				return -1, true
			case l.After(r):
				return 1, true
			default:
				return 0, true
			}
		}
		return 0, false
	}
	return 0, false
}

func numberValue(v any) (float64, bool) {
	switch x := v.(type) {
	case int:
		return float64(x), true
	case int64:
		return float64(x), true
	case uint64:
		return float64(x), true
	case float64:
		return x, true
	default:
		return 0, false
	}
}
