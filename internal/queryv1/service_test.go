package queryv1

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/doketfire/doketfire/internal/apperr"
	"github.com/doketfire/doketfire/internal/schema"
	"github.com/doketfire/doketfire/internal/store/migrate"
	"github.com/doketfire/doketfire/internal/store/sqlite"
)

func serviceTestSchema(t testing.TB) *schema.Schema {
	t.Helper()
	s, err := schema.Parse(strings.NewReader(testSchemaYAML))
	if err != nil {
		t.Fatalf("schema.Parse: %v", err)
	}
	return s
}

func openServiceDB(t *testing.T, sch *schema.Schema) *sql.DB {
	t.Helper()
	ctx := context.Background()
	db, err := sqlite.Open(ctx, sqlite.Options{Path: filepath.Join(t.TempDir(), "query.db")})
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if _, err := migrate.ApplySchema(ctx, db, sch); err != nil {
		t.Fatalf("ApplySchema: %v", err)
	}
	return db
}

func insertItem(t *testing.T, db *sql.DB, id string, createdAt int64, title string, score int64, active bool, meta any, data []byte, created int64, note any) {
	t.Helper()
	_, err := db.ExecContext(context.Background(),
		`INSERT INTO "items" ("id","created_at","updated_at","version","title","score","active","meta","data","created","note")
		 VALUES (?, ?, ?, 1, ?, ?, ?, ?, ?, ?, ?)`,
		id, createdAt, createdAt, title, score, active, meta, data, created, note,
	)
	if err != nil {
		t.Fatalf("insert %s: %v", id, err)
	}
}

func seedItems(t *testing.T, db *sql.DB) {
	t.Helper()
	insertItem(t, db, "01A", 1000, "Go basics", 1, true, `{"tags":["go"],"author":"Ada"}`, []byte("a"), 1000, nil)
	insertItem(t, db, "01B", 2000, "Go advanced", 2, false, `{"tags":["go","db"],"author":"Bob"}`, []byte("b"), 2000, "note b")
	insertItem(t, db, "01C", 3000, "Rust", 3, true, `{"tags":["rust"]}`, []byte("c"), 3000, nil)
	insertItem(t, db, "01D", 4000, "Go internals", 4, false, nil, []byte("d"), 4000, nil)
	insertItem(t, db, "01E", 5000, "Python", 5, true, `{"tags":["py"]}`, []byte("e"), 5000, nil)
}

