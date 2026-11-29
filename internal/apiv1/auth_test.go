package apiv1

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/doketfire/doketfire/internal/apperr"
)

func nestedMap(t *testing.T, value any, key string) map[string]any {
	t.Helper()
	m, ok := value.(map[string]any)
	if !ok {
		t.Fatalf("%s = %T, want map", key, value)
	}
	return m
}

func nestedString(t *testing.T, value any, key string) string {
	t.Helper()
	s, ok := value.(string)
	if !ok || s == "" {
		t.Fatalf("%s = %v, want non-empty string", key, value)
	}
	return s
}

func TestAuthHTTPLifecycle(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t, Deps{})
	env.useAuth(t)

	rec := env.request(t, http.MethodPost, "/api/auth/register",
		`{"email":"http@example.test","password":"correct horse"}`, nil)
	if rec.Code != http.StatusCreated {
		t.Fatalf("register status = %d, body %s", rec.Code, rec.Body.String())
	}
	registered := decodeMap(t, rec)
	tokens := nestedMap(t, registered["tokens"], "tokens")
	access := nestedString(t, tokens["access_token"], "access_token")
	refresh := nestedString(t, tokens["refresh_token"], "refresh_token")

	rec = env.request(t, http.MethodGet, "/api/auth/me", "", nil)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("me without token status = %d, want 401", rec.Code)
	}
	if decodeError(t, rec).Code != apperr.CodeUnauthorized {
		t.Fatalf("me error = %s", rec.Body.String())
	}

	headers := map[string]string{"Authorization": "Bearer " + access}
	rec = env.request(t, http.MethodGet, "/api/auth/me", "", headers)
	if rec.Code != http.StatusOK {
		t.Fatalf("me status = %d, body %s", rec.Code, rec.Body.String())
	}
	me := decodeMap(t, rec)
	user := nestedMap(t, me["user"], "user")
	if user["email"] != "http@example.test" {
		t.Fatalf("me user = %v", user)
	}

	rec = env.request(t, http.MethodPost, "/api/auth/login",
		`{"email":"http@example.test","password":"correct horse"}`, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("login status = %d, body %s", rec.Code, rec.Body.String())
	}
	rec = env.request(t, http.MethodPost, "/api/auth/login",
		`{"email":"http@example.test","password":"wrong password"}`, nil)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("bad login status = %d", rec.Code)
	}

	rec = env.request(t, http.MethodPost, "/api/auth/refresh",
		`{"refresh_token":"`+refresh+`"}`, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("refresh status = %d, body %s", rec.Code, rec.Body.String())
	}
	rotated := nestedString(t, decodeMap(t, rec)["access_token"], "access_token")
	if rotated == access {
		t.Fatal("refresh did not rotate access token")
	}

	rec = env.request(t, http.MethodPost, "/api/auth/keys",
		`{"name":"tests","scopes":["records:read"],"ttl_seconds":3600}`, headers)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create key status = %d, body %s", rec.Code, rec.Body.String())
	}
	key := decodeMap(t, rec)
	keyToken := nestedString(t, key["token"], "token")
	keyID := nestedString(t, key["id"], "id")

	keyHeaders := map[string]string{"Authorization": "Bearer " + keyToken}
	rec = env.request(t, http.MethodGet, "/api/auth/me", "", keyHeaders)
	if rec.Code != http.StatusOK {
		t.Fatalf("key auth status = %d, body %s", rec.Code, rec.Body.String())
	}

	rec = env.request(t, http.MethodGet, "/api/auth/keys", "", headers)
	if rec.Code != http.StatusOK {
		t.Fatalf("list keys status = %d, body %s", rec.Code, rec.Body.String())
	}
	var list []any
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
		t.Fatalf("decode key list: %v", err)
	}
	if len(list) != 1 {
		t.Fatalf("key list = %v", list)
	}

	rec = env.request(t, http.MethodDelete, "/api/auth/keys/"+keyID, "", headers)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("revoke key status = %d, body %s", rec.Code, rec.Body.String())
	}
	rec = env.request(t, http.MethodGet, "/api/auth/me", "", keyHeaders)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("revoked key status = %d, want 401", rec.Code)
	}
}

func TestAuthValidationAndOpenAPI(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t, Deps{})
	env.useAuth(t)

	rec := env.request(t, http.MethodPost, "/api/auth/register", `{"email":"bad"}`, nil)
	if rec.Code != http.StatusBadRequest || decodeError(t, rec).Code != apperr.CodeValidation {
		t.Fatalf("bad register status = %d, body %s", rec.Code, rec.Body.String())
	}
	rec = env.request(t, http.MethodPost, "/api/auth/refresh", `{}`, nil)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("empty refresh status = %d, body %s", rec.Code, rec.Body.String())
	}
	rec = env.request(t, http.MethodGet, "/api/auth/oauth/unknown", "", nil)
	if rec.Code != http.StatusBadRequest || decodeError(t, rec).Code != apperr.CodeValidation {
		t.Fatalf("unknown oauth status = %d, body %s", rec.Code, rec.Body.String())
	}

	rec = env.request(t, http.MethodGet, "/api/openapi.json", "", nil)
	var doc map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &doc); err != nil {
		t.Fatalf("decode openapi: %v", err)
	}
	paths := nestedMap(t, doc["paths"], "paths")
	if _, ok := paths["/api/auth/login"]; !ok {
		t.Fatalf("openapi missing auth paths: %v", paths)
	}
}
