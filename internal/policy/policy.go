// Package policy compiles collection and field CEL rules into query
// predicates and row-level programs. It implements the v1 deny-by-default
// authorization model: a missing rule never allows an action.
package policy

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"cel.dev/cel-go/cel"
	exprpb "google.golang.org/genproto/googleapis/api/expr/v1alpha1"

	"github.com/doketfire/doketfire/internal/apperr"
	"github.com/doketfire/doketfire/internal/authn"
	"github.com/doketfire/doketfire/internal/query"
	"github.com/doketfire/doketfire/internal/schema"
)

// ErrDenied means the principal has no rule granting the requested action.
var ErrDenied = errors.New("policy: denied")

type ruleKey struct {
	table  string
	action schema.Action
}

type colKey struct {
	table  string
	field  string
	action string
}

type compiledRule struct {
	source  string
	ast     *cel.Ast
	expr    *exprpb.Expr
	program cel.Program
}

// Engine holds the CEL environment and every compiled rule in the schema.
type Engine struct {
	schema  *schema.Schema
	env     *cel.Env
	rules   map[ruleKey]*compiledRule
	columns map[colKey]*compiledRule
}

// New compiles every table and field permission. Invalid CEL, a non-boolean
// rule or an unsupported node fails startup instead of failing a request.
func New(s *schema.Schema) (*Engine, error) {
	if s == nil {
		return nil, fmt.Errorf("policy: nil schema")
	}
	if err := s.Validate(); err != nil {
		return nil, fmt.Errorf("policy: invalid schema: %w", err)
	}
	env, err := cel.NewEnv(
		cel.Variable("request", cel.DynType),
		cel.Variable("resource", cel.DynType),
		cel.Variable("input", cel.DynType),
		cel.Variable("now", cel.TimestampType),
	)
	if err != nil {
		return nil, fmt.Errorf("policy: create CEL environment: %w", err)
	}

	e := &Engine{
		schema:  s,
		env:     env,
		rules:   make(map[ruleKey]*compiledRule),
		columns: make(map[colKey]*compiledRule),
	}
	probe := authn.Principal{
		ID:     "policy-probe",
		Email:  "probe@doketfire.invalid",
		Role:   "probe",
		Scopes: []string{"probe"},
	}

	for _, t := range s.Tables {
		for action, source := range t.Permissions {
			rule, err := e.compile(source)
			if err != nil {
				return nil, fmt.Errorf("policy: table %q action %q: %w", t.Name, action, err)
			}
			if rule == nil {
				continue
			}
			e.rules[ruleKey{table: t.Name, action: action}] = rule
			if isListAction(action) {
				if _, err := convert(rule.expr, t, probe, time.Now().UTC(), true); err != nil {
					return nil, fmt.Errorf("policy: table %q action %q: %w", t.Name, action, err)
				}
			}
		}
		for _, f := range t.Fields {
			for action, source := range f.Permissions {
				rule, err := e.compile(source)
				if err != nil {
					return nil, fmt.Errorf("policy: table %q field %q rule %q: %w", t.Name, f.Name, action, err)
				}
				if rule == nil {
					continue
				}
				e.columns[colKey{table: t.Name, field: f.Name, action: action}] = rule
				if action == "read" {
					if _, err := convert(rule.expr, t, probe, time.Now().UTC(), true); err != nil {
						return nil, fmt.Errorf("policy: table %q field %q rule %q: %w", t.Name, f.Name, action, err)
					}
				}
			}
		}
	}
	return e, nil
}

func (e *Engine) compile(source string) (*compiledRule, error) {
	source = strings.TrimSpace(source)
	if source == "" {
		return nil, nil
	}
	ast, issues := e.env.Compile(source)
	if issues != nil && issues.Err() != nil {
		return nil, issues.Err()
	}
	if !ast.OutputType().IsExactType(cel.BoolType) {
		return nil, fmt.Errorf("rule must return bool, got %s", ast.OutputType())
	}
	program, err := e.env.Program(ast)
	if err != nil {
		return nil, err
	}
	checked, err := cel.AstToCheckedExpr(ast)
	if err != nil {
		return nil, err
	}
	return &compiledRule{source: source, ast: ast, expr: checked.GetExpr(), program: program}, nil
}

