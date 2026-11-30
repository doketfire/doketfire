package queryv1

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/doketfire/doketfire/internal/apperr"
	"github.com/doketfire/doketfire/internal/schema"
)

// CountRequest counts rows after applying the caller filter and policy. The
// policy predicate is part of the WHERE clause, never a post-filter.
type CountRequest struct {
	Collection   string
	Filter       string
	Policy       Expr
	Params       map[string]any
	FilterFields []string
}

// Count returns the number of rows visible under the policy.
func (s *Service) Count(ctx context.Context, req CountRequest) (int64, error) {
	t, ok := s.schema.Table(req.Collection)
	if !ok {
		return 0, apperr.E("query.count", apperr.CodeNotFound, "collection not found", nil)
	}
	filter, err := s.parseFilter(req.Collection, t, req.Filter, req.FilterFields, "query.count")
	if err != nil {
		return 0, err
	}
	plan, err := CompileCount(t, CountOptions{Filter: And(filter, req.Policy), Params: req.Params})
	if err != nil {
		return 0, apperr.E("query.count", apperr.CodeValidation, "invalid query", err)
	}

	ctx, cancel := context.WithTimeout(ctx, s.opts.Timeout)
	defer cancel()
	var count int64
	if err := s.db.QueryRowContext(ctx, plan.SQL, plan.Args...).Scan(&count); err != nil {
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return 0, apperr.E("query.count", apperr.CodeQueryTimeout, "query timed out", err)
		}
		return 0, apperr.E("query.count", apperr.CodeInternal, "query failed", err)
	}
	return count, nil
}

// AggregateRequest computes one aggregate over the rows visible under the
// policy. Function is one of count, sum, avg, min or max.
type AggregateRequest struct {
	Collection   string
	Filter       string
	Policy       Expr
	Params       map[string]any
	FilterFields []string
	Function     string
	Field        string
}

// AggregateResult carries the aggregate value and the number of visible rows.
type AggregateResult struct {
	Function string `json:"function"`
	Field    string `json:"field,omitempty"`
	Value    any    `json:"value"`
	Count    int64  `json:"count"`
}

// Aggregate computes a single aggregate after applying the policy to WHERE.
func (s *Service) Aggregate(ctx context.Context, req AggregateRequest) (AggregateResult, error) {
	t, ok := s.schema.Table(req.Collection)
	if !ok {
		return AggregateResult{}, apperr.E("query.aggregate", apperr.CodeNotFound, "collection not found", nil)
	}
	filter, err := s.parseFilter(req.Collection, t, req.Filter, req.FilterFields, "query.aggregate")
	if err != nil {
		return AggregateResult{}, err
	}
	if req.Field != "" && !fieldAllowed(req.Field, req.FilterFields) {
		return AggregateResult{}, apperr.E("query.aggregate", apperr.CodeValidation, "aggregate field is not readable", nil).
			WithDetail("field", req.Field)
	}
	plan, err := CompileAggregate(t, AggregateOptions{
		Filter:   And(filter, req.Policy),
		Params:   req.Params,
		Function: req.Function,
		Field:    req.Field,
	})
	if err != nil {
		return AggregateResult{}, apperr.E("query.aggregate", apperr.CodeValidation, "invalid aggregate", err)
	}

	ctx, cancel := context.WithTimeout(ctx, s.opts.Timeout)
	defer cancel()
	var value any
	var count int64
	if err := s.db.QueryRowContext(ctx, plan.SQL, plan.Args...).Scan(&value, &count); err != nil {
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return AggregateResult{}, apperr.E("query.aggregate", apperr.CodeQueryTimeout, "query timed out", err)
		}
		return AggregateResult{}, apperr.E("query.aggregate", apperr.CodeInternal, "query failed", err)
	}
	return AggregateResult{Function: strings.ToLower(req.Function), Field: req.Field, Value: value, Count: count}, nil
}

func (s *Service) parseFilter(collection string, t *schema.Table, raw string, allowed []string, op string) (Expr, error) {
	filter, err := ParseFilter(raw)
	if err != nil {
		return nil, apperr.E(op, apperr.CodeValidation, "invalid filter", err)
	}
	if err := ValidateFields(filter, allowed); err != nil {
		return nil, apperr.E(op, apperr.CodeValidation, "filter is not allowed", err)
	}
	return filter, nil
}

// CountOptions configures CompileCount.
type CountOptions struct {
	Filter Expr
	Params map[string]any
}

// CompileCount builds a parameterized COUNT(*) query.
func CompileCount(t *schema.Table, opts CountOptions) (Plan, error) {
	if t == nil {
		return Plan{}, fmt.Errorf("query: nil table")
	}
	c := &compiler{table: t, params: opts.Params}
	where, err := c.filter(opts.Filter)
	if err != nil {
		return Plan{}, err
	}
	sql := "SELECT COUNT(*) FROM " + schema.QuoteIdent(t.Name)
	if where != "" {
		sql += " WHERE " + where
	}
	return Plan{SQL: sql, Args: c.args}, nil
}

// AggregateOptions configures CompileAggregate.
type AggregateOptions struct {
	Filter   Expr
	Params   map[string]any
	Function string
	Field    string
}

var aggregateFunctions = map[string]struct{}{
	"count": {},
	"sum":   {},
	"avg":   {},
	"min":   {},
	"max":   {},
}

// CompileAggregate builds a parameterized aggregate plus COUNT(*) query.
func CompileAggregate(t *schema.Table, opts AggregateOptions) (Plan, error) {
	if t == nil {
		return Plan{}, fmt.Errorf("query: nil table")
	}
	fn := strings.ToLower(strings.TrimSpace(opts.Function))
	if _, ok := aggregateFunctions[fn]; !ok {
		return Plan{}, fmt.Errorf("query: unsupported aggregate %q", opts.Function)
	}
	if fn != "count" && opts.Field == "" {
		return Plan{}, fmt.Errorf("query: aggregate %q requires a field", fn)
	}

	c := &compiler{table: t, params: opts.Params}
	target := "*"
	if opts.Field != "" {
		col, info, err := c.column(opts.Field)
		if err != nil {
			return Plan{}, err
		}
		if err := aggregateFieldAllowed(fn, info.Type); err != nil {
			return Plan{}, err
		}
		target = col
	}

	where, err := c.filter(opts.Filter)
	if err != nil {
		return Plan{}, err
	}
	sql := "SELECT " + strings.ToUpper(fn) + "(" + target + "), COUNT(*) FROM " + schema.QuoteIdent(t.Name)
	if where != "" {
		sql += " WHERE " + where
	}
	return Plan{SQL: sql, Args: c.args}, nil
}

func aggregateFieldAllowed(fn string, t schema.FieldType) error {
	switch fn {
	case "sum", "avg":
		if t != schema.TypeInteger && t != schema.TypeReal {
			return fmt.Errorf("query: %s requires a numeric field, got %q", fn, t)
		}
	case "min", "max":
		switch t {
		case schema.TypeText, schema.TypeUUID, schema.TypeEnum, schema.TypeInteger, schema.TypeReal, schema.TypeTimestamp:
		default:
			return fmt.Errorf("query: %s does not support %q fields", fn, t)
		}
	}
	return nil
}
