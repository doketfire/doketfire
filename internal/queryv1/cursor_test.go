package queryv1

import (
	"encoding/base64"
	"errors"
	"strings"
	"testing"
	"time"
)

func testCodec(t *testing.T) *CursorCodec {
	t.Helper()
	codec, err := NewCursorCodec([]byte("0123456789abcdef0123456789abcdef"), time.Hour)
	if err != nil {
		t.Fatalf("NewCursorCodec: %v", err)
	}
	return codec
}

func TestCursorRoundTrip(t *testing.T) {
	t.Parallel()
	codec := testCodec(t)
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	codec.now = func() time.Time { return now }

	cur := Cursor{
		Table:      "posts",
		FilterHash: FilterHash("published = true"),
		SortField:  "created_at",
		Desc:       true,
		Values:     []any{int64(1700000000000), "01ABC"},
	}
	token, err := codec.Encode(cur)
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	got, err := codec.Decode(token)
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	if got.Table != cur.Table || got.FilterHash != cur.FilterHash || got.SortField != cur.SortField || got.Desc != cur.Desc {
		t.Fatalf("cursor = %#v, want %#v", got, cur)
	}
	if len(got.Values) != 2 {
		t.Fatalf("values = %#v", got.Values)
	}
	if n, err := toInt64(got.Values[0]); err != nil || n != 1700000000000 {
		t.Fatalf("value[0] = %#v, err = %v", got.Values[0], err)
	}
	if got.Values[1] != "01ABC" {
		t.Fatalf("value[1] = %#v", got.Values[1])
	}
}

func TestCursorRejectsTamperingAndExpiry(t *testing.T) {
	t.Parallel()
	codec := testCodec(t)
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	codec.now = func() time.Time { return now }

	token, err := codec.Encode(Cursor{
		Table: "posts", FilterHash: FilterHash(""), SortField: "created_at", Desc: true,
		Values: []any{int64(1), "id"},
	})
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}

	bad := token[:len(token)-1] + "A"
	if bad == token {
		bad = token[:len(token)-1] + "B"
	}
	if _, err := codec.Decode(bad); !errors.Is(err, ErrInvalidCursor) {
		t.Fatalf("tampered decode error = %v, want ErrInvalidCursor", err)
	}

	codec.now = func() time.Time { return now.Add(2 * time.Hour) }
	if _, err := codec.Decode(token); !errors.Is(err, ErrInvalidCursor) {
		t.Fatalf("expired decode error = %v, want ErrInvalidCursor", err)
	}
}

func TestCursorWrongSecret(t *testing.T) {
	t.Parallel()
	codec := testCodec(t)
	token, err := codec.Encode(Cursor{
		Table: "posts", FilterHash: FilterHash(""), SortField: "id", Values: []any{"id1"},
	})
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	other, err := NewCursorCodec([]byte("ffffffffffffffffffffffffffffffff"), time.Hour)
	if err != nil {
		t.Fatalf("NewCursorCodec: %v", err)
	}
	if _, err := other.Decode(token); !errors.Is(err, ErrInvalidCursor) {
		t.Fatalf("decode with wrong secret = %v, want ErrInvalidCursor", err)
	}
}

func TestCursorRejectsOversizedToken(t *testing.T) {
	t.Parallel()
	codec := testCodec(t)
	if _, err := codec.Decode(strings.Repeat("a", maxCursorTokenBytes+1)); !errors.Is(err, ErrInvalidCursor) {
		t.Fatalf("oversized decode error = %v, want ErrInvalidCursor", err)
	}
}

func TestCursorCodecValidation(t *testing.T) {
	t.Parallel()
	if _, err := NewCursorCodec([]byte("short"), time.Hour); err == nil {
		t.Fatal("short secret accepted")
	}
	if _, err := NewCursorCodec([]byte("0123456789abcdef"), -time.Second); err == nil {
		t.Fatal("negative ttl accepted")
	}
}

func TestCursorPredicate(t *testing.T) {
	t.Parallel()

	asc := &Cursor{SortField: "score", Values: []any{int64(10), "id2"}}
	sql, args, err := asc.Predicate()
	if err != nil {
		t.Fatalf("Predicate: %v", err)
	}
	if sql != `("score" > ? OR ("score" = ? AND "id" > ?))` {
		t.Fatalf("SQL = %s", sql)
	}
	if len(args) != 3 || args[0] != int64(10) || args[1] != int64(10) || args[2] != "id2" {
		t.Fatalf("args = %#v", args)
	}

	desc := &Cursor{SortField: "score", Desc: true, Values: []any{int64(10), "id2"}}
	sql, _, err = desc.Predicate()
	if err != nil {
		t.Fatalf("Predicate desc: %v", err)
	}
	if !strings.Contains(sql, `"score" < ?`) {
		t.Fatalf("desc SQL = %s", sql)
	}

	byID := &Cursor{SortField: "id", Values: []any{"id2"}}
	sql, args, err = byID.Predicate()
	if err != nil {
		t.Fatalf("Predicate id: %v", err)
	}
	if sql != `("id" > ?)` || len(args) != 1 || args[0] != "id2" {
		t.Fatalf("id predicate = %s, %#v", sql, args)
	}
}

func TestCursorCheckSort(t *testing.T) {
	t.Parallel()
	cur := &Cursor{SortField: "score", Values: []any{int64(1), "id"}}
	if err := cur.checkSort([]Sort{{Field: "score"}}); err != nil {
		t.Fatalf("checkSort: %v", err)
	}
	if err := cur.checkSort([]Sort{{Field: "score", Desc: true}}); !errors.Is(err, ErrInvalidCursor) {
		t.Fatalf("desc mismatch error = %v", err)
	}
	if err := (&Cursor{SortField: "score", Values: []any{int64(1)}}).checkSort([]Sort{{Field: "score"}}); !errors.Is(err, ErrInvalidCursor) {
		t.Fatalf("short values error = %v", err)
	}
}

func TestCursorEncodeValidation(t *testing.T) {
	t.Parallel()
	codec := testCodec(t)

	tests := []Cursor{
		{SortField: "id", Values: []any{"id1"}},
		{Table: "posts", Values: []any{"id1"}},
		{Table: "posts", SortField: "id"},
		{Table: "posts", SortField: "id", Values: []any{nil}},
	}
	for _, cur := range tests {
		if _, err := codec.Encode(cur); err == nil {
			t.Fatalf("Encode(%#v) succeeded, want error", cur)
		}
	}
}

func TestCursorRejectsTrailingPayloadData(t *testing.T) {
	t.Parallel()
	codec := testCodec(t)
	body := []byte(`{"v":1,"t":"posts","f":"","s":"id","d":false,"vals":["id1"]} trailing`)
	sig := codec.sign(body)
	token := base64.RawURLEncoding.EncodeToString(body) + "." +
		base64.RawURLEncoding.EncodeToString(sig)
	if _, err := codec.Decode(token); !errors.Is(err, ErrInvalidCursor) {
		t.Fatalf("trailing data decode error = %v, want ErrInvalidCursor", err)
	}
}

func TestFilterHash(t *testing.T) {
	t.Parallel()
	a := FilterHash("published = true")
	b := FilterHash("  published = true  ")
	c := FilterHash("published = false")
	if a != b {
		t.Fatalf("trimmed hashes differ: %s vs %s", a, b)
	}
	if a == c {
		t.Fatal("different filters share a hash")
	}
}
