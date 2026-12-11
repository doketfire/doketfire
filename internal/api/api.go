// Package api implements the v1.0 document API over the SQL store.
//
// The handler layer parses requests, enforces request limits and serializes
// responses. All data access goes through query.Service; no handler writes
// SQL or evaluates authorization rules.
package api

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/oklog/ulid/v2"

	"github.com/doketfire/doketfire/internal/apperr"

	"github.com/doketfire/doketfire/internal/admin"
	"github.com/doketfire/doketfire/internal/auth"
	"github.com/doketfire/doketfire/internal/authn"
	"github.com/doketfire/doketfire/internal/files"
	"github.com/doketfire/doketfire/internal/policy"
	"github.com/doketfire/doketfire/internal/query"
	"github.com/doketfire/doketfire/internal/realtime"
	"github.com/doketfire/doketfire/internal/schema"
)

// DefaultMaxBodyBytes bounds JSON request bodies.
const DefaultMaxBodyBytes int64 = 1 << 20

// Config controls HTTP-level limits and CORS.
type Config struct {
	MaxBodyBytes int64
	// AuthRateLimit is the fallback attempts-per-minute budget for login and
	// registration when the admin service is not configured. Panel settings
	// take precedence at runtime.
	AuthRateLimit int
	// TrustProxy makes client identity (logs and auth rate limiting) honor
	// X-Forwarded-For. Enable it only behind a trusted reverse proxy.
	TrustProxy bool
	// Metrics exposes GET /metrics in Prometheus text format.
	Metrics        bool
	AllowedOrigins []string
}

// Principal is the authenticated caller passed to downstream services. The
// concrete v1 auth implementation lives in internal/auth.
type Principal = authn.Principal

// Authenticator resolves a caller from a request. An error means 401.
type Authenticator interface {
	Authenticate(*http.Request) (Principal, error)
}

// Deps are the services required by the API.
type Deps struct {
	Schema      *schema.Schema
	SchemaPath  string
	Query       *query.Service
	Auth        Authenticator
	AuthService *auth.Service
	Admin       *admin.Service
	// Policy enforces CEL deny-by-default authorization. When nil no policy
	// is enforced; production wiring must always supply it.
	Policy   *policy.Engine
	Realtime *realtime.Runtime
	Files    *files.Service
	DB       *sql.DB
	OpenAPI  []byte
	Config   Config
	Logger   *slog.Logger
}

// Server is the v1 HTTP API.
type Server struct {
	schema          *schema.Schema
	schemaPath      string
	schemaGate      sync.RWMutex
	schemaDiverged  atomic.Bool
	liveSchema      atomic.Pointer[apiSchemaSnapshot]
	query           *query.Service
	auth            Authenticator
	authService     *auth.Service
	admin           *admin.Service
	policy          *policy.Engine
	realtime        *realtime.Runtime
	files           *files.Service
	db              *sql.DB
	openapi         []byte
	openapiETag     string
	cfg             Config
	logger          *slog.Logger
	logs            *logBuffer
	authLimiter     *authRateLimiter
	metrics         *httpMetrics
	originsMu       sync.RWMutex
	origins         map[string]struct{}
	allowAllOrigins bool
}

type apiSchemaSnapshot struct {
	schema *schema.Schema
	policy *policy.Engine
}

