// Package admin implements the operational API used by the embedded panel.
//
// The package is intentionally separate from the public document API: every
// method here assumes the caller is already authenticated as a superuser.
// Authorization of the HTTP layer lives in internal/api.
package admin

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/mail"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/doketfire/doketfire/internal/apperr"
	"github.com/doketfire/doketfire/internal/auth"
	"github.com/doketfire/doketfire/internal/authn"
	"github.com/doketfire/doketfire/internal/policy"
	"github.com/doketfire/doketfire/internal/query"
	"github.com/doketfire/doketfire/internal/schema"
	"github.com/doketfire/doketfire/internal/store"
	"github.com/doketfire/doketfire/internal/store/migrate"
)

// UsersCollection is the virtual collection that exposes accounts in the
// panel. It is not part of doketfire.yaml; the auth tables own the data.
const UsersCollection = "users"

// Options configures the admin service.
type Options struct {
	Version      string
	DBPath       string
	CORSOrigins  []string
	LogRetention int
}

// Service provides panel operations over the schema, query and auth services.
type Service struct {
	db     store.DB
	schema *schema.Schema
	query  *query.Service
	auth   *auth.Service
	policy *policy.Engine
	opts   Options

	mu       sync.RWMutex
	settings Settings
	onChange func(Settings)
}

// New builds the admin service and loads persisted panel settings.
func New(
	ctx context.Context,
	db store.DB,
	sch *schema.Schema,
	querySvc *query.Service,
	authSvc *auth.Service,
	pol *policy.Engine,
	opts Options,
) (*Service, error) {
	if db == nil {
		return nil, errors.New("admin: database is required")
	}
	if sch == nil {
		return nil, errors.New("admin: schema is required")
	}
	if querySvc == nil {
		return nil, errors.New("admin: query service is required")
	}
	if authSvc == nil {
		return nil, errors.New("admin: auth service is required")
	}
	if opts.LogRetention <= 0 {
		opts.LogRetention = 500
	}
	s := &Service{
		db:     db,
		schema: sch,
		query:  querySvc,
		auth:   authSvc,
		policy: pol,
		opts:   opts,
		settings: Settings{
			Title:         "Doketfire",
			CORSOrigins:   append([]string(nil), opts.CORSOrigins...),
			AuthRateLimit: 10,
			LogRetention:  opts.LogRetention,
		},
	}
	if err := s.loadSettings(ctx); err != nil {
		return nil, err
	}
	return s, nil
}

// SetOnSettingsChange registers a callback invoked after settings are saved.
func (s *Service) SetOnSettingsChange(fn func(Settings)) {
	s.mu.Lock()
	s.onChange = fn
	s.mu.Unlock()
}

// SetSchemaRuntime replaces the immutable schema dependencies after a live
// schema migration. The API coordinates this swap with its request gate.
func (s *Service) SetSchemaRuntime(sch *schema.Schema, querySvc *query.Service, pol *policy.Engine) {
	s.schema = sch
	s.query = querySvc
	s.policy = pol
}

// Collection is one row of the panel collection list.
type Collection struct {
	Name          string `json:"name"`
	Type          string `json:"type"`
	System        bool   `json:"system,omitempty"`
	Realtime      bool   `json:"realtime,omitempty"`
	DocumentCount int64  `json:"documentCount"`
}

