package query

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/oklog/ulid/v2"

	"github.com/doketfire/doketfire/internal/apperr"
	"github.com/doketfire/doketfire/internal/schema"
	"github.com/doketfire/doketfire/internal/store"
)

// MaxBatchOperations bounds the size of a batch request.
const MaxBatchOperations = 100

// WriteAuthorizer is invoked inside the write transaction. Returning an error
// rolls the operation back. existing is nil for create; input is the caller
// payload; record is the final written row (nil for delete).
type WriteAuthorizer func(existing, input, record map[string]any) error

// CreateRequest holds the data for one new record.
type CreateRequest struct {
	Collection string
	Data       map[string]any
	// Authorize is called inside the transaction before commit.
	Authorize WriteAuthorizer
}

// UpdateRequest holds the data for one record update. A non-nil Version is
// checked against the stored version before writing (optimistic concurrency).
type UpdateRequest struct {
	Collection string
	ID         string
	Data       map[string]any
	Version    *int64
	// Authorize is called inside the transaction before commit.
	Authorize WriteAuthorizer
}

// UpsertRequest holds the data for an insert-or-update. If ID (or a non-empty
// string "id" in Data) identifies an existing record it is updated; otherwise
// a new record is created with that id. Without any id a new record is created
// with a generated id. A non-nil Version (or a "version" in Data when Version
// is nil) is checked against the stored version on the update path only.
type UpsertRequest struct {
	Collection string
	Data       map[string]any
	// ID optionally identifies the record. A non-empty Data["id"] is used
	// when ID is empty; supplying two different ids is a validation error.
	ID string
	// Version optionally enables optimistic concurrency on the update path.
	Version *int64
	// CreateAuthorize is called inside the transaction on the create path.
	CreateAuthorize WriteAuthorizer
	// UpdateAuthorize is called inside the transaction on the update path.
	UpdateAuthorize WriteAuthorizer
}

// UpsertResult describes the outcome of an Upsert. Created reports whether a
// new record was inserted (false means an existing record was updated).
type UpsertResult struct {
	Record  map[string]any
	Created bool
}

// DeleteRequest identifies one record to delete. A non-nil Version is checked
// against the stored version before writing.
type DeleteRequest struct {
	Collection string
	ID         string
	Version    *int64
	// Authorize is called inside the transaction before commit.
	Authorize WriteAuthorizer
}

// Operation is one entry of a transactional batch. Method is POST, PATCH or
// DELETE; Collection is resolved from the request path by the HTTP layer.
type Operation struct {
	Method     string
	Collection string
	ID         string
	Data       map[string]any
	Version    *int64
	// Authorize is called inside the transaction before commit.
	Authorize WriteAuthorizer
}

// BatchResult describes the outcome of one batch operation.
type BatchResult struct {
	Method     string         `json:"method"`
	Collection string         `json:"collection"`
	ID         string         `json:"id,omitempty"`
	Status     int            `json:"status"`
	Record     map[string]any `json:"record,omitempty"`
}

// sqlExecutor is implemented by both *sql.DB and *sql.Tx.
type sqlExecutor interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

// Create inserts one record and returns it with system fields populated.
func (s *Service) Create(ctx context.Context, req CreateRequest) (map[string]any, error) {
	var out map[string]any
	err := s.write(ctx, func(ctx context.Context, tx *sql.Tx) error {
		var err error
		out, err = s.create(ctx, tx, req)
		return err
	})
	return out, err
}

// Update applies a patch and increments version. A stale version returns a
// conflict error; a missing id returns a not-found error.
func (s *Service) Update(ctx context.Context, req UpdateRequest) (map[string]any, error) {
	var out map[string]any
	err := s.write(ctx, func(ctx context.Context, tx *sql.Tx) error {
		var err error
		out, err = s.update(ctx, tx, req)
		return err
	})
	return out, err
}

