package realtimev1

import (
	"testing"

	"github.com/oklog/ulid/v2"
)

func TestRuntimeStatsTracksPublishedEventsAndLag(t *testing.T) {
	ctx, store := openOutboxStore(t)
	cfg := DefaultConfig()
	cfg.PollInterval = 0
	rt, err := NewRuntime(ctx, store.db, store.schema, cfg)
	if err != nil {
		t.Fatalf("NewRuntime: %v", err)
	}

	id := ulid.Make().String()
	_, err = store.db.ExecContext(ctx,
		`INSERT INTO "posts" ("id","created_at","updated_at","version","title")
		 VALUES (?, ?, ?, 1, 'first')`, id, 1, 1)
	if err != nil {
		t.Fatalf("insert first: %v", err)
	}
	if _, err := rt.Publisher.PollOnce(ctx); err != nil {
		t.Fatalf("PollOnce: %v", err)
	}
	stats, err := rt.Stats(ctx)
	if err != nil {
		t.Fatalf("Stats: %v", err)
	}
	if stats.Published != 1 || stats.Stats.Events != 1 || stats.Lag != 0 {
		t.Fatalf("stats after poll = %+v", stats)
	}

	_, err = store.db.ExecContext(ctx,
		`INSERT INTO "posts" ("id","created_at","updated_at","version","title")
		 VALUES (?, ?, ?, 1, 'second')`, ulid.Make().String(), 2, 2)
	if err != nil {
		t.Fatalf("insert second: %v", err)
	}
	stats, err = rt.Stats(ctx)
	if err != nil {
		t.Fatalf("Stats after second insert: %v", err)
	}
	if stats.Lag != 1 || stats.Published != 1 {
		t.Fatalf("stats with pending row = %+v", stats)
	}
}