// ListCollections returns every user collection plus the virtual users
// collection so the panel can manage accounts.
func (s *Service) ListCollections(ctx context.Context) ([]Collection, error) {
	out := make([]Collection, 0, len(s.schema.Tables)+1)
	for _, t := range s.schema.Tables {
		count, err := s.query.Count(ctx, query.CountRequest{Collection: t.Name})
		if err != nil {
			return nil, err
		}
		out = append(out, Collection{Name: t.Name, Type: "base", Realtime: t.Realtime, DocumentCount: count})
	}
	var users int64
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM _dk_users`).Scan(&users); err != nil {
		return nil, fmt.Errorf("admin: count users: %w", err)
	}
	out = append(out, Collection{Name: UsersCollection, Type: "auth", System: true, DocumentCount: users})
	return out, nil
}

// Field is the panel representation of a schema column.
type Field struct {
	Name       string         `json:"name"`
	Type       string         `json:"type"`
	SchemaType string         `json:"schemaType,omitempty"`
	Required   bool           `json:"required"`
	Unique     bool           `json:"unique"`
	Default    any            `json:"default,omitempty"`
	Min        *float64       `json:"min,omitempty"`
	Max        *float64       `json:"max,omitempty"`
	Pattern    string         `json:"pattern,omitempty"`
	Enum       []string       `json:"enum,omitempty"`
	Ref        map[string]any `json:"ref,omitempty"`
}

// Index is the panel representation of a table index.
type Index struct {
	Name   string       `json:"name"`
	Unique bool         `json:"unique"`
	Where  string       `json:"where,omitempty"`
	Fields []IndexField `json:"fields"`
}

// IndexField is one column inside a panel index.
type IndexField struct {
	Name string `json:"name"`
	Desc bool   `json:"desc,omitempty"`
}

// Detail is the schema view used by the collection screen.
type Detail struct {
	Name          string            `json:"name"`
	Type          string            `json:"type"`
	System        bool              `json:"system,omitempty"`
	Realtime      bool              `json:"realtime,omitempty"`
	DocumentCount int64             `json:"documentCount"`
	Fields        []Field           `json:"fields"`
	Indexes       []Index           `json:"indexes"`
	Rules         map[string]string `json:"rules"`
	Cascade       []Cascade         `json:"cascade"`
}

// Cascade describes a foreign-key relationship.
type Cascade struct {
	Collection string `json:"collection"`
	Field      string `json:"field"`
	OnDelete   string `json:"onDelete,omitempty"`
}

// Detail returns the schema metadata for one collection.
func (s *Service) Detail(ctx context.Context, name string) (*Detail, error) {
	if name == UsersCollection {
		return s.usersDetail(ctx)
	}
	t, ok := s.schema.Table(name)
	if !ok {
		return nil, apperr.E("admin.detail", apperr.CodeNotFound, "collection not found", nil)
	}
	count, err := s.query.Count(ctx, query.CountRequest{Collection: name})
	if err != nil {
		return nil, err
	}
	detail := &Detail{
		Name:          t.Name,
		Type:          "base",
		Realtime:      t.Realtime,
		DocumentCount: count,
		Fields:        make([]Field, 0, len(t.Fields)),
		Indexes:       make([]Index, 0, len(t.Indexes)),
		Rules:         make(map[string]string, len(t.Permissions)+1),
		Cascade:       make([]Cascade, 0),
	}
	for _, f := range t.Fields {
		field := Field{
			Name:       f.Name,
			Type:       panelFieldType(f.Type),
			SchemaType: string(f.Type),
			Required:   f.Required,
			Unique:     f.Unique,
			Default:    f.Default,
			Min:        f.Min,
			Max:        f.Max,
			Pattern:    f.Pattern,
			Enum:       f.Enum,
		}
		if f.Ref != nil {
			field.Ref = map[string]any{
				"table":    f.Ref.Table,
				"field":    f.Ref.Field,
				"onDelete": f.Ref.OnDelete,
			}
			detail.Cascade = append(detail.Cascade, Cascade{
				Collection: f.Ref.Table, Field: f.Ref.Field, OnDelete: f.Ref.OnDelete,
			})
		}
		detail.Fields = append(detail.Fields, field)
	}
	for _, idx := range t.Indexes {
		item := Index{Name: idx.Name, Unique: idx.Unique, Where: idx.Where, Fields: make([]IndexField, 0, len(idx.Fields))}
		for _, f := range idx.Fields {
			item.Fields = append(item.Fields, IndexField{Name: f.Name, Desc: f.Desc})
		}
		detail.Indexes = append(detail.Indexes, item)
	}
	for action, rule := range t.Permissions {
		key := string(action)
		if key == string(schema.ActionRead) {
			key = "view"
		}
		detail.Rules[key] = rule
	}
	return detail, nil
}

func (s *Service) usersDetail(ctx context.Context) (*Detail, error) {
	var count int64
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM _dk_users`).Scan(&count); err != nil {
		return nil, fmt.Errorf("admin: count users: %w", err)
	}
	return &Detail{
		Name:          UsersCollection,
		Type:          "auth",
		System:        true,
		DocumentCount: count,
		Fields: []Field{
			{Name: "id", Type: "string", SchemaType: "text", Required: true},
			{Name: "email", Type: "string", SchemaType: "text", Required: true, Unique: true},
			{Name: "role", Type: "string", SchemaType: "text", Required: true},
			{Name: "verified", Type: "bool", SchemaType: "boolean"},
		},
		Indexes: []Index{},
		Rules:   map[string]string{},
		Cascade: []Cascade{},
	}, nil
}

