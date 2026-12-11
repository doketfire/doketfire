package realtime

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

type recordedDelivery struct {
	body   []byte
	header http.Header
}

type recordingServer struct {
	mu        sync.Mutex
	byPath    map[string][]recordedDelivery
	failTimes map[string]int // remaining forced 500s per path
	attempts  map[string]int
}

func newRecordingServer(t *testing.T) (*recordingServer, *httptest.Server) {
	t.Helper()
	rec := &recordingServer{
		byPath:    map[string][]recordedDelivery{},
		failTimes: map[string]int{},
		attempts:  map[string]int{},
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		rec.mu.Lock()
		rec.attempts[r.URL.Path]++
		if rec.failTimes[r.URL.Path] > 0 {
			rec.failTimes[r.URL.Path]--
			rec.mu.Unlock()
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		rec.byPath[r.URL.Path] = append(rec.byPath[r.URL.Path], recordedDelivery{body: body, header: r.Header.Clone()})
		rec.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(srv.Close)
	return rec, srv
}

func (r *recordingServer) deliveries(path string) []recordedDelivery {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]recordedDelivery(nil), r.byPath[path]...)
}

func (r *recordingServer) attemptCount(path string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.attempts[path]
}

func fastWebhookOptions() WebhookOptions {
	return WebhookOptions{Timeout: 2 * time.Second, Backoff: 5 * time.Millisecond, MaxAttempts: 3}
}

func TestWebhooksDeliverMatchingEvents(t *testing.T) {
	rec, srv := newRecordingServer(t)
	hooks, err := NewWebhooks([]WebhookConfig{
		{Name: "posts-create", URL: srv.URL + "/a", Collections: []string{"posts"}, Actions: []string{"create"}},
		{Name: "all", URL: srv.URL + "/b"},
	}, fastWebhookOptions())
	if err != nil {
		t.Fatalf("NewWebhooks: %v", err)
	}

	hooks.Handle([]Event{
		{Seq: 1, Collection: "posts", ID: "p1", Action: "create", Record: map[string]any{"id": "p1", "title": "one"}},
		{Seq: 2, Collection: "posts", ID: "p1", Action: "update", Record: map[string]any{"id": "p1", "title": "two"}},
		{Seq: 3, Collection: "comments", ID: "c1", Action: "create", Record: map[string]any{"id": "c1"}},
	})
	hooks.Wait()

	if got := len(rec.deliveries("/a")); got != 1 {
		t.Fatalf("target /a deliveries = %d, want 1 (posts+create only)", got)
	}
	if got := len(rec.deliveries("/b")); got != 3 {
		t.Fatalf("target /b deliveries = %d, want 3 (all events)", got)
	}
	first := rec.deliveries("/a")[0]
	if first.header.Get("X-Doketfire-Event") != "create" || first.header.Get("X-Doketfire-Collection") != "posts" || first.header.Get("X-Doketfire-Seq") != "1" {
		t.Fatalf("headers = %v", first.header)
	}
	var ev Event
	if err := json.Unmarshal(first.body, &ev); err != nil {
		t.Fatalf("decode payload: %v", err)
	}
	if ev.Seq != 1 || ev.Action != "create" || ev.Record["title"] != "one" {
		t.Fatalf("payload = %+v", ev)
	}
	if stats := hooks.Stats(); stats.Delivered != 4 || stats.Failed != 0 {
		t.Fatalf("stats = %+v, want 4 delivered", stats)
	}
}

func TestWebhookSignature(t *testing.T) {
	rec, srv := newRecordingServer(t)
	hooks, err := NewWebhooks([]WebhookConfig{
		{Name: "signed", URL: srv.URL + "/s", Secret: "s3cr3t"},
	}, fastWebhookOptions())
	if err != nil {
		t.Fatalf("NewWebhooks: %v", err)
	}
	hooks.Handle([]Event{{Seq: 7, Collection: "posts", ID: "p1", Action: "create", Record: map[string]any{"id": "p1"}}})
	hooks.Wait()

	deliveries := rec.deliveries("/s")
	if len(deliveries) != 1 {
		t.Fatalf("deliveries = %d, want 1", len(deliveries))
	}
	mac := hmac.New(sha256.New, []byte("s3cr3t"))
	mac.Write(deliveries[0].body)
	want := "sha256=" + hex.EncodeToString(mac.Sum(nil))
	if got := deliveries[0].header.Get("X-Doketfire-Signature"); got != want {
		t.Fatalf("signature = %q, want %q", got, want)
	}
}

