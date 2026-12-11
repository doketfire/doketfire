package api

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/oklog/ulid/v2"

	"github.com/doketfire/doketfire/internal/authn"
	"github.com/doketfire/doketfire/internal/realtime"
)

func filteredTopic(collection, filter string) string {
	return collection + "?" + url.Values{"filter": {filter}}.Encode()
}

func subscribeBody(t *testing.T, clientID string, subs []string) string {
	t.Helper()
	raw, err := json.Marshal(map[string]any{"client_id": clientID, "subscriptions": subs})
	if err != nil {
		t.Fatalf("marshal subscribe body: %v", err)
	}
	return string(raw)
}

func TestRealtimeSubscribeFilterValidation(t *testing.T) {
	t.Parallel()
	user := authn.Principal{ID: "01JUSER0000000000000000001", Role: "user"}
	cfg := realtime.DefaultConfig()
	cfg.Heartbeat = time.Hour
	env, rt := newRealtimeEnv(t, user, cfg)
	client, err := rt.Hub.Connect(0)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer rt.Hub.Unregister(client.ID)

	post := func(subs []string) *httptest.ResponseRecorder {
		return env.request(t, http.MethodPost, "/api/realtime/subscriptions",
			subscribeBody(t, client.ID, subs), map[string]string{"Content-Type": "application/json"})
	}

	// Valid filters on a realtime collection subscribe (204).
	if res := post([]string{filteredTopic("posts", `title ~ "match"`)}); res.Code != http.StatusNoContent {
		t.Fatalf("valid filter status = %d, body %s", res.Code, res.Body.String())
	}
	// Plain topics keep working unchanged.
	if res := post([]string{"posts"}); res.Code != http.StatusNoContent {
		t.Fatalf("plain topic status = %d, body %s", res.Code, res.Body.String())
	}

	// Unknown filter fields are rejected at subscribe time.
	if res := post([]string{filteredTopic("posts", "bogus = 1")}); res.Code != http.StatusBadRequest {
		t.Fatalf("unknown field status = %d, want 400, body %s", res.Code, res.Body.String())
	}
	// Broken filter syntax is rejected.
	if res := post([]string{filteredTopic("posts", "title =")}); res.Code != http.StatusBadRequest {
		t.Fatalf("broken filter status = %d, want 400, body %s", res.Code, res.Body.String())
	}
	// Unknown collections are still rejected when a filter is present
	// (collection extraction happens before the "?").
	if res := post([]string{filteredTopic("nope", `title = "x"`)}); res.Code != http.StatusBadRequest {
		t.Fatalf("unknown collection status = %d, want 400, body %s", res.Code, res.Body.String())
	}
	// Unsupported subscription options are rejected by the hub.
	if res := post([]string{"posts?foo=bar"}); res.Code != http.StatusBadRequest {
		t.Fatalf("unsupported option status = %d, want 400, body %s", res.Code, res.Body.String())
	}
}

func TestRealtimeSSESubscriptionFilterDeliversMatchesOnly(t *testing.T) {
	user := authn.Principal{ID: "01JUSER0000000000000000001", Role: "user"}
	cfg := realtime.DefaultConfig()
	cfg.Heartbeat = time.Hour
	env, rt := newRealtimeEnv(t, user, cfg)
	srv := httptest.NewServer(env.handler)
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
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

	reader := bufio.NewReader(resp.Body)
	connect := readSSEFrame(t, reader)
	var hello struct {
		ClientID string `json:"client_id"`
	}
	if err := json.Unmarshal([]byte(connect.data), &hello); err != nil || hello.ClientID == "" {
		t.Fatalf("connect data = %q, %v", connect.data, err)
	}

	topic := filteredTopic("posts", `title ~ "match"`)
	res, err := http.Post(srv.URL+"/api/realtime/subscriptions", "application/json",
		strings.NewReader(subscribeBody(t, hello.ClientID, []string{topic})))
	if err != nil {
		t.Fatalf("subscribe: %v", err)
	}
	raw, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != http.StatusNoContent {
		t.Fatalf("subscribe status = %d, body %s", res.StatusCode, raw)
	}

	skipID := ulid.Make().String()
	hitID := ulid.Make().String()
	rt.Hub.Publish([]realtime.Event{
		{Seq: 1, Collection: "posts", ID: skipID, Action: "create", Record: map[string]any{
			"id": skipID, "title": "other", "author_id": user.ID,
		}},
		{Seq: 2, Collection: "posts", ID: hitID, Action: "create", Record: map[string]any{
			"id": hitID, "title": "a match here", "author_id": user.ID, "secret": "hidden",
		}},
	})

	frame := readSSEFrame(t, reader)
	if frame.event != "change" || frame.id != "2" {
		t.Fatalf("frame = (%q, %q), want (change, 2) — only the matching event", frame.event, frame.id)
	}
	var payload realtime.Event
	if err := json.Unmarshal([]byte(frame.data), &payload); err != nil {
		t.Fatalf("decode event: %v", err)
	}
	if payload.Record["title"] != "a match here" {
		t.Fatalf("title = %v", payload.Record["title"])
	}
	if _, leaked := payload.Record["secret"]; leaked {
		t.Fatalf("projection leaked secret: %+v", payload.Record)
	}
}
