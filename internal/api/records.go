package api

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/doketfire/doketfire/internal/apperr"
	"github.com/doketfire/doketfire/internal/query"
	"github.com/doketfire/doketfire/internal/schema"
)

func (s *Server) handleListRecords(w http.ResponseWriter, r *http.Request) {
	if err := rejectInclude(r); err != nil {
		s.writeError(w, r, err)
		return
	}
	limit, err := intQuery(r, "limit", 0)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	collection := r.PathValue("name")
	userFields := r.URL.Query().Get("fields")

	var policyExpr query.Expr
	var filterFields []string
	var policyHash string
	if s.policy != nil {
		t, ok := s.table(collection)
		if !ok {
			s.writeError(w, r, apperr.E("policy.list", apperr.CodeNotFound, "collection not found", nil))
			return
		}
		listPolicy, err := s.policy.CompileList(t, s.principal(r))
		if err != nil {
			s.writeError(w, r, policyError("policy.list", err))
			return
		}
		policyExpr = listPolicy.Filter
		filterFields = listPolicy.FilterFields
		policyHash = listPolicy.Hash
	}

	queryFields := userFields
	if s.policy != nil {
		// Fetch full rows; column rules are applied after policy evaluation.
		queryFields = ""
	}
	var expands []expandPath
	if expandRaw := r.URL.Query().Get("expand"); expandRaw != "" {
		t, _ := s.table(collection)
		parsed, err := parseExpand(expandRaw, t, s)
		if err != nil {
			s.writeError(w, r, err)
			return
		}
		expands = parsed
	}

	page, err := s.query.List(r.Context(), query.ListRequest{
		Collection:   collection,
		Filter:       r.URL.Query().Get("filter"),
		Sort:         r.URL.Query().Get("sort"),
		Fields:       queryFields,
		Cursor:       r.URL.Query().Get("cursor"),
		Limit:        limit,
		Policy:       policyExpr,
		FilterFields: filterFields,
		PolicyHash:   policyHash,
	})
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	originals := page.Records
	if s.policy != nil {
		t, _ := s.table(collection)
		records, err := s.project(r, t, page.Records, userFields)
		if err != nil {
			s.writeError(w, r, err)
			return
		}
		page.Records = records
	}
	if len(expands) > 0 {
		t, _ := s.table(collection)
		if err := s.applyExpand(r, t, originals, page.Records, expands); err != nil {
			s.writeError(w, r, err)
			return
		}
	}
	writeJSON(w, http.StatusOK, page)
}

func (s *Server) handleGetRecord(w http.ResponseWriter, r *http.Request) {
	if err := rejectInclude(r); err != nil {
		s.writeError(w, r, err)
		return
	}
	collection := r.PathValue("name")
	userFields := r.URL.Query().Get("fields")
	queryFields := userFields
	if s.policy != nil {
		queryFields = ""
	}
	rec, err := s.query.Get(r.Context(), query.GetRequest{
		Collection: collection,
		ID:         r.PathValue("id"),
		Fields:     queryFields,
	})
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	full := rec
	if s.policy != nil {
		t, _ := s.table(collection)
		allowed, err := s.policy.CanRead(t, s.principal(r), rec)
		if err != nil {
			s.writeError(w, r, policyError("policy.read", err))
			return
		}
		if !allowed {
			// Do not reveal existence to unauthorized callers.
			s.writeError(w, r, apperr.E("query.get", apperr.CodeNotFound, "record not found", nil))
			return
		}
		rec, err = s.projectOne(r, t, rec, userFields)
		if err != nil {
			s.writeError(w, r, err)
			return
		}
	}
	if expandRaw := r.URL.Query().Get("expand"); expandRaw != "" {
		t, _ := s.table(collection)
		expands, err := parseExpand(expandRaw, t, s)
		if err != nil {
			s.writeError(w, r, err)
			return
		}
		if err := s.applyExpand(r, t, []map[string]any{full}, []map[string]any{rec}, expands); err != nil {
			s.writeError(w, r, err)
			return
		}
	}
	writeJSON(w, http.StatusOK, rec)
}

