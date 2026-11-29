package queryv1

import (
	"bytes"
	"encoding/json"
	"fmt"
	"time"

	"github.com/doketfire/doketfire/internal/schema"
)

// DecodeRecord converts SQLite scalar values to their API types:
// boolean -> bool, timestamp -> time.Time (UTC), json -> decoded value,
// blob -> []byte, integer -> int64, real -> float64.
func DecodeRecord(t *schema.Table, rec map[string]any) (map[string]any, error) {
	if t == nil {
		return nil, fmt.Errorf("query: nil table")
	}
	out := make(map[string]any, len(rec))
	for name, value := range rec {
		info, err := lookupColumn(t, name)
		if err != nil {
			return nil, err
		}
		decoded, err := decodeValue(info.Type, value)
		if err != nil {
			return nil, fmt.Errorf("query: decode %q: %w", name, err)
		}
		out[name] = decoded
	}
	return out, nil
}

func decodeValue(t schema.FieldType, v any) (any, error) {
	if v == nil {
		return nil, nil
	}
	switch t {
	case schema.TypeBoolean:
		switch x := v.(type) {
		case bool:
			return x, nil
		case int64:
			switch x {
			case 0:
				return false, nil
			case 1:
				return true, nil
			}
		case []byte:
			if len(x) == 1 && (x[0] == 0 || x[0] == 1) {
				return x[0] == 1, nil
			}
		}
		return nil, fmt.Errorf("boolean has value %v", v)
	case schema.TypeTimestamp:
		switch x := v.(type) {
		case int64:
			return time.UnixMilli(x).UTC(), nil
		case time.Time:
			return x.UTC(), nil
		case []byte:
			var ms int64
			if _, err := fmt.Sscan(string(x), &ms); err == nil {
				return time.UnixMilli(ms).UTC(), nil
			}
		}
		return nil, fmt.Errorf("timestamp has value %v", v)
	case schema.TypeJSON:
		var raw []byte
		switch x := v.(type) {
		case string:
			raw = []byte(x)
		case []byte:
			raw = x
		default:
			return v, nil
		}
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.UseNumber()
		var decoded any
		if err := dec.Decode(&decoded); err != nil {
			return nil, fmt.Errorf("invalid json: %w", err)
		}
		return decoded, nil
	case schema.TypeBlob:
		switch x := v.(type) {
		case []byte:
			return x, nil
		case string:
			return []byte(x), nil
		}
		return nil, fmt.Errorf("blob has value %T", v)
	case schema.TypeInteger:
		switch x := v.(type) {
		case int64:
			return x, nil
		case int:
			return int64(x), nil
		case float64:
			return int64(x), nil
		}
		return nil, fmt.Errorf("integer has value %T", v)
	case schema.TypeReal:
		switch x := v.(type) {
		case float64:
			return x, nil
		case int64:
			return float64(x), nil
		}
		return nil, fmt.Errorf("real has value %T", v)
	case schema.TypeText, schema.TypeUUID, schema.TypeEnum:
		switch x := v.(type) {
		case string:
			return x, nil
		case []byte:
			return string(x), nil
		}
		return nil, fmt.Errorf("text has value %T", v)
	default:
		return v, nil
	}
}