func TestWebhookRetriesOnServerErrors(t *testing.T) {
	rec, srv := newRecordingServer(t)
	rec.failTimes["/flaky"] = 2
	hooks, err := NewWebhooks([]WebhookConfig{{Name: "flaky", URL: srv.URL + "/flaky"}}, fastWebhookOptions())
	if err != nil {
		t.Fatalf("NewWebhooks: %v", err)
	}
	hooks.Handle([]Event{{Seq: 1, Collection: "posts", ID: "p1", Action: "create", Record: map[string]any{"id": "p1"}}})
	hooks.Wait()

	if got := rec.attemptCount("/flaky"); got != 3 {
		t.Fatalf("attempts = %d, want 3 (two 500s then success)", got)
	}
	if stats := hooks.Stats(); stats.Delivered != 1 || stats.Failed != 0 {
		t.Fatalf("stats = %+v, want 1 delivered", stats)
	}
}

func TestWebhookDoesNotRetryClientErrors(t *testing.T) {
	var attempts int
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		attempts++
		mu.Unlock()
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer srv.Close()

	hooks, err := NewWebhooks([]WebhookConfig{{Name: "bad", URL: srv.URL}}, fastWebhookOptions())
	if err != nil {
		t.Fatalf("NewWebhooks: %v", err)
	}
	hooks.Handle([]Event{{Seq: 1, Collection: "posts", ID: "p1", Action: "create", Record: map[string]any{"id": "p1"}}})
	hooks.Wait()

	mu.Lock()
	defer mu.Unlock()
	if attempts != 1 {
		t.Fatalf("attempts = %d, want 1 (400 is not retryable)", attempts)
	}
	if stats := hooks.Stats(); stats.Failed != 1 || stats.Delivered != 0 {
		t.Fatalf("stats = %+v, want 1 failed", stats)
	}
}

func TestNewWebhooksValidation(t *testing.T) {
	cases := []WebhookConfig{
		{URL: ""},
		{URL: "ftp://example.com/hook"},
		{URL: "http://example.com/hook", Actions: []string{"upsert"}},
		{URL: "http://example.com/hook", Collections: []string{"bad-name"}},
		{URL: "://missing-scheme"},
	}
	for _, cfg := range cases {
		if _, err := NewWebhooks([]WebhookConfig{cfg}, WebhookOptions{}); err == nil {
			t.Errorf("NewWebhooks(%+v) succeeded, want error", cfg)
		}
	}
}

func TestPublisherOnPublishHook(t *testing.T) {
	outbox := &fakeOutbox{batches: [][]Event{{
		{Seq: 1, Collection: "posts", ID: "p1", Action: "create", Record: map[string]any{"id": "p1"}},
		{Seq: 2, Collection: "posts", ID: "p1", Action: "update", Record: map[string]any{"id": "p1"}},
	}}}
	hub := NewHub(16, 8)
	p, err := NewPublisher(outbox, hub, PublisherOptions{})
	if err != nil {
		t.Fatalf("NewPublisher: %v", err)
	}

	var batches [][]Event
	p.SetOnPublish(func(events []Event) {
		batches = append(batches, append([]Event(nil), events...))
	})

	if n, err := p.PollOnce(context.Background()); err != nil || n != 2 {
		t.Fatalf("PollOnce = %d, %v", n, err)
	}
	if len(batches) != 1 || len(batches[0]) != 2 || batches[0][0].Seq != 1 || batches[0][1].Seq != 2 {
		t.Fatalf("hook batches = %+v, want one batch with seqs 1,2", batches)
	}

	// Empty polls do not invoke the hook.
	if n, err := p.PollOnce(context.Background()); err != nil || n != 0 {
		t.Fatalf("second PollOnce = %d, %v", n, err)
	}
	if len(batches) != 1 {
		t.Fatalf("hook invoked %d times, want 1", len(batches))
	}
}
