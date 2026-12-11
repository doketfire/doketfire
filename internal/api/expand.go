package api

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"

	"github.com/doketfire/doketfire/internal/apperr"
	"github.com/doketfire/doketfire/internal/auth"
	"github.com/doketfire/doketfire/internal/query"
	"github.com/doketfire/doketfire/internal/schema"
)

// Relation expansion mirrors PocketBase's ?expand= parameter: list/get
// responses gain an "expand" object keyed by relation field whose values are
// the related records, e.g. ?expand=author_id,comment.post_id. Expansion is
// additive (foreign keys are untouched) and is performed here, after policy
// projection, so CEL read rules and field permissions apply to related
// records exactly as they do to direct reads. Unresolvable or unauthorized
// relations are omitted from "expand" rather than failing the request.

const (
	maxExpandPaths = 10
	maxExpandDepth = 3
)

// expandPath is a validated dot-separated relation chain, e.g. ["post_id"] or
// ["post_id", "author_id"].
type expandPath []string

func parseExpand(raw string, t *schema.Table, s *Server) ([]expandPath, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	if t == nil {
		return nil, apperr.E("api.expand", apperr.CodeValidation, "expand requires a known collection", nil).
			WithDetail("field", "expand")
	}
	parts := strings.Split(raw, ",")
	if len(parts) > maxExpandPaths {
		return nil, apperr.E("api.expand", apperr.CodeValidation, "too many expand paths", nil).
			WithDetail("field", "expand")
	}
	paths := make([]expandPath, 0, len(parts))
	seen := make(map[string]struct{}, len(parts))
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part == "" {
			return nil, apperr.E("api.expand", apperr.CodeValidation, "invalid expand", nil).
				WithDetail("field", "expand")
		}
		if _, dup := seen[part]; dup {
			continue
		}
		seen[part] = struct{}{}

		segments := strings.Split(part, ".")
		if len(segments) > maxExpandDepth {
			return nil, apperr.E("api.expand", apperr.CodeValidation, "expand nesting is too deep", nil).
				WithDetail("field", "expand")
		}
		current := t
		for i, segment := range segments {
			field, ok := current.Field(segment)
			if !ok || field.Ref == nil {
				return nil, apperr.E("api.expand", apperr.CodeValidation, "expand field is not a relation", nil).
					WithDetail("field", "expand").WithDetail("path", part)
			}
			if i == len(segments)-1 {
				break
			}
			next, ok := s.table(field.Ref.Table)
			if !ok {
				return nil, apperr.E("api.expand", apperr.CodeValidation, "expand path crosses a system collection", nil).
					WithDetail("field", "expand").WithDetail("path", part)
			}
			current = next
		}
		paths = append(paths, expandPath(segments))
	}
	return paths, nil
}

// applyExpand attaches related records to each projected record under an
// "expand" key. originals are the pre-projection records (used only to read
// foreign keys, so ?fields= may omit them); projected are parallel in order.
func (s *Server) applyExpand(r *http.Request, t *schema.Table, originals, projected []map[string]any, paths []expandPath) error {
	if len(paths) == 0 {
		return nil
	}
	for i := range projected {
		if i >= len(originals) {
			break
		}
		if err := s.expandOne(r.Context(), r, t, originals[i], projected[i], paths); err != nil {
			return err
		}
	}
	return nil
}

func (s *Server) expandOne(ctx context.Context, r *http.Request, t *schema.Table, full, projected map[string]any, paths []expandPath) error {
	// Group paths by their first segment, keeping the remaining chain.
	groups := make(map[string][]expandPath)
	order := make([]string, 0, len(paths))
	for _, path := range paths {
		head := path[0]
		if _, ok := groups[head]; !ok {
			order = append(order, head)
		}
		groups[head] = append(groups[head], path[1:])
	}

	var expanded map[string]any
	for _, fieldName := range order {
		field, ok := t.Field(fieldName)
		if !ok || field.Ref == nil {
			continue
		}
		id, ok := full[fieldName].(string)
		if !ok || id == "" {
			continue
		}
		target := field.Ref.Table
		relatedFull, relatedProjected, found, err := s.fetchRelated(ctx, r, target, id)
		if err != nil {
			return err
		}
		if !found {
			continue
		}
		rest := groups[fieldName]
		var nested []expandPath
		for _, p := range rest {
			if len(p) > 0 {
				nested = append(nested, p)
			}
		}
		if len(nested) > 0 {
			if targetTable, ok := s.table(target); ok {
				if err := s.expandOne(ctx, r, targetTable, relatedFull, relatedProjected, nested); err != nil {
					return err
				}
			}
		}
		if expanded == nil {
			expanded = make(map[string]any)
		}
		expanded[fieldName] = relatedProjected
	}
	if len(expanded) > 0 {
		projected["expand"] = expanded
	}
	return nil
}

// fetchRelated loads one related record applying the target collection's CEL
// read rule and field projection, exactly like a direct GET on it. The
// _dk_users system collection is served from the auth service (public fields
// only) and requires an authenticated caller when authentication is wired.
func (s *Server) fetchRelated(ctx context.Context, r *http.Request, target, id string) (map[string]any, map[string]any, bool, error) {
	if target == "_dk_users" {
		if s.authService == nil {
			return nil, nil, false, nil
		}
		if s.auth != nil && s.principal(r).ID == "" {
			return nil, nil, false, nil
		}
		user, err := s.authService.GetUser(ctx, id)
		if err != nil {
			return nil, nil, false, nil
		}
		record, err := userToRecord(user)
		if err != nil {
			return nil, nil, false, err
		}
		return record, record, true, nil
	}

	targetTable, ok := s.table(target)
	if !ok {
		return nil, nil, false, nil
	}
	rec, err := s.query.Get(ctx, query.GetRequest{Collection: target, ID: id})
	if err != nil {
		// Missing records are omitted from expand, never an error.
		return nil, nil, false, nil
	}
	if s.policy != nil {
		allowed, err := s.policy.CanRead(targetTable, s.principal(r), rec)
		if err != nil {
			return nil, nil, false, policyError("policy.expand", err)
		}
		if !allowed {
			return nil, nil, false, nil
		}
		projected, err := s.policy.Project(targetTable, s.principal(r), rec)
		if err != nil {
			return nil, nil, false, policyError("policy.expand", err)
		}
		return rec, projected, true, nil
	}
	return rec, rec, true, nil
}

// userToRecord converts the public user representation to a record map. The
// password hash is unexported and therefore never leaves the auth package.
func userToRecord(user *auth.User) (map[string]any, error) {
	raw, err := json.Marshal(user)
	if err != nil {
		return nil, err
	}
	var record map[string]any
	if err := json.Unmarshal(raw, &record); err != nil {
		return nil, err
	}
	return record, nil
}