func newService(t *testing.T, db *sql.DB, sch *schema.Schema) *Service {
	t.Helper()
	svc, err := New(db, sch, Options{
		DefaultLimit: 2,
		MaxLimit:     4,
		Timeout:      time.Second,
		CursorSecret: []byte("0123456789abcdef0123456789abcdef"),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return svc
}

func pageIDs(page Page) []string {
	out := make([]string, len(page.Records))
	for i, rec := range page.Records {
		out[i] = fmt.Sprint(rec["id"])
	}
	return out
}

func TestServiceListPaginates(t *testing.T) {
	t.Parallel()
	sch := serviceTestSchema(t)
	db := openServiceDB(t, sch)
	seedItems(t, db)
	svc := newService(t, db, sch)

	page1, err := svc.List(context.Background(), ListRequest{Collection: "items", Limit: 2})
	if err != nil {
		t.Fatalf("List page1: %v", err)
	}
	if got := pageIDs(page1); strings.Join(got, ",") != "01E,01D" {
		t.Fatalf("page1 = %v", got)
	}
	if page1.NextCursor == "" {
		t.Fatal("page1 has no next cursor")
	}

	page2, err := svc.List(context.Background(), ListRequest{Collection: "items", Limit: 2, Cursor: page1.NextCursor})
	if err != nil {
		t.Fatalf("List page2: %v", err)
	}
	if got := pageIDs(page2); strings.Join(got, ",") != "01C,01B" {
		t.Fatalf("page2 = %v", got)
	}
	if page2.NextCursor == "" {
		t.Fatal("page2 has no next cursor")
	}

	page3, err := svc.List(context.Background(), ListRequest{Collection: "items", Limit: 2, Cursor: page2.NextCursor})
	if err != nil {
		t.Fatalf("List page3: %v", err)
	}
	if got := pageIDs(page3); strings.Join(got, ",") != "01A" {
		t.Fatalf("page3 = %v", got)
	}
	if page3.NextCursor != "" {
		t.Fatalf("page3 next cursor = %q, want empty", page3.NextCursor)
	}
}

func TestServiceListSortsAndProjects(t *testing.T) {
	t.Parallel()
	sch := serviceTestSchema(t)
	db := openServiceDB(t, sch)
	seedItems(t, db)
	svc := newService(t, db, sch)

	page, err := svc.List(context.Background(), ListRequest{Collection: "items", Sort: "score", Limit: 2, Fields: "title"})
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if got := pageIDs(page); strings.Join(got, ",") != "01A,01B" {
		t.Fatalf("ids = %v", got)
	}
	for _, rec := range page.Records {
		if _, ok := rec["score"]; ok {
			t.Fatalf("projection leaked score: %#v", rec)
		}
		if _, ok := rec["title"]; !ok {
			t.Fatalf("projection missing title: %#v", rec)
		}
		if _, ok := rec["id"]; !ok {
			t.Fatalf("projection missing id: %#v", rec)
		}
	}

	desc, err := svc.List(context.Background(), ListRequest{Collection: "items", Sort: "-score", Limit: 2})
	if err != nil {
		t.Fatalf("List desc: %v", err)
	}
	if got := pageIDs(desc); strings.Join(got, ",") != "01E,01D" {
		t.Fatalf("desc ids = %v", got)
	}
}

func TestServiceListIDPaginationAndOperators(t *testing.T) {
	t.Parallel()
	sch := serviceTestSchema(t)
	db := openServiceDB(t, sch)
	seedItems(t, db)
	svc := newService(t, db, sch)
	ctx := context.Background()

	page1, err := svc.List(ctx, ListRequest{Collection: "items", Sort: "id", Limit: 2})
	if err != nil {
		t.Fatalf("List page1: %v", err)
	}
	if got := pageIDs(page1); strings.Join(got, ",") != "01A,01B" {
		t.Fatalf("page1 = %v", got)
	}
	page2, err := svc.List(ctx, ListRequest{Collection: "items", Sort: "id", Limit: 2, Cursor: page1.NextCursor})
	if err != nil {
		t.Fatalf("List page2: %v", err)
	}
	if got := pageIDs(page2); strings.Join(got, ",") != "01C,01D" {
		t.Fatalf("page2 = %v", got)
	}
	page3, err := svc.List(ctx, ListRequest{Collection: "items", Sort: "id", Limit: 2, Cursor: page2.NextCursor})
	if err != nil {
		t.Fatalf("List page3: %v", err)
	}
	if got := pageIDs(page3); strings.Join(got, ",") != "01E" {
		t.Fatalf("page3 = %v", got)
	}
	if page3.NextCursor != "" {
		t.Fatalf("page3 next cursor = %q", page3.NextCursor)
	}

	inFilter, err := svc.List(ctx, ListRequest{Collection: "items", Filter: `score in [2, 4]`, Limit: 4})
	if err != nil {
		t.Fatalf("List in: %v", err)
	}
	if got := pageIDs(inFilter); strings.Join(got, ",") != "01D,01B" {
		t.Fatalf("in ids = %v", got)
	}

	starts, err := svc.List(ctx, ListRequest{Collection: "items", Filter: `title starts_with "Go"`, Limit: 4})
	if err != nil {
		t.Fatalf("List starts_with: %v", err)
	}
	if got := pageIDs(starts); strings.Join(got, ",") != "01D,01B,01A" {
		t.Fatalf("starts_with ids = %v", got)
	}

	nulls, err := svc.List(ctx, ListRequest{Collection: "items", Filter: `note is_null`, Limit: 4})
	if err != nil {
		t.Fatalf("List is_null: %v", err)
	}
	if got := pageIDs(nulls); strings.Join(got, ",") != "01E,01D,01C,01A" {
		t.Fatalf("is_null ids = %v", got)
	}
}

func TestServiceListFiltersAndDecodesTypes(t *testing.T) {
	t.Parallel()
	sch := serviceTestSchema(t)
	db := openServiceDB(t, sch)
	seedItems(t, db)
	svc := newService(t, db, sch)

	page, err := svc.List(context.Background(), ListRequest{Collection: "items", Filter: `active = true`, Limit: 4})
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if got := pageIDs(page); strings.Join(got, ",") != "01E,01C,01A" {
		t.Fatalf("filtered ids = %v", got)
	}

	rec := page.Records[0]
	if rec["active"] != true {
		t.Fatalf("active = %#v, want bool true", rec["active"])
	}
	if _, ok := rec["created_at"].(time.Time); !ok {
		t.Fatalf("created_at = %#v, want time.Time", rec["created_at"])
	}
	meta, ok := rec["meta"].(map[string]any)
	if !ok {
		t.Fatalf("meta = %#v, want map", rec["meta"])
	}
	if meta["author"] != nil {
		t.Fatalf("unexpected meta author: %#v", meta)
	}
	if _, ok := rec["data"].([]byte); !ok {
		t.Fatalf("data = %#v, want []byte", rec["data"])
	}

	search, err := svc.List(context.Background(), ListRequest{Collection: "items", Filter: `title ~ "Go"`, Limit: 4})
	if err != nil {
		t.Fatalf("List search: %v", err)
	}
	if got := pageIDs(search); strings.Join(got, ",") != "01D,01B,01A" {
		t.Fatalf("search ids = %v", got)
	}

	jsonFilter, err := svc.List(context.Background(), ListRequest{Collection: "items", Filter: `meta.tags contains "go"`, Limit: 4})
	if err != nil {
		t.Fatalf("List json: %v", err)
	}
	if got := pageIDs(jsonFilter); strings.Join(got, ",") != "01B,01A" {
		t.Fatalf("json ids = %v", got)
	}

	pathFilter, err := svc.List(context.Background(), ListRequest{Collection: "items", Filter: `meta.author = "Ada"`, Limit: 4})
	if err != nil {
		t.Fatalf("List path: %v", err)
	}
	if got := pageIDs(pathFilter); strings.Join(got, ",") != "01A" {
		t.Fatalf("path ids = %v", got)
	}
}

func TestServiceListRejectsBadCursorAndInput(t *testing.T) {
	t.Parallel()
	sch := serviceTestSchema(t)
	db := openServiceDB(t, sch)
	seedItems(t, db)
	svc := newService(t, db, sch)

	page, err := svc.List(context.Background(), ListRequest{Collection: "items", Limit: 2})
	if err != nil {
		t.Fatalf("List: %v", err)
	}

	// Flip a payload character. Changing only the last base64 character is not
	// enough: unused trailing bits decode to the same bytes, so the signature
	// still matches and the cursor is accepted.
	parts := strings.Split(page.NextCursor, ".")
	if len(parts) != 2 {
		t.Fatalf("cursor = %q, want two parts", page.NextCursor)
	}
	payload := []byte(parts[0])
	if payload[0] == 'A' {
		payload[0] = 'B'
	} else {
		payload[0] = 'A'
	}
	tampered := string(payload) + "." + parts[1]
	_, err = svc.List(context.Background(), ListRequest{Collection: "items", Limit: 2, Cursor: tampered})
	if !apperr.IsCode(err, apperr.CodeValidation) {
		t.Fatalf("tampered cursor error = %v, want validation", err)
	}

	_, err = svc.List(context.Background(), ListRequest{Collection: "items", Filter: "active = false", Limit: 2, Cursor: page.NextCursor})
	if !apperr.IsCode(err, apperr.CodeValidation) {
		t.Fatalf("filter mismatch error = %v, want validation", err)
	}

	_, err = svc.List(context.Background(), ListRequest{Collection: "items", Sort: "score", Limit: 2, Cursor: page.NextCursor})
	if !apperr.IsCode(err, apperr.CodeValidation) {
		t.Fatalf("sort mismatch error = %v, want validation", err)
	}

	_, err = svc.List(context.Background(), ListRequest{Collection: "items", Limit: 99})
	if !apperr.IsCode(err, apperr.CodeValidation) {
		t.Fatalf("limit error = %v, want validation", err)
	}

	_, err = svc.List(context.Background(), ListRequest{Collection: "items", Limit: -1})
	if !apperr.IsCode(err, apperr.CodeValidation) {
		t.Fatalf("negative limit error = %v, want validation", err)
	}

	_, err = svc.List(context.Background(), ListRequest{Collection: "items", Sort: "meta"})
	if !apperr.IsCode(err, apperr.CodeValidation) {
		t.Fatalf("json sort error = %v, want validation", err)
	}

	_, err = svc.List(context.Background(), ListRequest{Collection: "items", Fields: "meta.author"})
	if !apperr.IsCode(err, apperr.CodeValidation) {
		t.Fatalf("projection error = %v, want validation", err)
	}

	_, err = svc.List(context.Background(), ListRequest{Collection: "nope"})
	if !apperr.IsCode(err, apperr.CodeNotFound) {
		t.Fatalf("collection error = %v, want not_found", err)
	}

	_, err = svc.List(context.Background(), ListRequest{Collection: "items", Filter: `title = "x' OR 1=1 --"`})
	if err != nil {
		t.Fatalf("injection filter failed: %v", err)
	}
	var count int
	if err := db.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM "items"`).Scan(&count); err != nil || count != 5 {
		t.Fatalf("items after injection = %d, err = %v", count, err)
	}
}

func TestServiceGet(t *testing.T) {
	t.Parallel()
	sch := serviceTestSchema(t)
	db := openServiceDB(t, sch)
	seedItems(t, db)
	svc := newService(t, db, sch)

	rec, err := svc.Get(context.Background(), GetRequest{Collection: "items", ID: "01A", Fields: "title"})
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if rec["id"] != "01A" || rec["title"] != "Go basics" {
		t.Fatalf("record = %#v", rec)
	}
	if _, ok := rec["score"]; ok {
		t.Fatalf("projection leaked score: %#v", rec)
	}

	_, err = svc.Get(context.Background(), GetRequest{Collection: "items", ID: "missing"})
	if !apperr.IsCode(err, apperr.CodeNotFound) {
		t.Fatalf("missing record error = %v, want not_found", err)
	}

	_, err = svc.Get(context.Background(), GetRequest{Collection: "nope", ID: "01A"})
	if !apperr.IsCode(err, apperr.CodeNotFound) {
		t.Fatalf("missing collection error = %v, want not_found", err)
	}
}

func TestServiceOptionsValidation(t *testing.T) {
	t.Parallel()
	sch := serviceTestSchema(t)
	db := openServiceDB(t, sch)

	if _, err := New(nil, sch, Options{}); err == nil {
		t.Fatal("nil db accepted")
	}
	if _, err := New(db, nil, Options{}); err == nil {
		t.Fatal("nil schema accepted")
	}
	if _, err := New(db, sch, Options{DefaultLimit: 10, MaxLimit: 5}); err == nil {
		t.Fatal("invalid limits accepted")
	}
	if _, err := New(db, sch, Options{Timeout: -time.Second}); err == nil {
		t.Fatal("negative timeout accepted")
	}
}

func BenchmarkList10k(b *testing.B) {
	sch := serviceTestSchema(b)
	ctx := context.Background()
	db, err := sqlite.Open(ctx, sqlite.Options{Path: filepath.Join(b.TempDir(), "bench.db")})
	if err != nil {
		b.Fatalf("sqlite.Open: %v", err)
	}
	b.Cleanup(func() { _ = db.Close() })
	if _, err := migrate.ApplySchema(ctx, db, sch); err != nil {
		b.Fatalf("ApplySchema: %v", err)
	}

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		b.Fatalf("BeginTx: %v", err)
	}
	stmt, err := tx.PrepareContext(ctx,
		`INSERT INTO "items" ("id","created_at","updated_at","version","title","score","active","meta","data","created","note")
		 VALUES (?, ?, ?, 1, ?, ?, ?, ?, ?, ?, ?)`)
	if err != nil {
		b.Fatalf("Prepare: %v", err)
	}
	for i := 0; i < 10000; i++ {
		if _, err := stmt.ExecContext(ctx,
			fmt.Sprintf("id%05d", i), int64(i), int64(i),
			fmt.Sprintf("title %d", i), int64(i%100), i%2 == 0,
			`{"tags":["go"]}`, []byte("x"), int64(i), nil,
		); err != nil {
			b.Fatalf("insert: %v", err)
		}
	}
	if err := stmt.Close(); err != nil {
		b.Fatalf("stmt close: %v", err)
	}
	if err := tx.Commit(); err != nil {
		b.Fatalf("commit: %v", err)
	}

	svc, err := New(db, sch, Options{
		DefaultLimit: 50,
		MaxLimit:     500,
		CursorSecret: []byte("0123456789abcdef0123456789abcdef"),
	})
	if err != nil {
		b.Fatalf("New: %v", err)
	}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := svc.List(ctx, ListRequest{Collection: "items", Filter: `active = true`, Limit: 50}); err != nil {
			b.Fatalf("List: %v", err)
		}
	}
}
