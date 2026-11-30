// Package apiv1 implements the v1.0 document API over the SQL store.
//
// The handler layer parses requests, enforces request limits and serializes
// responses. All data access goes through queryv1.Service; no handler writes
// SQL or evaluates authorization rules.
package apiv1

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"

	"github.com/oklog/ulid/v2"

	"github.com/doketfire/doketfire/internal/authn"
	"github.com/doketfire/doketfire/internal/authv1"
	"github.com/doketfire/doketfire/internal/filesv1"
	"github.com/doketfire/doketfire/internal/policyv1"
	"github.com/doketfire/doketfire/internal/queryv1"
	"github.com/doketfire/doketfire/internal/realtimev1"
	"github.com/doketfire/doketfire/internal/schema"
)

// DefaultMaxBodyBytes bounds JSON request bodies.
const DefaultMaxBodyBytes int64 = 1 << 20

// Config controls HTTP-level limits and CORS.
type Config struct {
	MaxBodyBytes   int64
	AllowedOrigins []string
}

// Principal is the authenticated caller passed to downstream services. The
// concrete v1 auth implementation lives in internal/authv1.
type Principal = authn.Principal

// Authenticator resolves a caller from a request. An error means 401.
type Authenticator interface {
	Authenticate(*http.Request) (Principal, error)
}

// Deps are the services required by the API.
type Deps struct {
	Schema      *schema.Schema
	Query       *queryv1.Service
	Auth        Authenticator
	AuthService *authv1.Service
	// Policy enforces CEL deny-by-default authorization. When nil no policy
	// is enforced; production wiring must always supply it.
	Policy   *policyv1.Engine
	Realtime *realtimev1.Runtime
	Files    *filesv1.Service
	OpenAPI  []byte
	Config   Config
	Logger   *slog.Logger
}

// Server is the v1 HTTP API.
type Server struct {
	schema          *schema.Schema
	query           *queryv1.Service
	auth            Authenticator
	authService     *authv1.Service
	policy          *policyv1.Engine
	realtime        *realtimev1.Runtime
	files           *filesv1.Service
	openapi         []byte
	cfg             Config
	logger          *slog.Logger
	origins         map[string]struct{}
	allowAllOrigins bool
}

// New builds the router and middleware chain. Middleware order is recover,
// request ID, security headers, CORS, then authentication.
func New(deps Deps) (http.Handler, error) {
	if deps.Schema == nil {
		return nil, errors.New("apiv1: schema is required")
	}
	if deps.Query == nil {
		return nil, errors.New("apiv1: query service is required")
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
			return nil, fmt.Errorf("apiv1: generate openapi: %w", err)
		}
	}

	doc = augmentOpenAPI(doc)

	if deps.Realtime != nil && deps.Policy == nil {
		return nil, errors.New("apiv1: realtime requires a configured policy")
	}
	if deps.Files != nil && deps.Policy == nil {
		return nil, errors.New("apiv1: files require a configured policy")
	}

	s := &Server{
		schema:      deps.Schema,
		query:       deps.Query,
		auth:        deps.Auth,
		authService: deps.AuthService,
		policy:      deps.Policy,
		realtime:    deps.Realtime,
		files:       deps.Files,
		openapi:     doc,
		cfg:         cfg,
		logger:      deps.Logger,
		origins:     make(map[string]struct{}, len(cfg.AllowedOrigins)),
	}
	if s.logger == nil {
		s.logger = slog.Default()
	}
	for _, origin := range cfg.AllowedOrigins {
		origin = strings.TrimSpace(origin)
		if origin == "*" {
			s.allowAllOrigins = true
			continue
		}
		if origin != "" {
			s.origins[origin] = struct{}{}
		}
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/health", s.handleHealth)
	mux.HandleFunc("GET /api/openapi.json", s.handleOpenAPI)
	mux.HandleFunc("POST /api/auth/register", s.handleRegister)
	mux.HandleFunc("POST /api/auth/login", s.handleLogin)
	mux.HandleFunc("POST /api/auth/refresh", s.handleRefresh)
	mux.HandleFunc("GET /api/auth/me", s.handleMe)
	mux.HandleFunc("POST /api/auth/keys", s.handleCreateAPIKey)
	mux.HandleFunc("GET /api/auth/keys", s.handleListAPIKeys)
	mux.HandleFunc("DELETE /api/auth/keys/{id}", s.handleRevokeAPIKey)
	mux.HandleFunc("GET /api/auth/oauth/{provider}", s.handleOAuthStart)
	mux.HandleFunc("GET /api/auth/oauth/{provider}/callback", s.handleOAuthCallback)
	mux.HandleFunc("GET /api/collections/{name}/records", s.handleListRecords)
	mux.HandleFunc("GET /api/collections/{name}/records/count", s.handleCountRecords)
	mux.HandleFunc("GET /api/collections/{name}/records/aggregate", s.handleAggregateRecords)
	mux.HandleFunc("POST /api/collections/{name}/records", s.handleCreateRecord)
	mux.HandleFunc("POST /api/collections/{name}/records/batch", s.handleBatchRecords)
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

	return chain(mux,
		s.recoverer,
		s.requestID,
		s.securityHeaders,
		s.cors,
		s.authenticate,
	), nil
}

func (s *Server) handleHealth(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *Server) handleOpenAPI(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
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
