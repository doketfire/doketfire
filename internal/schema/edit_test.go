package schema

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestAddFieldsFileAppendsValidatedFieldsAtomically(t *testing.T) {
	path := filepath.Join(t.TempDir(), "doketfire.yaml")
	initial := `version: 1
project: editor
tables:
  items:
    # Keep collection comments when saving a field.
    fields:
      title: { type: text, required: true }
`
	if err := os.WriteFile(path, []byte(initial), 0o600); err != nil {
		t.Fatal(err)
	}

	err := AddFieldsFile(path, "items", []*Field{
		{Name: "state", Type: TypeEnum, Enum: []string{"open", "closed"}, Default: "open"},
		{Name: "count", Type: TypeInteger, Required: true, Default: float64(0)},
	})
	if err != nil {
		t.Fatalf("AddFieldsFile: %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "# Keep collection comments") {
		t.Fatalf("collection comment was lost: %s", data)
	}
	parsed, err := Parse(strings.NewReader(string(data)))
	if err != nil {
		t.Fatalf("parse saved schema: %v", err)
	}
	table, _ := parsed.Table("items")
	state, ok := table.Field("state")
	if !ok || state.Type != TypeEnum || len(state.Enum) != 2 || state.Default != "open" {
		t.Fatalf("saved enum field = %#v", state)
	}

	before := string(data)
	if err := AddFieldsFile(path, "items", []*Field{
		{Name: "unsafe", Type: TypeBoolean, Default: float64(2)},
	}); err == nil {
		t.Fatal("invalid boolean default accepted")
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(after) != before {
		t.Fatalf("failed edit changed schema file: %s", after)
	}
}
