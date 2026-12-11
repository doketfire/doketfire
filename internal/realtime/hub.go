package realtime

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/oklog/ulid/v2"

	"github.com/doketfire/doketfire/internal/authn"
	"github.com/doketfire/doketfire/internal/query"
	"github.com/doketfire/doketfire/internal/schema"
)

var (
	// ErrClientNotFound indicates an unknown or disconnected SSE client.
	ErrClientNotFound = errors.New("realtime: client not found")
	// ErrInvalidSubscription indicates a malformed subscription.
	ErrInvalidSubscription = errors.New("realtime: invalid subscription")
	// ErrHubClosed indicates a hub that has been shut down.
	ErrHubClosed = errors.New("realtime: hub is closed")
)

// Authorizer decides whether a principal may receive a change. Collection
// subscriptions use ActionList; document subscriptions use ActionRead.
type Authorizer func(principal authn.Principal, operation schema.Action, collection string, record map[string]any) (bool, error)

// Projector removes fields the principal may not read before delivery.
type Projector func(principal authn.Principal, collection string, record map[string]any) (map[string]any, error)

// Client is an SSE connection. Events is closed on disconnect.
type Client struct {
	ID        string
	ch        chan Event
	hub       *Hub
	subs      map[string]subscription
	principal authn.Principal
	last      int64
	pending   []Event
}

// Events returns the delivery channel.
func (c *Client) Events() <-chan Event { return c.ch }

type subscription struct {
	collection string
	id         string
	isDoc      bool
	// filter is the optional client-side query filter from
	// "collection?filter=<expr>". It is evaluated against the projected
	// record at delivery time, so hidden fields cannot act as an oracle.
	filter query.Expr
}

// Hub fans out outbox events to SSE clients. Delivery is non-blocking: a slow
// client is disconnected instead of stalling the publisher or other clients.
type Hub struct {
	mu         sync.Mutex
	clients    map[string]*Client
	ring       []Event
	ringLimit  int
	clientBuf  int
	seq        int64
	authorizer Authorizer
	projector  Projector
	closed     bool
	discards   uint64
	events     uint64
	started    time.Time
}

// NewHub creates a hub with bounded replay and client queues.
func NewHub(ringLimit, clientBuf int) *Hub {
	if ringLimit <= 0 {
		ringLimit = 256
	}
	if clientBuf <= 0 {
		clientBuf = 256
	}
	return &Hub{
		clients:   make(map[string]*Client),
		ringLimit: ringLimit,
		clientBuf: clientBuf,
		started:   time.Now(),
	}
}

// SetAccess installs the per-event authorization and projection callbacks.
// Production wiring must supply both; nil authorizers allow every event.
func (h *Hub) SetAccess(authorizer Authorizer, projector Projector) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.authorizer = authorizer
	h.projector = projector
}

// Connect registers a client that will resume after lastSeq.
func (h *Hub) Connect(lastSeq int64) (*Client, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return nil, ErrHubClosed
	}
	if lastSeq < 0 {
		lastSeq = 0
	}
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return nil, fmt.Errorf("realtime: generate client id: %w", err)
	}
	c := &Client{
		ID:   hex.EncodeToString(b),
		ch:   make(chan Event, h.clientBuf),
		hub:  h,
		subs: map[string]subscription{},
		last: lastSeq,
	}
	h.clients[c.ID] = c
	return c, nil
}

// Unregister disconnects a client. It is safe to call more than once.
func (h *Hub) Unregister(id string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.unregisterLocked(id)
}

func (h *Hub) unregisterLocked(id string) {
	c, ok := h.clients[id]
	if !ok {
		return
	}
	delete(h.clients, id)
	close(c.ch)
}

// Subscribe replaces a client's subscriptions and replays ring events newer
// than its last delivered sequence.
func (h *Hub) Subscribe(clientID string, principal authn.Principal, subscriptions []string) error {
	subs, err := parseSubscriptions(subscriptions)
	if err != nil {
		return err
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	c, ok := h.clients[clientID]
	if !ok {
		return ErrClientNotFound
	}
	c.subs = subs
	c.principal = principal
	for _, ev := range c.pending {
		if ev.Seq > c.last && !h.deliverLocked(c, ev) {
			return nil
		}
	}
	c.pending = nil
	for _, ev := range h.ring {
		if ev.Seq <= c.last {
			continue
		}
		if !h.deliverLocked(c, ev) {
			return nil
		}
	}
	return nil
}

// Replay queues already-retained events for one client. SSE clients subscribe
// after opening the stream, so events are buffered until authorization context
// is installed. Duplicates are dropped by seq when the queue is drained.
func (h *Hub) Replay(clientID string, events []Event) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	c, ok := h.clients[clientID]
	if !ok {
		return ErrClientNotFound
	}
	for _, ev := range events {
		if ev.Seq > c.last {
			c.pending = append(c.pending, ev)
		}
	}
	if len(c.subs) > 0 {
		for _, ev := range c.pending {
			if !h.deliverLocked(c, ev) {
				return nil
			}
		}
		c.pending = nil
	}
	return nil
}

// Sequence returns the greatest sequence observed by the hub.
func (h *Hub) Sequence() int64 {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.seq
}

// Publish fans out committed events. The outbox sequence is preserved: the hub
// never renumbers events, so SSE ids remain replayable.
func (h *Hub) Publish(events []Event) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return 0
	}
	delivered := 0
	h.events += uint64(len(events))
	for _, ev := range events {
		if ev.Seq > h.seq {
			h.seq = ev.Seq
		}
		h.ring = append(h.ring, ev)
		if len(h.ring) > h.ringLimit {
			h.ring = h.ring[len(h.ring)-h.ringLimit:]
		}
		for _, c := range h.clients {
			if h.deliverLocked(c, ev) {
				delivered++
			}
		}
	}
	return delivered
}

