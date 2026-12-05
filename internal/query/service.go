package query

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/doketfire/doketfire/internal/apperr"
	"github.com/doketfire/doketfire/internal/schema"
	"github.com/doketfire/doketfire/internal/store"
)

const (
	DefaultLimit     = 50
	DefaultMaxLimit  = 500
	DefaultTimeout   = 5 * time.Second
	DefaultCursorTTL = 24 * time.Hour
)

// Options configures a query Service.
type Options struct {
	DefaultLimit int
	MaxLimit     int
	Timeout      time.Duration
	CursorSecret []byte
	CursorTTL    time.Duration
}

// Service executes v1 collection queries against SQLite.
type Service struct {
	db      store.DB
	schema  *schema.Schema
	opts    Options
	cursors *CursorCodec
}

// New creates a query service. When CursorSecret is empty a random secret is
// generated for the lifetime of the process.
func New(db store.DB, sch *schema.Schema, opts Options) (*Service, error) {
	if db == nil {
		return nil, fmt.Errorf("query: nil db")
	}
	if sch == nil {
		return nil, fmt.Errorf("query: nil schema")
	}

	opts, err := normalizeOptions(opts)
	if err != nil {
		return nil, err
	}
	if len(opts.CursorSecret) == 0 {
		secret := make([]byte, 32)
		if _, err := rand.Read(secret); err != nil {
			return nil, fmt.Errorf("query: generate cursor secret: %w", err)
		}
		opts.CursorSecret = secret
	}
	codec, err := NewCursorCodec(opts.CursorSecret, opts.CursorTTL)
	if err != nil {
		return nil, err
	}
	return &Service{db: db, schema: sch, opts: opts, cursors: codec}, nil
}

// WithSchema creates a service for a new immutable schema while preserving
// this service's database, limits and cursor signing key.
func (s *Service) WithSchema(sch *schema.Schema) (*Service, error) {
	if s == nil {
		return nil, fmt.Errorf("query: nil service")
	}
	return New(s.db, sch, s.opts)
}

func normalizeOptions(opts Options) (Options, error) {
	if opts.DefaultLimit <= 0 {
		opts.DefaultLimit = DefaultLimit
	}
	if opts.MaxLimit <= 0 {
		opts.MaxLimit = DefaultMaxLimit
	}
	if opts.MaxLimit < opts.DefaultLimit {
		return Options{}, fmt.Errorf("query: max limit cannot be lower than default limit")
	}
	if opts.Timeout < 0 {
		return Options{}, fmt.Errorf("query: timeout cannot be negative")
	}
	if opts.Timeout == 0 {
		opts.Timeout = DefaultTimeout
	}
	if opts.CursorTTL < 0 {
		return Options{}, fmt.Errorf("query: cursor ttl cannot be negative")
	}
	if opts.CursorTTL == 0 {
		opts.CursorTTL = DefaultCursorTTL
	}
	return opts, nil
}

// ListRequest is one page request. Filter uses the v1 filter language; Sort is
// a single field with an optional "-" prefix; Fields is a comma-separated
// projection.
//
// Policy is ANDed with Filter before compiling SQL; it is never applied after
// pagination. Params supplies values referenced by Policy. FilterFields, when
// non-nil, restricts which fields the caller may filter, sort and project by.
// PolicyHash binds the cursor to the policy that produced it.
type ListRequest struct {
	Collection   string
	Filter       string
	Sort         string
	Fields       string
	Cursor       string
	Limit        int
	Policy       Expr
	Params       map[string]any
	FilterFields []string
	PolicyHash   string
}

// Page is one page of records plus an opaque next cursor.
type Page struct {
	Records    []map[string]any `json:"records"`
	NextCursor string           `json:"next_cursor,omitempty"`
}

