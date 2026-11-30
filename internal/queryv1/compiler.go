package queryv1

import (
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/doketfire/doketfire/internal/schema"
)

// ListOptions configures CompileList.
type ListOptions struct {
	Filter     Expr
	Sort       []Sort
	Limit      int
	Projection []string
	Cursor     *Cursor
	Params     map[string]any
}

// Plan is parameterized SQL plus its arguments.
type Plan struct {
	SQL  string
	Args []any
}

type columnInfo struct {
	Name       string
	Type       schema.FieldType
	Required   bool
	HasDefault bool
}

type compiler struct {
	table  *schema.Table
	args   []any
	params map[string]any
}

// CompileList builds a parameterized SELECT for a collection page.
func CompileList(t *schema.Table, opts ListOptions) (Plan, error) {
	if t == nil {
		return Plan{}, fmt.Errorf("query: nil table")
	}
	if opts.Limit <= 0 {
		return Plan{}, fmt.Errorf("query: limit must be positive")
	}

	cols, err := projection(t, opts.Projection)
	if err != nil {
		return Plan{}, err
	}
	sortSQL, normalizedSort, err := orderBy(t, opts.Sort)
	if err != nil {
		return Plan{}, err
	}

	c := &compiler{table: t, params: opts.Params}
	where, err := c.filter(opts.Filter)
	if err != nil {
		return Plan{}, err
	}

	if opts.Cursor != nil {
		if err := opts.Cursor.checkSort(normalizedSort); err != nil {
			return Plan{}, err
		}
		pred, args, err := opts.Cursor.Predicate()
		if err != nil {
			return Plan{}, err
		}
		where = andSQL(where, pred)
		c.args = append(c.args, args...)
	}

	sql := "SELECT " + strings.Join(cols, ", ") +
		" FROM " + schema.QuoteIdent(t.Name)
	if where != "" {
		sql += " WHERE " + where
	}
	sql += " ORDER BY " + sortSQL + " LIMIT ?"

	args := append(c.args, opts.Limit+1) // +1 tells the service whether another page exists
	return Plan{SQL: sql, Args: args}, nil
}

// CompileGet builds a parameterized SELECT by primary key.
func CompileGet(t *schema.Table, projectionFields []string, id string) (Plan, error) {
	if t == nil {
		return Plan{}, fmt.Errorf("query: nil table")
	}
	cols, err := projection(t, projectionFields)
	if err != nil {
		return Plan{}, err
	}
	sql := "SELECT " + strings.Join(cols, ", ") +
		" FROM " + schema.QuoteIdent(t.Name) +
		" WHERE " + schema.QuoteIdent("id") + " = ? LIMIT 1"
	return Plan{SQL: sql, Args: []any{id}}, nil
}

func (c *compiler) filter(e Expr) (string, error) {
	if e == nil {
		return "", nil
	}
	if lit, ok := e.(*Literal); ok {
		if b, ok := lit.Value.(bool); ok {
			if b {
				return "", nil
			}
			return "1 = 0", nil
		}
	}
	return c.expr(e)
}

func (c *compiler) expr(e Expr) (string, error) {
	switch n := e.(type) {
	case *Binary:
		return c.binary(n)
	case *Unary:
		return c.unary(n)
	case *Literal:
		return c.literal(n.Value)
	case *Param:
		return c.param(n.Name)
	case *Field:
		return "", fmt.Errorf("query: field %q cannot be used as a predicate", n.Path)
	case *List:
		return "", fmt.Errorf("query: list cannot be used as a predicate")
	default:
		return "", fmt.Errorf("query: unsupported expression %T", e)
	}
}

func (c *compiler) binary(n *Binary) (string, error) {
	switch n.Op {
	case OpAnd, OpOr:
		left, err := c.expr(n.Left)
		if err != nil {
			return "", err
		}
		right, err := c.expr(n.Right)
		if err != nil {
			return "", err
		}
		return "(" + left + " " + strings.ToUpper(string(n.Op)) + " " + right + ")", nil
	}

	if left, ok := n.Left.(*Field); ok {
		return c.fieldBinary(n, left)
	}
	return c.valueBinary(n)
}