// Upsert creates or updates one record atomically inside a single write
// transaction. See UpsertRequest for id and version resolution.
func (s *Service) Upsert(ctx context.Context, req UpsertRequest) (UpsertResult, error) {
	var out UpsertResult
	err := s.write(ctx, func(ctx context.Context, tx *sql.Tx) error {
		var err error
		out, err = s.upsert(ctx, tx, req)
		return err
	})
	if err != nil {
		return UpsertResult{}, err
	}
	return out, err
}

// Delete removes one record. A stale version returns a conflict error.
func (s *Service) Delete(ctx context.Context, req DeleteRequest) error {
	return s.write(ctx, func(ctx context.Context, tx *sql.Tx) error {
		return s.del(ctx, tx, req)
	})
}

// Batch applies all operations in one transaction and returns their results.
// Any error rolls the whole batch back.
func (s *Service) Batch(ctx context.Context, ops []Operation) ([]BatchResult, error) {
	if len(ops) == 0 {
		return nil, apperr.E("query.batch", apperr.CodeValidation, "batch cannot be empty", nil)
	}
	if len(ops) > MaxBatchOperations {
		return nil, apperr.E("query.batch", apperr.CodeValidation, "batch is too large", nil).
			WithDetail("max", MaxBatchOperations)
	}

	var results []BatchResult
	err := s.write(ctx, func(ctx context.Context, tx *sql.Tx) error {
		results = make([]BatchResult, 0, len(ops))
		for i, op := range ops {
			switch strings.ToUpper(strings.TrimSpace(op.Method)) {
			case "POST":
				rec, err := s.create(ctx, tx, CreateRequest{Collection: op.Collection, Data: op.Data, Authorize: op.Authorize})
				if err != nil {
					return fmt.Errorf("operation %d: %w", i, err)
				}
				results = append(results, BatchResult{
					Method: "POST", Collection: op.Collection, ID: fmt.Sprint(rec["id"]),
					Status: 201, Record: rec,
				})
			case "PATCH":
				rec, err := s.update(ctx, tx, UpdateRequest{
					Collection: op.Collection, ID: op.ID, Data: op.Data, Version: op.Version, Authorize: op.Authorize,
				})
				if err != nil {
					return fmt.Errorf("operation %d: %w", i, err)
				}
				results = append(results, BatchResult{
					Method: "PATCH", Collection: op.Collection, ID: fmt.Sprint(rec["id"]),
					Status: 200, Record: rec,
				})
			case "DELETE":
				if err := s.del(ctx, tx, DeleteRequest{
					Collection: op.Collection, ID: op.ID, Version: op.Version, Authorize: op.Authorize,
				}); err != nil {
					return fmt.Errorf("operation %d: %w", i, err)
				}
				results = append(results, BatchResult{
					Method: "DELETE", Collection: op.Collection, ID: op.ID, Status: 204,
				})
			default:
				return apperr.E("query.batch", apperr.CodeValidation, "unsupported batch method", nil).
					WithDetail("operation", i).WithDetail("method", op.Method)
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return results, nil
}

func (s *Service) write(ctx context.Context, fn func(context.Context, *sql.Tx) error) error {
	ctx, cancel := context.WithTimeout(ctx, s.opts.Timeout)
	defer cancel()

	err := store.WithTx(ctx, s.db, func(tx *sql.Tx) error { return fn(ctx, tx) })
	if err != nil && errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return apperr.E("query.write", apperr.CodeQueryTimeout, "write timed out", err)
	}
	return err
}

func (s *Service) create(ctx context.Context, exec sqlExecutor, req CreateRequest) (map[string]any, error) {
	return s.createInternal(ctx, exec, req, "")
}

// createInternal inserts one record. A non-empty forcedID is used as the
// record id (upsert create path); otherwise a ULID is generated.
func (s *Service) createInternal(ctx context.Context, exec sqlExecutor, req CreateRequest, forcedID string) (map[string]any, error) {
	t, ok := s.schema.Table(req.Collection)
	if !ok {
		return nil, apperr.E("query.create", apperr.CodeNotFound, "collection not found", nil)
	}
	cols, args, err := prepareValues("query.create", t, req.Data, true)
	if err != nil {
		return nil, err
	}

	now := time.Now().UTC().UnixMilli()
	id := forcedID
	if id == "" {
		id = ulid.Make().String()
	}
	allCols := append([]string{"id", "created_at", "updated_at", "version"}, cols...)
	allArgs := append([]any{id, now, now, int64(1)}, args...)

	stmt := "INSERT INTO " + schema.QuoteIdent(t.Name) +
		" (" + quotedList(allCols) + ") VALUES (" + placeholders(len(allArgs)) + ")"
	if _, err := exec.ExecContext(ctx, stmt, allArgs...); err != nil {
		return nil, writeError("query.create", err)
	}
	rec, err := s.fetch(ctx, exec, t, id)
	if err != nil {
		return nil, err
	}
	if req.Authorize != nil {
		if err := req.Authorize(nil, req.Data, rec); err != nil {
			return nil, err
		}
	}
	return rec, nil
}

func (s *Service) update(ctx context.Context, exec sqlExecutor, req UpdateRequest) (map[string]any, error) {
	t, ok := s.schema.Table(req.Collection)
	if !ok {
		return nil, apperr.E("query.update", apperr.CodeNotFound, "collection not found", nil)
	}
	var existing map[string]any
	if req.Authorize != nil {
		var fetchErr error
		existing, fetchErr = s.fetch(ctx, exec, t, req.ID)
		if fetchErr != nil {
			return nil, fetchErr
		}
	}
	cols, args, err := prepareValues("query.update", t, req.Data, false)
	if err != nil {
		return nil, err
	}

	sets := make([]string, 0, len(cols)+2)
	for _, col := range cols {
		sets = append(sets, schema.QuoteIdent(col)+" = ?")
	}
	sets = append(sets, `"updated_at" = ?, "version" = "version" + 1`)

	allArgs := append(append([]any{}, args...), time.Now().UTC().UnixMilli(), req.ID)
	stmt := "UPDATE " + schema.QuoteIdent(t.Name) + " SET " + strings.Join(sets, ", ") +
		" WHERE " + schema.QuoteIdent("id") + " = ?"
	if req.Version != nil {
		stmt += " AND " + schema.QuoteIdent("version") + " = ?"
		allArgs = append(allArgs, *req.Version)
	}

	res, err := exec.ExecContext(ctx, stmt, allArgs...)
	if err != nil {
		return nil, writeError("query.update", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return nil, apperr.E("query.update", apperr.CodeInternal, "update failed", err)
	}
	if n == 0 {
		return nil, s.missingOrStale(ctx, exec, "query.update", t, req.ID, req.Version)
	}
	rec, err := s.fetch(ctx, exec, t, req.ID)
	if err != nil {
		return nil, err
	}
	if req.Authorize != nil {
		if err := req.Authorize(existing, req.Data, rec); err != nil {
			return nil, err
		}
	}
	return rec, nil
}

// upsert resolves the target id and version, checks existence inside the
// caller's transaction, then delegates to the create or update path so
// validation, authorizer invocation and error conventions stay shared.
func (s *Service) upsert(ctx context.Context, exec sqlExecutor, req UpsertRequest) (UpsertResult, error) {
	t, ok := s.schema.Table(req.Collection)
	if !ok {
		return UpsertResult{}, apperr.E("query.upsert", apperr.CodeNotFound, "collection not found", nil)
	}

	// Work on a copy so stripping "id"/"version" never mutates the caller's map.
	payload := make(map[string]any, len(req.Data))
	for name, value := range req.Data {
		payload[name] = value
	}

	id := strings.TrimSpace(req.ID)
	if raw, present := payload["id"]; present {
		delete(payload, "id")
		if raw != nil {
			idStr, isString := raw.(string)
			if !isString {
				return UpsertResult{}, apperr.E("query.upsert", apperr.CodeValidation, "id must be a string", nil).
					WithDetail("field", "id")
			}
			if trimmed := strings.TrimSpace(idStr); trimmed != "" {
				if id != "" && id != trimmed {
					return UpsertResult{}, apperr.E("query.upsert", apperr.CodeValidation, "conflicting id values", nil).
						WithDetail("field", "id")
				}
				id = trimmed
			}
		}
	}

	// An explicit Version wins over Data["version"]; the latter is validated
	// whenever present and used when no explicit version was supplied.
	version := req.Version
	if raw, present := payload["version"]; present {
		delete(payload, "version")
		parsed, err := upsertVersionFromValue(raw)
		if err != nil {
			return UpsertResult{}, err
		}
		if version == nil {
			version = parsed
		}
	}

	if id != "" {
		exists, err := s.recordExists(ctx, exec, t, id)
		if err != nil {
			return UpsertResult{}, err
		}
		if exists {
			rec, err := s.update(ctx, exec, UpdateRequest{
				Collection: req.Collection, ID: id, Data: payload, Version: version, Authorize: req.UpdateAuthorize,
			})
			if err != nil {
				return UpsertResult{}, err
			}
			return UpsertResult{Record: rec, Created: false}, nil
		}
		rec, err := s.createInternal(ctx, exec, CreateRequest{
			Collection: req.Collection, Data: payload, Authorize: req.CreateAuthorize,
		}, id)
		if err != nil {
			return UpsertResult{}, err
		}
		return UpsertResult{Record: rec, Created: true}, nil
	}

	rec, err := s.createInternal(ctx, exec, CreateRequest{
		Collection: req.Collection, Data: payload, Authorize: req.CreateAuthorize,
	}, "")
	if err != nil {
		return UpsertResult{}, err
	}
	return UpsertResult{Record: rec, Created: true}, nil
}

func (s *Service) recordExists(ctx context.Context, exec sqlExecutor, t *schema.Table, id string) (bool, error) {
	var one int
	err := exec.QueryRowContext(ctx,
		"SELECT 1 FROM "+schema.QuoteIdent(t.Name)+" WHERE "+schema.QuoteIdent("id")+" = ?", id,
	).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, writeError("query.upsert", err)
	}
	return true, nil
}

// upsertVersionFromValue parses a caller-supplied version the same way the
// HTTP PATCH handler does (see versionFromValue in internal/api).
func upsertVersionFromValue(v any) (*int64, error) {
	var n int64
	switch x := v.(type) {
	case json.Number:
		parsed, err := x.Int64()
		if err != nil {
			return nil, apperr.E("query.upsert", apperr.CodeValidation, "invalid version", err).WithDetail("field", "version")
		}
		n = parsed
	case int64:
		n = x
	case int:
		n = int64(x)
	case float64:
		if x != float64(int64(x)) {
			return nil, apperr.E("query.upsert", apperr.CodeValidation, "invalid version", nil).WithDetail("field", "version")
		}
		n = int64(x)
	case string:
		parsed, err := strconv.ParseInt(x, 10, 64)
		if err != nil {
			return nil, apperr.E("query.upsert", apperr.CodeValidation, "invalid version", err).WithDetail("field", "version")
		}
		n = parsed
	default:
		return nil, apperr.E("query.upsert", apperr.CodeValidation, "invalid version", nil).WithDetail("field", "version")
	}
	if n < 1 {
		return nil, apperr.E("query.upsert", apperr.CodeValidation, "invalid version", nil).WithDetail("field", "version")
	}
	return &n, nil
}

func (s *Service) del(ctx context.Context, exec sqlExecutor, req DeleteRequest) error {
	t, ok := s.schema.Table(req.Collection)
	if !ok {
		return apperr.E("query.delete", apperr.CodeNotFound, "collection not found", nil)
	}

	var existing map[string]any
	if req.Authorize != nil {
		var fetchErr error
		existing, fetchErr = s.fetch(ctx, exec, t, req.ID)
		if fetchErr != nil {
			return fetchErr
		}
		if err := req.Authorize(existing, nil, nil); err != nil {
			return err
		}
	}

	args := []any{req.ID}
	stmt := "DELETE FROM " + schema.QuoteIdent(t.Name) + " WHERE " + schema.QuoteIdent("id") + " = ?"
	if req.Version != nil {
		stmt += " AND " + schema.QuoteIdent("version") + " = ?"
		args = append(args, *req.Version)
	}
	res, err := exec.ExecContext(ctx, stmt, args...)
	if err != nil {
		return writeError("query.delete", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return apperr.E("query.delete", apperr.CodeInternal, "delete failed", err)
	}
	if n == 0 {
		return s.missingOrStale(ctx, exec, "query.delete", t, req.ID, req.Version)
	}
	return nil
}

func (s *Service) missingOrStale(ctx context.Context, exec sqlExecutor, op string, t *schema.Table, id string, version *int64) error {
	var one int
	err := exec.QueryRowContext(ctx,
		"SELECT 1 FROM "+schema.QuoteIdent(t.Name)+" WHERE "+schema.QuoteIdent("id")+" = ?", id,
	).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return apperr.E(op, apperr.CodeNotFound, "record not found", nil)
	}
	if err != nil {
		return writeError(op, err)
	}
	if version != nil {
		return apperr.E(op, apperr.CodeConflict, "version conflict", nil).WithDetail("field", "version")
	}
	return apperr.E(op, apperr.CodeNotFound, "record not found", nil)
}

func (s *Service) fetch(ctx context.Context, exec sqlExecutor, t *schema.Table, id string) (map[string]any, error) {
	cols, err := projection(t, nil)
	if err != nil {
		return nil, apperr.E("query.fetch", apperr.CodeInternal, "projection failed", err)
	}
	rows, err := exec.QueryContext(ctx,
		"SELECT "+strings.Join(cols, ", ")+" FROM "+schema.QuoteIdent(t.Name)+
			" WHERE "+schema.QuoteIdent("id")+" = ?", id,
	)
	if err != nil {
		return nil, writeError("query.fetch", err)
	}
	raw, err := store.ScanRows(rows)
	if err != nil {
		return nil, writeError("query.fetch", err)
	}
	if len(raw) == 0 {
		return nil, apperr.E("query.fetch", apperr.CodeNotFound, "record not found", nil)
	}
	rec, err := DecodeRecord(t, raw[0])
	if err != nil {
		return nil, apperr.E("query.fetch", apperr.CodeInternal, "decode failed", err)
	}
	return rec, nil
}

// prepareValues validates the payload and converts API values to SQLite values
// in schema order. System columns are never accepted from a client.
func prepareValues(op string, t *schema.Table, data map[string]any, creating bool) ([]string, []any, error) {
	for name := range data {
		if isSystemColumn(name) {
			return nil, nil, apperr.E(op, apperr.CodeValidation, "system field is read-only", nil).
				WithDetail("field", name)
		}
		if _, ok := t.Field(name); !ok {
			return nil, nil, apperr.E(op, apperr.CodeValidation, "unknown field", nil).
				WithDetail("field", name)
		}
	}

	cols := make([]string, 0, len(t.Fields))
	args := make([]any, 0, len(t.Fields))
	for _, f := range t.Fields {
		value, present := data[f.Name]
		if !present {
			if creating && f.Required && f.Default == nil {
				return nil, nil, apperr.E(op, apperr.CodeValidation, "field is required", nil).
					WithDetail("field", f.Name)
			}
			if !creating || f.Default == nil {
				continue
			}
			value = f.Default
		}
		if value == nil {
			if f.Required {
				return nil, nil, apperr.E(op, apperr.CodeValidation, "field cannot be null", nil).
					WithDetail("field", f.Name)
			}
			cols = append(cols, f.Name)
			args = append(args, nil)
			continue
		}
		converted, err := writeValue(f, value)
		if err != nil {
			return nil, nil, apperr.E(op, apperr.CodeValidation, "invalid field value", err).
				WithDetail("field", f.Name)
		}
		cols = append(cols, f.Name)
		args = append(args, converted)
	}
	return cols, args, nil
}

// writeValue converts one JSON-decoded value to the SQLite representation and
// applies the field's constraints.
func writeValue(f *schema.Field, v any) (any, error) {
	switch f.Type {
	case schema.TypeJSON:
		raw, err := json.Marshal(v)
		if err != nil {
			return nil, fmt.Errorf("cannot encode json: %w", err)
		}
		return string(raw), nil
	case schema.TypeBlob:
		switch x := v.(type) {
		case []byte:
			return x, nil
		case string:
			decoded, err := base64.StdEncoding.DecodeString(x)
			if err != nil {
				return nil, fmt.Errorf("blob must be base64 encoded")
			}
			return decoded, nil
		default:
			return nil, fmt.Errorf("blob must be a base64 string")
		}
	case schema.TypeText, schema.TypeUUID, schema.TypeEnum:
		s, ok := v.(string)
		if !ok {
			return nil, fmt.Errorf("value must be a string")
		}
		if f.Type == schema.TypeEnum && len(f.Enum) > 0 && !contains(f.Enum, s) {
			return nil, fmt.Errorf("value %q is not an allowed enum value", s)
		}
		length := float64(len([]rune(s)))
		if f.Min != nil && length < *f.Min {
			return nil, fmt.Errorf("string is shorter than %v", *f.Min)
		}
		if f.Max != nil && length > *f.Max {
			return nil, fmt.Errorf("string is longer than %v", *f.Max)
		}
		if f.Pattern != "" {
			re, err := regexp.Compile(f.Pattern)
			if err != nil {
				return nil, fmt.Errorf("invalid pattern in schema: %w", err)
			}
			if !re.MatchString(s) {
				return nil, fmt.Errorf("value does not match pattern")
			}
		}
		return s, nil
	default:
		converted, err := coerceValue(f.Type, v)
		if err != nil {
			return nil, err
		}
		if f.Min != nil || f.Max != nil {
			n, err := numericValue(converted)
			if err != nil {
				return nil, err
			}
			if f.Min != nil && n < *f.Min {
				return nil, fmt.Errorf("value is below %v", *f.Min)
			}
			if f.Max != nil && n > *f.Max {
				return nil, fmt.Errorf("value is above %v", *f.Max)
			}
		}
		return converted, nil
	}
}

func isSystemColumn(name string) bool {
	switch name {
	case "id", "created_at", "updated_at", "version":
		return true
	default:
		return false
	}
}

func numericValue(v any) (float64, error) {
	switch x := v.(type) {
	case int64:
		return float64(x), nil
	case float64:
		return x, nil
	case json.Number:
		return x.Float64()
	default:
		return 0, fmt.Errorf("value is not numeric")
	}
}

func quotedList(names []string) string {
	quoted := make([]string, len(names))
	for i, name := range names {
		quoted[i] = schema.QuoteIdent(name)
	}
	return strings.Join(quoted, ", ")
}

func placeholders(n int) string {
	if n == 0 {
		return ""
	}
	return strings.TrimSuffix(strings.Repeat("?, ", n), ", ")
}

func writeError(op string, err error) error {
	if errors.Is(err, context.DeadlineExceeded) {
		return apperr.E(op, apperr.CodeQueryTimeout, "write timed out", err)
	}
	msg := err.Error()
	if strings.Contains(msg, "UNIQUE constraint failed") ||
		strings.Contains(msg, "FOREIGN KEY constraint failed") {
		return apperr.E(op, apperr.CodeConflict, "write conflicts with existing data", err)
	}
	return apperr.E(op, apperr.CodeInternal, "write failed", err)
}
