package realtime

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"time"
)

// DefaultPollInterval is the delay between outbox reads.
const DefaultPollInterval = 200 * time.Millisecond

// PublisherOptions configures the outbox poller.
type PublisherOptions struct {
	Interval  time.Duration
	BatchSize int
	StartSeq  int64
	Logger    *slog.Logger
}

// Publisher polls _dk_changes and fans new rows out to the hub. Delivery is
// at-least-once: the cursor advances only after a successful batch publish,
// and clients deduplicate by seq.
type Publisher struct {
	outbox   Outbox
	hub      *Hub
	log      *slog.Logger
	interval time.Duration
	batch    int

	mu        sync.Mutex
	seq       int64
	published uint64
	onPublish func([]Event)
}

// NewPublisher builds a poller. startSeq is the last sequence already handled
// by this process; pass 0 to replay all retained rows.
func NewPublisher(outbox Outbox, hub *Hub, opts PublisherOptions) (*Publisher, error) {
	if outbox == nil {
		return nil, fmt.Errorf("realtime: nil outbox")
	}
	if hub == nil {
		return nil, fmt.Errorf("realtime: nil hub")
	}
	if opts.Interval <= 0 {
		opts.Interval = DefaultPollInterval
	}
	if opts.BatchSize <= 0 {
		opts.BatchSize = DefaultBatchLimit
	}
	if opts.BatchSize > 1000 {
		opts.BatchSize = 1000
	}
	log := opts.Logger
	if log == nil {
		log = slog.Default()
	}
	return &Publisher{
		outbox:   outbox,
		hub:      hub,
		log:      log,
		interval: opts.Interval,
		batch:    opts.BatchSize,
		seq:      opts.StartSeq,
	}, nil
}

// SetOnPublish installs an optional callback invoked with each published
// batch after hub fan-out (used by the webhook dispatcher). The callback
// must be fast and non-blocking: it only enqueues work. Because publication
// is at-least-once across restarts, callbacks must tolerate duplicates and
// deduplicate by Event.Seq when that matters.
func (p *Publisher) SetOnPublish(fn func([]Event)) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.onPublish = fn
}

// Run polls until ctx is cancelled. It returns ctx.Err().
func (p *Publisher) Run(ctx context.Context) error {
	ticker := time.NewTicker(p.interval)
	defer ticker.Stop()

	for {
		if _, err := p.PollOnce(ctx); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			p.log.Error("outbox poll failed", "err", err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

// PollOnce reads and publishes one batch. It returns the number of events read.
func (p *Publisher) PollOnce(ctx context.Context) (int, error) {
	p.mu.Lock()
	seq := p.seq
	p.mu.Unlock()

	events, err := p.outbox.ChangesAfter(ctx, seq, p.batch)
	if err != nil {
		return 0, err
	}
	if len(events) == 0 {
		return 0, nil
	}
	p.hub.Publish(events)

	p.mu.Lock()
	for _, ev := range events {
		if ev.Seq > p.seq {
			p.seq = ev.Seq
		}
	}
	p.published += uint64(len(events))
	onPublish := p.onPublish
	p.mu.Unlock()

	if onPublish != nil {
		onPublish(events)
	}
	return len(events), nil
}

// Sequence returns the last outbox sequence the poller has consumed.
func (p *Publisher) Sequence() int64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.seq
}

// Published returns the number of events read from the outbox.
func (p *Publisher) Published() uint64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.published
}

// Lag returns how many retained outbox events have not been consumed yet.
// Outbox implementations that cannot report their latest sequence return zero.
func (p *Publisher) Lag(ctx context.Context) (int64, error) {
	latest, ok := p.outbox.(interface {
		LatestSeq(context.Context) (int64, error)
	})
	if !ok {
		return 0, nil
	}
	seq, err := latest.LatestSeq(ctx)
	if err != nil {
		return 0, err
	}
	p.mu.Lock()
	consumed := p.seq
	p.mu.Unlock()
	if seq <= consumed {
		return 0, nil
	}
	return seq - consumed, nil
}