// fieldBinary compiles a comparison whose left side is a column. The right
// side is always a literal, a param or a list, never another column.
func (c *compiler) fieldBinary(n *Binary, left *Field) (string, error) {
	colSQL, info, err := c.column(left.Path)
	if err != nil {
		return "", err
	}

	switch n.Op {
	case OpIn:
		list, ok := n.Right.(*List)
		if !ok {
			return "", fmt.Errorf("query: in requires a list")
		}
		if len(list.Values) == 0 {
			return "", fmt.Errorf("query: in list cannot be empty")
		}
		parts := make([]string, 0, len(list.Values))
		for _, item := range list.Values {
			v, err := c.value(item)
			if err != nil {
				return "", err
			}
			v, err = coerceValue(info.Type, v)
			if err != nil {
				return "", err
			}
			c.args = append(c.args, v)
			parts = append(parts, "?")
		}
		return "(" + colSQL + " IN (" + strings.Join(parts, ", ") + "))", nil
	case OpContains:
		if info.Type != schema.TypeJSON {
			return "", fmt.Errorf("query: contains requires a json field, got %q", info.Type)
		}
		v, err := c.value(n.Right)
		if err != nil {
			return "", err
		}
		c.args = append(c.args, v)
		return "(EXISTS (SELECT 1 FROM json_each(" + colSQL + ") WHERE value = ?))", nil
	case OpStartsWith:
		v, err := c.stringValue(n.Right)
		if err != nil {
			return "", err
		}
		c.args = append(c.args, escapeLike(v)+"%")
		return "(" + colSQL + " LIKE ? ESCAPE '\\')", nil
	case OpEndsWith:
		v, err := c.stringValue(n.Right)
		if err != nil {
			return "", err
		}
		c.args = append(c.args, "%"+escapeLike(v))
		return "(" + colSQL + " LIKE ? ESCAPE '\\')", nil
	case OpLike:
		v, err := c.stringValue(n.Right)
		if err != nil {
			return "", err
		}
		c.args = append(c.args, "%"+escapeLike(v)+"%")
		return "(" + colSQL + " LIKE ? ESCAPE '\\')", nil
	case OpEq, OpNe, OpLt, OpLte, OpGt, OpGte:
		v, err := c.value(n.Right)
		if err != nil {
			return "", err
		}
		v, err = coerceValue(info.Type, v)
		if err != nil {
			return "", err
		}
		op, ok := comparisonSQL(n.Op)
		if !ok {
			return "", fmt.Errorf("query: unsupported binary op %q", n.Op)
		}
		c.args = append(c.args, v)
		return "(" + colSQL + " " + op + " ?)", nil
	default:
		return "", fmt.Errorf("query: unsupported binary op %q", n.Op)
	}
}

