package schema

import (
	"encoding/hex"
	"path/filepath"
	"strings"
	"testing"
)

func TestHashIdenticalSchemas(t *testing.T) {
	first, err := Hash(hashTestSchema())
	if err != nil {
		t.Fatalf("Hash() error: %v", err)
	}
	second, err := Hash(hashTestSchema())
	if err != nil {
		t.Fatalf("Hash() error: %v", err)
	}

	if first != second {
		t.Fatalf("hash mismatch for identical schemas:\n  first:  %s\n  second: %s", first, second)
	}
	if len(first) != 64 {
		t.Fatalf("hash length = %d, want 64", len(first))
	}
	if _, err := hex.DecodeString(first); err != nil {
		t.Fatalf("hash is not valid hex: %v", err)
	}
	if strings.ToLower(first) != first {
		t.Fatalf("hash is not lowercase: %s", first)
	}
}

func TestHashDetectsChanges(t *testing.T) {
	base, err := Hash(hashTestSchema())
	if err != nil {
		t.Fatalf("Hash() error: %v", err)
	}

	tests := []struct {
		name   string
		mutate func(*Schema)
	}{
		{"version", func(s *Schema) { s.Version = 2 }},
		{"project", func(s *Schema) { s.Project = "other-project" }},
		{"table order", func(s *Schema) {
			s.Tables[0], s.Tables[1] = s.Tables[1], s.Tables[0]
		}},
		{"permission expression", func(s *Schema) {
			s.Tables[0].Permissions[ActionRead] = "false"
		}},
		{"permission added", func(s *Schema) {
			s.Tables[0].Permissions[ActionUpdate] = "true"
		}},
		{"permission removed", func(s *Schema) {
			delete(s.Tables[0].Permissions, ActionDelete)
		}},
		{"field type", func(s *Schema) {
			s.Tables[0].Fields[0].Type = TypeInteger
		}},
		{"field required", func(s *Schema) {
			s.Tables[0].Fields[1].Required = true
		}},
		{"field unique", func(s *Schema) {
			s.Tables[0].Fields[0].Unique = true
		}},
		{"field default", func(s *Schema) {
			s.Tables[0].Fields[2].Default = "published"
		}},
		{"field min", func(s *Schema) {
			*s.Tables[0].Fields[0].Min = 2
		}},
		{"field max", func(s *Schema) {
			*s.Tables[0].Fields[0].Max = 80
		}},
		{"field pattern", func(s *Schema) {
			s.Tables[0].Fields[1].Pattern = "^[a-z]+$"
		}},
		{"field enum", func(s *Schema) {
			s.Tables[0].Fields[2].Enum = append(s.Tables[0].Fields[2].Enum, "archived")
		}},
		{"field ref target", func(s *Schema) {
			s.Tables[0].Fields[3].Ref.Table = "profiles"
		}},
		{"field ref on delete", func(s *Schema) {
			s.Tables[0].Fields[3].Ref.OnDelete = "CASCADE"
		}},
		{"field json schema", func(s *Schema) {
			s.Tables[0].Fields[4].JSONSchema = `{"type":"array"}`
		}},
		{"field order", func(s *Schema) {
			s.Tables[0].Fields[0], s.Tables[0].Fields[1] = s.Tables[0].Fields[1], s.Tables[0].Fields[0]
		}},
		{"index field desc", func(s *Schema) {
			s.Tables[0].Indexes[0].Fields[0].Desc = true
		}},
		{"index unique", func(s *Schema) {
			s.Tables[0].Indexes[0].Unique = true
		}},
		{"index where", func(s *Schema) {
			s.Tables[0].Indexes[0].Where = "title != ''"
		}},
		{"index order", func(s *Schema) {
			s.Tables[0].Indexes[0], s.Tables[0].Indexes[1] = s.Tables[0].Indexes[1], s.Tables[0].Indexes[0]
		}},
		{"table realtime", func(s *Schema) {
			s.Tables[1].Realtime = true
		}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := hashTestSchema()
			tt.mutate(s)
			got, err := Hash(s)
			if err != nil {
				t.Fatalf("Hash() error: %v", err)
			}
			if got == base {
				t.Fatalf("hash did not change after %s", tt.name)
			}
		})
	}
}

