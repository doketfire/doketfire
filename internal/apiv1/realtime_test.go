package apiv1

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/oklog/ulid/v2"

	"github.com/doketfire/doketfire/internal/authn"
	"github.com/doketfire/doketfire/internal/policyv1"
	"github.com/doketfire/doketfire/internal/queryv1"
	"github.com/doketfire/doketfire/internal/realtimev1"
	"github.com/doketfire/doketfire/internal/schema"
	"github.com/doketfire/doketfire/internal/store/migrate"
	"github.com/doketfire/doketfire/internal/store/sqlite"
)

const realtimeSchemaYAML = `
version: 1
project: realtime_api
tables:
  posts:
    fields:
      title: { type: text, required: true }
      author_id: { type: uuid }
      secret: { type: text, permissions: { read: "request.auth != null && request.auth.role == 'admin'" } }
    permissions:
      list: "request.auth != null && request.auth.id == resource.author_id"
      read: "request.auth != null && request.auth.id == resource.author_id"
      create: "request.auth != null"
    realtime: true
  locked:
    fields:
      title: { type: text }
    realtime: true
`

func newRealtimeEnv(t *testing.T, principal authn.Principal, cfg realtimev1.Config) (*testEnv, *realtimev1.Runtime) {
	t.Helper()
	ctx := context.Background()
	sch, err := schema.Parse(strings.NewReader(realtimeSchemaYAML))
	if err != nil {
		t.Fatalf("schema.Parse: %v", err)
	}
	db, err := sqlite.Open(ctx, sqlite.Options{Path: filepath.Join(t.TempDir(), "realtime.db")})
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if _, err := migrate.Apply(ctx, db, migrate.SystemMigrations()); err != nil {
		t.Fatalf("Apply system: %v", err)
	}
	if _, err := migrate.ApplySchema(ctx, db, sch); err != nil {
		t.Fatalf("ApplySchema: %v", err)
	}
	q, err := queryv1.New(db, sch, queryv1.Options{})
	if err != nil {
		t.Fatalf("queryv1.New: %v", err)
	}
	engine, err := policyv1.New(sch)
	if err != nil {
		t.Fatalf("policyv1.New: %v", err)
	}
	rt, err := realtimev1.NewRuntime(ctx, db, sch, cfg)
	if err != nil {
		t.Fatalf("realtimev1.NewRuntime: %v", err)
	}
	h, err := New(Deps{
		Schema:   sch,
		Query:    q,
		Auth:     &staticAuthenticator{principal: principal},
		Policy:   engine,
		Realtime: rt,
		Config:   Config{AllowedOrigins: []string{"https://example.com"}},
		Logger:   slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return &testEnv{handler: h, db: db, schema: sch, query: q}, rt
}

type sseFrame struct {
	event string
	id    string
	data  string
}

func readSSEFrame(t *testing.T, r *bufio.Reader) sseFrame {
	t.Helper()
	frame := sseFrame{}
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			t.Fatalf("read SSE: %v", err)
		}
		line = strings.TrimRight(line, "\r\n")
		if line == "" {
			if frame.event != "" {
				return frame
			}
			continue
		}
		if strings.HasPrefix(line, ":") {
			continue
		}
		key, value, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		value = strings.TrimPrefix(value, " ")
		switch key {
		case "event":
			frame.event = value
		case "id":
			frame.id = value
		case "data":
			frame.data += value
		}
	}
}