func isListAction(action schema.Action) bool {
	switch action {
	case schema.ActionList, schema.ActionCount, schema.ActionAggregate:
		return true
	default:
		return false
	}
}

// ListPolicy is the predicate and field visibility for one list, count or
// aggregate request.
type ListPolicy struct {
	Filter       query.Expr
	FilterFields []string
	Hash         string
}

// CompileList builds the list policy for a principal.
func (e *Engine) CompileList(t *schema.Table, p authn.Principal) (ListPolicy, error) {
	return e.compileListPolicy(schema.ActionList, t, p)
}

// CompileCount builds the policy for COUNT. It requires its own count rule;
// list is not silently reused.
func (e *Engine) CompileCount(t *schema.Table, p authn.Principal) (ListPolicy, error) {
	return e.compileListPolicy(schema.ActionCount, t, p)
}

// CompileAggregate builds the policy for aggregates. It requires its own
// aggregate rule.
func (e *Engine) CompileAggregate(t *schema.Table, p authn.Principal) (ListPolicy, error) {
	return e.compileListPolicy(schema.ActionAggregate, t, p)
}

func (e *Engine) compileListPolicy(action schema.Action, t *schema.Table, p authn.Principal) (ListPolicy, error) {
	if t == nil {
		return ListPolicy{}, fmt.Errorf("policy: nil table")
	}
	rule := e.rules[ruleKey{table: t.Name, action: action}]
	if rule == nil {
		return ListPolicy{}, ErrDenied
	}
	filter, err := convert(rule.expr, t, p, time.Now().UTC(), false)
	if err != nil {
		return ListPolicy{}, fmt.Errorf("policy: %s.%s: %w", t.Name, action, err)
	}
	fields, err := e.filterableFields(t, p)
	if err != nil {
		return ListPolicy{}, err
	}
	return ListPolicy{
		Filter:       filter,
		FilterFields: fields,
		Hash:         policyHash(t.Name, string(action), rule.source, p, fields),
	}, nil
}

// filterableFields returns nil when no field read rules exist. Otherwise it
// returns the fields whose read rule is statically true for the principal.
// Dynamic rules are masked in responses and cannot be filtered or sorted.
func (e *Engine) filterableFields(t *schema.Table, p authn.Principal) ([]string, error) {
	restricted := false
	for _, f := range t.Fields {
		if _, ok := e.columns[colKey{table: t.Name, field: f.Name, action: "read"}]; ok {
			restricted = true
			break
		}
	}
	if !restricted {
		return nil, nil
	}

	allowed := make([]string, 0, len(t.Fields)+4)
	allowed = append(allowed, systemFields...)
	for _, f := range t.Fields {
		rule := e.columns[colKey{table: t.Name, field: f.Name, action: "read"}]
		if rule == nil {
			allowed = append(allowed, f.Name)
			continue
		}
		expr, err := convert(rule.expr, t, p, time.Now().UTC(), false)
		if err != nil {
			return nil, fmt.Errorf("policy: %s.%s read: %w", t.Name, f.Name, err)
		}
		if literal, ok := expr.(*query.Literal); ok {
			if value, ok := literal.Value.(bool); ok && value {
				allowed = append(allowed, f.Name)
			}
		}
	}
	sort.Strings(allowed)
	return allowed, nil
}