// valueBinary compiles comparisons where neither side is a column. Policy
// compilation folds most of these into literals, but params such as now may
// still reach the compiler.
func (c *compiler) valueBinary(n *Binary) (string, error) {
	switch n.Op {
	case OpEq, OpNe, OpLt, OpLte, OpGt, OpGte:
		left, err := c.operandValue(n.Left)
		if err != nil {
			return "", err
		}
		right, err := c.operandValue(n.Right)
		if err != nil {
			return "", err
		}
		op, ok := comparisonSQL(n.Op)
		if !ok {
			return "", fmt.Errorf("query: unsupported binary op %q", n.Op)
		}
		c.args = append(c.args, left, right)
		return "(? " + op + " ?)", nil
	case OpIn:
		list, ok := n.Right.(*List)
		if !ok {
			return "", fmt.Errorf("query: in requires a list")
		}
		if len(list.Values) == 0 {
			return "", fmt.Errorf("query: in list cannot be empty")
		}
		left, err := c.operandValue(n.Left)
		if err != nil {
			return "", err
		}
		c.args = append(c.args, left)
		parts := make([]string, 0, len(list.Values))
		for _, item := range list.Values {
			v, err := c.operandValue(item)
			if err != nil {
				return "", err
			}
			c.args = append(c.args, v)
			parts = append(parts, "?")
		}
		return "(? IN (" + strings.Join(parts, ", ") + "))", nil
	case OpStartsWith, OpEndsWith, OpLike:
		left, err := c.operandValue(n.Left)
		if err != nil {
			return "", err
		}
		v, err := c.stringValue(n.Right)
		if err != nil {
			return "", err
		}
		pattern := "%" + escapeLike(v) + "%"
		if n.Op == OpStartsWith {
			pattern = escapeLike(v) + "%"
		} else if n.Op == OpEndsWith {
			pattern = "%" + escapeLike(v)
		}
		c.args = append(c.args, left, pattern)
		return "(? LIKE ? ESCAPE '\\')", nil
	default:
		return "", fmt.Errorf("query: left side of %s must be a field", n.Op)
	}
}

func (c *compiler) operandValue(e Expr) (any, error) {
	v, err := c.value(e)
	if err != nil {
		return nil, err
	}
	switch x := v.(type) {
	case time.Time:
		return x.UTC().UnixMilli(), nil
	case bool:
		if x {
			return int64(1), nil
		}
		return int64(0), nil
	default:
		return v, nil
	}
}

func comparisonSQL(op Op) (string, bool) {
	sql, ok := map[Op]string{
		OpEq: "=", OpNe: "!=", OpLt: "<", OpLte: "<=", OpGt: ">", OpGte: ">=",
	}[op]
	return sql, ok
}

func (c *compiler) unary(n *Unary) (string, error) {
	switch n.Op {
	case OpNot:
		inner, err := c.expr(n.Expr)
		if err != nil {
			return "", err
		}
		return "(NOT " + inner + ")", nil
	case OpIsNull:
		f, ok := n.Expr.(*Field)
		if !ok {
			return "", fmt.Errorf("query: is_null requires a field")
		}
		colSQL, _, err := c.column(f.Path)
		if err != nil {
			return "", err
		}
		return "(" + colSQL + " IS NULL)", nil
	default:
		return "", fmt.Errorf("query: unsupported unary op %q", n.Op)
	}
}

func (c *compiler) literal(v any) (string, error) {
	// Booleans only appear as predicate operands (for example when a policy
	// expression is combined with a user filter), so render them as SQL
	// integers instead of relying on driver-specific bool binding.
	if b, ok := v.(bool); ok {
		if b {
			return "1", nil
		}
		return "0", nil
	}
	c.args = append(c.args, v)
	return "?", nil
}

func (c *compiler) param(name string) (string, error) {
	v, ok := c.params[name]
	if !ok {
		return "", fmt.Errorf("query: missing param %q", name)
	}
	c.args = append(c.args, v)
	return "?", nil
}

func (c *compiler) value(e Expr) (any, error) {
	switch n := e.(type) {
	case *Literal:
		return n.Value, nil
	case *Param:
		v, ok := c.params[n.Name]
		if !ok {
			return nil, fmt.Errorf("query: missing param %q", n.Name)
		}
		return v, nil
	default:
		return nil, fmt.Errorf("query: expected a literal or param, got %T", e)
	}
}

func (c *compiler) stringValue(e Expr) (string, error) {
	v, err := c.value(e)
	if err != nil {
		return "", err
	}
	s, ok := v.(string)
	if !ok {
		return "", fmt.Errorf("query: expected a string, got %T", v)
	}
	return s, nil
}