func panelFieldType(t schema.FieldType) string {
	switch t {
	case schema.TypeInteger, schema.TypeReal, schema.TypeTimestamp:
		return "number"
	case schema.TypeBoolean:
		return "bool"
	case schema.TypeJSON:
		return "object"
	case schema.TypeBlob:
		return "file"
	default:
		return "string"
	}
}

// Page is one page of panel records. The cursor is opaque.
type Page struct {
	Items      []map[string]any `json:"items"`
	NextCursor string           `json:"nextCursor,omitempty"`
}

// ListRecords returns one page of records bypassing user policies because the
// caller is a superuser.
func (s *Service) ListRecords(ctx context.Context, name, filter, sort, cursor string, limit int) (Page, error) {
	if name == UsersCollection {
		return s.listUsers(ctx, filter, sort, limit)
	}
	page, err := s.query.List(ctx, query.ListRequest{
		Collection: name,
		Filter:     filter,
		Sort:       sort,
		Cursor:     cursor,
		Limit:      limit,
	})
	if err != nil {
		return Page{}, err
	}
	return Page{Items: page.Records, NextCursor: page.NextCursor}, nil
}

// listUsers applies filter and sort in memory with the same semantics as
// the document query path. Cursor pagination is not supported for users:
// NextCursor is always empty, as before.
func (s *Service) listUsers(ctx context.Context, filter, sortRaw string, limit int) (Page, error) {
	if limit <= 0 || limit > 500 {
		limit = 500
	}
	users, err := s.auth.ListUsers(ctx)
	if err != nil {
		return Page{}, err
	}
	items := make([]map[string]any, 0, len(users))
	for _, u := range users {
		items = append(items, userRecord(u))
	}
	if strings.TrimSpace(filter) != "" {
		expr, err := query.ParseFilter(filter)
		if err != nil {
			return Page{}, err
		}
		filtered := items[:0]
		for _, item := range items {
			if query.EvalFilter(expr, item) {
				filtered = append(filtered, item)
			}
		}
		items = filtered
	}
	if strings.TrimSpace(sortRaw) != "" {
		keys, err := parseUserSort(sortRaw)
		if err != nil {
			return Page{}, err
		}
		sort.SliceStable(items, func(i, j int) bool {
			for _, k := range keys {
				if c := compareRecordValues(items[i][k.field], items[j][k.field]); c != 0 {
					if k.desc {
						return c > 0
					}
					return c < 0
				}
			}
			return false
		})
	}
	if len(items) > limit {
		items = items[:limit]
	}
	return Page{Items: items}, nil
}

type userSortKey struct {
	field string
	desc  bool
}

func parseUserSort(raw string) ([]userSortKey, error) {
	allowed := map[string]bool{
		"id": true, "email": true, "role": true,
		"verified": true, "created": true, "updated": true,
	}
	var keys []userSortKey
	for _, part := range strings.Split(raw, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		key := userSortKey{field: part}
		if strings.HasPrefix(part, "-") {
			key.field = strings.TrimSpace(strings.TrimPrefix(part, "-"))
			key.desc = true
		}
		if !allowed[key.field] {
			return nil, fmt.Errorf("admin: unknown sort field %q", key.field)
		}
		keys = append(keys, key)
	}
	return keys, nil
}

