package realtimev1

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/doketfire/doketfire/internal/store"
)

const retentionBatch = 500

// Retention removes old _dk_changes rows in bounded batches. Cleanup never
// blocks collection writes and never deletes rows newer than the window.
type Retention struct {
	db       store.DB
	interval time.Duration
	days     int
	rows     int

	mu      sync.Mutex
	deleted uint64
}

// NewRetention builds the outbox cleaner.
func NewRetention(db store.DB, cfg Config) (*Retention, error) {
	if db == nil {
		return nil, fmt.Errorf("realtime: nil db")
	}
	cfg = cfg.normalized()
	return &Retention{
		db:       db,
		interval: cfg.CleanupInterval,
		days:     cfg.RetentionDays,
		rows:     cfg.RetentionRows,
	}, nil
}

// Run cleans the outbox until ctx is cancelled. It returns ctx.Err().
func (r *Retention) Run(ctx context.Context) error {
	ticker := time.NewTicker(r.interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
			if _, err := r.PurgeOnce(ctx); err != nil && ctx.Err() == nil {
				continue
			}
		}
	}
}

// PurgeOnce deletes rows older than the day window, then trims the oldest rows
// until the configured row limit is met. It returns the number of rows deleted.
func (r *Retention) PurgeOnce(ctx context.Context) (int64, error) {
	cutoff := time.Now().UTC().AddDate(0, 0, -r.days).UnixMilli()
	var total int64
	for {
		res, err := r.db.ExecContext(ctx,
			`DELETE FROM "_dk_changes" WHERE "seq" IN (
			   SELECT "seq" FROM "_dk_changes" WHERE "created_at" < ? ORDER BY "seq" LIMIT ?)`,
			cutoff, retentionBatch)
		if err != nil {
			return total, fmt.Errorf("realtime: purge old changes: %w", err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return total, fmt.Errorf("realtime: purge rows affected: %w", err)
		}
		total += n
		if n < retentionBatch {
			break
		}
	}

	var count int64
	if err := r.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM "_dk_changes"`).Scan(&count); err != nil {
		return total, fmt.Errorf("realtime: count outbox for retention: %w", err)
	}
	for count > int64(r.rows) {
		limit := int64(retentionBatch)
		if excess := count - int64(r.rows); excess < limit {
			limit = excess
		}
		res, err := r.db.ExecContext(ctx,
			`DELETE FROM "_dk_changes" WHERE "seq" IN (
			   SELECT "seq" FROM "_dk_changes" ORDER BY "seq" LIMIT ?)`, limit)
		if err != nil {
			return total, fmt.Errorf("realtime: trim outbox: %w", err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return total, fmt.Errorf("realtime: trim rows affected: %w", err)
		}
		if n == 0 {
			break
		}
		total += n
		count -= n
	}

	r.mu.Lock()
	r.deleted += uint64(total)
	r.mu.Unlock()
	return total, nil
}

// Deleted returns the number of rows removed since startup.
func (r *Retention) Deleted() uint64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.deleted
}