func (s *Server) handleCreateRecord(w http.ResponseWriter, r *http.Request) {
	var data map[string]any
	if err := s.decodeJSON(w, r, &data); err != nil {
		s.writeError(w, r, err)
		return
	}
	if data == nil {
		data = map[string]any{}
	}
	collection := r.PathValue("name")
	var authorize query.WriteAuthorizer
	if s.policy != nil {
		authorize = s.writeAuthorizer(schema.ActionCreate, collection, s.principal(r))
	}
	rec, err := s.query.Create(r.Context(), query.CreateRequest{
		Collection: collection,
		Data:       data,
		Authorize:  authorize,
	})
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if s.policy != nil {
		t, _ := s.table(collection)
		rec, err = s.projectOne(r, t, rec, "")
		if err != nil {
			s.writeError(w, r, err)
			return
		}
	}
	writeJSON(w, http.StatusCreated, rec)
}

func (s *Server) handleUpdateRecord(w http.ResponseWriter, r *http.Request) {
	var data map[string]any
	if err := s.decodeJSON(w, r, &data); err != nil {
		s.writeError(w, r, err)
		return
	}
	if data == nil {
		data = map[string]any{}
	}
	expected, err := parseIfMatch(r.Header.Get("If-Match"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if expected == nil {
		if raw, ok := data["version"]; ok {
			expected, err = versionFromValue(raw)
			if err != nil {
				s.writeError(w, r, err)
				return
			}
		}
	}
	delete(data, "version")

	collection := r.PathValue("name")
	var authorize query.WriteAuthorizer
	if s.policy != nil {
		authorize = s.writeAuthorizer(schema.ActionUpdate, collection, s.principal(r))
	}
	rec, err := s.query.Update(r.Context(), query.UpdateRequest{
		Collection: collection,
		ID:         r.PathValue("id"),
		Data:       data,
		Version:    expected,
		Authorize:  authorize,
	})
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if s.policy != nil {
		t, _ := s.table(collection)
		rec, err = s.projectOne(r, t, rec, "")
		if err != nil {
			s.writeError(w, r, err)
			return
		}
	}
	writeJSON(w, http.StatusOK, rec)
}

func (s *Server) handleUpsertRecord(w http.ResponseWriter, r *http.Request) {
	var data map[string]any
	if err := s.decodeJSON(w, r, &data); err != nil {
		s.writeError(w, r, err)
		return
	}
	if data == nil {
		data = map[string]any{}
	}
	expected, err := parseIfMatch(r.Header.Get("If-Match"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if expected == nil {
		if raw, ok := data["version"]; ok {
			expected, err = versionFromValue(raw)
			if err != nil {
				s.writeError(w, r, err)
				return
			}
		}
	}
	delete(data, "version")

	collection := r.PathValue("name")
	var createAuthorize, updateAuthorize query.WriteAuthorizer
	if s.policy != nil {
		principal := s.principal(r)
		createAuthorize = s.writeAuthorizer(schema.ActionCreate, collection, principal)
		updateAuthorize = s.writeAuthorizer(schema.ActionUpdate, collection, principal)
	}
	result, err := s.query.Upsert(r.Context(), query.UpsertRequest{
		Collection:      collection,
		Data:            data,
		Version:         expected,
		CreateAuthorize: createAuthorize,
		UpdateAuthorize: updateAuthorize,
	})
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	rec := result.Record
	if s.policy != nil {
		t, _ := s.table(collection)
		rec, err = s.projectOne(r, t, rec, "")
		if err != nil {
			s.writeError(w, r, err)
			return
		}
	}
	status := http.StatusOK
	if result.Created {
		status = http.StatusCreated
	}
	writeJSON(w, status, rec)
}

func (s *Server) handleDeleteRecord(w http.ResponseWriter, r *http.Request) {
	expected, err := parseIfMatch(r.Header.Get("If-Match"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if expected == nil && r.URL.Query().Has("version") {
		n, err := strconv.ParseInt(r.URL.Query().Get("version"), 10, 64)
		if err != nil || n < 1 {
			s.writeError(w, r, apperr.E("api.delete", apperr.CodeValidation, "invalid version", err))
			return
		}
		expected = &n
	}
	collection := r.PathValue("name")
	var authorize query.WriteAuthorizer
	if s.policy != nil {
		authorize = s.writeAuthorizer(schema.ActionDelete, collection, s.principal(r))
	}
	if err := s.query.Delete(r.Context(), query.DeleteRequest{
		Collection: collection,
		ID:         r.PathValue("id"),
		Version:    expected,
		Authorize:  authorize,
	}); err != nil {
		s.writeError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

type batchOperation struct {
	Method     string         `json:"method"`
	Collection string         `json:"collection,omitempty"`
	ID         string         `json:"id,omitempty"`
	Record     map[string]any `json:"record,omitempty"`
	Version    *int64         `json:"version,omitempty"`
}

type batchRequest struct {
	Operations []batchOperation `json:"operations"`
}

func (s *Server) handleBatchRecords(w http.ResponseWriter, r *http.Request) {
	var req batchRequest
	if err := s.decodeJSON(w, r, &req); err != nil {
		s.writeError(w, r, err)
		return
	}
	if len(req.Operations) == 0 {
		s.writeError(w, r, apperr.E("api.batch", apperr.CodeValidation, "at least one operation is required", nil))
		return
	}

	collection := r.PathValue("name")
	principal := s.principal(r)
	ops := make([]query.Operation, 0, len(req.Operations))
	for _, op := range req.Operations {
		name := op.Collection
		if name == "" {
			name = collection
		}
		var authorize query.WriteAuthorizer
		if s.policy != nil {
			authorize = s.writeAuthorizer(batchAction(op.Method), name, principal)
		}
		ops = append(ops, query.Operation{
			Method:     op.Method,
			Collection: name,
			ID:         op.ID,
			Data:       op.Record,
			Version:    op.Version,
			Authorize:  authorize,
		})
	}

	results, err := s.query.Batch(r.Context(), ops)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if s.policy != nil {
		for i := range results {
			if results[i].Record == nil {
				continue
			}
			t, ok := s.table(results[i].Collection)
			if !ok {
				continue
			}
			projected, err := s.policy.Project(t, principal, results[i].Record)
			if err != nil {
				s.writeError(w, r, err)
				return
			}
			results[i].Record = projected
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"results": results})
}

// decodeJSON enforces the body limit and rejects trailing data. UseNumber
// keeps integers lossless until the write service coerces them by field type.
func (s *Server) decodeJSON(w http.ResponseWriter, r *http.Request, dst any) error {
	r.Body = http.MaxBytesReader(w, r.Body, s.cfg.MaxBodyBytes)
	dec := json.NewDecoder(r.Body)
	dec.UseNumber()
	if err := dec.Decode(dst); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			return apperr.E("api.decode", apperr.CodePayloadLarge, "request body is too large", err)
		}
		return apperr.E("api.decode", apperr.CodeValidation, "invalid json body", err)
	}
	var extra any
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return apperr.E("api.decode", apperr.CodeValidation, "unexpected trailing data", nil)
	}
	return nil
}

func intQuery(r *http.Request, name string, fallback int) (int, error) {
	raw := r.URL.Query().Get(name)
	if raw == "" {
		return fallback, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 0 {
		return 0, apperr.E("api.query", apperr.CodeValidation, "invalid "+name, err).WithDetail("field", name)
	}
	return n, nil
}

func parseIfMatch(header string) (*int64, error) {
	raw := strings.TrimSpace(header)
	if raw == "" {
		return nil, nil
	}
	raw = strings.TrimPrefix(raw, "W/")
	raw = strings.Trim(raw, `"`)
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || n < 1 {
		return nil, apperr.E("api.if_match", apperr.CodeValidation, "invalid If-Match version", err).
			WithDetail("field", "If-Match")
	}
	return &n, nil
}

func versionFromValue(v any) (*int64, error) {
	var n int64
	switch x := v.(type) {
	case json.Number:
		parsed, err := x.Int64()
		if err != nil {
			return nil, apperr.E("api.version", apperr.CodeValidation, "invalid version", err).WithDetail("field", "version")
		}
		n = parsed
	case int64:
		n = x
	case float64:
		if x != float64(int64(x)) {
			return nil, apperr.E("api.version", apperr.CodeValidation, "invalid version", nil).WithDetail("field", "version")
		}
		n = int64(x)
	case string:
		parsed, err := strconv.ParseInt(x, 10, 64)
		if err != nil {
			return nil, apperr.E("api.version", apperr.CodeValidation, "invalid version", err).WithDetail("field", "version")
		}
		n = parsed
	default:
		return nil, apperr.E("api.version", apperr.CodeValidation, "invalid version", nil).WithDetail("field", "version")
	}
	if n < 1 {
		return nil, apperr.E("api.version", apperr.CodeValidation, "invalid version", nil).WithDetail("field", "version")
	}
	return &n, nil
}
