package realtime

import (
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/doketfire/doketfire/internal/authn"
)

func filterTopic(collection, filter string) string {
	return collection + "?" + url.Values{"filter": {filter}}.Encode()
}

func drainEvents(t *testing.T, client *Client, want int) []Event {
	t.Helper()
	out := make([]Event, 0, want)
	for len(out) < want {
		select {
		case ev, ok := <-client.Events():
			if !ok {
				t.Fatalf("channel closed after %d events, want %d", len(out), want)
			}
			out = append(out, ev)
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out after %d events, want %d", len(out), want)
		}
	}
	return out
}

func assertNoEvent(t *testing.T, client *Client) {
	t.Helper()
	select {
	case ev, ok := <-client.Events():
		t.Fatalf("unexpected event delivered: %+v (open=%v)", ev, ok)
	case <-time.After(50 * time.Millisecond):
	}
}

func TestHubSubscriptionFilter(t *testing.T) {
	hub := NewHub(8, 8)
	client, err := hub.Connect(0)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer hub.Unregister(client.ID)
	if err := hub.Subscribe(client.ID, authPrincipal(),
		[]string{filterTopic("posts", "published = true")}); err != nil {
		t.Fatalf("Subscribe: %v", err)
	}

	hub.Publish([]Event{
		{Seq: 1, Collection: "posts", ID: "a", Action: "create", Record: map[string]any{"id": "a", "published": false}},
		{Seq: 2, Collection: "posts", ID: "b", Action: "create", Record: map[string]any{"id": "b", "published": true}},
		{Seq: 3, Collection: "posts", ID: "c", Action: "create", Record: map[string]any{"id": "c"}},
	})

	events := drainEvents(t, client, 1)
	if events[0].Seq != 2 {
		t.Fatalf("delivered seq = %d, want 2 (only the matching event)", events[0].Seq)
	}
	assertNoEvent(t, client)
}

func TestHubSubscriptionFilterEvaluatesProjectedRecord(t *testing.T) {
	// The projector strips "secret" field-level rules; a filter on secret
	// must therefore never match (no existence oracle over hidden fields),
	// while a filter on visible fields still delivers.
	hub := NewHub(8, 8)
	hub.SetAccess(nil, func(_ authn.Principal, _ string, record map[string]any) (map[string]any, error) {
		out := make(map[string]any, len(record))
		for k, v := range record {
			if k != "secret" {
				out[k] = v
			}
		}
		return out, nil
	})
	client, err := hub.Connect(0)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer hub.Unregister(client.ID)
	if err := hub.Subscribe(client.ID, authPrincipal(), []string{
		filterTopic("posts", `secret = "s3cr3t"`),
		filterTopic("posts", `title = "visible"`),
	}); err != nil {
		t.Fatalf("Subscribe: %v", err)
	}

	hub.Publish([]Event{{
		Seq: 1, Collection: "posts", ID: "a", Action: "create",
		Record: map[string]any{"id": "a", "title": "visible", "secret": "s3cr3t"},
	}})

	events := drainEvents(t, client, 1)
	if _, leaked := events[0].Record["secret"]; leaked {
		t.Fatalf("secret leaked in delivered event: %+v", events[0].Record)
	}
	assertNoEvent(t, client)
}

func TestHubTwoFiltersOnSameCollection(t *testing.T) {
	hub := NewHub(8, 8)
	client, err := hub.Connect(0)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer hub.Unregister(client.ID)
	if err := hub.Subscribe(client.ID, authPrincipal(), []string{
		filterTopic("posts", "published = true"),
		filterTopic("posts", "published = false"),
	}); err != nil {
		t.Fatalf("Subscribe: %v", err)
	}

	hub.Publish([]Event{
		{Seq: 1, Collection: "posts", ID: "a", Action: "create", Record: map[string]any{"id": "a", "published": true}},
		{Seq: 2, Collection: "posts", ID: "b", Action: "create", Record: map[string]any{"id": "b", "published": false}},
	})

	events := drainEvents(t, client, 2)
	if events[0].Seq != 1 || events[1].Seq != 2 {
		t.Fatalf("seqs = %d,%d, want 1,2 delivered once each", events[0].Seq, events[1].Seq)
	}
	assertNoEvent(t, client)
}

func TestHubSubscriptionFilterOnDeleteUsesOldRecord(t *testing.T) {
	hub := NewHub(8, 8)
	client, err := hub.Connect(0)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer hub.Unregister(client.ID)
	if err := hub.Subscribe(client.ID, authPrincipal(),
		[]string{filterTopic("posts", `status = "live"`)}); err != nil {
		t.Fatalf("Subscribe: %v", err)
	}

	hub.Publish([]Event{
		{Seq: 1, Collection: "posts", ID: "a", Action: "delete", Old: map[string]any{"id": "a", "status": "draft"}},
		{Seq: 2, Collection: "posts", ID: "b", Action: "delete", Old: map[string]any{"id": "b", "status": "live"}},
	})

	events := drainEvents(t, client, 1)
	if events[0].Seq != 2 || events[0].Action != "delete" {
		t.Fatalf("delivered = %+v, want delete seq 2", events[0])
	}
	assertNoEvent(t, client)
}

func TestHubSubscriptionFilterValidation(t *testing.T) {
	hub := NewHub(8, 8)
	client, err := hub.Connect(0)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer hub.Unregister(client.ID)

	invalid := []string{
		filterTopic("posts", "title ="),             // syntax error
		"posts?foo=bar",                             // unsupported option
		"posts?filter=" + strings.Repeat("a", 2000), // too long
		"posts?filter=%zz",                          // bad escaping
	}
	for _, topic := range invalid {
		if err := hub.Subscribe(client.ID, authPrincipal(), []string{topic}); err == nil {
			t.Errorf("Subscribe(%q) succeeded, want error", topic)
		}
	}

	// Plain topics and empty filters keep working (backwards compatibility).
	for _, topic := range []string{
		"posts",
		"posts?filter=",
		filterTopic("posts", "published = true"),
	} {
		if err := hub.Subscribe(client.ID, authPrincipal(), []string{topic}); err != nil {
			t.Errorf("Subscribe(%q): %v, want nil", topic, err)
		}
	}
}
