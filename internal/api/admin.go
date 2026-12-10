package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"strings"

	"github.com/doketfire/doketfire/internal/admin"
	"github.com/doketfire/doketfire/internal/apperr"
	"github.com/doketfire/doketfire/internal/auth"
	"github.com/doketfire/doketfire/internal/authn"
	"github.com/doketfire/doketfire/internal/policy"
	"github.com/doketfire/doketfire/internal/schema"
	"github.com/doketfire/doketfire/internal/store/migrate"
)

// declarativeSchemaError explains why the panel cannot mutate the schema.
var declarativeSchemaError = apperr.E("api.admin.schema", apperr.CodeConflict,
	"the schema is declarative: edit doketfire.yaml and run `doketfire check` or restart the server", nil)

func (s *Server) requireAdminService(w http.ResponseWriter, r *http.Request) bool {
	if s.admin != nil {
		return true
	}
	s.writeError(w, r, apperr.E("api.admin", apperr.CodeInternal, "admin service is not configured", nil))
	return false
}

// requireAdmin wraps the admin subtree and rejects non-superusers.
func (s *Server) requireAdmin(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p, ok := PrincipalFrom(r.Context())
		if !ok || p.ID == "" {
			s.writeError(w, r, apperr.E("api.admin", apperr.CodeUnauthorized, "authentication is required", nil))
			return
		}
		if p.Role != "admin" && p.Role != "superuser" {
			s.writeError(w, r, apperr.E("api.admin", apperr.CodeForbidden, "superuser access is required", nil))
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) handleAdminCollections(w http.ResponseWriter, r *http.Request) {
	if !s.requireAdminService(w, r) {
		return
	}
	items, err := s.admin.ListCollections(r.Context())
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (s *Server) handleAdminCollectionDetail(w http.ResponseWriter, r *http.Request) {
	if !s.requireAdminService(w, r) {
		return
	}
	detail, err := s.admin.Detail(r.Context(), r.PathValue("name"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, detail)
}

func (s *Server) handleAdminCollectionMutation(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPatch {
		s.writeError(w, r, declarativeSchemaError)
		return
	}
	if !s.requireAdminService(w, r) {
		return
	}
	s.schemaGate.Lock()
	defer s.schemaGate.Unlock()
	if s.schemaDiverged.Load() {
		s.writeError(w, r, apperr.E("api.admin.schema", apperr.CodeUnavailable,
			"schema state is uncertain; restart the server to recover from doketfire.yaml", nil))
		return
	}
	if s.schemaPath == "" {
		s.writeError(w, r, apperr.E("api.admin.schema", apperr.CodeConflict,
			"schema file path is not configured", nil))
		return
	}
	if s.db == nil {
		s.writeError(w, r, apperr.E("api.admin.schema", apperr.CodeInternal,
			"database is not configured for live schema updates", nil))
		return
	}

	var request struct {
		Fields []struct {
			Name      string           `json:"name"`
			Type      schema.FieldType `json:"type"`
			Required  bool             `json:"required"`
			Unique    bool             `json:"unique"`
			Default   *json.RawMessage `json:"default"`
			Enum      []string         `json:"enum"`
			Reference string           `json:"references"`
		} `json:"fields"`
	}
	if err := s.decodeJSON(w, r, &request); err != nil {
		s.writeError(w, r, err)
		return
	}
	name := r.PathValue("name")
	if name == "users" || strings.HasPrefix(name, "_dk_") {
		s.writeError(w, r, apperr.E("api.admin.schema", apperr.CodeConflict,
			"system collections cannot be changed", nil))
		return
	}
	if _, ok := s.schema.Table(name); !ok {
		s.writeError(w, r, apperr.E("api.admin.schema", apperr.CodeNotFound,
			"collection not found", nil))
		return
	}
	fields := make([]*schema.Field, 0, len(request.Fields))
	for _, field := range request.Fields {
		if field.Reference != "" {
			s.writeError(w, r, apperr.E("api.admin.schema", apperr.CodeValidation,
				fmt.Sprintf("field %q: references are not supported for additive fields", field.Name), nil))
			return
		}
		var defaultValue any
		if field.Default != nil {
			if strings.TrimSpace(string(*field.Default)) == "null" {
				s.writeError(w, r, apperr.E("api.admin.schema", apperr.CodeValidation,
					fmt.Sprintf("field %q: null is not a supported default", field.Name), nil))
				return
			}
			if err := json.Unmarshal(*field.Default, &defaultValue); err != nil {
				s.writeError(w, r, apperr.E("api.admin.schema", apperr.CodeValidation,
					fmt.Sprintf("field %q: invalid default", field.Name), err))
				return
			}
		}
		fields = append(fields, &schema.Field{
			Name: field.Name, Type: field.Type, Required: field.Required, Unique: field.Unique,
			Default: defaultValue, Enum: field.Enum,
		})
	}

	original, err := os.ReadFile(s.schemaPath)
	if err != nil {
		s.writeError(w, r, apperr.E("api.admin.schema", apperr.CodeInternal, "could not read schema file", err))
		return
	}
	fileSchema, err := schema.Parse(strings.NewReader(string(original)))
	if err != nil {
		s.writeError(w, r, apperr.E("api.admin.schema", apperr.CodeInternal, "could not parse schema file", err))
		return
	}
	fileHash, err := schema.Hash(fileSchema)
	if err != nil {
		s.writeError(w, r, apperr.E("api.admin.schema", apperr.CodeInternal, "could not hash schema file", err))
		return
	}
	currentHash, err := schema.Hash(s.schema)
	if err != nil || fileHash != currentHash {
		s.writeError(w, r, apperr.E("api.admin.schema", apperr.CodeConflict,
			"schema file changed outside the running server; restart to load the canonical schema", err))
		return
	}
	updatedBytes, updatedSchema, err := schema.AddFieldsBytes(original, name, fields)
	if err != nil {
		s.writeSchemaEditError(w, r, err)
		return
	}

	nextQuery, err := s.query.WithSchema(updatedSchema)
	if err != nil {
		s.writeError(w, r, apperr.E("api.admin.schema", apperr.CodeInternal, "could not prepare updated query service", err))
		return
	}
	var nextPolicy = s.policy
	if s.policy != nil {
		nextPolicy, err = policy.New(updatedSchema)
		if err != nil {
			s.writeError(w, r, apperr.E("api.admin.schema", apperr.CodeValidation, "updated policy schema is invalid", err))
			return
		}
	}
	openAPI, err := schema.OpenAPI(updatedSchema)
	if err != nil {
		s.writeError(w, r, apperr.E("api.admin.schema", apperr.CodeInternal, "could not prepare updated API schema", err))
		return
	}
	openAPI = augmentOpenAPI(openAPI)

	// YAML is written first: after a crash, startup migration can always move
	// the database forward to the canonical file. On an in-process DB failure,
	// restore the old bytes before allowing requests to continue.
	if err := schema.WriteFileAtomic(s.schemaPath, updatedBytes); err != nil {
		s.writeError(w, r, apperr.E("api.admin.schema", apperr.CodeInternal, "could not persist schema file", err))
		return
	}
	if s.realtime != nil {
		s.realtime.Store.SetSchema(updatedSchema)
	}
	if _, err := migrate.ApplySchema(r.Context(), s.db, updatedSchema); err != nil {
		if s.realtime != nil {
			s.realtime.Store.SetSchema(s.schema)
		}
		if restoreErr := schema.WriteFileAtomic(s.schemaPath, original); restoreErr != nil {
			s.schemaDiverged.Store(true)
			s.writeError(w, r, apperr.E("api.admin.schema", apperr.CodeUnavailable,
				"database migration failed and the schema file could not be restored; restart the server to recover", restoreErr))
			return
		}
		s.writeError(w, r, apperr.E("api.admin.schema", apperr.CodeInternal,
			"database migration failed; the previous schema file was restored", err))
		return
	}

	s.schema = updatedSchema
	s.query = nextQuery
	s.policy = nextPolicy
	s.openapi = openAPI
	s.openapiETag = openAPIETag(openAPI)
	s.admin.SetSchemaRuntime(updatedSchema, nextQuery, nextPolicy)
	s.liveSchema.Store(&apiSchemaSnapshot{schema: updatedSchema, policy: nextPolicy})
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":              true,
		"applied":         true,
		"restartRequired": false,
		"message":         "Schema saved and applied; the new fields are active.",
	})
}

func (s *Server) writeSchemaEditError(w http.ResponseWriter, r *http.Request, err error) {
	code := apperr.CodeInternal
	message := "could not validate schema change"
	switch {
	case strings.Contains(err.Error(), "already exists"):
		code, message = apperr.CodeConflict, err.Error()
	case strings.Contains(err.Error(), "does not exist"):
		code, message = apperr.CodeNotFound, err.Error()
	case strings.Contains(err.Error(), "invalid") ||
		strings.Contains(err.Error(), "required") ||
		strings.Contains(err.Error(), "unsupported") ||
		strings.Contains(err.Error(), "not supported") ||
		strings.Contains(err.Error(), "at least") ||
		strings.Contains(err.Error(), "cannot") ||
		strings.Contains(err.Error(), "must") ||
		strings.Contains(err.Error(), "duplicate") ||
		strings.Contains(err.Error(), "reserved"):
		code, message = apperr.CodeValidation, err.Error()
	}
	s.writeError(w, r, apperr.E("api.admin.schema", code, message, err))
}

func (s *Server) handleAdminCollectionRecords(w http.ResponseWriter, r *http.Request) {
	if !s.requireAdminService(w, r) {
		return
	}
	name := r.PathValue("name")
	switch r.Method {
	case http.MethodGet:
		limit, err := intQuery(r, "limit", 25)
		if err != nil {
			s.writeError(w, r, err)
			return
		}
		page, err := s.admin.ListRecords(
			r.Context(), name,
			r.URL.Query().Get("filter"),
			r.URL.Query().Get("sort"),
			r.URL.Query().Get("cursor"),
			limit,
		)
		if err != nil {
			s.writeError(w, r, err)
			return
		}
		writeJSON(w, http.StatusOK, page)
	case http.MethodPost:
		var data map[string]any
		if err := s.decodeJSON(w, r, &data); err != nil {
			s.writeError(w, r, err)
			return
		}
		record, err := s.admin.CreateRecord(r.Context(), name, data)
		if err != nil {
			s.writeError(w, r, err)
			return
		}
		writeJSON(w, http.StatusCreated, record)
	default:
		w.Header().Set("Allow", "GET, POST")
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func (s *Server) handleAdminCollectionRecord(w http.ResponseWriter, r *http.Request) {
	if !s.requireAdminService(w, r) {
		return
	}
	name := r.PathValue("name")
	id := r.PathValue("id")
	switch r.Method {
	case http.MethodGet:
		page, err := s.admin.ListRecords(r.Context(), name, "id = "+strconv.Quote(id), "", "", 1)
		if err != nil {
			s.writeError(w, r, err)
			return
		}
		if len(page.Items) == 0 {
			s.writeError(w, r, apperr.E("api.admin.record", apperr.CodeNotFound, "record not found", nil))
			return
		}
		writeJSON(w, http.StatusOK, page.Items[0])
	case http.MethodPatch:
		var data map[string]any
		if err := s.decodeJSON(w, r, &data); err != nil {
			s.writeError(w, r, err)
			return
		}
		record, err := s.admin.UpdateRecord(r.Context(), name, id, data)
		if err != nil {
			s.writeError(w, r, err)
			return
		}
		writeJSON(w, http.StatusOK, record)
	case http.MethodDelete:
		principal, _ := PrincipalFrom(r.Context())
		if err := s.admin.DeleteRecord(r.Context(), name, id, principal.ID); err != nil {
			s.writeError(w, r, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	default:
		w.Header().Set("Allow", "GET, PATCH, DELETE")
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func (s *Server) handleAdminSessions(w http.ResponseWriter, r *http.Request) {
	if !s.requireAdminService(w, r) {
		return
	}
	limit, err := intQuery(r, "limit", 100)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	items, err := s.admin.ListSessions(r.Context(), r.URL.Query().Get("kind"), limit)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

type adminRevokeRequest struct {
	Family   string `json:"family"`
	All      bool   `json:"all"`
	Identity *struct {
		Kind       string `json:"kind"`
		Collection string `json:"collection"`
		ID         string `json:"id"`
	} `json:"identity"`
}

func (s *Server) handleAdminRevokeSessions(w http.ResponseWriter, r *http.Request) {
	if !s.requireAdminService(w, r) {
		return
	}
	var req adminRevokeRequest
	if err := s.decodeJSON(w, r, &req); err != nil {
		s.writeError(w, r, err)
		return
	}
	filter := auth.RevokeFilter{Family: strings.TrimSpace(req.Family), All: req.All}
	if req.Identity != nil {
		filter.UserID = strings.TrimSpace(req.Identity.ID)
	}
	revoked, err := s.admin.RevokeSessions(r.Context(), filter)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"revoked": revoked})
}

func (s *Server) handleAdminAdmins(w http.ResponseWriter, r *http.Request) {
	if !s.requireAdminService(w, r) {
		return
	}
	switch r.Method {
	case http.MethodGet:
		items, err := s.admin.ListAdmins(r.Context())
		if err != nil {
			s.writeError(w, r, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"items": items})
	case http.MethodPost:
		var req struct {
			Email    string `json:"email"`
			Password string `json:"password"`
		}
		if err := s.decodeJSON(w, r, &req); err != nil {
			s.writeError(w, r, err)
			return
		}
		created, err := s.admin.CreateAdmin(r.Context(), req.Email, req.Password)
		if err != nil {
			s.writeError(w, r, err)
			return
		}
		writeJSON(w, http.StatusCreated, created)
	default:
		w.Header().Set("Allow", "GET, POST")
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func (s *Server) handleAdminAdmin(w http.ResponseWriter, r *http.Request) {
	if !s.requireAdminService(w, r) {
		return
	}
	if r.Method != http.MethodDelete {
		w.Header().Set("Allow", "DELETE")
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	principal, _ := PrincipalFrom(r.Context())
	if err := s.admin.DeleteAdmin(r.Context(), r.PathValue("id"), principal.ID); err != nil {
		s.writeError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleAdminUsers(w http.ResponseWriter, r *http.Request) {
	if !s.requireAdminService(w, r) {
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		Email    string `json:"email"`
		Password string `json:"password"`
	}
	if err := s.decodeJSON(w, r, &req); err != nil {
		s.writeError(w, r, err)
		return
	}
	created, err := s.admin.CreateUser(r.Context(), req.Email, req.Password)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, created)
}

func (s *Server) handleAdminUser(w http.ResponseWriter, r *http.Request) {
	if !s.requireAdminService(w, r) {
		return
	}
	principal, _ := PrincipalFrom(r.Context())
	if r.Method != http.MethodDelete {
		w.Header().Set("Allow", "DELETE")
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	if err := s.admin.DeleteUser(r.Context(), r.PathValue("id"), principal.ID); err != nil {
		s.writeError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleAdminUserPassword(w http.ResponseWriter, r *http.Request) {
	if !s.requireAdminService(w, r) {
		return
	}
	if r.Method != http.MethodPatch && r.Method != http.MethodPost {
		w.Header().Set("Allow", "PATCH, POST")
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		Password string `json:"password"`
	}
	if err := s.decodeJSON(w, r, &req); err != nil {
		s.writeError(w, r, err)
		return
	}
	if err := s.admin.UpdatePassword(r.Context(), r.PathValue("id"), req.Password); err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleAdminLogs(w http.ResponseWriter, r *http.Request) {
	if !s.requireAdminService(w, r) {
		return
	}
	limit, err := intQuery(r, "limit", 200)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	status := 0
	if raw := strings.TrimSpace(r.URL.Query().Get("status")); raw != "" {
		status, err = strconv.Atoi(raw)
		if err != nil {
			s.writeError(w, r, apperr.E("api.admin.logs", apperr.CodeValidation, "invalid status", err))
			return
		}
	}
	if s.logs == nil {
		writeJSON(w, http.StatusOK, map[string]any{"items": []any{}, "total": 0, "truncated": false})
		return
	}
	items, total, truncated := s.logs.List(r.URL.Query().Get("q"), status, limit)
	writeJSON(w, http.StatusOK, map[string]any{"items": items, "total": total, "truncated": truncated})
}

func (s *Server) handleAdminSettings(w http.ResponseWriter, r *http.Request) {
	if !s.requireAdminService(w, r) {
		return
	}
	switch r.Method {
	case http.MethodGet:
		writeJSON(w, http.StatusOK, s.admin.Settings())
	case http.MethodPatch:
		var patch admin.SettingsPatch
		if err := s.decodeJSON(w, r, &patch); err != nil {
			s.writeError(w, r, err)
			return
		}
		settings, err := s.admin.UpdateSettings(r.Context(), patch)
		if err != nil {
			s.writeError(w, r, err)
			return
		}
		writeJSON(w, http.StatusOK, settings)
	default:
		w.Header().Set("Allow", "GET, PATCH")
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func (s *Server) handleAdminCheck(w http.ResponseWriter, r *http.Request) {
	if !s.requireAdminService(w, r) {
		return
	}
	report, err := s.admin.Check(r.Context())
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, report)
}

func (s *Server) handleAdminBackup(w http.ResponseWriter, r *http.Request) {
	if !s.requireAdminService(w, r) {
		return
	}
	path, err := s.admin.CreateBackup(r.Context())
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	defer os.Remove(path)
	file, err := os.Open(path)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	w.Header().Set("Content-Type", "application/vnd.sqlite3")
	w.Header().Set("Content-Disposition", `attachment; filename="doketfire-backup.db"`)
	http.ServeContent(w, r, "doketfire-backup.db", info.ModTime(), file)
}

func (s *Server) handleAdminCompact(w http.ResponseWriter, r *http.Request) {
	if !s.requireAdminService(w, r) {
		return
	}
	report, err := s.admin.Compact(r.Context())
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, report)
}

func (s *Server) handleAdminRestore(w http.ResponseWriter, r *http.Request) {
	if !s.requireAdminService(w, r) {
		return
	}
	s.writeError(w, r, admin.RestoreError)
}

func (s *Server) handleAdminRulesTest(w http.ResponseWriter, r *http.Request) {
	if !s.requireAdminService(w, r) {
		return
	}
	var req struct {
		Collection string         `json:"collection"`
		Operation  string         `json:"operation"`
		Rule       string         `json:"rule"`
		Auth       map[string]any `json:"auth"`
		Resource   map[string]any `json:"resource"`
		Body       map[string]any `json:"body"`
		Query      map[string]any `json:"query"`
	}
	if err := s.decodeJSON(w, r, &req); err != nil {
		s.writeError(w, r, err)
		return
	}
	principal := authn.Principal{}
	if req.Auth != nil {
		principal.ID, _ = req.Auth["id"].(string)
		principal.Email, _ = req.Auth["email"].(string)
		principal.Role, _ = req.Auth["role"].(string)
	}
	allowed, err := s.admin.TestRule(req.Rule, principal, req.Resource, req.Body, req.Query)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"allowed":    allowed,
		"locked":     false,
		"collection": req.Collection,
		"operation":  req.Operation,
		"rule":       req.Rule,
	})
}