func (c *compiler) column(path string) (string, columnInfo, error) {
	info, err := lookupColumn(c.table, path)
	if err != nil {
		return "", columnInfo{}, err
	}
	parts := strings.Split(path, ".")
	if len(parts) == 1 {
		return schema.QuoteIdent(parts[0]), info, nil
	}
	jsonPath := make([]string, 0, len(parts)-1)
	for _, p := range parts[1:] {
		if !schema.ValidIdent(p) {
			return "", columnInfo{}, fmt.Errorf("query: invalid json path %q", path)
		}
		jsonPath = append(jsonPath, p)
	}
	return "json_extract(" + schema.QuoteIdent(parts[0]) + ", '$." + strings.Join(jsonPath, ".") + "')", info, nil
}

func lookupColumn(t *schema.Table, path string) (columnInfo, error) {
	if t == nil {
		return columnInfo{}, fmt.Errorf("query: nil table")
	}
	parts := strings.Split(path, ".")
	if len(parts) == 0 || !schema.ValidIdent(parts[0]) {
		return columnInfo{}, fmt.Errorf("query: invalid field %q", path)
	}

	switch parts[0] {
	case "id":
		if len(parts) != 1 {
			return columnInfo{}, fmt.Errorf("query: field %q is not json", path)
		}
		return columnInfo{Name: "id", Type: schema.TypeText, Required: true, HasDefault: true}, nil
	case "created_at", "updated_at":
		if len(parts) != 1 {
			return columnInfo{}, fmt.Errorf("query: field %q is not json", path)
		}
		return columnInfo{Name: parts[0], Type: schema.TypeTimestamp, Required: true, HasDefault: true}, nil
	case "version":
		if len(parts) != 1 {
			return columnInfo{}, fmt.Errorf("query: field %q is not json", path)
		}
		return columnInfo{Name: "version", Type: schema.TypeInteger, Required: true, HasDefault: true}, nil
	}

	f, ok := t.Field(parts[0])
	if !ok {
		return columnInfo{}, fmt.Errorf("query: unknown field %q", path)
	}
	if len(parts) == 1 {
		return columnInfo{
			Name:       f.Name,
			Type:       f.Type,
			Required:   f.Required,
			HasDefault: f.Default != nil,
		}, nil
	}
	if f.Type != schema.TypeJSON {
		return columnInfo{}, fmt.Errorf("query: field %q is not json", f.Name)
	}
	for _, p := range parts[1:] {
		if !schema.ValidIdent(p) {
			return columnInfo{}, fmt.Errorf("query: invalid json path %q", path)
		}
	}
	return columnInfo{Name: f.Name, Type: schema.TypeJSON}, nil
}

func coerceValue(t schema.FieldType, v any) (any, error) {
	if v == nil {
		return nil, nil
	}
	switch t {
	case schema.TypeBoolean:
		switch x := v.(type) {
		case bool:
			if x {
				return int64(1), nil
			}
			return int64(0), nil
		case int64:
			if x == 0 || x == 1 {
				return x, nil
			}
		case float64:
			if x == 0 || x == 1 {
				return int64(x), nil
			}
		case string:
			switch strings.ToLower(x) {
			case "true":
				return int64(1), nil
			case "false":
				return int64(0), nil
			}
		}
		return nil, fmt.Errorf("query: value %v is not a boolean", v)
	case schema.TypeInteger:
		switch x := v.(type) {
		case int64:
			return x, nil
		case int:
			return int64(x), nil
		case float64:
			if math.Trunc(x) == x && x >= math.MinInt64 && x <= math.MaxInt64 {
				return int64(x), nil
			}
		case json.Number:
			if n, err := x.Int64(); err == nil {
				return n, nil
			}
		}
		return nil, fmt.Errorf("query: value %v is not an integer", v)
	case schema.TypeReal:
		switch x := v.(type) {
		case float64:
			return x, nil
		case int64:
			return float64(x), nil
		case json.Number:
			if f, err := x.Float64(); err == nil {
				return f, nil
			}
		}
		return nil, fmt.Errorf("query: value %v is not a real", v)
	case schema.TypeTimestamp:
		switch x := v.(type) {
		case time.Time:
			return x.UTC().UnixMilli(), nil
		case int64:
			return x, nil
		case float64:
			if math.Trunc(x) == x {
				return int64(x), nil
			}
		case string:
			for _, layout := range []string{time.RFC3339Nano, time.RFC3339, "2006-01-02"} {
				if parsed, err := time.Parse(layout, x); err == nil {
					return parsed.UTC().UnixMilli(), nil
				}
			}
		}
		return nil, fmt.Errorf("query: value %v is not an RFC3339 timestamp", v)
	case schema.TypeText, schema.TypeUUID, schema.TypeEnum:
		if s, ok := v.(string); ok {
			return s, nil
		}
		return nil, fmt.Errorf("query: value %v is not a string", v)
	case schema.TypeBlob:
		switch x := v.(type) {
		case []byte:
			return x, nil
		case string:
			return []byte(x), nil
		}
		return nil, fmt.Errorf("query: value %v is not a blob", v)
	case schema.TypeJSON:
		return v, nil
	default:
		return v, nil
	}
}

