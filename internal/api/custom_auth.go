package api

import (
	"net/http"
	"time"

	"github.com/doketfire/doketfire/internal/apperr"
	"github.com/doketfire/doketfire/internal/auth"
)

type customTokenCreateRequest struct {
	UID    string         `json:"uid"`
	UserID string         `json:"user_id,omitempty"`
	Claims map[string]any `json:"claims,omitempty"`
	TTL    int64          `json:"ttl_seconds,omitempty"`
}

type customTokenExchangeRequest struct {
	Token string `json:"token"`
}

func (s *Server) handleAnonymousSignIn(w http.ResponseWriter, r *http.Request) {
	if !s.requireAuthService(w, r) {
		return
	}
	result, err := s.authService.SignInAnonymous(r.Context())
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, result)
}

func (s *Server) handleCreateCustomToken(w http.ResponseWriter, r *http.Request) {
	if !s.requireAuthService(w, r) {
		return
	}
	principal, ok := s.requirePrincipal(w, r)
	if !ok {
		return
	}
	var req customTokenCreateRequest
	if err := s.decodeJSON(w, r, &req); err != nil {
		s.writeError(w, r, err)
		return
	}
	if req.TTL < 0 {
		s.writeError(w, r, apperr.E("api.auth", apperr.CodeValidation, "invalid ttl_seconds", nil).
			WithDetail("field", "ttl_seconds"))
		return
	}
	uid := req.UID
	if uid == "" {
		uid = req.UserID
	}
	ttl := time.Duration(req.TTL) * time.Second
	raw, err := s.authService.CreateCustomToken(r.Context(), principal, uid,
		req.Claims, ttl)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if ttl <= 0 {
		ttl = auth.DefaultCustomTokenTTL
	}
	writeJSON(w, http.StatusCreated, map[string]any{
		"token":      raw,
		"token_type": "custom",
		"expires_in": int64(ttl / time.Second),
		"uid":        uid,
	})
}

// handleAuthMethods reports which sign-in methods this server offers so
// clients can render login options without hardcoding provider names.
func (s *Server) handleAuthMethods(w http.ResponseWriter, r *http.Request) {
	if !s.requireAuthService(w, r) {
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"password":  true,
		"anonymous": true,
		"oauth":     s.authService.OAuthProviders(),
	})
}

func (s *Server) handleExchangeCustomToken(w http.ResponseWriter, r *http.Request) {
	if !s.requireAuthService(w, r) {
		return
	}
	var req customTokenExchangeRequest
	if err := s.decodeJSON(w, r, &req); err != nil {
		s.writeError(w, r, err)
		return
	}
	result, err := s.authService.ExchangeCustomToken(r.Context(), req.Token)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}
