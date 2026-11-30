package apiv1

import (
	"errors"
	"net/http"
	"strings"

	"github.com/doketfire/doketfire/internal/apperr"
	"github.com/doketfire/doketfire/internal/authn"
	"github.com/doketfire/doketfire/internal/policyv1"
	"github.com/doketfire/doketfire/internal/queryv1"
	"github.com/doketfire/doketfire/internal/schema"
)

func (s *Server) principal(r *http.Request) authn.Principal {
	p, _ := authn.FromContext(r.Context())
	return p
}

// policyError maps policy denial to 403 and evaluation problems to 500.
func policyError(op string, err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, policyv1.ErrDenied) {
		return apperr.E(op, apperr.CodeForbidden, "operation not allowed", err)
	}
	if appErr, ok := err.(*apperr.Error); ok {
		return appErr
	}
	return apperr.E(op, apperr.CodeInternal, "policy evaluation failed", err)
}

func (s *Server) table(name string) (*schema.Table, bool) {
	if s.schema == nil {
		return nil, false
	}
	return s.schema.Table(name)
}

func (s *Server) writeAuthorizer(action schema.Action, collection string, p authn.Principal) queryv1.WriteAuthorizer {
	return func(existing, input, record map[string]any) error {
		t, ok := s.table(collection)
		if !ok {
			return apperr.E("policy.write", apperr.CodeNotFound, "collection not found", nil)
		}
		return s.policy.AuthorizeWrite(action, t, p, existing, input, record)
	}
}

// project applies column-level read rules and the caller's explicit projection.
func (s *Server) project(r *http.Request, t *schema.Table, records []map[string]any, userFields string) ([]map[string]any, error) {
	p := s.principal(r)
	requested, err := parseProjection(userFields)
	if err != nil {
		return nil, err
	}
	out := make([]map[string]any, 0, len(records))
	for _, record := range records {
		projected := record
		if s.policy != nil {
			projected, err = s.policy.Project(t, p, record)
			if err != nil {
				return nil, err
			}
		}
		if requested != nil {
			projected = pickFields(projected, requested)
		}
		out = append(out, projected)
	}
	return out, nil
}

func (s *Server) projectOne(r *http.Request, t *schema.Table, record map[string]any, userFields string) (map[string]any, error) {
	projected, err := s.project(r, t, []map[string]any{record}, userFields)
	if err != nil {
		return nil, err
	}
	return projected[0], nil
}

func parseProjection(raw string) ([]string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	seen := make(map[string]struct{}, len(parts))
	for _, part := range parts {
		field := strings.TrimSpace(part)
		if field == "" {
			return nil, apperr.E("api.fields", apperr.CodeValidation, "invalid fields", nil)
		}
		if strings.Contains(field, ".") {
			return nil, apperr.E("api.fields", apperr.CodeValidation, "projection supports top-level fields only", nil)
		}
		if _, ok := seen[field]; ok {
			continue
		}
		seen[field] = struct{}{}
		out = append(out, field)
	}
	return out, nil
}

func pickFields(record map[string]any, fields []string) map[string]any {
	out := make(map[string]any, len(fields))
	for _, name := range fields {
		if value, ok := record[name]; ok {
			out[name] = value
		}
	}
	return out
}

func batchAction(method string) schema.Action {
	switch strings.ToUpper(strings.TrimSpace(method)) {
	case "POST":
		return schema.ActionCreate
	case "PATCH":
		return schema.ActionUpdate
	case "DELETE":
		return schema.ActionDelete
	default:
		return schema.Action(method)
	}
}

func rejectInclude(r *http.Request) error {
	if r.URL.Query().Has("include") {
		return apperr.E("api.include", apperr.CodeValidation, "include is not supported", nil).
			WithDetail("field", "include")
	}
	return nil
}
