package realtime

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/doketfire/doketfire/internal/schema"
)

// Webhooks deliver committed outbox events to operator-configured HTTP
// endpoints — the "database webhooks" of Supabase / event triggers of
// Firebase Cloud Functions / hooks of PocketBase, without a script runtime.
// Targets come only from runtime configuration (operator-trusted), never
// from request input, so no new SSRF surface is exposed to API clients.
//
// Delivery semantics: at-most-once per configured retry budget. Each event
// is attempted up to MaxAttempts times (network errors, 429 and 5xx are
// retryable; other 4xx are not) with exponential backoff, then dropped and
// logged. The outbox poller may re-send a batch after a restart, so
// receivers must deduplicate by the event "seq". Payloads carry the full
// committed record (server-to-server trust), exactly like the SSE "change"
// frame body.
//
// When Secret is set, deliveries carry X-Doketfire-Signature:
// sha256=<hex HMAC-SHA256 of the raw body>. Receivers should verify it
// before trusting the payload.

// WebhookConfig is one outbound webhook target.
type WebhookConfig struct {
	Name        string
	URL         string
	Collections []string // empty means all collections
	Actions     []string // create|update|delete; empty means all
	Secret      string
}

// WebhookOptions tunes delivery. Zero fields take defaults.
type WebhookOptions struct {
	HTTPClient    *http.Client
	Logger        *slog.Logger
	Timeout       time.Duration // per attempt; default 5s
	MaxAttempts   int           // default 3
	Backoff       time.Duration // base backoff, doubled per retry; default 250ms
	MaxConcurrent int           // default 32 in-flight deliveries
}

// WebhookStats is a snapshot of dispatcher counters.
type WebhookStats struct {
	Delivered uint64
	Failed    uint64
	Dropped   uint64
}

type webhookTarget struct {
	name        string
	url         string
	collections map[string]struct{} // nil means all
	actions     map[string]struct{} // nil means all
	secret      string
}

func (t webhookTarget) matches(ev Event) bool {
	if t.collections != nil {
		if _, ok := t.collections[ev.Collection]; !ok {
			return false
		}
	}
	if t.actions != nil {
		if _, ok := t.actions[ev.Action]; !ok {
			return false
		}
	}
	return true
}

// Webhooks is the outbound dispatcher fed by Publisher.SetOnPublish.
type Webhooks struct {
	targets  []webhookTarget
	client   *http.Client
	log      *slog.Logger
	timeout  time.Duration
	attempts int
	backoff  time.Duration
	sem      chan struct{}
	wg       sync.WaitGroup

	delivered atomic.Uint64
	failed    atomic.Uint64
	dropped   atomic.Uint64
}

// NewWebhooks validates targets and builds a dispatcher.
func NewWebhooks(configs []WebhookConfig, opts WebhookOptions) (*Webhooks, error) {
	if opts.Timeout <= 0 {
		opts.Timeout = 5 * time.Second
	}
	if opts.MaxAttempts <= 0 {
		opts.MaxAttempts = 3
	}
	if opts.Backoff <= 0 {
		opts.Backoff = 250 * time.Millisecond
	}
	if opts.MaxConcurrent <= 0 {
		opts.MaxConcurrent = 32
	}
	log := opts.Logger
	if log == nil {
		log = slog.Default()
	}
	client := opts.HTTPClient
	if client == nil {
		client = http.DefaultClient
	}

	ws := &Webhooks{
		client:   client,
		log:      log,
		timeout:  opts.Timeout,
		attempts: opts.MaxAttempts,
		backoff:  opts.Backoff,
		sem:      make(chan struct{}, opts.MaxConcurrent),
	}
	for i, cfg := range configs {
		target := webhookTarget{
			name:   strings.TrimSpace(cfg.Name),
			url:    strings.TrimSpace(cfg.URL),
			secret: cfg.Secret,
		}
		parsed, err := url.Parse(target.url)
		if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
			return nil, fmt.Errorf("realtime: webhooks[%d].url must be an http(s) URL", i)
		}
		if len(cfg.Collections) > 0 {
			target.collections = make(map[string]struct{}, len(cfg.Collections))
			for _, name := range cfg.Collections {
				if !schema.ValidIdent(name) {
					return nil, fmt.Errorf("realtime: webhooks[%d] invalid collection %q", i, name)
				}
				target.collections[name] = struct{}{}
			}
		}
		if len(cfg.Actions) > 0 {
			target.actions = make(map[string]struct{}, len(cfg.Actions))
			for _, action := range cfg.Actions {
				switch action {
				case "create", "update", "delete":
					target.actions[action] = struct{}{}
				default:
					return nil, fmt.Errorf("realtime: webhooks[%d] invalid action %q", i, action)
				}
			}
		}
		ws.targets = append(ws.targets, target)
	}
	return ws, nil
}

