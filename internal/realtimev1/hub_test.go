package realtimev1

import (
	"testing"
	"time"

	"github.com/oklog/ulid/v2"

	"github.com/doketfire/doketfire/internal/authn"
	"github.com/doketfire/doketfire/internal/schema"
)

func authPrincipal() authn.Principal {
	return authn.Principal{ID: "01JUSER0000000000000000001", Role: "user"}
}

func TestHubDisconnectsSlowClient(t *testing.T) {
	hub := NewHub(8, 1)
	client, err := hub.Connect(0)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	if err := hub.Subscribe(client.ID, authPrincipal(), []string{"posts"}); err != nil {
		t.Fatalf("Subscribe: %v", err)
	}
	events := []Event{
		{Seq: 1, Collection: "posts", ID: "a", Action: "create", Record: map[string]any{"id": "a"}},
		{Seq: 2, Collection: "posts", ID: "b", Action: "create", Record: map[string]any{"id": "b"}},
	}
	if delivered := hub.Publish(events); delivered != 1 {
		t.Fatalf("delivered = %d, want 1", delivered)
	}
	if hub.ClientCount() != 0 {
		t.Fatalf("client count = %d, want 0 after slow disconnect", hub.ClientCount())
	}
	if ev, ok := <-client.Events(); !ok || ev.Seq != 1 {
		t.Fatalf("first event = (%+v, %v), want seq 1 and open", ev, ok)
	}
	if _, ok := <-client.Events(); ok {
		t.Fatal("slow client channel was not closed")
	}
	if stats := hub.Stats(); stats.Discards != 1 {
		t.Fatalf("discards = %d, want 1", stats.Discards)
	}
}

func TestHubAuthorizesAndProjectsEvents(t *testing.T) {
	hub := NewHub(8, 8)
	hub.SetAccess(
		func(p authn.Principal, op schema.Action, _ string, record map[string]any) (bool, error) {
			if op != schema.ActionList {
				return false, nil
			}
			return record["owner_id"] == p.ID, nil
		},
		func(_ authn.Principal, _ string, record map[string]any) (map[string]any, error) {
			out := make(map[string]any, len(record))
			for k, v := range record {
				if k != "secret" {
					out[k] = v
				}
			}
			return out, nil
		},
	)
	client, err := hub.Connect(0)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer hub.Unregister(client.ID)
	if err := hub.Subscribe(client.ID, authPrincipal(), []string{"posts"}); err != nil {
		t.Fatalf("Subscribe: %v", err)
	}

	p := authPrincipal()
	hub.Publish([]Event{
		{Seq: 1, Collection: "posts", ID: "a", Action: "create", Record: map[string]any{
			"id": "a", "owner_id": p.ID, "secret": "hidden",
		}},
		{Seq: 2, Collection: "posts", ID: "b", Action: "create", Record: map[string]any{
			"id": "b", "owner_id": "someone-else",
		}},
	})

	select {
	case ev := <-client.Events():
		if ev.Seq != 1 {
			t.Fatalf("seq = %d, want 1", ev.Seq)
		}
		if _, ok := ev.Record["secret"]; ok {
			t.Fatalf("projection leaked secret: %+v", ev.Record)
		}
		if ev.Record["owner_id"] != p.ID {
			t.Fatalf("owner_id = %v, want %s", ev.Record["owner_id"], p.ID)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for authorized event")
	}
	select {
	case ev := <-client.Events():
		t.Fatalf("unauthorized event was delivered: %+v", ev)
	case <-time.After(20 * time.Millisecond):
	}
}

func TestHubThousandConnectionsAndSlowClient(t *testing.T) {
	const clients = 1000
	hub := NewHub(8, 1)
	for i := 0; i < clients; i++ {
		c, err := hub.Connect(0)
		if err != nil {
			t.Fatalf("Connect %d: %v", i, err)
		}
		if err := hub.Subscribe(c.ID, authPrincipal(), []string{"posts"}); err != nil {
			t.Fatalf("Subscribe %d: %v", i, err)
		}
	}
	if got := hub.ClientCount(); got != clients {
		t.Fatalf("client count = %d, want %d", got, clients)
	}

	ev := Event{Seq: 1, Collection: "posts", ID: "a", Action: "create", Record: map[string]any{"id": "a"}}
	if delivered := hub.Publish([]Event{ev}); delivered != clients {
		t.Fatalf("delivered = %d, want %d", delivered, clients)
	}
	ev.Seq = 2
	if delivered := hub.Publish([]Event{ev}); delivered != 0 {
		t.Fatalf("delivered to full buffers = %d, want 0", delivered)
	}
	if got := hub.ClientCount(); got != 0 {
		t.Fatalf("client count after backpressure = %d, want 0", got)
	}
	stats := hub.Stats()
	if stats.Clients != 0 || stats.Sequence != 2 || stats.Events != 2 ||
		stats.Discards != clients || stats.EventsPerSecond <= 0 {
		t.Fatalf("stats = %+v", stats)
	}
}

func TestHubReplayQueuesUntilSubscribe(t *testing.T) {
	hub := NewHub(8, 8)
	client, err := hub.Connect(1)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer hub.Unregister(client.ID)
	ev := Event{
		Seq: 2, Collection: "posts", ID: "a", Action: "create",
		Record: map[string]any{"id": "a", "title": "replayed"},
	}
	if err := hub.Replay(client.ID, []Event{ev, ev}); err != nil {
		t.Fatalf("Replay: %v", err)
	}
	select {
	case got := <-client.Events():
		t.Fatalf("event delivered before Subscribe: %+v", got)
	default:
	}
	if err := hub.Subscribe(client.ID, authPrincipal(), []string{"posts"}); err != nil {
		t.Fatalf("Subscribe: %v", err)
	}
	select {
	case got := <-client.Events():
		if got.Seq != 2 || got.Record["title"] != "replayed" {
			t.Fatalf("replayed event = %+v", got)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for replayed event")
	}
	select {
	case got := <-client.Events():
		t.Fatalf("duplicate replay delivered: %+v", got)
	case <-time.After(20 * time.Millisecond):
	}
}

func TestParseSubscriptionsValidation(t *testing.T) {
	validID := ulid.Make().String()
	for _, raw := range []string{"posts", "posts/" + validID} {
		subs, err := parseSubscriptions([]string{raw})
		if err != nil || len(subs) != 1 {
			t.Fatalf("parseSubscriptions(%q) = %v, %v", raw, subs, err)
		}
	}
	for _, raw := range []string{"", "123bad", "posts/not-a-ulid", "posts/", "a/b/c"} {
		subs, err := parseSubscriptions([]string{raw})
		if raw == "" {
			if err != nil || len(subs) != 0 {
				t.Fatalf("empty subscription = %v, %v", subs, err)
			}
			continue
		}
		if err == nil {
			t.Fatalf("parseSubscriptions(%q) unexpectedly succeeded: %v", raw, subs)
		}
	}
	subs := make([]string, 101)
	for i := range subs {
		subs[i] = "posts"
	}
	if _, err := parseSubscriptions(subs); err == nil {
		t.Fatal("expected error for more than 100 subscriptions")
	}
}