func TestHashPermissionOrderIndependent(t *testing.T) {
	actions := []Action{
		ActionList, ActionRead, ActionCreate, ActionUpdate,
		ActionDelete, ActionCount, ActionAggregate,
	}
	build := func(reverse bool) *Schema {
		s := hashTestSchema()
		s.Tables[0].Permissions = make(map[Action]string, len(actions))
		for i := range actions {
			action := actions[i]
			if reverse {
				action = actions[len(actions)-1-i]
			}
			s.Tables[0].Permissions[action] = "true"
		}
		return s
	}

	want, err := Hash(build(false))
	if err != nil {
		t.Fatalf("Hash() error: %v", err)
	}
	for i := 0; i < 20; i++ {
		got, err := Hash(build(false))
		if err != nil {
			t.Fatalf("Hash() error: %v", err)
		}
		if got != want {
			t.Fatalf("hash changed between runs:\n  want: %s\n  got:  %s", want, got)
		}

		rev, err := Hash(build(true))
		if err != nil {
			t.Fatalf("Hash() error: %v", err)
		}
		if rev != want {
			t.Fatalf("hash depends on permission insertion order:\n  forward: %s\n  reverse: %s", want, rev)
		}
	}
}

func TestHashNil(t *testing.T) {
	got, err := Hash(nil)
	if err == nil {
		t.Fatal("Hash(nil) returned no error")
	}
	if got != "" {
		t.Fatalf("Hash(nil) = %q, want empty string", got)
	}
	if !strings.Contains(err.Error(), "nil") {
		t.Fatalf("Hash(nil) error = %q, want it to mention nil", err)
	}
}

func TestHashLoadedTwice(t *testing.T) {
	path := filepath.Join("testdata", "valid", "blog.yaml")

	first, err := LoadFile(path)
	if err != nil {
		t.Fatalf("LoadFile() error: %v", err)
	}
	second, err := LoadFile(path)
	if err != nil {
		t.Fatalf("LoadFile() error: %v", err)
	}

	firstHash, err := Hash(first)
	if err != nil {
		t.Fatalf("Hash() error: %v", err)
	}
	secondHash, err := Hash(second)
	if err != nil {
		t.Fatalf("Hash() error: %v", err)
	}
	if firstHash != secondHash {
		t.Fatalf("hash mismatch for two loads of %s:\n  first:  %s\n  second: %s",
			path, firstHash, secondHash)
	}

	again, err := Hash(first)
	if err != nil {
		t.Fatalf("Hash() error: %v", err)
	}
	if again != firstHash {
		t.Fatalf("hash is not stable across calls: %s != %s", again, firstHash)
	}
}

func hashTestSchema() *Schema {
	minLen := 1.0
	maxLen := 120.0
	return &Schema{
		Version: 1,
		Project: "hash-test",
		Tables: []*Table{
			{
				Name: "posts",
				Fields: []*Field{
					{
						Name:     "title",
						Type:     TypeText,
						Required: true,
						Min:      &minLen,
						Max:      &maxLen,
					},
					{
						Name:    "slug",
						Type:    TypeText,
						Unique:  true,
						Pattern: "^[a-z0-9-]+$",
					},
					{
						Name:    "status",
						Type:    TypeEnum,
						Default: "draft",
						Enum:    []string{"draft", "published"},
					},
					{
						Name: "author_id",
						Type: TypeUUID,
						Ref: &Ref{
							Table:    "_dk_users",
							Field:    "id",
							OnDelete: "SET NULL",
						},
					},
					{
						Name:       "metadata",
						Type:       TypeJSON,
						JSONSchema: `{"type":"object"}`,
					},
				},
				Indexes: []Index{
					{
						Name:   "idx_posts_title",
						Fields: []IndexField{{Name: "title"}},
					},
					{
						Name:   "idx_posts_status",
						Fields: []IndexField{{Name: "status", Desc: true}},
						Unique: true,
						Where:  "status = 'draft'",
					},
				},
				Permissions: map[Action]string{
					ActionList:   "true",
					ActionRead:   "true",
					ActionDelete: "request.auth.role == 'admin'",
				},
				Realtime: true,
			},
			{
				Name: "comments",
				Fields: []*Field{
					{Name: "body", Type: TypeText, Required: true},
					{
						Name: "post_id",
						Type: TypeUUID,
						Ref: &Ref{
							Table:    "posts",
							Field:    "id",
							OnDelete: "CASCADE",
						},
					},
				},
				Permissions: map[Action]string{ActionList: "true"},
			},
		},
	}
}