func (h *Hub) deliverLocked(c *Client, ev Event) bool {
	// At-least-once publication can re-send an event after a restart.
	if ev.Seq <= c.last {
		return true
	}
	out, ok := h.prepareLocked(c, ev)
	if !ok {
		return true // denied and unmatched events are not delivery failures
	}
	select {
	case c.ch <- *out:
		c.last = ev.Seq
		return true
	default:
		h.discards++
		h.unregisterLocked(c.ID)
		return false
	}
}

// prepareLocked authorizes and projects one event for one client.
func (h *Hub) prepareLocked(c *Client, ev Event) (*Event, bool) {
	if len(c.subs) == 0 {
		return nil, false
	}
	doc := ev.Record
	if ev.Action == "delete" {
		doc = ev.Old
	}
	if doc == nil {
		return nil, false
	}
	eventID := ev.ID
	if eventID == "" {
		if id, ok := doc["id"].(string); ok {
			eventID = id
		}
	}
	for _, sub := range c.subs {
		if sub.collection != ev.Collection {
			continue
		}
		if sub.isDoc && sub.id != eventID {
			continue
		}
		op := schema.ActionList
		if sub.isDoc {
			op = schema.ActionRead
		}
		if h.authorizer != nil {
			allowed, err := h.authorizer(c.principal, op, ev.Collection, doc)
			if err != nil || !allowed {
				continue
			}
		}
		safe := doc
		if h.projector != nil {
			projected, err := h.projector(c.principal, ev.Collection, doc)
			if err != nil {
				continue
			}
			safe = projected
		} else {
			safe = cloneMap(safe)
		}
		if sub.filter != nil && !query.EvalFilter(sub.filter, safe) {
			continue
		}
		out := ev
		out.Record = nil
		out.Old = nil
		if ev.Action == "delete" {
			out.Old = safe
		} else {
			out.Record = safe
		}
		return &out, true
	}
	return nil, false
}

func cloneMap(in map[string]any) map[string]any {
	out := make(map[string]any, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

// Close disconnects every client and stops publication.
func (h *Hub) Close() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.closed = true
	for id := range h.clients {
		h.unregisterLocked(id)
	}
}

// ClientCount returns the number of connected clients.
func (h *Hub) ClientCount() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.clients)
}

// Stats is a snapshot of hub counters used by tests and metrics.
// EventsPerSecond is the average publication rate since startup.
type Stats struct {
	Clients         int
	Sequence        int64
	Events          uint64
	EventsPerSecond float64
	Discards        uint64
}

// Stats returns the current hub counters.
func (h *Hub) Stats() Stats {
	h.mu.Lock()
	defer h.mu.Unlock()
	elapsed := time.Since(h.started).Seconds()
	if elapsed < 0.001 {
		elapsed = 0.001
	}
	return Stats{
		Clients:         len(h.clients),
		Sequence:        h.seq,
		Events:          h.events,
		EventsPerSecond: float64(h.events) / elapsed,
		Discards:        h.discards,
	}
}

// maxSubscriptionFilterBytes bounds a single ?filter= expression. It keeps
// subscribe payloads small and evaluation cheap per event.
const maxSubscriptionFilterBytes = 1024

func parseSubscriptions(subs []string) (map[string]subscription, error) {
	const maxSubscriptions = 100
	if len(subs) > maxSubscriptions {
		return nil, fmt.Errorf("%w: too many subscriptions", ErrInvalidSubscription)
	}
	out := make(map[string]subscription, len(subs))
	for _, raw := range subs {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		// Topic grammar: collection[/<id>][?filter=<expr>]. Everything before
		// the first "?" is the topic; the query part may only carry filter.
		topic, rawQuery, hasQuery := strings.Cut(raw, "?")
		collection, id, hasID := strings.Cut(topic, "/")
		if !schema.ValidIdent(collection) {
			return nil, fmt.Errorf("%w: invalid collection %q", ErrInvalidSubscription, collection)
		}
		sub := subscription{collection: collection}
		if hasID {
			parsed, err := ulid.Parse(id)
			if err != nil || parsed.String() != id {
				return nil, fmt.Errorf("%w: invalid document id %q", ErrInvalidSubscription, id)
			}
			sub.id = id
			sub.isDoc = true
		}
		key := topic
		if hasQuery {
			values, err := url.ParseQuery(rawQuery)
			if err != nil {
				return nil, fmt.Errorf("%w: invalid subscription query", ErrInvalidSubscription)
			}
			for name := range values {
				if name != "filter" {
					return nil, fmt.Errorf("%w: unsupported subscription option %q", ErrInvalidSubscription, name)
				}
			}
			filterText := values.Get("filter")
			if len(filterText) > maxSubscriptionFilterBytes {
				return nil, fmt.Errorf("%w: subscription filter is too long", ErrInvalidSubscription)
			}
			if strings.TrimSpace(filterText) != "" {
				filter, err := query.ParseFilter(filterText)
				if err != nil {
					return nil, fmt.Errorf("%w: invalid subscription filter: %w", ErrInvalidSubscription, err)
				}
				sub.filter = filter
				key = topic + "?filter=" + filterText
			}
		}
		out[key] = sub
	}
	return out, nil
}
