package queryv1

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/doketfire/doketfire/internal/schema"
)

// ErrInvalidCursor is returned for malformed, tampered, expired or
// context-mismatched cursors.
var ErrInvalidCursor = errors.New("invalid cursor")

const maxCursorTokenBytes = 8 * 1024

// Cursor is the decoded, unsigned cursor state. The service checks Table,
// FilterHash, SortField and Desc against the current request before compiling
// the predicate.
type Cursor struct {
	Table      string
	FilterHash string
	PolicyHash string
	SortField  string
	Desc       bool
	Values     []any
}

// FilterHash binds a cursor to the exact filter string used to produce it.
func FilterHash(filter string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(filter)))
	return hex.EncodeToString(sum[:])
}

func (c *Cursor) checkSort(normalized []Sort) error {
	if len(normalized) != 1 {
		return fmt.Errorf("%w: unsupported sort", ErrInvalidCursor)
	}
	if c.SortField != normalized[0].Field || c.Desc != normalized[0].Desc {
		return fmt.Errorf("%w: sort does not match", ErrInvalidCursor)
	}
	want := 2
	if c.SortField == "id" {
		want = 1
	}
	if len(c.Values) != want {
		return fmt.Errorf("%w: wrong value count", ErrInvalidCursor)
	}
	if c.Values[0] == nil {
		return fmt.Errorf("%w: null sort value", ErrInvalidCursor)
	}
	return nil
}

// Predicate returns the keyset pagination predicate for this cursor.
func (c *Cursor) Predicate() (string, []any, error) {
	if len(c.Values) == 0 {
		return "", nil, fmt.Errorf("%w: empty values", ErrInvalidCursor)
	}
	op := ">"
	if c.Desc {
		op = "<"
	}
	id := schema.QuoteIdent("id")

	if c.SortField == "id" {
		if len(c.Values) != 1 {
			return "", nil, fmt.Errorf("%w: wrong id cursor", ErrInvalidCursor)
		}
		return "(" + id + " " + op + " ?)", []any{c.Values[0]}, nil
	}
	if len(c.Values) != 2 {
		return "", nil, fmt.Errorf("%w: wrong value count", ErrInvalidCursor)
	}
	col := schema.QuoteIdent(c.SortField)
	pred := "(" + col + " " + op + " ? OR (" + col + " = ? AND " + id + " > ?))"
	return pred, []any{c.Values[0], c.Values[0], c.Values[1]}, nil
}

type cursorPayload struct {
	Version   int    `json:"v"`
	Table     string `json:"t"`
	Filter    string `json:"f"`
	Policy    string `json:"p,omitempty"`
	Sort      string `json:"s"`
	Desc      bool   `json:"d"`
	Values    []any  `json:"vals"`
	ExpiresAt int64  `json:"e,omitempty"`
}

// CursorCodec signs and verifies opaque pagination cursors with HMAC-SHA256.
type CursorCodec struct {
	secret []byte
	ttl    time.Duration
	now    func() time.Time
}

// NewCursorCodec creates a codec. The secret must be at least 16 bytes; a TTL
// of zero disables expiry (not recommended in production).
func NewCursorCodec(secret []byte, ttl time.Duration) (*CursorCodec, error) {
	if len(secret) < 16 {
		return nil, fmt.Errorf("query: cursor secret must be at least 16 bytes")
	}
	if ttl < 0 {
		return nil, fmt.Errorf("query: cursor ttl cannot be negative")
	}
	return &CursorCodec{
		secret: append([]byte(nil), secret...),
		ttl:    ttl,
		now:    func() time.Time { return time.Now().UTC() },
	}, nil
}