func compareRecordValues(a, b any) int {
	switch av := a.(type) {
	case string:
		bv, _ := b.(string)
		return strings.Compare(av, bv)
	case bool:
		bv, _ := b.(bool)
		switch {
		case av == bv:
			return 0
		case !av:
			return -1
		default:
			return 1
		}
	case time.Time:
		bv, _ := b.(time.Time)
		switch {
		case av.Before(bv):
			return -1
		case av.After(bv):
			return 1
		default:
			return 0
		}
	default:
		return strings.Compare(fmt.Sprint(a), fmt.Sprint(b))
	}
}

func userRecord(u auth.User) map[string]any {
	return map[string]any{
		"id":       u.ID,
		"email":    u.Email,
		"role":     u.Role,
		"verified": u.Verified,
		"created":  u.CreatedAt,
		"updated":  u.UpdatedAt,
	}
}

// CreateRecord creates a document as a superuser. The users collection is
// special-cased to create an account.
func (s *Service) CreateRecord(ctx context.Context, name string, data map[string]any) (map[string]any, error) {
	if name == UsersCollection {
		email, _ := data["email"].(string)
		password, _ := data["password"].(string)
		role := "user"
		if raw, ok := data["role"].(string); ok && strings.TrimSpace(raw) != "" {
			role = strings.TrimSpace(raw)
		}
		u, err := s.auth.CreateUser(ctx, email, password, role)
		if err != nil {
			return nil, err
		}
		return userRecord(*u), nil
	}
	return s.query.Create(ctx, query.CreateRequest{Collection: name, Data: data})
}

// UpdateRecord updates a document as a superuser. The users collection is
// mapped onto the account service so the panel can edit roles and passwords.
func (s *Service) UpdateRecord(ctx context.Context, name, id string, data map[string]any) (map[string]any, error) {
	if name == UsersCollection {
		patch := auth.UserPatch{}
		if raw, ok := data["email"].(string); ok {
			patch.Email = &raw
		}
		if raw, ok := data["role"].(string); ok {
			patch.Role = &raw
		}
		if raw, ok := data["verified"].(bool); ok {
			patch.Verified = &raw
		}
		if raw, ok := data["password"].(string); ok && strings.TrimSpace(raw) != "" {
			patch.Password = &raw
		}
		user, err := s.auth.UpdateUser(ctx, id, patch)
		if err != nil {
			return nil, err
		}
		return userRecord(*user), nil
	}
	var version *int64
	if raw, ok := data["version"]; ok {
		if n, ok := numberToInt64(raw); ok {
			version = &n
		}
	}
	return s.query.Update(ctx, query.UpdateRequest{Collection: name, ID: id, Data: data, Version: version})
}

// DeleteRecord deletes a document as a superuser. For the virtual users
// collection actorID protects the caller from deleting their own account.
func (s *Service) DeleteRecord(ctx context.Context, name, id, actorID string) error {
	if name == UsersCollection {
		return s.DeleteUser(ctx, id, actorID)
	}
	return s.query.Delete(ctx, query.DeleteRequest{Collection: name, ID: id})
}

func numberToInt64(v any) (int64, bool) {
	switch n := v.(type) {
	case int64:
		return n, true
	case int:
		return int64(n), true
	case float64:
		return int64(n), true
	case json.Number:
		value, err := n.Int64()
		return value, err == nil
	default:
		return 0, false
	}
}

// ListAdmins returns administrative accounts ordered by creation time.
func (s *Service) ListAdmins(ctx context.Context) ([]map[string]any, error) {
	users, err := s.auth.ListUsers(ctx)
	if err != nil {
		return nil, err
	}
	items := make([]map[string]any, 0, 4)
	for _, u := range users {
		if !isAdminRole(u.Role) {
			continue
		}
		items = append(items, map[string]any{
			"id":      u.ID,
			"email":   u.Email,
			"created": u.CreatedAt,
			"updated": u.UpdatedAt,
		})
	}
	return items, nil
}

// CreateAdmin provisions a superuser.
func (s *Service) CreateAdmin(ctx context.Context, email, password string) (map[string]any, error) {
	u, err := s.auth.CreateUser(ctx, email, password, "admin")
	if err != nil {
		return nil, err
	}
	return map[string]any{"id": u.ID, "email": u.Email}, nil
}

