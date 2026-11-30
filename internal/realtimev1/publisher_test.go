package realtimev1

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/oklog/ulid/v2"
)

type fakeOutbox struct {
	batches [][]Event
	calls   int
	seq     int64
	limit   int
}

func (f *fakeOutbox) ChangesAfter(_ context.Context, seq int64, limit int) ([]Event, error) {
	f.seq = seq
	f.limit = limit
	if len(f.batches) == 0 {
		return nil, nil
	}
	f.calls++
	batch := f.batches[0]
	f.batches = f.batches[1:]
	return batch, nil
}

func TestPublisherDedupesBySeq(t *testing.T) {
	id := ulid.Make().String()
	hub := NewHub(16, 8)
	client, err := hub.Connect(0)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer hub.Unregister(client.ID)
	if err := hub.Subscribe(client.ID, authPrincipal(), []string{"posts/" + id}); err != nil {
		t.Fatalf("Subscribe: %v", err)
	}

	outbox := &fakeOutbox{batches: [][]Event{{
		{Seq: 1, Collection: "posts", ID: id, Action: "create", Record: map[string]any{"id": id, "title": "a"}},
		{Seq: 2, Collection: "posts", ID: id, Action: "update", Record: map[string]any{"id": id, "title": "b"}},
		{Seq: 2, Collection: "posts", ID: id, Action: "update", Record: map[string]any{"id": id, "title": "duplicate"}},
		{Seq: 3, Collection: "posts", ID: id, Action: "delete", Old: map[string]any{"id": id, "title": "b"}},
	}}}
	p, err := NewPublisher(outbox, hub, PublisherOptions{})
	if err != nil {
		t.Fatalf("NewPublisher: %v", err)
	}
	n, err := p.PollOnce(context.Background())
	if err != nil {
		t.Fatalf("PollOnce: %v", err)
	}
	if n != 4 {
		t.Fatalf("read %d events, want 4", n)
	}
	if p.Sequence() != 3 || p.Published() != 4 {
		t.Fatalf("sequence = %d, published = %d; want 3 and 4", p.Sequence(), p.Published())
	}

	var got []Event
	for i := 0; i < 3; i++ {
		select {
		case ev := <-client.Events():
			got = append(got, ev)
		case <-time.After(time.Second):
			t.Fatalf("timed out waiting for event %d", i)
		}
	}
	select {
	case ev := <-client.Events():
		t.Fatalf("unexpected extra event: %+v", ev)
	default:
	}
	if got[0].Seq != 1 || got[1].Seq != 2 || got[2].Seq != 3 {
		t.Fatalf("delivered seqs = %v, want [1 2 3]", []int64{got[0].Seq, got[1].Seq, got[2].Seq})
	}
	if got[2].Action != "delete" || got[2].Old == nil || got[2].Record != nil {
		t.Fatalf("delete event = %+v", got[2])
	}
}

func TestPublisherCursorAdvancesOnlyAfterPublish(t *testing.T) {
	hub := NewHub(4, 4)
	outbox := &fakeOutbox{}
	p, err := NewPublisher(outbox, hub, PublisherOptions{StartSeq: 41, BatchSize: 7})
	if err != nil {
		t.Fatalf("NewPublisher: %v", err)
	}
	if _, err := p.PollOnce(context.Background()); err != nil {
		t.Fatalf("PollOnce: %v", err)
	}
	if outbox.seq != 41 || outbox.limit != 7 {
		t.Fatalf("query used seq=%d limit=%d, want 41 and 7", outbox.seq, outbox.limit)
	}

	outbox.batches = [][]Event{{{Seq: 42, Collection: "posts", ID: ulid.Make().String(), Action: "create"}}}
	if _, err := p.PollOnce(context.Background()); err != nil {
		t.Fatalf("second PollOnce: %v", err)
	}
	if p.Sequence() != 42 {
		t.Fatalf("sequence = %d, want 42", p.Sequence())
	}
	if _, err := p.PollOnce(context.Background()); err != nil {
		t.Fatalf("third PollOnce: %v", err)
	}
	if outbox.seq != 42 {
		t.Fatalf("next cursor = %d, want 42", outbox.seq)
	}
}

func TestPublisherRunStopsOnContextCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	hub := NewHub(4, 4)
	p, err := NewPublisher(&fakeOutbox{}, hub, PublisherOptions{Interval: time.Millisecond})
	if err != nil {
		t.Fatalf("NewPublisher: %v", err)
	}
	done := make(chan error, 1)
	go func() { done <- p.Run(ctx) }()
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Run error = %v, want context.Canceled", err)
		}
	case <-time.After(time.Second):
		t.Fatal("Run did not stop on cancellation")
	}
}
