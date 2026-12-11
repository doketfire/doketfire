package api

import (
	"net/http"
)

func (s *Server) handleListOwnSessions(w http.ResponseWriter, r *http.Request) {
	if !s.requireAuthService(w, r) {
		return
	}
	principal, ok := s.requirePrincipal(w, r)
	if !ok {
		return
	}
	sessions, err := s.authService.ListOwnSessions(r.Context(), principal.ID)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, sessions)
}

func (s *Server) handleRevokeOwnSession(w http.ResponseWriter, r *http.Request) {
	if !s.requireAuthService(w, r) {
		return
	}
	principal, ok := s.requirePrincipal(w, r)
	if !ok {
		return
	}
	if err := s.authService.RevokeOwnSession(r.Context(), principal.ID, r.PathValue("id")); err != nil {
		s.writeError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleRevokeAllOwnSessions(w http.ResponseWriter, r *http.Request) {
	if !s.requireAuthService(w, r) {
		return
	}
	principal, ok := s.requirePrincipal(w, r)
	if !ok {
		return
	}
	revoked, err := s.authService.RevokeAllOwnSessions(r.Context(), principal.ID)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"revoked": revoked})
}