// List returns one page of a collection.
func (s *Service) List(ctx context.Context, req ListRequest) (Page, error) {
	t, ok := s.schema.Table(req.Collection)
	if !ok {
		return Page{}, apperr.E("query.list", apperr.CodeNotFound, "collection not found", nil)
	}

	filter, err := ParseFilter(req.Filter)
	if err != nil {
		return Page{}, apperr.E("query.list", apperr.CodeValidation, "invalid filter", err)
	}
	if err := ValidateFields(filter, req.FilterFields); err != nil {
		return Page{}, apperr.E("query.list", apperr.CodeValidation, "filter is not allowed", err)
	}
	sorts, err := parseSort(req.Sort)
	if err != nil {
		return Page{}, apperr.E("query.list", apperr.CodeValidation, "invalid sort", err)
	}
	sorts, err = NormalizeSort(t, sorts)
	if err != nil {
		return Page{}, apperr.E("query.list", apperr.CodeValidation, "invalid sort", err)
	}
	if !fieldAllowed(sorts[0].Field, req.FilterFields) {
		return Page{}, apperr.E("query.list", apperr.CodeValidation, "sort is not allowed", nil).
			WithDetail("field", sorts[0].Field)
	}
	limit, err := s.limit(req.Limit)
	if err != nil {
		return Page{}, apperr.E("query.list", apperr.CodeValidation, "invalid limit", err)
	}
	fields, err := parseFields(req.Fields)
	if err != nil {
		return Page{}, apperr.E("query.list", apperr.CodeValidation, "invalid fields", err)
	}
	projection := fields
	sortField := sorts[0].Field
	if projection != nil && !contains(projection, sortField) {
		projection = append(append([]string(nil), projection...), sortField)
	}

	var cursor *Cursor
	if req.Cursor != "" {
		decoded, err := s.cursors.Decode(req.Cursor)
		if err != nil {
			return Page{}, apperr.E("query.list", apperr.CodeValidation, "invalid cursor", err)
		}
		if decoded.Table != req.Collection ||
			decoded.FilterHash != FilterHash(req.Filter) ||
			decoded.PolicyHash != req.PolicyHash ||
			decoded.SortField != sortField ||
			decoded.Desc != sorts[0].Desc {
			return Page{}, apperr.E("query.list", apperr.CodeValidation, "invalid cursor", ErrInvalidCursor)
		}
		values, err := normalizeCursorValues(t, sortField, decoded.Values)
		if err != nil {
			return Page{}, apperr.E("query.list", apperr.CodeValidation, "invalid cursor", err)
		}
		decoded.Values = values
		cursor = &decoded
	}

	plan, err := CompileList(t, ListOptions{
		Filter:     And(filter, req.Policy),
		Sort:       sorts,
		Limit:      limit,
		Projection: projection,
		Cursor:     cursor,
		Params:     req.Params,
	})
	if err != nil {
		return Page{}, apperr.E("query.list", apperr.CodeValidation, "invalid query", err)
	}

	raw, err := s.queryRows(ctx, plan)
	if err != nil {
		return Page{}, err
	}

	hasNext := len(raw) > limit
	if hasNext {
		raw = raw[:limit]
	}

	records := make([]map[string]any, 0, len(raw))
	for _, row := range raw {
		rec, err := DecodeRecord(t, row)
		if err != nil {
			return Page{}, apperr.E("query.list", apperr.CodeInternal, "decode failed", err)
		}
		if fields != nil && sortField != "id" && !contains(fields, sortField) {
			delete(rec, sortField)
		}
		records = append(records, rec)
	}

	page := Page{Records: records}
	if hasNext && len(raw) > 0 {
		last := raw[len(raw)-1]
		values, err := cursorValues(last, sortField)
		if err != nil {
			return Page{}, apperr.E("query.list", apperr.CodeInternal, "cursor failed", err)
		}
		next, err := s.cursors.Encode(Cursor{
			Table:      req.Collection,
			FilterHash: FilterHash(req.Filter),
			PolicyHash: req.PolicyHash,
			SortField:  sortField,
			Desc:       sorts[0].Desc,
			Values:     values,
		})
		if err != nil {
			return Page{}, apperr.E("query.list", apperr.CodeInternal, "cursor failed", err)
		}
		page.NextCursor = next
	}
	return page, nil
}

// GetRequest fetches one record by id.
type GetRequest struct {
	Collection string
	ID         string
	Fields     string
}

// Get returns one record or a not_found application error.
func (s *Service) Get(ctx context.Context, req GetRequest) (map[string]any, error) {
	t, ok := s.schema.Table(req.Collection)
	if !ok {
		return nil, apperr.E("query.get", apperr.CodeNotFound, "collection not found", nil)
	}
	fields, err := parseFields(req.Fields)
	if err != nil {
		return nil, apperr.E("query.get", apperr.CodeValidation, "invalid fields", err)
	}
	plan, err := CompileGet(t, fields, req.ID)
	if err != nil {
		return nil, apperr.E("query.get", apperr.CodeValidation, "invalid query", err)
	}
	raw, err := s.queryRows(ctx, plan)
	if err != nil {
		return nil, err
	}
	if len(raw) == 0 {
		return nil, apperr.E("query.get", apperr.CodeNotFound, "record not found", nil)
	}
	rec, err := DecodeRecord(t, raw[0])
	if err != nil {
		return nil, apperr.E("query.get", apperr.CodeInternal, "decode failed", err)
	}
	return rec, nil
}