// Handle enqueues deliveries for one published batch. It returns quickly:
// deliveries run in bounded background goroutines.
func (ws *Webhooks) Handle(events []Event) {
	for _, ev := range events {
		body, err := json.Marshal(ev)
		if err != nil {
			ws.log.Error("webhook: marshal event failed", "err", err, "seq", ev.Seq)
			continue
		}
		for _, target := range ws.targets {
			if !target.matches(ev) {
				continue
			}
			ws.enqueue(target, ev, body)
		}
	}
}

func (ws *Webhooks) enqueue(target webhookTarget, ev Event, body []byte) {
	ws.wg.Add(1)
	select {
	case ws.sem <- struct{}{}:
		go ws.deliver(target, ev, body)
	case <-time.After(2 * time.Second):
		ws.wg.Done()
		ws.dropped.Add(1)
		ws.log.Warn("webhook: dispatcher saturated, dropping delivery",
			"target", target.name, "seq", ev.Seq, "collection", ev.Collection)
	}
}

func (ws *Webhooks) deliver(target webhookTarget, ev Event, body []byte) {
	defer ws.wg.Done()
	defer func() { <-ws.sem }()

	var lastErr error
	for attempt := 0; attempt < ws.attempts; attempt++ {
		if attempt > 0 {
			time.Sleep(ws.backoff << (attempt - 1))
		}
		retryable, err := ws.post(target, ev, body)
		if err == nil {
			ws.delivered.Add(1)
			return
		}
		lastErr = err
		if !retryable {
			break
		}
	}
	ws.failed.Add(1)
	ws.log.Error("webhook: delivery failed",
		"target", target.name, "seq", ev.Seq,
		"collection", ev.Collection, "action", ev.Action, "err", lastErr)
}

// post performs one attempt. It reports whether a retry is worthwhile.
func (ws *Webhooks) post(target webhookTarget, ev Event, body []byte) (bool, error) {
	ctx, cancel := context.WithTimeout(context.Background(), ws.timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target.url, bytes.NewReader(body))
	if err != nil {
		return false, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "doketfire-webhook")
	req.Header.Set("X-Doketfire-Event", ev.Action)
	req.Header.Set("X-Doketfire-Collection", ev.Collection)
	req.Header.Set("X-Doketfire-Seq", strconv.FormatInt(ev.Seq, 10))
	if target.secret != "" {
		mac := hmac.New(sha256.New, []byte(target.secret))
		mac.Write(body)
		req.Header.Set("X-Doketfire-Signature", "sha256="+hex.EncodeToString(mac.Sum(nil)))
	}

	resp, err := ws.client.Do(req)
	if err != nil {
		return true, err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))

	switch {
	case resp.StatusCode >= 200 && resp.StatusCode < 300:
		return false, nil
	case resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500:
		return true, fmt.Errorf("webhook: receiver answered %s", resp.Status)
	default:
		return false, fmt.Errorf("webhook: receiver answered %s", resp.Status)
	}
}

// Wait blocks until all enqueued deliveries have finished. It is used by
// tests and graceful shutdown paths; delivery goroutines are bounded by
// per-attempt timeouts and the retry budget.
func (ws *Webhooks) Wait() {
	ws.wg.Wait()
}

// Stats returns dispatcher counters.
func (ws *Webhooks) Stats() WebhookStats {
	return WebhookStats{
		Delivered: ws.delivered.Load(),
		Failed:    ws.failed.Load(),
		Dropped:   ws.dropped.Load(),
	}
}