// PolicyHash binds a cursor to the exact rule and principal that produced it.
func policyHash(table, action, source string, p authn.Principal, fields []string) string {
	h := sha256.New()
	for _, part := range []string{table, action, source, p.ID, p.Role} {
		_, _ = h.Write([]byte(part))
		_, _ = h.Write([]byte{0})
	}
	for _, field := range fields {
		_, _ = h.Write([]byte(field))
		_, _ = h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}

// Allow evaluates one row-level rule. A missing rule denies; an evaluation
// error also denies.
func (e *Engine) Allow(action schema.Action, t *schema.Table, p authn.Principal, resource, input map[string]any) (bool, error) {
	if t == nil {
		return false, fmt.Errorf("policy: nil table")
	}
	rule := e.rules[ruleKey{table: t.Name, action: action}]
	if rule == nil {
		return false, nil
	}
	return e.eval(rule, p, resource, input)
}

func (e *Engine) eval(rule *compiledRule, p authn.Principal, resource, input map[string]any) (bool, error) {
	out, _, err := rule.program.Eval(map[string]any{
		"request":  requestContext(p),
		"resource": nilIfEmpty(resource),
		"input":    nilIfEmpty(input),
		"now":      time.Now().UTC(),
	})
	if err != nil {
		return false, err
	}
	allowed, ok := out.Value().(bool)
	if !ok {
		return false, fmt.Errorf("policy: rule did not return bool")
	}
	return allowed, nil
}

// Test compiles and evaluates an arbitrary rule with a synthetic context. It
// is used by the admin rule tester; an empty rule allows the operation.
func (e *Engine) Test(source string, p authn.Principal, resource, body, queryCtx map[string]any) (bool, error) {
	rule, err := e.compile(source)
	if err != nil {
		return false, err
	}
	if rule == nil {
		return true, nil
	}
	request := requestContext(p)
	if body != nil {
		request["body"] = body
	}
	if queryCtx != nil {
		request["query"] = queryCtx
	}
	out, _, err := rule.program.Eval(map[string]any{
		"request":  request,
		"resource": nilIfEmpty(resource),
		"input":    nilIfEmpty(body),
		"now":      time.Now().UTC(),
	})
	if err != nil {
		return false, err
	}
	allowed, ok := out.Value().(bool)
	if !ok {
		return false, fmt.Errorf("policy: rule did not return bool")
	}
	return allowed, nil
}

// AuthorizeWrite checks the collection action and every field write rule for
// the supplied input. It is called inside the write transaction so a denial
// rolls the whole operation back.
func (e *Engine) AuthorizeWrite(action schema.Action, t *schema.Table, p authn.Principal, existing, input, record map[string]any) error {
	resource := existing
	if action == schema.ActionCreate && resource == nil {
		resource = record
	}
	allowed, err := e.Allow(action, t, p, resource, input)
	if err != nil {
		return apperr.E("policy.write", apperr.CodeInternal, "policy evaluation failed", err)
	}
	if !allowed {
		return apperr.E("policy.write", apperr.CodeForbidden, "operation not allowed", nil)
	}
	if action != schema.ActionCreate && action != schema.ActionUpdate {
		return nil
	}

	names := make([]string, 0, len(input))
	for name := range input {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		rule := e.columns[colKey{table: t.Name, field: name, action: "write"}]
		if rule == nil {
			continue
		}
		allowed, err := e.eval(rule, p, resource, input)
		if err != nil {
			return apperr.E("policy.write", apperr.CodeInternal, "policy evaluation failed", err)
		}
		if !allowed {
			return apperr.E("policy.write", apperr.CodeForbidden, "field is not writable", nil).
				WithDetail("field", name)
		}
	}
	return nil
}

// Project removes fields whose read rule denies the principal for this row.
// Evaluation errors deny the field, never the whole response.
func (e *Engine) Project(t *schema.Table, p authn.Principal, record map[string]any) (map[string]any, error) {
	if t == nil {
		return nil, fmt.Errorf("policy: nil table")
	}
	out := make(map[string]any, len(record))
	for name, value := range record {
		if isSystemField(name) {
			out[name] = value
			continue
		}
		rule := e.columns[colKey{table: t.Name, field: name, action: "read"}]
		if rule == nil {
			out[name] = value
			continue
		}
		allowed, err := e.eval(rule, p, record, nil)
		if err != nil || !allowed {
			continue
		}
		out[name] = value
	}
	return out, nil
}

// CanRead evaluates the collection read rule for one row.
func (e *Engine) CanRead(t *schema.Table, p authn.Principal, record map[string]any) (bool, error) {
	return e.Allow(schema.ActionRead, t, p, record, nil)
}

var systemFields = []string{"id", "created_at", "updated_at", "version"}

func isSystemField(name string) bool {
	for _, field := range systemFields {
		if name == field {
			return true
		}
	}
	return false
}

func nilIfEmpty(m map[string]any) any {
	if m == nil {
		return nil
	}
	return m
}
