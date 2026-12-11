package query

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/doketfire/doketfire/internal/schema"
)

// EvalFilter evaluates a parsed filter expression against an in-memory
// record, mirroring CompileList's SQL semantics for the realtime pipeline.
//
// It uses SQL three-valued logic: comparisons against missing or null values
// (or between incomparable types) are UNKNOWN, and UNKNOWN never matches —
// including under NOT. That keeps realtime filtering fail-closed and
// consistent with what the same filter would do in a REST list query.
// LIKE-family operators are ASCII case-insensitive like SQLite's LIKE.
// A nil expression matches every record.
func EvalFilter(e Expr, record map[string]any) bool {
	result, known := evalTri(e, record, 0)
	return known && result
}

// ValidateExprFields checks every field path referenced by e against table t,
// using the same column rules as the SQL compiler (including JSON sub-paths).
// It is used to reject realtime subscription filters up front, at subscribe
// time, instead of silently matching nothing forever.
func ValidateExprFields(t *schema.Table, e Expr) error {
	return validateExprFields(t, e, 0)
}

const maxEvalDepth = 64

func validateExprFields(t *schema.Table, e Expr, depth int) error {
	if e == nil {
		return nil
	}
	if depth > maxEvalDepth {
		return fmt.Errorf("query: filter expression is too deep")
	}
	switch n := e.(type) {
	case *Field:
		_, err := lookupColumn(t, n.Path)
		return err
	case *Binary:
		if err := validateExprFields(t, n.Left, depth+1); err != nil {
			return err
		}
		return validateExprFields(t, n.Right, depth+1)
	case *Unary:
		return validateExprFields(t, n.Expr, depth+1)
	case *List:
		for _, item := range n.Values {
			if err := validateExprFields(t, item, depth+1); err != nil {
				return err
			}
		}
	}
	return nil
}

// evalTri returns (value, known). known=false means UNKNOWN.
func evalTri(e Expr, record map[string]any, depth int) (bool, bool) {
	if depth > maxEvalDepth {
		return false, false
	}
	switch n := e.(type) {
	case nil:
		return true, true
	case *Literal:
		if b, ok := n.Value.(bool); ok {
			return b, true
		}
		return false, false
	case *Unary:
		switch n.Op {
		case OpNot:
			value, known := evalTri(n.Expr, record, depth+1)
			if !known {
				return false, false
			}
			return !value, true
		case OpIsNull:
			field, ok := n.Expr.(*Field)
			if !ok {
				return false, false
			}
			return fieldValue(record, field.Path) == nil, true
		}
		return false, false
	case *Binary:
		switch n.Op {
		case OpAnd:
			lv, lk := evalTri(n.Left, record, depth+1)
			rv, rk := evalTri(n.Right, record, depth+1)
			if (lk && !lv) || (rk && !rv) {
				return false, true
			}
			if !lk || !rk {
				return false, false
			}
			return lv && rv, true
		case OpOr:
			lv, lk := evalTri(n.Left, record, depth+1)
			rv, rk := evalTri(n.Right, record, depth+1)
			if (lk && lv) || (rk && rv) {
				return true, true
			}
			if !lk || !rk {
				return false, false
			}
			return lv || rv, true
		default:
			return evalComparison(n, record)
		}
	default:
		return false, false
	}
}

func evalComparison(n *Binary, record map[string]any) (bool, bool) {
	var left any
	if field, ok := n.Left.(*Field); ok {
		left = fieldValue(record, field.Path)
	} else {
		value, ok := staticValue(n.Left)
		if !ok {
			return false, false
		}
		left = value
	}

	switch n.Op {
	case OpIn:
		list, ok := n.Right.(*List)
		if !ok || len(list.Values) == 0 || left == nil {
			return false, false
		}
		sawNull := false
		for _, item := range list.Values {
			value, ok := staticValue(item)
			if !ok {
				return false, false
			}
			if value == nil {
				sawNull = true
				continue
			}
			if cmp, ok := compareValues(left, value); ok && cmp == 0 {
				return true, true
			}
		}
		if sawNull {
			return false, false
		}
		return false, true
	case OpContains:
		right, ok := staticValue(n.Right)
		if !ok {
			return false, false
		}
		items, ok := left.([]any)
		if !ok {
			return false, false
		}
		for _, item := range items {
			if cmp, ok := compareValues(item, right); ok && cmp == 0 {
				return true, true
			}
		}
		return false, true
	case OpLike, OpStartsWith, OpEndsWith:
		right, ok := staticValue(n.Right)
		pattern, isString := right.(string)
		text, textOK := left.(string)
		if !ok || !isString || !textOK {
			return false, false
		}
		foldedText, foldedPattern := foldASCII(text), foldASCII(pattern)
		switch n.Op {
		case OpLike:
			return strings.Contains(foldedText, foldedPattern), true
		case OpStartsWith:
			return strings.HasPrefix(foldedText, foldedPattern), true
		default:
			return strings.HasSuffix(foldedText, foldedPattern), true
		}
	case OpEq, OpNe, OpLt, OpLte, OpGt, OpGte:
		right, ok := staticValue(n.Right)
		if !ok {
			return false, false
		}
		cmp, ok := compareValues(left, right)
		if !ok {
			return false, false
		}
		switch n.Op {
		case OpEq:
			return cmp == 0, true
		case OpNe:
			return cmp != 0, true
		case OpLt:
			return cmp < 0, true
		case OpLte:
			return cmp <= 0, true
		case OpGt:
			return cmp > 0, true
		default:
			return cmp >= 0, true
		}
	}
	return false, false
}

