package api

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
)

type adminSQLTestResult struct {
	Columns   []string `json:"columns"`
	Rows      [][]any  `json:"rows"`
	Truncated bool     `json:"truncated"`
	Affected  *int64   `json:"affected"`
}

func adminSQLCall(t *testing.T, env *testEnv, token, body string) (*adminSQLTestResult, int) {
	t.Helper()
	headers := map[string]string{}
	if token != "" {
		headers["Authorization"] = "Bearer " + token
	}
	rec := env.request(t, http.MethodPost, "/api/admin/sql", body, headers)
	if rec.Code != http.StatusOK {
		return nil, rec.Code
	}
	var out adminSQLTestResult
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode admin sql response: %v (%s)", err, rec.Body.String())
	}
	return &out, rec.Code
}

func TestAdminSQLEndpoint(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t, Deps{})
	env.useAuth(t)
	ctx := context.Background()
	if _, err := env.auth.CreateUser(ctx, "admin@example.com", "correct horse battery", "admin"); err != nil {
		t.Fatalf("create admin: %v", err)
	}
	if _, err := env.auth.CreateUser(ctx, "user@example.com", "correct horse battery", "user"); err != nil {
		t.Fatalf("create user: %v", err)
	}
	adminToken := loginToken(t, env, "admin@example.com", "correct horse battery")
	userToken := loginToken(t, env, "user@example.com", "correct horse battery")

	// Unauthenticated and non-admin callers are rejected by requireAdmin.
	if _, code := adminSQLCall(t, env, "", `{"sql":"SELECT 1"}`); code != http.StatusUnauthorized {
		t.Fatalf("no-auth status = %d, want 401", code)
	}
	if _, code := adminSQLCall(t, env, userToken, `{"sql":"SELECT 1"}`); code != http.StatusForbidden {
		t.Fatalf("user status = %d, want 403", code)
	}

	// Parameterized query over a system table.
	out, code := adminSQLCall(t, env, adminToken,
		`{"sql":"SELECT email, role FROM _dk_users WHERE email = ?","params":["user@example.com"]}`)
	if code != http.StatusOK {
		t.Fatalf("select status = %d, want 200", code)
	}
	if len(out.Columns) != 2 || len(out.Rows) != 1 || out.Rows[0][0] != "user@example.com" || out.Rows[0][1] != "user" {
		t.Fatalf("select result = %+v", out)
	}
	if out.Truncated {
		t.Fatal("small result marked truncated")
	}

	// A semicolon inside a string literal is not a second statement.
	out, code = adminSQLCall(t, env, adminToken, `{"sql":"SELECT ';'"}`)
	if code != http.StatusOK || len(out.Rows) != 1 || out.Rows[0][0] != ";" {
		t.Fatalf("literal semicolon status = %d, result = %+v", code, out)
	}

	// Writes report affected rows through the exec path.
	out, code = adminSQLCall(t, env, adminToken, `{"sql":"CREATE TABLE sql_scratch (id TEXT PRIMARY KEY, note TEXT)"}`)
	if code != http.StatusOK || out.Affected == nil {
		t.Fatalf("create status = %d, result = %+v", code, out)
	}
	out, code = adminSQLCall(t, env, adminToken,
		`{"sql":"INSERT INTO sql_scratch (id, note) VALUES (?, ?)","params":["a1","hello"]}`)
	if code != http.StatusOK || out.Affected == nil || *out.Affected != 1 {
		t.Fatalf("insert status = %d, result = %+v", code, out)
	}
	out, code = adminSQLCall(t, env, adminToken, `{"sql":"SELECT note FROM sql_scratch WHERE id = 'a1'"}`)
	if code != http.StatusOK || len(out.Rows) != 1 || out.Rows[0][0] != "hello" {
		t.Fatalf("scratch select status = %d, result = %+v", code, out)
	}
	if _, code := adminSQLCall(t, env, adminToken, `{"sql":"DROP TABLE sql_scratch"}`); code != http.StatusOK {
		t.Fatalf("drop status = %d, want 200", code)
	}

	// Multiple statements and broken SQL are validation errors.
	if _, code := adminSQLCall(t, env, adminToken, `{"sql":"SELECT 1; SELECT 2"}`); code != http.StatusBadRequest {
		t.Fatalf("multi-statement status = %d, want 400", code)
	}
	if _, code := adminSQLCall(t, env, adminToken, `{"sql":"SELEC bogus"}`); code != http.StatusBadRequest {
		t.Fatalf("broken sql status = %d, want 400", code)
	}
	if _, code := adminSQLCall(t, env, adminToken, `{"sql":"  "}`); code != http.StatusBadRequest {
		t.Fatalf("empty sql status = %d, want 400", code)
	}

	// Executions are audited (verb + counts only, never the SQL text).
	var audits int
	if err := env.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM _dk_audit WHERE action = 'admin.sql'`).Scan(&audits); err != nil {
		t.Fatalf("count audits: %v", err)
	}
	if audits == 0 {
		t.Fatal("no admin.sql audit rows recorded")
	}
}
