// Package realtime implements the v1 transactional-outbox SSE pipeline.
// It never parses the SQLite WAL: collection triggers write _dk_changes in the
// same transaction as the document write, and a poller fans those rows out.
package realtime

import (
	"encoding/hex"
	"encoding/json"
	"fmt"

	"github.com/doketfire/doketfire/internal/query"
	"github.com/doketfire/doketfire/internal/schema"
)

// Event is one committed collection change read from _dk_changes. Seq is the
// outbox sequence, so the same value is used for SSE id, replay and dedup.
type Event struct {
	Seq        int64          `json:"seq"`
	Collection string         `json:"collection"`
	ID         string         `json:"id"`
	Action     string         `json:"action"`
	Record     map[string]any `json:"record,omitempty"`
	Old        map[string]any `json:"old,omitempty"`
	CreatedAt  int64          `json:"created_at"`
}

// decodePayload converts the JSON stored by the outbox trigger into the same
// Go types used by the query API. BLOB columns are hex-encoded by the trigger
// because SQLite's json_object cannot represent binary values.
func decodePayload(t *schema.Table, raw string) (map[string]any, error) {
	var payload map[string]any
	if err := json.Unmarshal([]byte(raw), &payload); err != nil {
		return nil, fmt.Errorf("realtime: decode outbox payload: %w", err)
	}
	for _, name := range []string{"id", "created_at", "updated_at", "version"} {
		payload[name] = jsonInt64(payload[name])
	}
	for _, f := range t.Fields {
		v, ok := payload[f.Name]
		if !ok || v == nil {
			continue
		}
		switch f.Type {
		case schema.TypeInteger, schema.TypeTimestamp:
			payload[f.Name] = jsonInt64(v)
		case schema.TypeBoolean:
			// SQLite stores booleans as 0/1 and json_object emits them as
			// JSON numbers, which encoding/json decodes as float64.
			payload[f.Name] = jsonInt64(v)
		case schema.TypeBlob:
			s, ok := v.(string)
			if !ok {
				return nil, fmt.Errorf("realtime: blob field %q is %T, want string", f.Name, v)
			}
			b, err := hex.DecodeString(s)
			if err != nil {
				return nil, fmt.Errorf("realtime: decode blob field %q: %w", f.Name, err)
			}
			payload[f.Name] = b
		}
	}
	return query.DecodeRecord(t, payload)
}

func jsonInt64(v any) any {
	switch x := v.(type) {
	case float64:
		return int64(x)
	case json.Number:
		if n, err := x.Int64(); err == nil {
			return n
		}
	}
	return v
}