// DeleteAdmin removes a superuser while protecting the caller and the last
// administrative account.
func (s *Service) DeleteAdmin(ctx context.Context, id, actorID string) error {
	id = strings.TrimSpace(id)
	if id == "" {
		return apperr.E("admin.delete_admin", apperr.CodeValidation, "admin id is required", nil)
	}
	if id == actorID {
		return apperr.E("admin.delete_admin", apperr.CodeConflict, "you cannot delete your own account", nil)
	}
	target, err := s.auth.GetUser(ctx, id)
	if err != nil {
		return err
	}
	if !isAdminRole(target.Role) {
		return apperr.E("admin.delete_admin", apperr.CodeValidation, "account is not a superuser", nil)
	}
	count, err := s.auth.CountAdmins(ctx)
	if err != nil {
		return err
	}
	if count <= 1 {
		return apperr.E("admin.delete_admin", apperr.CodeConflict, "at least one superuser is required", nil)
	}
	return s.auth.DeleteUser(ctx, id)
}

// CreateUser provisions a regular account.
func (s *Service) CreateUser(ctx context.Context, email, password string) (map[string]any, error) {
	u, err := s.auth.CreateUser(ctx, email, password, "user")
	if err != nil {
		return nil, err
	}
	return userRecord(*u), nil
}

// UpdatePassword replaces an account password and revokes its sessions.
func (s *Service) UpdatePassword(ctx context.Context, id, password string) error {
	return s.auth.SetPassword(ctx, id, password)
}

// DeleteUser removes a regular account, protecting administrative accounts.
func (s *Service) DeleteUser(ctx context.Context, id, actorID string) error {
	user, err := s.auth.GetUser(ctx, id)
	if err != nil {
		return err
	}
	if isAdminRole(user.Role) {
		return s.DeleteAdmin(ctx, id, actorID)
	}
	return s.auth.DeleteUser(ctx, id)
}

func isAdminRole(role string) bool {
	return role == "admin" || role == "superuser"
}

// ListSessions returns session metadata for the panel.
func (s *Service) ListSessions(ctx context.Context, kind string, limit int) ([]auth.Session, error) {
	return s.auth.ListSessions(ctx, kind, limit)
}

// RevokeSessions revokes matching refresh sessions.
func (s *Service) RevokeSessions(ctx context.Context, filter auth.RevokeFilter) (int64, error) {
	return s.auth.RevokeSessions(ctx, filter)
}

// ValidateEmail exposes the email rule used by admin account handlers.
func ValidateEmail(email string) error {
	email = strings.TrimSpace(email)
	if email == "" {
		return apperr.E("admin.email", apperr.CodeValidation, "email is required", nil).
			WithDetail("field", "email")
	}
	address, err := mail.ParseAddress(email)
	if err != nil || address.Address != email {
		return apperr.E("admin.email", apperr.CodeValidation, "invalid email", err).
			WithDetail("field", "email")
	}
	return nil
}

// TestRule evaluates an arbitrary CEL expression with a synthetic context.
func (s *Service) TestRule(source string, p authn.Principal, resource, body, queryCtx map[string]any) (bool, error) {
	if s.policy == nil {
		return false, apperr.E("admin.rules", apperr.CodeInternal, "policy engine is not configured", nil)
	}
	allowed, err := s.policy.Test(source, p, resource, body, queryCtx)
	if err != nil {
		return false, apperr.E("admin.rules", apperr.CodeValidation, "invalid rule", err)
	}
	return allowed, nil
}

// Settings is the persisted panel configuration.
type Settings struct {
	Title         string   `json:"title"`
	CORSOrigins   []string `json:"corsOrigins"`
	AuthRateLimit int      `json:"authRateLimit"`
	LogRetention  int      `json:"logRetention"`
	UpdatedAt     int64    `json:"updatedAt,omitempty"`
}

// Settings returns a copy of the current panel settings.
func (s *Service) Settings() Settings {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := s.settings
	out.CORSOrigins = append([]string(nil), s.settings.CORSOrigins...)
	return out
}

// SettingsPatch is the mutable subset accepted by PATCH.
type SettingsPatch struct {
	Title         *string   `json:"title"`
	CORSOrigins   *[]string `json:"corsOrigins"`
	AuthRateLimit *int      `json:"authRateLimit"`
	LogRetention  *int      `json:"logRetention"`
}

