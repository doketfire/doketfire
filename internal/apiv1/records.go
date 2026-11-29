package apiv1

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/doketfire/doketfire/internal/apperr"
	"github.com/doketfire/doketfire/internal/queryv1"
)

func (s *Server) handleListRecords(w http.ResponseWriter, r *http.Request) {
	limit, err := intQuery(r, "limit", 0)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	page, err := s.query.List(r.Context(), queryv1.ListRequest{
		Collection: r.PathValue("name"),
		Filter:     r.URL.Query().Get("filter"),
		Sort:       r.URL.Query().Get("sort"),
		Fields:     r.URL.Query().Get("fields"),
		Cursor:     r.URL.Query().Get("cursor"),
		Limit:      limit,
	})
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, page)
}

func (s *Server) handleGetRecord(w http.ResponseWriter, r *http.Request) {
	rec, err := s.query.Get(r.Context(), queryv1.GetRequest{
		Collection: r.PathValue("name"),
		ID:         r.PathValue("id"),
		Fields:     r.URL.Query().Get("fields"),
	})
	if err != nil {
		s.writeError(w, r, err)
		return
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
	rec, err := s.query.Create(r.Context(), queryv1.CreateRequest{
		Collection: r.PathValue("name"),
		Data:       data,
	})
	if err != nil {
		s.writeError(w, r, err)
		return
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

	rec, err := s.query.Update(r.Context(), queryv1.UpdateRequest{
		Collection: r.PathValue("name"),
		ID:         r.PathValue("id"),
		Data:       data,
		Version:    expected,
	})
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, rec)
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
	if err := s.query.Delete(r.Context(), queryv1.DeleteRequest{
		Collection: r.PathValue("name"),
		ID:         r.PathValue("id"),
		Version:    expected,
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
	ops := make([]queryv1.Operation, 0, len(req.Operations))
	for _, op := range req.Operations {
		name := op.Collection
		if name == "" {
			name = collection
		}
		ops = append(ops, queryv1.Operation{
			Method:     op.Method,
			Collection: name,
			ID:         op.ID,
			Data:       op.Record,
			Version:    op.Version,
		})
	}

	results, err := s.query.Batch(r.Context(), ops)
	if err != nil {
		s.writeError(w, r, err)
		return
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