func (s *Service) queryRows(ctx context.Context, plan Plan) ([]map[string]any, error) {
	ctx, cancel := context.WithTimeout(ctx, s.opts.Timeout)
	defer cancel()

	rows, err := s.db.QueryContext(ctx, plan.SQL, plan.Args...)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return nil, apperr.E("query", apperr.CodeQueryTimeout, "query timed out", err)
		}
		return nil, apperr.E("query", apperr.CodeInternal, "query failed", err)
	}
	out, err := store.ScanRows(rows)
	if err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return nil, apperr.E("query", apperr.CodeQueryTimeout, "query timed out", err)
		}
		return nil, apperr.E("query", apperr.CodeInternal, "query failed", err)
	}
	return out, nil
}

func (s *Service) limit(v int) (int, error) {
	if v < 0 {
		return 0, fmt.Errorf("limit cannot be negative")
	}
	if v == 0 {
		return s.opts.DefaultLimit, nil
	}
	if v > s.opts.MaxLimit {
		return 0, fmt.Errorf("limit exceeds maximum %d", s.opts.MaxLimit)
	}
	return v, nil
}

func parseSort(input string) ([]Sort, error) {
	input = strings.TrimSpace(input)
	if input == "" {
		return nil, nil
	}
	parts := strings.Split(input, ",")
	if len(parts) > 1 {
		return nil, fmt.Errorf("v1 supports exactly one sort field")
	}
	field := strings.TrimSpace(parts[0])
	if field == "" {
		return nil, fmt.Errorf("empty sort field")
	}
	desc := false
	switch field[0] {
	case '-':
		desc = true
		field = field[1:]
	case '+':
		field = field[1:]
	}
	if field == "" {
		return nil, fmt.Errorf("empty sort field")
	}
	return []Sort{{Field: field, Desc: desc}}, nil
}

func parseFields(input string) ([]string, error) {
	input = strings.TrimSpace(input)
	if input == "" {
		return nil, nil
	}
	parts := strings.Split(input, ",")
	out := make([]string, 0, len(parts))
	seen := make(map[string]struct{}, len(parts))
	for _, part := range parts {
		field := strings.TrimSpace(part)
		if field == "" {
			return nil, fmt.Errorf("empty field")
		}
		if strings.Contains(field, ".") {
			return nil, fmt.Errorf("projection supports top-level fields only")
		}
		if _, ok := seen[field]; ok {
			continue
		}
		seen[field] = struct{}{}
		out = append(out, field)
	}
	return out, nil
}

func contains(values []string, target string) bool {
	for _, v := range values {
		if v == target {
			return true
		}
	}
	return false
}

func normalizeCursorValues(t *schema.Table, sortField string, values []any) ([]any, error) {
	info, err := lookupColumn(t, sortField)
	if err != nil {
		return nil, err
	}
	out := make([]any, len(values))
	for i, v := range values {
		if v == nil {
			return nil, fmt.Errorf("cursor value cannot be null")
		}
		// The second value is always the id tiebreaker and stays a string.
		if i == 1 {
			s, ok := v.(string)
			if !ok {
				return nil, fmt.Errorf("cursor id is not a string")
			}
			out[i] = s
			continue
		}
		switch info.Type {
		case schema.TypeInteger, schema.TypeTimestamp:
			n, err := toInt64(v)
			if err != nil {
				return nil, err
			}
			out[i] = n
		case schema.TypeReal:
			f, err := toFloat64(v)
			if err != nil {
				return nil, err
			}
			out[i] = f
		case schema.TypeBoolean:
			b, err := toBool(v)
			if err != nil {
				return nil, err
			}
			if b {
				out[i] = int64(1)
			} else {
				out[i] = int64(0)
			}
		case schema.TypeText, schema.TypeUUID, schema.TypeEnum:
			s, ok := v.(string)
			if !ok {
				return nil, fmt.Errorf("cursor value is not a string")
			}
			out[i] = s
		default:
			return nil, fmt.Errorf("cannot paginate by %s", info.Type)
		}
	}
	return out, nil
}

func cursorValues(row map[string]any, sortField string) ([]any, error) {
	if sortField == "id" {
		id, ok := row["id"]
		if !ok || id == nil {
			return nil, fmt.Errorf("row has no id")
		}
		return []any{id}, nil
	}
	value, ok := row[sortField]
	if !ok || value == nil {
		return nil, fmt.Errorf("row has no sort value %q", sortField)
	}
	id, ok := row["id"]
	if !ok || id == nil {
		return nil, fmt.Errorf("row has no id")
	}
	return []any{value, id}, nil
}
