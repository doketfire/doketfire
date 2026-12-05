package realtime

import (
	"context"
	"fmt"
	"sync"

	"github.com/doketfire/doketfire/internal/schema"
	"github.com/doketfire/doketfire/internal/store"
)

// DefaultBatchLimit bounds one outbox read.
const DefaultBatchLimit = 500

// Outbox is the source consumed by Publisher. Implementations must return
// rows ordered by seq ascending.
type Outbox interface {
	ChangesAfter(ctx context.Context, seq int64, limit int) ([]Event, error)
}

// Store reads the _dk_changes table created by migrate.SystemMigrations and
// decodes payloads using the current schema IR.
type Store struct {
	db     store.DB
	mu     sync.RWMutex
	schema *schema.Schema
}

// NewStore builds an outbox reader. The schema must be the same one used to
// create the collection triggers.
func NewStore(db store.DB, sch *schema.Schema) (*Store, error) {
	if db == nil {
		return nil, fmt.Errorf("realtime: nil db")
	}
	if sch == nil {
		return nil, fmt.Errorf("realtime: nil schema")
	}
	return &Store{db: db, schema: sch}, nil
}

// SetSchema switches payload decoding to a new immutable schema snapshot.
func (s *Store) SetSchema(sch *schema.Schema) {
	s.mu.Lock()
	s.schema = sch
	s.mu.Unlock()
}

// ChangesAfter returns up to limit committed changes with seq greater than the
// cursor. The cursor is advanced by the caller only after successful delivery.
func (s *Store) ChangesAfter(ctx context.Context, seq int64, limit int) ([]Event, error) {
	if limit <= 0 {
		limit = DefaultBatchLimit
	}
	if limit > 1000 {
		limit = 1000
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT "seq", "collection", "record_id", "action", "payload", "created_at"
		   FROM "_dk_changes" WHERE "seq" > ? ORDER BY "seq" LIMIT ?`, seq, limit)
	if err != nil {
		return nil, fmt.Errorf("realtime: query outbox: %w", err)
	}
	defer rows.Close()

	s.mu.RLock()
	defer s.mu.RUnlock()
	events := make([]Event, 0, limit)
	for rows.Next() {
		var ev Event
		var payload string
		if err := rows.Scan(&ev.Seq, &ev.Collection, &ev.ID, &ev.Action, &payload, &ev.CreatedAt); err != nil {
			return nil, fmt.Errorf("realtime: scan outbox: %w", err)
		}
		t, ok := s.schema.Table(ev.Collection)
		if !ok {
			return nil, fmt.Errorf("realtime: unknown collection %q in outbox", ev.Collection)
		}
		record, err := decodePayload(t, payload)
		if err != nil {
			return nil, fmt.Errorf("realtime: event %d: %w", ev.Seq, err)
		}
		switch ev.Action {
		case "create", "update":
			ev.Record = record
		case "delete":
			ev.Old = record
		default:
			return nil, fmt.Errorf("realtime: event %d: unexpected action %q", ev.Seq, ev.Action)
		}
		events = append(events, ev)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("realtime: read outbox: %w", err)
	}
	return events, nil
}

// LatestSeq returns the greatest retained outbox sequence, or zero when the
// outbox is empty.
func (s *Store) LatestSeq(ctx context.Context) (int64, error) {
	var seq int64
	if err := s.db.QueryRowContext(ctx,
		`SELECT COALESCE(MAX("seq"), 0) FROM "_dk_changes"`).Scan(&seq); err != nil {
		return 0, fmt.Errorf("realtime: latest outbox sequence: %w", err)
	}
	return seq, nil
}

// EarliestSeq returns the smallest retained outbox sequence, or zero when the
// outbox is empty. Replay uses it to detect gaps caused by retention.
func (s *Store) EarliestSeq(ctx context.Context) (int64, error) {
	var seq int64
	if err := s.db.QueryRowContext(ctx,
		`SELECT COALESCE(MIN("seq"), 0) FROM "_dk_changes"`).Scan(&seq); err != nil {
		return 0, fmt.Errorf("realtime: earliest outbox sequence: %w", err)
	}
	return seq, nil
}