// New builds the router and middleware chain. Middleware order is recover,
// request ID, security headers, CORS, then authentication.
func New(deps Deps) (http.Handler, error) {
	if deps.Schema == nil {
		return nil, errors.New("api: schema is required")
	}
	if deps.Query == nil {
		return nil, errors.New("api: query service is required")
	}

	cfg := deps.Config
	if cfg.MaxBodyBytes <= 0 {
		cfg.MaxBodyBytes = DefaultMaxBodyBytes
	}

	doc := deps.OpenAPI
	if doc == nil {
		var err error
		doc, err = schema.OpenAPI(deps.Schema)
		if err != nil {
			return nil, fmt.Errorf("api: generate openapi: %w", err)
		}
	}

	doc = augmentOpenAPI(doc)

	if deps.Realtime != nil && deps.Policy == nil {
		return nil, errors.New("api: realtime requires a configured policy")
	}
	if deps.Files != nil && deps.Policy == nil {
		return nil, errors.New("api: files require a configured policy")
	}

	s := &Server{
		schema:      deps.Schema,
		schemaPath:  deps.SchemaPath,
		query:       deps.Query,
		auth:        deps.Auth,
		authService: deps.AuthService,
		admin:       deps.Admin,
		policy:      deps.Policy,
		realtime:    deps.Realtime,
		files:       deps.Files,
		db:          deps.DB,
		openapi:     doc,
		openapiETag: openAPIETag(doc),
		cfg:         cfg,
		logger:      deps.Logger,
		origins:     make(map[string]struct{}, len(cfg.AllowedOrigins)),
		logs:        newLogBuffer(500),
		authLimiter: newAuthRateLimiter(time.Minute),
	}
	if s.logger == nil {
		s.logger = slog.Default()
	}
	s.liveSchema.Store(&apiSchemaSnapshot{schema: s.schema, policy: s.policy})
	if cfg.Metrics {
		s.metrics = newHTTPMetrics()
	}
	s.applyOrigins(cfg.AllowedOrigins)
	if s.admin != nil {
		settings := s.admin.Settings()
		s.applyOrigins(settings.CORSOrigins)
		s.logs.SetMax(settings.LogRetention)
		s.admin.SetOnSettingsChange(func(next admin.Settings) {
			s.applyOrigins(next.CORSOrigins)
			s.logs.SetMax(next.LogRetention)
		})
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/health", s.handleHealth)
	mux.HandleFunc("GET /api/ready", s.handleReady)
	if s.metrics != nil {
		mux.HandleFunc("GET /metrics", s.handleMetrics)
	}
	mux.HandleFunc("GET /api/openapi.json", s.handleOpenAPI)
	mux.HandleFunc("GET /api/collections", s.handleCollections)
	adminMux := http.NewServeMux()
	adminMux.HandleFunc("GET /api/admin/collections", s.handleAdminCollections)
	adminMux.HandleFunc("POST /api/admin/collections", s.handleAdminCollectionMutation)
	adminMux.HandleFunc("GET /api/admin/collections/{name}", s.handleAdminCollectionDetail)
	adminMux.HandleFunc("PATCH /api/admin/collections/{name}", s.handleAdminCollectionMutation)
	adminMux.HandleFunc("DELETE /api/admin/collections/{name}", s.handleAdminCollectionMutation)
	adminMux.HandleFunc("GET /api/admin/collections/{name}/records", s.handleAdminCollectionRecords)
	adminMux.HandleFunc("POST /api/admin/collections/{name}/records", s.handleAdminCollectionRecords)
	adminMux.HandleFunc("GET /api/admin/collections/{name}/records/{id}", s.handleAdminCollectionRecord)
	adminMux.HandleFunc("PATCH /api/admin/collections/{name}/records/{id}", s.handleAdminCollectionRecord)
	adminMux.HandleFunc("DELETE /api/admin/collections/{name}/records/{id}", s.handleAdminCollectionRecord)
	adminMux.HandleFunc("GET /api/admin/sessions", s.handleAdminSessions)
	adminMux.HandleFunc("POST /api/admin/sessions/revoke", s.handleAdminRevokeSessions)
	adminMux.HandleFunc("GET /api/admin/admins", s.handleAdminAdmins)
	adminMux.HandleFunc("POST /api/admin/admins", s.handleAdminAdmins)
	adminMux.HandleFunc("DELETE /api/admin/admins/{id}", s.handleAdminAdmin)
	adminMux.HandleFunc("POST /api/admin/users", s.handleAdminUsers)
	adminMux.HandleFunc("DELETE /api/admin/users/{id}", s.handleAdminUser)
	adminMux.HandleFunc("PATCH /api/admin/users/{id}/password", s.handleAdminUserPassword)
	adminMux.HandleFunc("GET /api/admin/logs", s.handleAdminLogs)
	adminMux.HandleFunc("GET /api/admin/settings", s.handleAdminSettings)
	adminMux.HandleFunc("PATCH /api/admin/settings", s.handleAdminSettings)
	adminMux.HandleFunc("POST /api/admin/check", s.handleAdminCheck)
	adminMux.HandleFunc("GET /api/admin/backup", s.handleAdminBackup)
	adminMux.HandleFunc("POST /api/admin/compact", s.handleAdminCompact)
	adminMux.HandleFunc("POST /api/admin/restore", s.handleAdminRestore)
	adminMux.HandleFunc("POST /api/admin/rules/test", s.handleAdminRulesTest)
	adminMux.HandleFunc("POST /api/admin/sql", s.handleAdminSQL)
	mux.Handle("/api/admin/", s.requireAdmin(adminMux))
	mux.HandleFunc("POST /api/auth/register", s.handleRegister)
	mux.HandleFunc("POST /api/auth/login", s.handleLogin)
	mux.HandleFunc("POST /api/auth/anonymous", s.handleAnonymousSignIn)
	mux.HandleFunc("POST /api/auth/custom-token", s.handleCreateCustomToken)
	mux.HandleFunc("POST /api/auth/custom-token/exchange", s.handleExchangeCustomToken)
	mux.HandleFunc("POST /api/auth/password-reset/request", s.handlePasswordResetRequest)
	mux.HandleFunc("POST /api/auth/password-reset/confirm", s.handlePasswordResetConfirm)
	mux.HandleFunc("POST /api/auth/verification/request", s.handleVerificationRequest)
	mux.HandleFunc("POST /api/auth/verification/confirm", s.handleVerificationConfirm)
	mux.HandleFunc("POST /api/auth/email-change/request", s.handleEmailChangeRequest)
	mux.HandleFunc("POST /api/auth/email-change/confirm", s.handleEmailChangeConfirm)
	mux.HandleFunc("POST /api/auth/refresh", s.handleRefresh)
	mux.HandleFunc("POST /api/auth/logout", s.handleLogout)
	mux.HandleFunc("GET /api/auth/methods", s.handleAuthMethods)
	mux.HandleFunc("GET /api/auth/me", s.handleMe)
	mux.HandleFunc("POST /api/auth/keys", s.handleCreateAPIKey)
	mux.HandleFunc("GET /api/auth/keys", s.handleListAPIKeys)
	mux.HandleFunc("DELETE /api/auth/keys/{id}", s.handleRevokeAPIKey)
	mux.HandleFunc("GET /api/auth/sessions", s.handleListOwnSessions)
	mux.HandleFunc("DELETE /api/auth/sessions/{id}", s.handleRevokeOwnSession)
	mux.HandleFunc("DELETE /api/auth/sessions", s.handleRevokeAllOwnSessions)
	mux.HandleFunc("GET /api/auth/oauth/{provider}", s.handleOAuthStart)
	mux.HandleFunc("GET /api/auth/oauth/{provider}/callback", s.handleOAuthCallback)
	mux.HandleFunc("GET /api/collections/{name}/records", s.handleListRecords)
	mux.HandleFunc("GET /api/collections/{name}/records/count", s.handleCountRecords)
	mux.HandleFunc("GET /api/collections/{name}/records/aggregate", s.handleAggregateRecords)
	mux.HandleFunc("POST /api/collections/{name}/records", s.handleCreateRecord)
	mux.HandleFunc("POST /api/collections/{name}/records/batch", s.handleBatchRecords)
	mux.HandleFunc("POST /api/collections/{name}/records/upsert", s.handleUpsertRecord)
	mux.HandleFunc("GET /api/collections/{name}/records/{id}", s.handleGetRecord)
	mux.HandleFunc("PATCH /api/collections/{name}/records/{id}", s.handleUpdateRecord)
	mux.HandleFunc("DELETE /api/collections/{name}/records/{id}", s.handleDeleteRecord)
	if s.realtime != nil {
		s.configureRealtime()
		mux.HandleFunc("GET /api/realtime", s.handleRealtimeStream)
		mux.HandleFunc("POST /api/realtime/subscriptions", s.handleRealtimeSubscribe)
	}
	if s.files != nil {
		mux.HandleFunc("GET /api/collections/{name}/records/{id}/files", s.handleListFiles)
		mux.HandleFunc("POST /api/collections/{name}/records/{id}/files", s.handleUploadFile)
		mux.HandleFunc("GET /api/files/{id}", s.handleGetFile)
		mux.HandleFunc("DELETE /api/files/{id}", s.handleDeleteFile)
	}

	var root http.Handler = mux
	if s.metrics != nil {
		// Metrics wrap the mux itself so the handler observes the mux pattern
		// and the request clones created by auth/request-ID middleware.
		root = s.metrics.middleware(mux)
	}
	root = s.schemaGuard(root)
	return chain(root,
		s.recoverer,
		s.requestID,
		s.securityHeaders,
		s.cors,
		s.gzipResponse,
		s.requestLogger,
		s.rateLimit,
		s.authenticate,
	), nil
}

func (s *Server) schemaGuard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		if s.schemaDiverged.Load() && path != "/api/health" && path != "/api/ready" {
			s.writeError(w, r, apperr.E("api.schema", apperr.CodeUnavailable,
				"schema persistence could not be rolled back; restart the server to recover from doketfire.yaml", nil))
			return
		}
		if isSchemaMutation(r) || (r.Method == http.MethodGet && path == "/api/realtime") {
			next.ServeHTTP(w, r)
			return
		}
		s.schemaGate.RLock()
		defer s.schemaGate.RUnlock()
		next.ServeHTTP(w, r)
	})
}