func projection(t *schema.Table, requested []string) ([]string, error) {
	if t == nil {
		return nil, fmt.Errorf("query: nil table")
	}
	if len(requested) == 0 {
		out := []string{schema.QuoteIdent("id"), schema.QuoteIdent("created_at"), schema.QuoteIdent("updated_at"), schema.QuoteIdent("version")}
		for _, f := range t.Fields {
			out = append(out, schema.QuoteIdent(f.Name))
		}
		return out, nil
	}

	seen := make(map[string]struct{}, len(requested)+1)
	out := make([]string, 0, len(requested)+1)
	add := func(name string) {
		if _, ok := seen[name]; ok {
			return
		}
		seen[name] = struct{}{}
		out = append(out, schema.QuoteIdent(name))
	}
	add("id")
	for _, name := range requested {
		name = strings.TrimSpace(name)
		if name == "" {
			continue
		}
		if strings.Contains(name, ".") {
			return nil, fmt.Errorf("query: projection supports top-level fields only, got %q", name)
		}
		if _, err := lookupColumn(t, name); err != nil {
			return nil, err
		}
		add(name)
	}
	return out, nil
}

// NormalizeSort validates the requested sort and applies the v1.0 default
// (created_at DESC). Only one user sort field is supported; id is always the
// tiebreaker.
func NormalizeSort(t *schema.Table, sorts []Sort) ([]Sort, error) {
	if t == nil {
		return nil, fmt.Errorf("query: nil table")
	}
	if len(sorts) == 0 {
		return []Sort{{Field: "created_at", Desc: true}}, nil
	}
	if len(sorts) > 1 {
		return nil, fmt.Errorf("query: v1 supports exactly one sort field")
	}
	s := sorts[0]
	if s.Field == "" {
		return nil, fmt.Errorf("query: empty sort field")
	}
	info, err := lookupColumn(t, s.Field)
	if err != nil {
		return nil, err
	}
	if info.Type == schema.TypeJSON || info.Type == schema.TypeBlob {
		return nil, fmt.Errorf("query: cannot sort by %s field %q", info.Type, s.Field)
	}
	if !info.Required && !info.HasDefault {
		return nil, fmt.Errorf("query: sort field %q must be required or have a default", s.Field)
	}
	return []Sort{s}, nil
}

func orderBy(t *schema.Table, sorts []Sort) (string, []Sort, error) {
	normalized, err := NormalizeSort(t, sorts)
	if err != nil {
		return "", nil, err
	}
	s := normalized[0]
	dir := "ASC"
	if s.Desc {
		dir = "DESC"
	}
	if s.Field == "id" {
		return schema.QuoteIdent("id") + " " + dir, normalized, nil
	}
	return schema.QuoteIdent(s.Field) + " " + dir + ", " + schema.QuoteIdent("id") + " ASC", normalized, nil
}

func andSQL(a, b string) string {
	if a == "" {
		return b
	}
	if b == "" {
		return a
	}
	return "(" + a + ") AND (" + b + ")"
}

func escapeLike(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return r.Replace(s)
}