// Encode serializes and signs a cursor.
func (c *CursorCodec) Encode(cur Cursor) (string, error) {
	if c == nil {
		return "", fmt.Errorf("query: cursor codec is nil")
	}
	if cur.Table == "" {
		return "", fmt.Errorf("query: cursor table is empty")
	}
	if cur.SortField == "" {
		return "", fmt.Errorf("query: cursor sort field is empty")
	}
	if len(cur.Values) == 0 || cur.Values[0] == nil {
		return "", fmt.Errorf("query: cursor has no sort value")
	}
	payload := cursorPayload{
		Version: 1,
		Table:   cur.Table,
		Filter:  cur.FilterHash,
		Policy:  cur.PolicyHash,
		Sort:    cur.SortField,
		Desc:    cur.Desc,
		Values:  cur.Values,
	}
	if c.ttl > 0 {
		payload.ExpiresAt = c.now().Add(c.ttl).UnixMilli()
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return "", fmt.Errorf("query: encode cursor: %w", err)
	}
	sig := c.sign(body)
	return base64.RawURLEncoding.EncodeToString(body) + "." +
		base64.RawURLEncoding.EncodeToString(sig), nil
}

// Decode verifies and parses a cursor.
func (c *CursorCodec) Decode(token string) (Cursor, error) {
	if c == nil {
		return Cursor{}, fmt.Errorf("%w: cursor support is disabled", ErrInvalidCursor)
	}
	if len(token) == 0 || len(token) > maxCursorTokenBytes {
		return Cursor{}, fmt.Errorf("%w: malformed token", ErrInvalidCursor)
	}
	parts := strings.Split(token, ".")
	if len(parts) != 2 {
		return Cursor{}, fmt.Errorf("%w: malformed token", ErrInvalidCursor)
	}
	body, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return Cursor{}, fmt.Errorf("%w: malformed payload", ErrInvalidCursor)
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return Cursor{}, fmt.Errorf("%w: malformed signature", ErrInvalidCursor)
	}
	if !hmac.Equal(sig, c.sign(body)) {
		return Cursor{}, fmt.Errorf("%w: bad signature", ErrInvalidCursor)
	}

	var payload cursorPayload
	dec := json.NewDecoder(strings.NewReader(string(body)))
	dec.UseNumber()
	if err := dec.Decode(&payload); err != nil {
		return Cursor{}, fmt.Errorf("%w: malformed json", ErrInvalidCursor)
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return Cursor{}, fmt.Errorf("%w: trailing data", ErrInvalidCursor)
	}
	if payload.Version != 1 {
		return Cursor{}, fmt.Errorf("%w: unsupported version", ErrInvalidCursor)
	}
	if payload.ExpiresAt > 0 && c.now().UnixMilli() > payload.ExpiresAt {
		return Cursor{}, fmt.Errorf("%w: expired", ErrInvalidCursor)
	}
	return Cursor{
		Table:      payload.Table,
		FilterHash: payload.Filter,
		PolicyHash: payload.Policy,
		SortField:  payload.Sort,
		Desc:       payload.Desc,
		Values:     payload.Values,
	}, nil
}

func (c *CursorCodec) sign(body []byte) []byte {
	mac := hmac.New(sha256.New, c.secret)
	mac.Write(body)
	return mac.Sum(nil)
}

func toInt64(v any) (int64, error) {
	switch x := v.(type) {
	case int64:
		return x, nil
	case int:
		return int64(x), nil
	case float64:
		return int64(x), nil
	case json.Number:
		return x.Int64()
	default:
		return 0, fmt.Errorf("cursor value is not an integer")
	}
}

func toFloat64(v any) (float64, error) {
	switch x := v.(type) {
	case float64:
		return x, nil
	case int64:
		return float64(x), nil
	case json.Number:
		return x.Float64()
	default:
		return 0, fmt.Errorf("cursor value is not a number")
	}
}

func toBool(v any) (bool, error) {
	switch x := v.(type) {
	case bool:
		return x, nil
	case int64:
		return x != 0, nil
	case json.Number:
		n, err := x.Int64()
		if err != nil {
			return false, err
		}
		return n != 0, nil
	default:
		return false, fmt.Errorf("cursor value is not a boolean")
	}
}