// UpdateSettings validates and persists the panel settings.
func (s *Service) UpdateSettings(ctx context.Context, patch SettingsPatch) (Settings, error) {
	s.mu.Lock()
	next := s.settings
	if patch.Title != nil {
		next.Title = strings.TrimSpace(*patch.Title)
	}
	if patch.CORSOrigins != nil {
		origins, err := normalizeOrigins(*patch.CORSOrigins)
		if err != nil {
			s.mu.Unlock()
			return Settings{}, err
		}
		next.CORSOrigins = origins
	}
	if patch.AuthRateLimit != nil {
		next.AuthRateLimit = *patch.AuthRateLimit
	}
	if patch.LogRetention != nil {
		next.LogRetention = *patch.LogRetention
	}
	if len(next.Title) == 0 || len(next.Title) > 80 {
		s.mu.Unlock()
		return Settings{}, apperr.E("admin.settings", apperr.CodeValidation,
			"title must contain between 1 and 80 characters", nil).WithDetail("field", "title")
	}
	if next.AuthRateLimit < 1 || next.AuthRateLimit > 1000 {
		s.mu.Unlock()
		return Settings{}, apperr.E("admin.settings", apperr.CodeValidation,
			"authRateLimit must be between 1 and 1000", nil).WithDetail("field", "authRateLimit")
	}
	if next.LogRetention < 50 || next.LogRetention > 5000 {
		s.mu.Unlock()
		return Settings{}, apperr.E("admin.settings", apperr.CodeValidation,
			"logRetention must be between 50 and 5000", nil).WithDetail("field", "logRetention")
	}
	next.UpdatedAt = time.Now().UTC().UnixMilli()
	data, err := json.Marshal(next)
	if err != nil {
		s.mu.Unlock()
		return Settings{}, fmt.Errorf("admin: encode settings: %w", err)
	}
	if _, err := s.db.ExecContext(ctx, `
		INSERT INTO _dk_settings (id, data, updated_at) VALUES (1, ?, ?)
		ON CONFLICT(id) DO UPDATE SET data = excluded.data, updated_at = excluded.updated_at`,
		string(data), next.UpdatedAt); err != nil {
		s.mu.Unlock()
		return Settings{}, fmt.Errorf("admin: save settings: %w", err)
	}
	s.settings = next
	callback := s.onChange
	s.mu.Unlock()

	if callback != nil {
		callback(s.Settings())
	}
	return s.Settings(), nil
}

func (s *Service) loadSettings(ctx context.Context) error {
	var raw string
	err := s.db.QueryRowContext(ctx, `SELECT data FROM _dk_settings WHERE id = 1`).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("admin: load settings: %w", err)
	}
	var stored Settings
	if err := json.Unmarshal([]byte(raw), &stored); err != nil {
		return fmt.Errorf("admin: decode settings: %w", err)
	}
	s.mu.Lock()
	s.settings = stored
	s.mu.Unlock()
	return nil
}

func normalizeOrigins(origins []string) ([]string, error) {
	out := make([]string, 0, len(origins))
	for _, raw := range origins {
		origin := strings.TrimSpace(raw)
		if origin == "" {
			continue
		}
		if origin == "*" {
			out = append(out, origin)
			continue
		}
		parsed, err := url.Parse(origin)
		if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
			return nil, apperr.E("admin.settings", apperr.CodeValidation,
				"invalid CORS origin", err).WithDetail("origin", origin)
		}
		out = append(out, origin)
	}
	return out, nil
}

// CheckReport is the result of an integrity check.
type CheckReport struct {
	Issues       []string `json:"issues"`
	Collections  int      `json:"collections"`
	Documents    int64    `json:"documents"`
	IndexEntries int64    `json:"indexEntries"`
	Truncated    bool     `json:"truncated"`
}