func TestRealtimeSSEStreamProjectsEvents(t *testing.T) {
	user := authn.Principal{ID: "01JUSER0000000000000000001", Role: "user"}
	cfg := realtimev1.DefaultConfig()
	cfg.Heartbeat = time.Hour
	env, rt := newRealtimeEnv(t, user, cfg)
	srv := httptest.NewServer(env.handler)
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/api/realtime", nil)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("open SSE: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("SSE status = %d", resp.StatusCode)
	}
	if got := resp.Header.Get("Content-Type"); got != "text/event-stream" {
		t.Fatalf("Content-Type = %q", got)
	}

	reader := bufio.NewReader(resp.Body)
	connect := readSSEFrame(t, reader)
	if connect.event != "connect" {
		t.Fatalf("first event = %q, want connect", connect.event)
	}
	var hello struct {
		ClientID string `json:"client_id"`
	}
	if err := json.Unmarshal([]byte(connect.data), &hello); err != nil || hello.ClientID == "" {
		t.Fatalf("connect data = %q, %v", connect.data, err)
	}

	body := `{"client_id":"` + hello.ClientID + `","subscriptions":["posts"]}`
	res, err := http.Post(srv.URL+"/api/realtime/subscriptions", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatalf("subscribe: %v", err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusNoContent {
		raw, _ := io.ReadAll(res.Body)
		t.Fatalf("subscribe status = %d, body %s", res.StatusCode, raw)
	}

	id := ulid.Make().String()
	rt.Hub.Publish([]realtimev1.Event{{
		Seq:        1,
		Collection: "posts",
		ID:         id,
		Action:     "create",
		Record: map[string]any{
			"id":        id,
			"title":     "mine",
			"author_id": user.ID,
			"secret":    "hidden",
		},
	}})
	frame := readSSEFrame(t, reader)
	if frame.event != "change" || frame.id != "1" {
		t.Fatalf("frame = (%q, %q), want (change, 1)", frame.event, frame.id)
	}
	var payload realtimev1.Event
	if err := json.Unmarshal([]byte(frame.data), &payload); err != nil {
		t.Fatalf("decode event: %v", err)
	}
	if payload.Record["title"] != "mine" {
		t.Fatalf("title = %v", payload.Record["title"])
	}
	if _, ok := payload.Record["secret"]; ok {
		t.Fatalf("projection leaked secret: %+v", payload.Record)
	}
}

func TestRealtimeSSEReplaysFromLastEventID(t *testing.T) {
	user := authn.Principal{ID: "01JUSER0000000000000000001", Role: "user"}
	cfg := realtimev1.DefaultConfig()
	cfg.Heartbeat = time.Hour
	env, _ := newRealtimeEnv(t, user, cfg)
	ctx := context.Background()
	now := time.Now().UTC().UnixMilli()
	for _, id := range []string{ulid.Make().String(), ulid.Make().String()} {
		_, err := env.db.ExecContext(ctx,
			`INSERT INTO "posts" ("id","created_at","updated_at","version","title","author_id","secret")
			 VALUES (?, ?, ?, 1, 'mine', ?, 'hidden')`, id, now, now, user.ID)
		if err != nil {
			t.Fatalf("insert post: %v", err)
		}
	}

	srv := httptest.NewServer(env.handler)
	defer srv.Close()
	streamCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(streamCtx, http.MethodGet, srv.URL+"/api/realtime", nil)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	req.Header.Set("Last-Event-ID", "1")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("open SSE: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("SSE status = %d", resp.StatusCode)
	}
	reader := bufio.NewReader(resp.Body)
	connect := readSSEFrame(t, reader)
	if connect.event != "connect" {
		t.Fatalf("first event = %q, want connect", connect.event)
	}
	var hello struct {
		ClientID string `json:"client_id"`
	}
	if err := json.Unmarshal([]byte(connect.data), &hello); err != nil {
		t.Fatalf("decode connect: %v", err)
	}
	body := `{"client_id":"` + hello.ClientID + `","subscriptions":["posts"]}`
	res, err := http.Post(srv.URL+"/api/realtime/subscriptions", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatalf("subscribe: %v", err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusNoContent {
		raw, _ := io.ReadAll(res.Body)
		t.Fatalf("subscribe status = %d, body %s", res.StatusCode, raw)
	}

	frame := readSSEFrame(t, reader)
	if frame.event != "change" || frame.id != "2" {
		t.Fatalf("frame = (%q, %q), want (change, 2)", frame.event, frame.id)
	}
	var payload realtimev1.Event
	if err := json.Unmarshal([]byte(frame.data), &payload); err != nil {
		t.Fatalf("decode event: %v", err)
	}
	if payload.Seq != 2 || payload.Action != "create" {
		t.Fatalf("replayed event = %+v", payload)
	}
	if _, ok := payload.Record["secret"]; ok {
		t.Fatalf("replay leaked secret: %+v", payload.Record)
	}
}

func TestRealtimeSSEReportsRetentionGap(t *testing.T) {
	user := authn.Principal{ID: "01JUSER0000000000000000001", Role: "user"}
	cfg := realtimev1.DefaultConfig()
	cfg.Heartbeat = time.Hour
	cfg.RetentionRows = 1
	env, rt := newRealtimeEnv(t, user, cfg)
	ctx := context.Background()
	now := time.Now().UTC().UnixMilli()
	for i := 0; i < 3; i++ {
		id := ulid.Make().String()
		_, err := env.db.ExecContext(ctx,
			`INSERT INTO "posts" ("id","created_at","updated_at","version","title","author_id")
			 VALUES (?, ?, ?, 1, 'mine', ?)`, id, now, now, user.ID)
		if err != nil {
			t.Fatalf("insert post: %v", err)
		}
	}
	if _, err := rt.Retention.PurgeOnce(ctx); err != nil {
		t.Fatalf("PurgeOnce: %v", err)
	}

	srv := httptest.NewServer(env.handler)
	defer srv.Close()
	streamCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(streamCtx, http.MethodGet, srv.URL+"/api/realtime", nil)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	req.Header.Set("Last-Event-ID", "1")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("open SSE: %v", err)
	}
	defer resp.Body.Close()
	reader := bufio.NewReader(resp.Body)
	if frame := readSSEFrame(t, reader); frame.event != "connect" {
		t.Fatalf("first event = %q, want connect", frame.event)
	}
	if frame := readSSEFrame(t, reader); frame.event != "gap" {
		t.Fatalf("second event = %q, want gap", frame.event)
	}
}

func TestRealtimeSSEHeartbeat(t *testing.T) {
	user := authn.Principal{ID: "01JUSER0000000000000000001", Role: "user"}
	cfg := realtimev1.DefaultConfig()
	cfg.Heartbeat = 20 * time.Millisecond
	env, _ := newRealtimeEnv(t, user, cfg)

	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Millisecond)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "/api/realtime", nil)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	rec := httptest.NewRecorder()
	env.handler.ServeHTTP(rec, req)
	if !strings.Contains(rec.Body.String(), ": ping\n\n") {
		t.Fatalf("SSE body has no heartbeat: %q", rec.Body.String())
	}
}

