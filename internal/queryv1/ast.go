// Package queryv1 implements the v1.0 filter language and SQLite query
// compiler. It lives next to the v0.x package query while both engines coexist;
// once v0.x is removed this package can take the query name.
package queryv1

import (
	"fmt"
	"strings"
)

// Op is a filter operator.
type Op string

const (
	OpEq         Op = "eq"
	OpNe         Op = "ne"
	OpLt         Op = "lt"
	OpLte        Op = "lte"
	OpGt         Op = "gt"
	OpGte        Op = "gte"
	OpLike       Op = "like"
	OpIn         Op = "in"
	OpContains   Op = "contains"
	OpStartsWith Op = "starts_with"
	OpEndsWith   Op = "ends_with"
	OpIsNull     Op = "is_null"
	OpAnd        Op = "and"
	OpOr         Op = "or"
	OpNot        Op = "not"
)

// Expr is a filter expression node.
type Expr interface {
	exprNode()
	String() string
}

// Binary combines two expressions. Logical operators use Left and Right;
// comparisons use Left as a field and Right as a literal, list or param.
type Binary struct {
	Op    Op
	Left  Expr
	Right Expr
}

func (*Binary) exprNode() {}
func (n *Binary) String() string {
	return fmt.Sprintf("(%s %s %s)", n.Left, n.Op, n.Right)
}

// Unary is a prefix or postfix operator.
type Unary struct {
	Op   Op
	Expr Expr
}

func (*Unary) exprNode() {}
func (n *Unary) String() string {
	if n.Op == OpIsNull {
		return fmt.Sprintf("(%s IS NULL)", n.Expr)
	}
	return fmt.Sprintf("(%s %s)", n.Op, n.Expr)
}

// Field references a column or a JSON path such as metadata.author.
type Field struct {
	Path string
}

func (*Field) exprNode()        {}
func (n *Field) String() string { return n.Path }

// Literal is a constant value.
type Literal struct {
	Value any
}

func (*Literal) exprNode() {}
func (n *Literal) String() string {
	switch v := n.Value.(type) {
	case string:
		return fmt.Sprintf("%q", v)
	case nil:
		return "null"
	default:
		return fmt.Sprint(v)
	}
}

// List is the right-hand side of an IN expression.
type List struct {
	Values []Expr
}

func (*List) exprNode() {}
func (n *List) String() string {
	parts := make([]string, len(n.Values))
	for i, v := range n.Values {
		parts[i] = v.String()
	}
	return "[" + strings.Join(parts, ", ") + "]"
}

// Sort is one ORDER BY term.
type Sort struct {
	Field string
	Desc  bool
}

// Param is a named value supplied by the caller. It is used by policy
// compilation and is never produced by the filter parser.
type Param struct {
	Name string
}

func (*Param) exprNode()        {}
func (n *Param) String() string { return ":" + n.Name }

// And combines two expressions, ignoring nil sides.
func And(a, b Expr) Expr {
	if a == nil {
		return b
	}
	if b == nil {
		return a
	}
	return &Binary{Op: OpAnd, Left: a, Right: b}
}

// Or combines two expressions, ignoring nil sides.
func Or(a, b Expr) Expr {
	if a == nil {
		return b
	}
	if b == nil {
		return a
	}
	return &Binary{Op: OpOr, Left: a, Right: b}
}
