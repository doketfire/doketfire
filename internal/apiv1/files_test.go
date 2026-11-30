package apiv1

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/doketfire/doketfire/internal/files"
	"github.com/doketfire/doketfire/internal/filesv1"
	"github.com/doketfire/doketfire/internal/policyv1"
	"github.com/doketfire/doketfire/internal/queryv1"
	"github.com/doketfire/doketfire/internal/schema"
	"github.com/doketfire/doketfire/internal/store/migrate"
	"github.com/doketfire/doketfire/internal/store/sqlite"
)

const fileSchemaYAML = `
version: 1
project: filetest
tables:
  posts:
    fields:
      title: { type: text, required: true }
    permissions:
      list: "true"
      read: "true"
      create: "true"
      update: "true"
      delete: "true"
`

func TestFileEndpoints(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	sch, err := schema.Parse(strings.NewReader(fileSchemaYAML))
	if err != nil {
		t.Fatal(err)
	}
	db, err := sqlite.Open(ctx, sqlite.Options{Path: filepath.Join(t.TempDir(), "api.db")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if _, err := migrate.Apply(ctx, db, migrate.SystemMigrations()); err != nil {
		t.Fatal(err)
	}
	if _, err := migrate.ApplySchema(ctx, db, sch); err != nil {
		t.Fatal(err)
	}
	q, err := queryv1.New(db, sch, queryv1.Options{})
	if err != nil {
		t.Fatal(err)
	}
	policy, err := policyv1.New(sch)
	if err != nil {
		t.Fatal(err)
	}
	blobs, err := files.New(filepath.Join(t.TempDir(), "blobs"), 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	svc, err := filesv1.New(db, blobs, filesv1.Options{})
	if err != nil {
		t.Fatal(err)
	}
	handler, err := New(Deps{
		Schema:  sch,
		Query:   q,
		Policy:  policy,
		Files:   svc,
		Logger:  slog.New(slog.NewTextHandler(io.Discard, nil)),
		OpenAPI: mustOpenAPI(t, sch),
	})
	if err != nil {
		t.Fatal(err)
	}
	rec, err := q.Create(ctx, queryv1.CreateRequest{
		Collection: "posts",
		Data: map[string]any{
			"title": "file owner",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	recordID, ok := rec["id"].(string)
	if !ok || recordID == "" {
		t.Fatalf("created record has no id: %+v", rec)
	}

	body := &bytes.Buffer{}
	writer := multipart.NewWriter(body)
	part, err := writer.CreateFormFile("file", "hello.txt")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := part.Write([]byte("hello v1")); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost,
		"/api/collections/posts/records/"+recordID+"/files", body)
	req.Header.Set("Content-Type", writer.FormDataContentType())
	uploadRes := httptest.NewRecorder()
	handler.ServeHTTP(uploadRes, req)
	if uploadRes.Code != http.StatusCreated {
		t.Fatalf("upload status = %d, body %s", uploadRes.Code, uploadRes.Body.String())
	}
	var uploaded filesv1.File
	if err := json.Unmarshal(uploadRes.Body.Bytes(), &uploaded); err != nil {
		t.Fatal(err)
	}
	if uploaded.Size != 8 || uploaded.Bucket != "default" {
		t.Fatalf("unexpected upload metadata: %+v", uploaded)
	}

	listRes := httptest.NewRecorder()
	handler.ServeHTTP(listRes, httptest.NewRequest(http.MethodGet,
		"/api/collections/posts/records/"+recordID+"/files", nil))
	if listRes.Code != http.StatusOK {
		t.Fatalf("list status = %d, body %s", listRes.Code, listRes.Body.String())
	}
	if !strings.Contains(listRes.Body.String(), uploaded.ID) {
		t.Fatalf("list body missing file: %s", listRes.Body.String())
	}

	downloadRes := httptest.NewRecorder()
	handler.ServeHTTP(downloadRes, httptest.NewRequest(http.MethodGet, "/api/files/"+uploaded.ID, nil))
	if downloadRes.Code != http.StatusOK {
		t.Fatalf("download status = %d, body %s", downloadRes.Code, downloadRes.Body.String())
	}
	if downloadRes.Body.String() != "hello v1" {
		t.Fatalf("download body = %q", downloadRes.Body.String())
	}

	deleteRes := httptest.NewRecorder()
	handler.ServeHTTP(deleteRes, httptest.NewRequest(http.MethodDelete, "/api/files/"+uploaded.ID, nil))
	if deleteRes.Code != http.StatusNoContent {
		t.Fatalf("delete status = %d, body %s", deleteRes.Code, deleteRes.Body.String())
	}
	missingRes := httptest.NewRecorder()
	handler.ServeHTTP(missingRes, httptest.NewRequest(http.MethodGet, "/api/files/"+uploaded.ID, nil))
	if missingRes.Code != http.StatusNotFound {
		t.Fatalf("deleted file status = %d", missingRes.Code)
	}
}

func TestFilesRequirePolicy(t *testing.T) {
	t.Parallel()
	if _, err := New(Deps{Files: &filesv1.Service{}}); err == nil {
		t.Fatal("file API without policy must be rejected")
	}
}

func mustOpenAPI(t *testing.T, sch *schema.Schema) []byte {
	t.Helper()
	doc, err := schema.OpenAPI(sch)
	if err != nil {
		t.Fatal(err)
	}
	return doc
}
