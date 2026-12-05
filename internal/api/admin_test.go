package api

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"testing"

	"github.com/doketfire/doketfire/internal/schema"
	"github.com/doketfire/doketfire/internal/store/migrate"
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

func TestAdminAddsFieldsToSchemaAndMigrationPreservesRecords(t *testing.T) {
	env := newTestEnv(t, Deps{})
	env.useAuth(t)
	if _, err := env.auth.CreateUser(context.Background(), "admin@example.com", "password123", "admin"); err != nil {
		t.Fatalf("create admin: %v", err)
	}
	headers := map[string]string{"Authorization": "Bearer " + loginToken(t, env, "admin@example.com", "password123")}
	record := env.request(t, http.MethodPost, "/api/admin/collections/items/records",
		`{"title":"keep me","score":7,"created":"2026-11-29T00:00:00Z"}`, headers)
	if record.Code != http.StatusCreated {
		t.Fatalf("create record status = %d, body %s", record.Code, record.Body.String())
	}
	recordID, _ := decodeMap(t, record)["id"].(string)
	if recordID == "" {
		t.Fatal("created record has no id")
	}

	invalid := env.request(t, http.MethodPatch, "/api/admin/collections/items",
		`{"fields":[{"name":"needs_value","type":"text","required":true}]}`, headers)
	if invalid.Code != http.StatusBadRequest {
		t.Fatalf("required field without default status = %d, body %s", invalid.Code, invalid.Body.String())
	}
	invalid = env.request(t, http.MethodPatch, "/api/admin/collections/items",
		`{"fields":[{"name":"unique_value","type":"text","unique":true}]}`, headers)
	if invalid.Code != http.StatusBadRequest {
		t.Fatalf("unique additive field status = %d, body %s", invalid.Code, invalid.Body.String())
	}

	rec := env.request(t, http.MethodPatch, "/api/admin/collections/items",
		`{"fields":[{"name":"status","type":"enum","enum":["open","closed"]},{"name":"label","type":"text","required":true,"default":"pending"}]}`, headers)
	if rec.Code != http.StatusOK {
		t.Fatalf("add fields status = %d, body %s", rec.Code, rec.Body.String())
	}
	response := decodeMap(t, rec)
	if response["applied"] != true || response["restartRequired"] != false {
		t.Fatalf("live apply result missing: %s", rec.Body.String())
	}
	updated, err := schema.LoadFile(env.schemaPath)
	if err != nil {
		t.Fatalf("load updated schema: %v", err)
	}
	items, _ := updated.Table("items")
	if _, ok := items.Field("status"); !ok {
		t.Fatal("enum field was not persisted")
	}
	if _, ok := items.Field("label"); !ok {
		t.Fatal("required field was not persisted")
	}
	var label string
	if err := env.db.QueryRowContext(context.Background(), `SELECT label FROM items WHERE id = ?`, recordID).Scan(&label); err != nil {
		t.Fatalf("read preserved record: %v", err)
	}
	if label != "pending" {
		t.Fatalf("new required field value = %q, want default", label)
	}
	detailRec := env.request(t, http.MethodGet, "/api/admin/collections/items", "", headers)
	if detailRec.Code != http.StatusOK {
		t.Fatalf("updated detail status = %d, body %s", detailRec.Code, detailRec.Body.String())
	}
	fields, _ := decodeMap(t, detailRec)["fields"].([]any)
	foundLiveField := false
	for _, raw := range fields {
		field, _ := raw.(map[string]any)
		if field["name"] == "label" {
			foundLiveField = true
		}
	}
	if !foundLiveField {
		t.Fatal("admin detail did not see the live schema update")
	}
	queryRec := env.request(t, http.MethodGet,
		`/api/collections/items/records?filter=label%20%3D%20%22pending%22`, "", headers)
	if queryRec.Code != http.StatusOK {
		t.Fatalf("query using new field status = %d, body %s", queryRec.Code, queryRec.Body.String())
	}
	if records, ok := decodeMap(t, queryRec)["records"].([]any); !ok || len(records) != 1 {
		t.Fatalf("query using new field returned unexpected records: %s", queryRec.Body.String())
	}
	report, err := migrate.CheckDrift(context.Background(), env.db, updated)
	if err != nil {
		t.Fatalf("check migrated schema: %v", err)
	}
	if report.Drifted {
		t.Fatalf("migrated schema drifted: %v", report.Reasons)
	}
}

func TestLiveSchemaMigrationFailureRestoresCanonicalFile(t *testing.T) {
	env := newTestEnv(t, Deps{})
	env.useAuth(t)
	if _, err := env.auth.CreateUser(context.Background(), "admin@example.com", "password123", "admin"); err != nil {
		t.Fatalf("create admin: %v", err)
	}
	headers := map[string]string{"Authorization": "Bearer " + loginToken(t, env, "admin@example.com", "password123")}
	before, err := os.ReadFile(env.schemaPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.db.ExecContext(context.Background(), `ALTER TABLE items ADD COLUMN external_change TEXT`); err != nil {
		t.Fatal(err)
	}
	rec := env.request(t, http.MethodPatch, "/api/admin/collections/items",
		`{"fields":[{"name":"new_field","type":"text"}]}`, headers)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("migration failure status = %d, body %s", rec.Code, rec.Body.String())
	}
	after, err := os.ReadFile(env.schemaPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(after) != string(before) {
		t.Fatal("schema file was not restored after migration failure")
	}
	detail := env.request(t, http.MethodGet, "/api/admin/collections/items", "", headers)
	if detail.Code != http.StatusOK {
		t.Fatalf("old schema remained unavailable: %d %s", detail.Code, detail.Body.String())
	}
}

func TestSchemaFileWrittenBeforeCrashRecoversOnStartup(t *testing.T) {
	env := newTestEnv(t, Deps{})
	env.useAuth(t)
	record, err := env.admin.CreateRecord(context.Background(), "items", map[string]any{
		"title": "kept", "score": int64(4), "created": "2026-11-29T00:00:00Z",
	})
	if err != nil {
		t.Fatalf("create existing record: %v", err)
	}
	recordID, _ := record["id"].(string)
	if recordID == "" {
		t.Fatal("created record has no id")
	}
	original, err := os.ReadFile(env.schemaPath)
	if err != nil {
		t.Fatal(err)
	}
	updated, _, err := schema.AddFieldsBytes(original, "items", []*schema.Field{
		{Name: "recovered", Type: schema.TypeText, Required: true, Default: "safe"},
	})
	if err != nil {
		t.Fatalf("prepare canonical update: %v", err)
	}
	if err := schema.WriteFileAtomic(env.schemaPath, updated); err != nil {
		t.Fatalf("persist canonical update: %v", err)
	}

	// This is the restart path after a crash between replacing YAML and
	// committing the live database migration.
	reloaded, err := schema.LoadFile(env.schemaPath)
	if err != nil {
		t.Fatalf("reload schema: %v", err)
	}
	if _, err := migrate.ApplySchema(context.Background(), env.db, reloaded); err != nil {
		t.Fatalf("startup additive migration: %v", err)
	}
	var value string
	if err := env.db.QueryRowContext(context.Background(),
		`SELECT recovered FROM items WHERE id = ?`, recordID).Scan(&value); err != nil {
		t.Fatalf("read recovered column: %v", err)
	}
	if value != "safe" {
		t.Fatalf("recovered default = %q, want safe", value)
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
