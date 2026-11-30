package schema

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
)

// hashDoc is the canonical, serializable representation of a Schema. It is
// intentionally separate from the IR so internal indexes (byName,
// fieldByName) can never leak into the hash, and so the hashed shape stays
// stable if the IR grows private state.
type hashDoc struct {
	Version int         `json:"version"`
	Project string      `json:"project"`
	Tables  []hashTable `json:"tables"`
}

type hashTable struct {
	Name        string           `json:"name"`
	Fields      []hashField      `json:"fields"`
	Indexes     []hashIndex      `json:"indexes"`
	Permissions []hashPermission `json:"permissions"`
	Realtime    bool             `json:"realtime"`
}

type hashPermission struct {
	Action string `json:"action"`
	Expr   string `json:"expr"`
}

type hashField struct {
	Name        string           `json:"name"`
	Type        FieldType        `json:"type"`
	Required    bool             `json:"required"`
	Unique      bool             `json:"unique"`
	Default     any              `json:"default"`
	Min         *float64         `json:"min"`
	Max         *float64         `json:"max"`
	Pattern     string           `json:"pattern"`
	Enum        []string         `json:"enum"`
	Ref         *hashRef         `json:"ref"`
	JSONSchema  string           `json:"json_schema"`
	Permissions []hashPermission `json:"permissions,omitempty"`
}

type hashRef struct {
	Table    string `json:"table"`
	Field    string `json:"field"`
	OnDelete string `json:"on_delete"`
}

type hashIndex struct {
	Name   string           `json:"name"`
	Fields []hashIndexField `json:"fields"`
	Unique bool             `json:"unique"`
	Where  string           `json:"where"`
}

type hashIndexField struct {
	Name string `json:"name"`
	Desc bool   `json:"desc"`
}

// Hash returns a deterministic lowercase hex SHA-256 of the schema's canonical
// representation. It covers version, project, tables, fields, indexes,
// permissions and realtime so a manual or semantic change is detectable.
func Hash(s *Schema) (string, error) {
	if s == nil {
		return "", fmt.Errorf("schema is nil")
	}

	doc, err := canonicalHashDoc(s)
	if err != nil {
		return "", err
	}
	data, err := json.Marshal(doc)
	if err != nil {
		return "", fmt.Errorf("marshal canonical schema: %w", err)
	}

	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:]), nil
}

func canonicalHashDoc(s *Schema) (hashDoc, error) {
	doc := hashDoc{
		Version: s.Version,
		Project: s.Project,
		Tables:  make([]hashTable, 0, len(s.Tables)),
	}

	for i, t := range s.Tables {
		if t == nil {
			return hashDoc{}, fmt.Errorf("table %d is nil", i)
		}

		table := hashTable{
			Name:        t.Name,
			Fields:      make([]hashField, 0, len(t.Fields)),
			Indexes:     make([]hashIndex, 0, len(t.Indexes)),
			Permissions: make([]hashPermission, 0, len(t.Permissions)),
			Realtime:    t.Realtime,
		}

		for j, f := range t.Fields {
			if f == nil {
				return hashDoc{}, fmt.Errorf("table %q: field %d is nil", t.Name, j)
			}
			field := hashField{
				Name:       f.Name,
				Type:       f.Type,
				Required:   f.Required,
				Unique:     f.Unique,
				Default:    f.Default,
				Min:        f.Min,
				Max:        f.Max,
				Pattern:    f.Pattern,
				Enum:       make([]string, len(f.Enum)),
				JSONSchema: f.JSONSchema,
			}
			copy(field.Enum, f.Enum)
			for action, expr := range f.Permissions {
				field.Permissions = append(field.Permissions, hashPermission{
					Action: action,
					Expr:   expr,
				})
			}
			sort.Slice(field.Permissions, func(a, b int) bool {
				return field.Permissions[a].Action < field.Permissions[b].Action
			})
			if f.Ref != nil {
				field.Ref = &hashRef{
					Table:    f.Ref.Table,
					Field:    f.Ref.Field,
					OnDelete: f.Ref.OnDelete,
				}
			}
			table.Fields = append(table.Fields, field)
		}

		for _, idx := range t.Indexes {
			index := hashIndex{
				Name:   idx.Name,
				Fields: make([]hashIndexField, 0, len(idx.Fields)),
				Unique: idx.Unique,
				Where:  idx.Where,
			}
			for _, f := range idx.Fields {
				index.Fields = append(index.Fields, hashIndexField(f))
			}
			table.Indexes = append(table.Indexes, index)
		}

		// Permissions is a map: sort by action so iteration order never leaks
		// into the hash.
		for action, expr := range t.Permissions {
			table.Permissions = append(table.Permissions, hashPermission{
				Action: string(action),
				Expr:   expr,
			})
		}
		sort.Slice(table.Permissions, func(a, b int) bool {
			return table.Permissions[a].Action < table.Permissions[b].Action
		})

		doc.Tables = append(doc.Tables, table)
	}
	return doc, nil
}