// Check runs PRAGMA integrity_check, schema drift detection and row counts.
func (s *Service) Check(ctx context.Context) (CheckReport, error) {
	report := CheckReport{Issues: []string{}}

	rows, err := s.db.QueryContext(ctx, `PRAGMA integrity_check(20)`)
	if err != nil {
		return report, fmt.Errorf("admin: integrity check: %w", err)
	}
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			rows.Close()
			return report, fmt.Errorf("admin: integrity check: %w", err)
		}
		if line != "ok" {
			report.Issues = append(report.Issues, line)
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return report, fmt.Errorf("admin: integrity check: %w", err)
	}
	rows.Close()

	drift, err := migrate.CheckDrift(ctx, s.db, s.schema)
	if err != nil {
		return report, err
	}
	if drift.Drifted {
		report.Issues = append(report.Issues, drift.Reasons...)
	}

	report.Collections = len(s.schema.Tables) + 1
	for _, t := range s.schema.Tables {
		var count int64
		stmt := fmt.Sprintf(`SELECT COUNT(*) FROM %s`, schema.QuoteIdent(t.Name))
		if err := s.db.QueryRowContext(ctx, stmt).Scan(&count); err != nil {
			report.Issues = append(report.Issues, fmt.Sprintf("%s: %v", t.Name, err))
			continue
		}
		report.Documents += count
	}
	var users int64
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM _dk_users`).Scan(&users); err != nil {
		report.Issues = append(report.Issues, fmt.Sprintf("users: %v", err))
	} else {
		report.Documents += users
	}
	if err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM sqlite_master WHERE type = 'index' AND name NOT LIKE 'sqlite_%'`,
	).Scan(&report.IndexEntries); err != nil {
		report.Issues = append(report.Issues, fmt.Sprintf("indexes: %v", err))
	}
	if len(report.Issues) > 20 {
		report.Issues = report.Issues[:20]
		report.Truncated = true
	}
	return report, nil
}

// Backup creates a consistent SQLite snapshot and returns its bytes.
// CreateBackup writes a consistent SQLite snapshot to a temporary file and
// returns its path. The file is created next to the database when known so the
// snapshot uses the same volume and disk space. The caller must remove it.
func (s *Service) CreateBackup(ctx context.Context) (string, error) {
	dir := ""
	if path := strings.TrimSpace(s.opts.DBPath); path != "" {
		dir = filepath.Dir(path)
	}
	file, err := os.CreateTemp(dir, ".doketfire-backup-*.db")
	if err != nil {
		return "", fmt.Errorf("admin: backup: %w", err)
	}
	name := file.Name()
	_ = file.Close()
	_ = os.Remove(name)

	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	if _, err := s.db.ExecContext(ctx, `VACUUM INTO ?`, name); err != nil {
		_ = os.Remove(name)
		return "", fmt.Errorf("admin: backup: %w", err)
	}
	return name, nil
}

// CompactReport describes a VACUUM run.
type CompactReport struct {
	Before int64 `json:"before"`
	After  int64 `json:"after"`
	Saved  int64 `json:"saved"`
}

// Compact runs VACUUM and reports the file size difference.
func (s *Service) Compact(ctx context.Context) (CompactReport, error) {
	if strings.TrimSpace(s.opts.DBPath) == "" {
		return CompactReport{}, apperr.E("admin.compact", apperr.CodeInternal, "database path is not configured", nil)
	}
	info, err := os.Stat(s.opts.DBPath)
	if err != nil {
		return CompactReport{}, fmt.Errorf("admin: stat database: %w", err)
	}
	before := info.Size()
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	if _, err := s.db.ExecContext(ctx, `VACUUM`); err != nil {
		return CompactReport{}, fmt.Errorf("admin: vacuum: %w", err)
	}
	info, err = os.Stat(s.opts.DBPath)
	if err != nil {
		return CompactReport{}, fmt.Errorf("admin: stat database: %w", err)
	}
	after := info.Size()
	return CompactReport{Before: before, After: after, Saved: before - after}, nil
}

// RestoreError explains why restoring must happen offline.
var RestoreError = apperr.E("admin.restore", apperr.CodeConflict,
	"restore is offline: stop the server and run `doketfire restore -in <file>`", nil)

// Version returns the build version reported to the panel.
func (s *Service) Version() string { return s.opts.Version }

// DatabasePath returns the configured database path.
func (s *Service) DatabasePath() string { return filepath.Clean(s.opts.DBPath) }
