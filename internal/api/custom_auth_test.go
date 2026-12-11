package api

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
)

func TestAnonymousSignInEndpoint(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t, Deps{})
	env.useAuth(t)

	rec := env.request(t, http.MethodPost, "/api/auth/anonymous", "", nil)
	if rec.Code != http.StatusCreated {
		t.Fatalf("anonymous status = %d, body %s", rec.Code, rec.Body.String())
	}
	result := decodeMap(t, rec)
	user, _ := result["user"].(map[string]any)
	if user["anonymous"] != true || user["email"] != "" {
		t.Fatalf("anonymous user = %+v", user)
	}
	tokens, _ := result["tokens"].(map[string]any)
	access, _ := tokens["access_token"].(string)
	if access == "" {
		t.Fatalf("anonymous response missing access token: %s", rec.Body.String())
	}

	rec = env.request(t, http.MethodGet, "/api/auth/me", "",
		map[string]string{"Authorization": "Bearer " + access})
	if rec.Code != http.StatusOK {
		t.Fatalf("me status = %d, body %s", rec.Code, rec.Body.String())
	}
}

func TestCustomTokenEndpoints(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t, Deps{})
	env.useAuth(t)

	if _, err := env.auth.CreateUser(context.Background(),
		"admin@example.com", "correct horse battery", "admin"); err != nil {
		t.Fatalf("create admin: %v", err)
	}
	if _, err := env.auth.CreateUser(context.Background(),
		"user@example.com", "correct horse battery", "user"); err != nil {
		t.Fatalf("create user: %v", err)
	}
	adminToken := loginToken(t, env, "admin@example.com", "correct horse battery")
	userToken := loginToken(t, env, "user@example.com", "correct horse battery")

	// Plain users cannot mint custom tokens.
	rec := env.request(t, http.MethodPost, "/api/auth/custom-token",
		`{"uid":"ext-1"}`, map[string]string{"Authorization": "Bearer " + userToken})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("user mint status = %d, want 403, body %s", rec.Code, rec.Body.String())
	}

	// Admin mints; anyone can exchange.
	rec = env.request(t, http.MethodPost, "/api/auth/custom-token",
		`{"uid":"ext-1","claims":{"tenant":"acme"}}`,
		map[string]string{"Authorization": "Bearer " + adminToken})
	if rec.Code != http.StatusCreated {
		t.Fatalf("admin mint status = %d, body %s", rec.Code, rec.Body.String())
	}
	minted := decodeMap(t, rec)
	customToken, _ := minted["token"].(string)
	if customToken == "" {
		t.Fatalf("mint response missing token: %s", rec.Body.String())
	}

	// The custom token itself is not an API credential.
	rec = env.request(t, http.MethodGet, "/api/auth/me", "",
		map[string]string{"Authorization": "Bearer " + customToken})
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("me with custom token status = %d, want 401", rec.Code)
	}

	body, _ := json.Marshal(map[string]string{"token": customToken})
	rec = env.request(t, http.MethodPost, "/api/auth/custom-token/exchange", string(body), nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("exchange status = %d, body %s", rec.Code, rec.Body.String())
	}
	exchanged := decodeMap(t, rec)
	user, _ := exchanged["user"].(map[string]any)
	if user["id"] != "ext-1" || user["anonymous"] != false {
		t.Fatalf("exchanged user = %+v", user)
	}

	// Reserved claims are rejected at mint time.
	rec = env.request(t, http.MethodPost, "/api/auth/custom-token",
		`{"uid":"ext-2","claims":{"role":"admin"}}`,
		map[string]string{"Authorization": "Bearer " + adminToken})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("reserved claim status = %d, want 400, body %s", rec.Code, rec.Body.String())
	}
}
