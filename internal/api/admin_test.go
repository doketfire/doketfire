package api

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
)

func loginToken(t *testing.T, env *testEnv, email, password string) string {
	t.Helper()
	rec := env.request(t, http.MethodPost, "/api/auth/login",
		`{"email":"`+email+`","password":"`+password+`"}`, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("login status = %d, body %s", rec.Code, rec.Body.String())
	}
	var out struct {
		Tokens struct {
			AccessToken string `json:"access_token"`
		} `json:"tokens"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode login: %v", err)
	}
	if out.Tokens.AccessToken == "" {
		t.Fatalf("login did not return an access token: %s", rec.Body.String())
	}
	return out.Tokens.AccessToken
}

func TestAdminEndpointsRequireSuperuser(t *testing.T) {
	env := newTestEnv(t, Deps{})
	env.useAuth(t)
	ctx := context.Background()
	if _, err := env.auth.CreateUser(ctx, "admin@example.com", "password123", "admin"); err != nil {
		t.Fatalf("create admin: %v", err)
	}
	if _, err := env.auth.CreateUser(ctx, "user@example.com", "password123", "user"); err != nil {
		t.Fatalf("create user: %v", err)
	}

	rec := env.request(t, http.MethodGet, "/api/admin/collections", "", nil)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous status = %d, want 401", rec.Code)
	}

	userToken := loginToken(t, env, "user@example.com", "password123")
	rec = env.request(t, http.MethodGet, "/api/admin/collections", "",
		map[string]string{"Authorization": "Bearer " + userToken})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("user status = %d, want 403", rec.Code)
	}

	adminToken := loginToken(t, env, "admin@example.com", "password123")
	rec = env.request(t, http.MethodGet, "/api/admin/collections", "",
		map[string]string{"Authorization": "Bearer " + adminToken})
	if rec.Code != http.StatusOK {
		t.Fatalf("admin status = %d, body %s", rec.Code, rec.Body.String())
	}
	body := decodeMap(t, rec)
	items, ok := body["items"].([]any)
	if !ok || len(items) == 0 {
		t.Fatalf("admin collections = %s", rec.Body.String())
	}
	var itemsCollection map[string]any
	for _, raw := range items {
		item, ok := raw.(map[string]any)
		if ok && item["name"] == "items" {
			itemsCollection = item
		}
	}
	if itemsCollection == nil || itemsCollection["realtime"] != true {
		t.Fatalf("realtime collection metadata missing: %s", rec.Body.String())
	}
}

func TestAdminRecordsAndSettings(t *testing.T) {
	env := newTestEnv(t, Deps{})
	env.useAuth(t)
	ctx := context.Background()
	if _, err := env.auth.CreateUser(ctx, "admin@example.com", "password123", "admin"); err != nil {
		t.Fatalf("create admin: %v", err)
	}
	token := loginToken(t, env, "admin@example.com", "password123")
	headers := map[string]string{"Authorization": "Bearer " + token}

	rec := env.request(t, http.MethodGet, "/api/admin/collections/items", "", headers)
	if rec.Code != http.StatusOK {
		t.Fatalf("detail status = %d, body %s", rec.Code, rec.Body.String())
	}
	detail := decodeMap(t, rec)
	if detail["name"] != "items" {
		t.Fatalf("detail = %s", rec.Body.String())
	}
	if detail["realtime"] != true {
		t.Fatalf("detail realtime flag missing: %s", rec.Body.String())
	}
	fields, ok := detail["fields"].([]any)
	if !ok || len(fields) == 0 {
		t.Fatalf("detail fields missing: %s", rec.Body.String())
	}
	var created map[string]any
	for _, raw := range fields {
		field, ok := raw.(map[string]any)
		if ok && field["name"] == "created" {
			created = field
		}
	}
	if created == nil || created["schemaType"] != "timestamp" {
		t.Fatalf("timestamp field metadata missing: %s", rec.Body.String())
	}

	recordBody := `{"title":"hello","score":7,"active":true,"created":"2026-11-29T00:00:00Z"}`
	rec = env.request(t, http.MethodPost, "/api/admin/collections/items/records", recordBody, headers)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create status = %d, body %s", rec.Code, rec.Body.String())
	}
	record := decodeMap(t, rec)
	id, _ := record["id"].(string)
	if id == "" {
		t.Fatalf("created record has no id: %s", rec.Body.String())
	}

	rec = env.request(t, http.MethodGet, "/api/admin/collections/items/records?limit=10", "", headers)
	if rec.Code != http.StatusOK {
		t.Fatalf("list status = %d, body %s", rec.Code, rec.Body.String())
	}
	page := decodeMap(t, rec)
	items, ok := page["items"].([]any)
	if !ok || len(items) != 1 {
		t.Fatalf("records = %s", rec.Body.String())
	}

	rec = env.request(t, http.MethodPatch, "/api/admin/collections/items/records/"+id, `{"title":"updated"}`, headers)
	if rec.Code != http.StatusOK {
		t.Fatalf("patch status = %d, body %s", rec.Code, rec.Body.String())
	}

	rec = env.request(t, http.MethodPost, "/api/admin/collections", `{"name":"other"}`, headers)
	if rec.Code != http.StatusConflict {
		t.Fatalf("schema mutation status = %d, want 409", rec.Code)
	}

	rec = env.request(t, http.MethodGet, "/api/admin/settings", "", headers)
	if rec.Code != http.StatusOK {
		t.Fatalf("settings status = %d, body %s", rec.Code, rec.Body.String())
	}
	rec = env.request(t, http.MethodPatch, "/api/admin/settings",
		`{"title":"Panel","logRetention":600}`, headers)
	if rec.Code != http.StatusOK {
		t.Fatalf("settings patch status = %d, body %s", rec.Code, rec.Body.String())
	}
	settings := decodeMap(t, rec)
	if settings["title"] != "Panel" || settings["logRetention"] != float64(600) {
		t.Fatalf("settings = %s", rec.Body.String())
	}

	rec = env.request(t, http.MethodGet, "/api/admin/logs?limit=10", "", headers)
	if rec.Code != http.StatusOK {
		t.Fatalf("logs status = %d, body %s", rec.Code, rec.Body.String())
	}

	rec = env.request(t, http.MethodPost, "/api/admin/check", `{}`, headers)
	if rec.Code != http.StatusOK {
		t.Fatalf("check status = %d, body %s", rec.Code, rec.Body.String())
	}
	report := decodeMap(t, rec)
	if issues, ok := report["issues"].([]any); !ok || len(issues) != 0 {
		t.Fatalf("check report = %s", rec.Body.String())
	}

	rec = env.request(t, http.MethodGet, "/api/admin/backup", "", headers)
	if rec.Code != http.StatusOK {
		t.Fatalf("backup status = %d, body %s", rec.Code, rec.Body.String())
	}
	if got := rec.Body.String(); len(got) < 16 || got[:15] != "SQLite format 3" {
		t.Fatalf("backup is not a SQLite database: %q", got[:min(16, len(got))])
	}
}

func TestAdminUsersAndAdmins(t *testing.T) {
	env := newTestEnv(t, Deps{})
	env.useAuth(t)
	ctx := context.Background()
	admin, err := env.auth.CreateUser(ctx, "admin@example.com", "password123", "admin")
	if err != nil {
		t.Fatalf("create admin: %v", err)
	}
	token := loginToken(t, env, "admin@example.com", "password123")
	headers := map[string]string{"Authorization": "Bearer " + token}

	rec := env.request(t, http.MethodPost, "/api/admin/users",
		`{"email":"member@example.com","password":"password123"}`, headers)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create user status = %d, body %s", rec.Code, rec.Body.String())
	}
	user := decodeMap(t, rec)
	userID, _ := user["id"].(string)

	rec = env.request(t, http.MethodGet, "/api/admin/collections/users/records?limit=10", "", headers)
	if rec.Code != http.StatusOK {
		t.Fatalf("users records status = %d, body %s", rec.Code, rec.Body.String())
	}
	page := decodeMap(t, rec)
	if items, ok := page["items"].([]any); !ok || len(items) != 2 {
		t.Fatalf("users page = %s", rec.Body.String())
	}

	rec = env.request(t, http.MethodPatch, "/api/admin/users/"+userID+"/password",
		`{"password":"newpassword123"}`, headers)
	if rec.Code != http.StatusOK {
		t.Fatalf("password status = %d, body %s", rec.Code, rec.Body.String())
	}

	rec = env.request(t, http.MethodGet, "/api/admin/admins", "", headers)
	if rec.Code != http.StatusOK {
		t.Fatalf("admins status = %d, body %s", rec.Code, rec.Body.String())
	}
	admins := decodeMap(t, rec)
	if items, ok := admins["items"].([]any); !ok || len(items) != 1 {
		t.Fatalf("admins = %s", rec.Body.String())
	}

	rec = env.request(t, http.MethodDelete, "/api/admin/admins/"+admin.ID, "", headers)
	if rec.Code != http.StatusConflict {
		t.Fatalf("self delete status = %d, want 409", rec.Code)
	}

	rec = env.request(t, http.MethodGet, "/api/admin/sessions?kind=admin&limit=10", "", headers)
	if rec.Code != http.StatusOK {
		t.Fatalf("sessions status = %d, body %s", rec.Code, rec.Body.String())
	}
	sessions := decodeMap(t, rec)
	rows, ok := sessions["items"].([]any)
	if !ok || len(rows) == 0 {
		t.Fatalf("sessions = %s", rec.Body.String())
	}

	rec = env.request(t, http.MethodPost, "/api/admin/sessions/revoke", `{"all":true}`, headers)
	if rec.Code != http.StatusOK {
		t.Fatalf("revoke status = %d, body %s", rec.Code, rec.Body.String())
	}
	revoked := decodeMap(t, rec)
	if count, ok := revoked["revoked"].(float64); !ok || count < 1 {
		t.Fatalf("revoked = %s", rec.Body.String())
	}
}
