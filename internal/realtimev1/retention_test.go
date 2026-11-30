package realtimev1

import (
	"fmt"
	"testing"
	"time"
)

func TestRetentionPurgesByAgeAndTrimsByRows(t *testing.T) {
	ctx, store := openOutboxStore(t)
	db := store.db

	old := time.Now().UTC().AddDate(0, 0, -30).UnixMilli()
	for i := 0; i < 3; i++ {
		if _, err := db.ExecContext(ctx,
			`INSERT INTO "_dk_changes" ("collection","record_id","action","payload","created_at")
			 VALUES ('posts', ?, 'create', '{}', ?)`, fmt.Sprintf("old-%d", i), old); err != nil {
			t.Fatalf("insert old change: %v", err)
		}
	}
	now := time.Now().UTC().UnixMilli()
	for i := 0; i < 5; i++ {
		if _, err := db.ExecContext(ctx,
			`INSERT INTO "_dk_changes" ("collection","record_id","action","payload","created_at")
			 VALUES ('posts', ?, 'create', '{}', ?)`, fmt.Sprintf("new-%d", i), now); err != nil {
			t.Fatalf("insert new change: %v", err)
		}
	}

	cfg := DefaultConfig()
	cfg.RetentionDays = 7
	cfg.RetentionRows = 2
	r, err := NewRetention(db, cfg)
	if err != nil {
		t.Fatalf("NewRetention: %v", err)
	}
	deleted, err := r.PurgeOnce(ctx)
	if err != nil {
		t.Fatalf("PurgeOnce: %v", err)
	}
	if deleted != 6 {
		t.Fatalf("deleted = %d, want 6 (3 old + 3 trimmed)", deleted)
	}
	if r.Deleted() != 6 {
		t.Fatalf("Deleted() = %d, want 6", r.Deleted())
	}

	var count int64
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM "_dk_changes"`).Scan(&count); err != nil {
		t.Fatalf("count: %v", err)
	}
	if count != 2 {
		t.Fatalf("retained rows = %d, want 2", count)
	}
	earliest, err := store.EarliestSeq(ctx)
	if err != nil || earliest != 7 {
		t.Fatalf("earliest seq = %d, %v; want 7", earliest, err)
	}
	latest, err := store.LatestSeq(ctx)
	if err != nil || latest != 8 {
		t.Fatalf("latest seq = %d, %v; want 8", latest, err)
	}
}
