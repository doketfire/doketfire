package queryv1

import (
	"fmt"
	"strconv"
	"strings"
)

const (
	maxFilterBytes = 16 * 1024
	maxConditions  = 64
	maxInList      = 200
	maxDepth       = 32
)

// ParseError describes a syntax or complexity error in a filter.
type ParseError struct {
	Pos     int    `json:"pos"`
	Message string `json:"message"`
}

func (e *ParseError) Error() string {
	return fmt.Sprintf("filter error at byte %d: %s", e.Pos, e.Message)
}

type parser struct {
	lex        *lexer
	cur        token
	err        error
	conditions int
	depth      int
}

// ParseFilter compiles a filter string into an AST. An empty filter returns a
// true literal so callers can combine it with policy predicates without a
// special case.
func ParseFilter(input string) (Expr, error) {
	if strings.TrimSpace(input) == "" {
		return &Literal{Value: true}, nil
	}
	if len(input) > maxFilterBytes {
		return nil, &ParseError{Message: fmt.Sprintf("filter exceeds %d bytes", maxFilterBytes)}
	}

	p := &parser{lex: &lexer{input: input}}
	p.advance()
	if p.err != nil {
		return nil, p.err
	}
	n, err := p.parseOr()
	if err != nil {
		return nil, err
	}
	if p.err != nil {
		return nil, p.err
	}
	if p.cur.typ != tokEOF {
		return nil, p.errorf("unexpected %s after expression", p.cur)
	}
	return n, nil
}

func (p *parser) advance() {
	if p.err != nil {
		return
	}
	t, err := p.lex.next()
	if err != nil {
		p.err = err
		return
	}
	p.cur = t
}

func (p *parser) errorf(format string, args ...any) error {
	return &ParseError{Pos: p.cur.pos, Message: fmt.Sprintf(format, args...)}
}

func (p *parser) parseOr() (Expr, error) {
	left, err := p.parseAnd()
	if err != nil {
		return nil, err
	}
	for p.cur.typ == tokOr {
		p.advance()
		right, err := p.parseAnd()
		if err != nil {
			return nil, err
		}
		left = &Binary{Op: OpOr, Left: left, Right: right}
	}
	return left, nil
}

func (p *parser) parseAnd() (Expr, error) {
	left, err := p.parseNot()
	if err != nil {
		return nil, err
	}
	for p.cur.typ == tokAnd {
		p.advance()
		right, err := p.parseNot()
		if err != nil {
			return nil, err
		}
		left = &Binary{Op: OpAnd, Left: left, Right: right}
	}
	return left, nil
}

func (p *parser) parseNot() (Expr, error) {
	if p.cur.typ != tokNot {
		return p.parsePrimary()
	}
	p.depth++
	if p.depth > maxDepth {
		return nil, p.errorf("expression is too deeply nested (max %d)", maxDepth)
	}
	defer func() { p.depth-- }()

	p.advance()
	n, err := p.parseNot()
	if err != nil {
		return nil, err
	}
	return &Unary{Op: OpNot, Expr: n}, nil
}

func (p *parser) parsePrimary() (Expr, error) {
	if p.cur.typ != tokLParen {
		return p.parseComparison()
	}
	p.depth++
	if p.depth > maxDepth {
		return nil, p.errorf("expression is too deeply nested (max %d)", maxDepth)
	}
	defer func() { p.depth-- }()

	p.advance()
	n, err := p.parseOr()
	if err != nil {
		return nil, err
	}
	if p.cur.typ != tokRParen {
		return nil, p.errorf("expected ')' but found %s", p.cur)
	}
	p.advance()
	return n, nil
}

func (p *parser) parseComparison() (Expr, error) {
	if p.err != nil {
		return nil, p.err
	}
	if p.cur.typ != tokIdent {
		return nil, p.errorf("expected a field path but found %s", p.cur)
	}
	path := p.cur.text
	p.advance()
	for p.cur.typ == tokDot {
		p.advance()
		if p.cur.typ != tokIdent {
			return nil, p.errorf("expected field name after '.' but found %s", p.cur)
		}
		path += "." + p.cur.text
		p.advance()
	}

	p.conditions++
	if p.conditions > maxConditions {
		return nil, p.errorf("too many conditions (max %d)", maxConditions)
	}

	if p.cur.typ == tokIsNull {
		p.advance()
		return &Unary{Op: OpIsNull, Expr: &Field{Path: path}}, nil
	}

	var op Op
	switch p.cur.typ {
	case tokEq:
		op = OpEq
	case tokNe:
		op = OpNe
	case tokGt:
		op = OpGt
	case tokGe:
		op = OpGte
	case tokLt:
		op = OpLt
	case tokLe:
		op = OpLte
	case tokTilde:
		op = OpLike
	case tokIn:
		op = OpIn
	case tokContains:
		op = OpContains
	case tokStartsWith:
		op = OpStartsWith
	default:
		return nil, p.errorf("expected a comparison operator after %s, found %s", path, p.cur)
	}
	p.advance()

	left := &Field{Path: path}
	if op == OpIn {
		list, err := p.parseList()
		if err != nil {
			return nil, err
		}
		return &Binary{Op: op, Left: left, Right: list}, nil
	}

	right, err := p.parseValue()
	if err != nil {
		return nil, err
	}
	return &Binary{Op: op, Left: left, Right: right}, nil
}

func (p *parser) parseList() (Expr, error) {
	if p.err != nil {
		return nil, p.err
	}
	if p.cur.typ != tokLBracket {
		return nil, p.errorf("expected '[' after in, found %s", p.cur)
	}
	p.advance()

	list := &List{}
	for p.cur.typ != tokRBracket {
		if len(list.Values) >= maxInList {
			return nil, p.errorf("in list exceeds %d values", maxInList)
		}
		v, err := p.parseValue()
		if err != nil {
			return nil, err
		}
		list.Values = append(list.Values, v)
		if p.cur.typ == tokComma {
			p.advance()
			continue
		}
		if p.cur.typ != tokRBracket {
			return nil, p.errorf("expected ',' or ']' in list, found %s", p.cur)
		}
	}
	if len(list.Values) == 0 {
		return nil, p.errorf("in list cannot be empty")
	}
	p.advance()
	return list, nil
}

func (p *parser) parseValue() (Expr, error) {
	if p.err != nil {
		return nil, p.err
	}
	switch p.cur.typ {
	case tokString:
		v := p.cur.text
		p.advance()
		return &Literal{Value: v}, nil
	case tokNumber:
		text := p.cur.text
		p.advance()
		if !strings.ContainsAny(text, ".eE") {
			if n, err := strconv.ParseInt(text, 10, 64); err == nil {
				return &Literal{Value: n}, nil
			}
		}
		f, err := strconv.ParseFloat(text, 64)
		if err != nil {
			return nil, p.errorf("invalid number %q", text)
		}
		return &Literal{Value: f}, nil
	case tokTrue:
		p.advance()
		return &Literal{Value: true}, nil
	case tokFalse:
		p.advance()
		return &Literal{Value: false}, nil
	case tokNull:
		p.advance()
		return &Literal{Value: nil}, nil
	default:
		return nil, p.errorf("expected a value but found %s", p.cur)
	}
}