// staticValue resolves literal operands. Params never appear in parsed
// client filters, so they are treated as unknown rather than resolved.
func staticValue(e Expr) (any, bool) {
	if literal, ok := e.(*Literal); ok {
		return literal.Value, true
	}
	return nil, false
}

// fieldValue reads a top-level field or a dotted JSON path (meta.author)
// from a decoded record. Missing paths yield nil.
func fieldValue(record map[string]any, path string) any {
	parts := strings.Split(path, ".")
	value, ok := record[parts[0]]
	if !ok {
		return nil
	}
	for _, part := range parts[1:] {
		object, ok := value.(map[string]any)
		if !ok {
			return nil
		}
		value, ok = object[part]
		if !ok {
			return nil
		}
	}
	return value
}

// compareValues compares two record/literal values, reporting whether they
// are comparable at all. It understands the exported record types (bool,
// int64, float64, string, JSON numbers, timestamps) and coerces RFC3339
// strings against millisecond timestamps the way coerceValue does for SQL.
func compareValues(a, b any) (int, bool) {
	if a == nil || b == nil {
		return 0, false
	}
	a = normalizeTimeValue(a)
	b = normalizeTimeValue(b)

	if ab, ok := bool01(a); ok {
		if bb, ok := bool01(b); ok {
			switch {
			case ab == bb:
				return 0, true
			case ab < bb:
				return -1, true
			default:
				return 1, true
			}
		}
	}
	if cmp, ok := compareNumbers(a, b); ok {
		return cmp, true
	}
	if as, ok := a.(string); ok {
		if bs, ok := b.(string); ok {
			return strings.Compare(as, bs), true
		}
		if bn, ok := toFloat(b); ok {
			if ms, ok := parseTimestampMillis(as); ok {
				return compareFloat(float64(ms), bn), true
			}
		}
	}
	if bs, ok := b.(string); ok {
		if an, ok := toFloat(a); ok {
			if ms, ok := parseTimestampMillis(bs); ok {
				return compareFloat(an, float64(ms)), true
			}
		}
	}
	if ab, ok := a.([]byte); ok {
		if bb, ok := b.([]byte); ok {
			return strings.Compare(string(ab), string(bb)), true
		}
	}
	return 0, false
}

func normalizeTimeValue(v any) any {
	if t, ok := v.(time.Time); ok {
		return t.UTC().UnixMilli()
	}
	return v
}

func bool01(v any) (int64, bool) {
	switch x := v.(type) {
	case bool:
		if x {
			return 1, true
		}
		return 0, true
	case int64:
		if x == 0 || x == 1 {
			return x, true
		}
	case float64:
		if x == 0 || x == 1 {
			return int64(x), true
		}
	case json.Number:
		if n, err := x.Int64(); err == nil && (n == 0 || n == 1) {
			return n, true
		}
	}
	return 0, false
}

func compareNumbers(a, b any) (int, bool) {
	ai, aInt := toInt(a)
	bi, bInt := toInt(b)
	if aInt && bInt {
		switch {
		case ai == bi:
			return 0, true
		case ai < bi:
			return -1, true
		default:
			return 1, true
		}
	}
	af, aOK := toFloat(a)
	bf, bOK := toFloat(b)
	if aOK && bOK {
		return compareFloat(af, bf), true
	}
	return 0, false
}

func compareFloat(a, b float64) int {
	switch {
	case a == b:
		return 0
	case a < b:
		return -1
	default:
		return 1
	}
}

func toInt(v any) (int64, bool) {
	switch x := v.(type) {
	case int:
		return int64(x), true
	case int64:
		return x, true
	case json.Number:
		n, err := x.Int64()
		return n, err == nil
	}
	return 0, false
}

func toFloat(v any) (float64, bool) {
	switch x := v.(type) {
	case int:
		return float64(x), true
	case int64:
		return float64(x), true
	case float64:
		return x, true
	case json.Number:
		f, err := x.Float64()
		return f, err == nil
	}
	return 0, false
}

func parseTimestampMillis(s string) (int64, bool) {
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339, "2006-01-02"} {
		if parsed, err := time.Parse(layout, s); err == nil {
			return parsed.UTC().UnixMilli(), true
		}
	}
	return 0, false
}

// foldASCII folds ASCII letters only, mirroring SQLite LIKE's case rules
// (case-insensitive for ASCII, exact for everything else).
func foldASCII(s string) string {
	b := []byte(s)
	changed := false
	for i, c := range b {
		if c >= 'A' && c <= 'Z' {
			b[i] = c + ('a' - 'A')
			changed = true
		}
	}
	if !changed {
		return s
	}
	return string(b)
}
