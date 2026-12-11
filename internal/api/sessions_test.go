package api

import (
	"encoding/json"
	"net/http"
	"testing"
)

func loginTokens(t *testing.T, env *testEnv, email, password string) (access, refresh string) {
	t.Helper()
	body, _ := json.Marshal(map[string]string{"email": email, "password": password})
	rec := env.request(t, http.MethodPost, "/api/auth/login", string(body), nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("login status = %d, body %s", rec.Code, rec.Body.String())
	}
	result := decodeMap(t, rec)
	tokens, _ := result["tokens"].(map[string]any)
	access, _ = tokens["access_token"].(string)
	refresh, _ = tokens["refresh_token"].(string)
	if access == "" || refresh == "" {
		t.Fatalf("login missing tokens: %s", rec.Body.String())
	}
	return access, refresh
}

func refreshViaAPI(t *testing.T, env *testEnv, refresh string) int {
	t.Helper()
	body, _ := json.Marshal(map[string]string{"refresh_token": refresh})
	rec := env.request(t, http.MethodPost, "/api/auth/refresh", string(body), nil)
	return rec.Code
}

func TestOwnSessionsEndpoints(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t, Deps{})
	env.useAuth(t)

	registerViaAPI(t, env, "user@example.com", "correct horse battery")
	access, refreshToken := loginTokens(t, env, "user@example.com", "correct horse battery")
	auth := map[string]string{"Authorization": "Bearer " + access}

	// Authentication is required.
	rec := env.request(t, http.MethodGet, "/api/auth/sessions", "", nil)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("list without auth status = %d, want 401", rec.Code)
	}

	rec = env.request(t, http.MethodGet, "/api/auth/sessions", "", auth)
	if rec.Code != http.StatusOK {
		t.Fatalf("list status = %d, body %s", rec.Code, rec.Body.String())
	}
	var sessions []map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &sessions); err != nil {
		t.Fatalf("decode sessions: %v", err)
	}
	if len(sessions) != 2 {
		t.Fatalf("sessions = %d, want 2 (register + login)", len(sessions))
	}
	if _, ok := sessions[0]["created_at"]; !ok {
		t.Fatalf("session uses snake_case fields: %+v", sessions[0])
	}
	if _, leaked := sessions[0]["refresh_hash"]; leaked {
		t.Fatalf("refresh hash leaked: %+v", sessions[0])
	}

	// Revoke the newest session (the login): its refresh token dies.
	newestID, _ := sessions[0]["id"].(string)
	rec = env.request(t, http.MethodDelete, "/api/auth/sessions/"+newestID, "", auth)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("revoke one status = %d, body %s", rec.Code, rec.Body.String())
	}
	if code := refreshViaAPI(t, env, refreshToken); code != http.StatusUnauthorized {
		t.Fatalf("refresh after revoke status = %d, want 401", code)
	}

	// Revoke unknown id -> 404.
	rec = env.request(t, http.MethodDelete, "/api/auth/sessions/01UNKNOWN0000000000000000", "", auth)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("revoke unknown status = %d, want 404, body %s", rec.Code, rec.Body.String())
	}

	// Revoke all remaining.
	rec = env.request(t, http.MethodDelete, "/api/auth/sessions", "", auth)
	if rec.Code != http.StatusOK {
		t.Fatalf("revoke all status = %d, body %s", rec.Code, rec.Body.String())
	}
	body := decodeMap(t, rec)
	if body["revoked"] != float64(1) {
		t.Fatalf("revoked = %+v, want 1 remaining", body)
	}
	rec = env.request(t, http.MethodGet, "/api/auth/sessions", "", auth)
	var after []map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &after); err != nil {
		t.Fatalf("decode sessions after revoke-all: %v", err)
	}
	if len(after) != 0 {
		t.Fatalf("sessions after revoke-all = %d, want 0", len(after))
	}
}