func TestRealtimeRequiresPolicy(t *testing.T) {
	cfg := realtimev1.DefaultConfig()
	cfg.Heartbeat = time.Hour
	env, rt := newRealtimeEnv(t, authn.Principal{}, cfg)
	if _, err := New(Deps{
		Schema:   env.schema,
		Query:    env.query,
		Realtime: rt,
		Logger:   slog.New(slog.NewTextHandler(io.Discard, nil)),
	}); err == nil {
		t.Fatal("New with realtime but no policy must fail")
	}
}

func TestRealtimeCORSPreflightAllowsLastEventID(t *testing.T) {
	cfg := realtimev1.DefaultConfig()
	cfg.Heartbeat = time.Hour
	env, _ := newRealtimeEnv(t, authn.Principal{}, cfg)
	res := env.request(t, http.MethodOptions, "/api/realtime", "", map[string]string{
		"Origin": "https://example.com",
	})
	if res.Code != http.StatusNoContent {
		t.Fatalf("preflight status = %d", res.Code)
	}
	headers := res.Header().Values("Access-Control-Allow-Headers")
	if len(headers) == 0 || !strings.Contains(headers[0], "Last-Event-ID") {
		t.Fatalf("allow headers = %v, want Last-Event-ID", headers)
	}
}

func TestRealtimeSubscribeValidation(t *testing.T) {
	user := authn.Principal{ID: "01JUSER0000000000000000001", Role: "user"}
	cfg := realtimev1.DefaultConfig()
	cfg.Heartbeat = time.Hour
	env, rt := newRealtimeEnv(t, user, cfg)
	client, err := rt.Hub.Connect(0)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer rt.Hub.Unregister(client.ID)

	body := `{"client_id":"` + client.ID + `","subscriptions":["locked"]}`
	res := env.request(t, http.MethodPost, "/api/realtime/subscriptions", body, map[string]string{
		"Content-Type": "application/json",
	})
	if res.Code != http.StatusForbidden {
		t.Fatalf("subscribe without list rule status = %d, body %s", res.Code, res.Body.String())
	}

	body = `{"client_id":"` + client.ID + `","subscriptions":["nope"]}`
	res = env.request(t, http.MethodPost, "/api/realtime/subscriptions", body, map[string]string{
		"Content-Type": "application/json",
	})
	if res.Code != http.StatusBadRequest {
		t.Fatalf("subscribe unknown collection status = %d, body %s", res.Code, res.Body.String())
	}

	res = env.request(t, http.MethodGet, "/api/realtime", "", map[string]string{"Last-Event-ID": "-1"})
	if res.Code != http.StatusBadRequest {
		t.Fatalf("invalid Last-Event-ID status = %d, body %s", res.Code, res.Body.String())
	}
}
