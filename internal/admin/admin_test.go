package admin

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"testing"

	"github.com/doketfire/doketfire/internal/schema"
)

// fakeDB only satisfies the store.DB interface for the nil-dependency checks
// in TestNewRequiresDependencies; it is never queried.
type fakeDB struct{}

func (fakeDB) ExecContext(context.Context, string, ...any) (sql.Result, error) {
	return nil, errors.New("unused")
}
func (fakeDB) QueryContext(context.Context, string, ...any) (*sql.Rows, error) {
	return nil, errors.New("unused")
}
func (fakeDB) QueryRowContext(context.Context, string, ...any) *sql.Row {
	return nil
}
func (fakeDB) BeginTx(context.Context, *sql.TxOptions) (*sql.Tx, error) {
	return nil, errors.New("unused")
}
func (fakeDB) PingContext(context.Context) error { return nil }
func (fakeDB) Close() error                      { return nil }

func TestNewRequiresDependencies(t *testing.T) {
	ctx := context.Background()
	if _, err := New(ctx, nil, &schema.Schema{}, nil, nil, nil, Options{}); err == nil {
		t.Fatal("expected error for nil database")
	}
	if _, err := New(ctx, fakeDB{}, nil, nil, nil, nil, Options{}); err == nil {
		t.Fatal("expected error for nil schema")
	}
	sch := &schema.Schema{}
	if _, err := New(ctx, fakeDB{}, sch, nil, nil, nil, Options{}); err == nil {
		t.Fatal("expected error for nil query service")
	}
}

func TestPanelFieldType(t *testing.T) {
	cases := map[schema.FieldType]string{
		schema.TypeText:      "string",
		schema.TypeInteger:   "number",
		schema.TypeReal:      "number",
		schema.TypeTimestamp: "number",
		schema.TypeBoolean:   "bool",
		schema.TypeJSON:      "object",
		schema.TypeBlob:      "file",
		schema.TypeUUID:      "string",
		schema.TypeEnum:      "string",
	}
	for in, want := range cases {
		if got := panelFieldType(in); got != want {
			t.Errorf("panelFieldType(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestNumberToInt64(t *testing.T) {
	cases := []struct {
		in   any
		want int64
		ok   bool
	}{
		{int64(7), 7, true},
		{int(3), 3, true},
		{float64(9.9), 9, true},
		{json.Number("42"), 42, true},
		{json.Number("x"), 0, false},
		{"7", 0, false},
		{nil, 0, false},
	}
	for _, tc := range cases {
		got, ok := numberToInt64(tc.in)
		if got != tc.want || ok != tc.ok {
			t.Errorf("numberToInt64(%v) = %d,%v want %d,%v", tc.in, got, ok, tc.want, tc.ok)
		}
	}
}

func TestIsAdminRole(t *testing.T) {
	if !isAdminRole("admin") || !isAdminRole("superuser") {
		t.Error("admin and superuser must be admin roles")
	}
	for _, role := range []string{"user", "", "Admin", "superadmin"} {
		if isAdminRole(role) {
			t.Errorf("role %q must not be admin", role)
		}
	}
}

func TestNormalizeOrigins(t *testing.T) {
	got, err := normalizeOrigins([]string{" https://app.example.com ", "", "*"})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0] != "https://app.example.com" || got[1] != "*" {
		t.Fatalf("unexpected origins: %v", got)
	}
	for _, bad := range []string{"ftp://x.test", "https://", "://bad", "not a url"} {
		if _, err := normalizeOrigins([]string{bad}); err == nil {
			t.Errorf("expected error for origin %q", bad)
		}
	}
}

func TestValidateEmail(t *testing.T) {
	if err := ValidateEmail(" admin@example.com "); err != nil {
		t.Fatalf("valid email rejected: %v", err)
	}
	for _, bad := range []string{"", "nope", "a@b@c.com", "Name <a@b.com>"} {
		if err := ValidateEmail(bad); err == nil {
			t.Errorf("expected error for email %q", bad)
		}
	}
}