func isSchemaMutation(r *http.Request) bool {
	const prefix = "/api/admin/collections/"
	if r.Method != http.MethodPatch || !strings.HasPrefix(r.URL.Path, prefix) {
		return false
	}
	name := strings.TrimPrefix(r.URL.Path, prefix)
	return name != "" && !strings.Contains(name, "/")
}

func (s *Server) handleHealth(w http.ResponseWriter, _ *http.Request) {
	body := map[string]string{"status": "ok"}
	if s.admin != nil {
		if title := strings.TrimSpace(s.admin.Settings().Title); title != "" {
			body["title"] = title
		}
	}
	writeJSON(w, http.StatusOK, body)
}

func (s *Server) handleReady(w http.ResponseWriter, r *http.Request) {
	if s.schemaDiverged.Load() {
		s.writeError(w, r, apperr.E("api.ready", apperr.CodeUnavailable,
			"schema persistence could not be rolled back; restart the server to recover", nil))
		return
	}
	if s.db == nil {
		s.writeError(w, r, apperr.E("api.ready", apperr.CodeUnavailable, "database is not configured", nil))
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	if err := s.db.PingContext(ctx); err != nil {
		s.writeError(w, r, apperr.E("api.ready", apperr.CodeUnavailable, "database is not ready", err))
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ready"})
}

func (s *Server) handleCollections(w http.ResponseWriter, r *http.Request) {
	type collectionSummary struct {
		Name     string   `json:"name"`
		Type     string   `json:"type"`
		Realtime bool     `json:"realtime"`
		Actions  []string `json:"actions,omitempty"`
	}
	principal := s.principal(r)
	collections := make([]collectionSummary, 0, len(s.schema.Tables))
	for _, t := range s.schema.Tables {
		// Deny-by-default: without a list rule the collection is not exposed
		// to this principal. Row-level rules still filter individual records
		// when the collection is queried.
		if s.policy != nil {
			listPolicy, err := s.policy.CompileList(t, principal)
			if err != nil {
				continue
			}
			if literal, ok := listPolicy.Filter.(*query.Literal); ok {
				if allowed, ok := literal.Value.(bool); ok && !allowed {
					continue
				}
			}
		}
		actions := make([]string, 0, len(t.Permissions))
		for a := range t.Permissions {
			actions = append(actions, string(a))
		}
		sort.Strings(actions)
		kind := "base"
		if t.Name == "_dk_users" {
			kind = "auth"
		}
		collections = append(collections, collectionSummary{
			Name:     t.Name,
			Type:     kind,
			Realtime: t.Realtime,
			Actions:  actions,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"collections": collections})
}

func openAPIETag(doc []byte) string {
	sum := sha256.Sum256(doc)
	return "\"" + hex.EncodeToString(sum[:16]) + "\""
}

func (s *Server) handleOpenAPI(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("ETag", s.openapiETag)
	w.Header().Set("Cache-Control", "public, max-age=60")
	if r.Header.Get("If-None-Match") == s.openapiETag {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(s.openapi)
}

type middleware func(http.Handler) http.Handler

func chain(h http.Handler, mws ...middleware) http.Handler {
	for i := len(mws) - 1; i >= 0; i-- {
		h = mws[i](h)
	}
	return h
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

type requestIDKey struct{}

// RequestID returns the request ID associated with ctx, if any.
func RequestID(ctx context.Context) string {
	id, _ := ctx.Value(requestIDKey{}).(string)
	return id
}

// PrincipalFrom returns the authenticated caller associated with ctx.
func PrincipalFrom(ctx context.Context) (Principal, bool) { return authn.FromContext(ctx) }

func newRequestID() string { return ulid.Make().String() }
