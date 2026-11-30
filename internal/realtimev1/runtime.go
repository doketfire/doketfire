package realtimev1

import (
	"context"
	"errors"
	"fmt"

	"github.com/doketfire/doketfire/internal/schema"
	"github.com/doketfire/doketfire/internal/store"
)

// Runtime owns the outbox reader, publisher, hub and retention cleaner. The
// process that starts it is responsible for calling Run and cancelling ctx on
// shutdown (HTTP first, then realtime, then the database).
type Runtime struct {
	Hub       *Hub
	Store     *Store
	Publisher *Publisher
	Retention *Retention
	cfg       Config
}

// NewRuntime builds the realtime pipeline. The publisher starts from the last
// retained sequence so a restart emits new events without re-broadcasting the
// whole outbox; SSE clients can still replay retained rows explicitly.
func NewRuntime(ctx context.Context, db store.DB, sch *schema.Schema, cfg Config) (*Runtime, error) {
	if db == nil {
		return nil, fmt.Errorf("realtime: nil db")
	}
	cfg = cfg.normalized()
	store, err := NewStore(db, sch)
	if err != nil {
		return nil, err
	}
	latest, err := store.LatestSeq(ctx)
	if err != nil {
		return nil, err
	}
	hub := NewHub(cfg.Ring, cfg.Buffer)
	publisher, err := NewPublisher(store, hub, PublisherOptions{
		Interval:  cfg.PollInterval,
		BatchSize: cfg.BatchLimit,
		StartSeq:  latest,
	})
	if err != nil {
		return nil, err
	}
	retention, err := NewRetention(db, cfg)
	if err != nil {
		return nil, err
	}
	return &Runtime{
		Hub:       hub,
		Store:     store,
		Publisher: publisher,
		Retention: retention,
		cfg:       cfg,
	}, nil
}

// Config returns the normalized runtime limits used by the SSE handler.
func (rt *Runtime) Config() Config { return rt.cfg }

// RuntimeStats combines hub counters with outbox lag and poller throughput.
type RuntimeStats struct {
	Stats     Stats
	Lag       int64
	Published uint64
}

// Stats returns a metrics snapshot. Lag is the number of retained outbox rows
// the publisher has not consumed yet.
func (rt *Runtime) Stats(ctx context.Context) (RuntimeStats, error) {
	lag, err := rt.Publisher.Lag(ctx)
	if err != nil {
		return RuntimeStats{}, err
	}
	return RuntimeStats{
		Stats:     rt.Hub.Stats(),
		Lag:       lag,
		Published: rt.Publisher.Published(),
	}, nil
}

// Run starts the publisher and retention cleaner and blocks until ctx is done
// or a worker fails. The first non-cancellation error is returned.
func (rt *Runtime) Run(ctx context.Context) error {
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	errs := make(chan error, 2)
	go func() { errs <- rt.Publisher.Run(runCtx) }()
	go func() { errs <- rt.Retention.Run(runCtx) }()

	var firstErr error
	for i := 0; i < 2; i++ {
		err := <-errs
		if err == nil || errors.Is(err, context.Canceled) {
			continue
		}
		if firstErr == nil {
			firstErr = err
			cancel()
		}
	}
	if firstErr != nil {
		return firstErr
	}
	return ctx.Err()
}
