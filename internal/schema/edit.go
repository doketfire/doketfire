package schema

import (
	"bytes"
	"fmt"
	"math"
	"os"
	"path/filepath"

	"go.yaml.in/yaml/v3"
)

type addedFieldYAML struct {
	Type     string   `yaml:"type"`
	Required bool     `yaml:"required,omitempty"`
	Default  any      `yaml:"default,omitempty"`
	Enum     []string `yaml:"enum,omitempty"`
}

// AddFieldsFile appends validated fields to an existing collection while
// retaining the rest of the YAML document, including comments and key order.
func AddFieldsFile(path, tableName string, fields []*Field) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("read schema: %w", err)
	}
	updated, _, err := AddFieldsBytes(data, tableName, fields)
	if err != nil {
		return err
	}
	return WriteFileAtomic(path, updated)
}

// AddFieldsBytes returns a validated schema document with only the requested
// additive fields appended. The input is never modified.
func AddFieldsBytes(data []byte, tableName string, fields []*Field) ([]byte, *Schema, error) {
	if len(fields) == 0 {
		return nil, nil, fmt.Errorf("at least one field is required")
	}
	current, err := Parse(bytes.NewReader(data))
	if err != nil {
		return nil, nil, fmt.Errorf("parse schema: %w", err)
	}
	table, ok := current.Table(tableName)
	if !ok {
		return nil, nil, fmt.Errorf("collection %q does not exist in the schema", tableName)
	}

	for _, field := range fields {
		if field == nil {
			return nil, nil, fmt.Errorf("field cannot be empty")
		}
		if _, exists := table.Field(field.Name); exists {
			return nil, nil, fmt.Errorf("field %q already exists", field.Name)
		}
		if field.Unique || field.Ref != nil {
			return nil, nil, fmt.Errorf("field %q: unique constraints and references are not supported for additive fields", field.Name)
		}
		if field.Required && field.Default == nil {
			return nil, nil, fmt.Errorf("field %q: required fields need a default so existing records remain valid", field.Name)
		}
		if err := validateAdditiveDefault(field); err != nil {
			return nil, nil, err
		}
		table.Fields = append(table.Fields, field)
	}
	if err := current.Validate(); err != nil {
		return nil, nil, fmt.Errorf("invalid schema change: %w", err)
	}

	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return nil, nil, fmt.Errorf("decode schema yaml: %w", err)
	}
	root := doc.Content[0]
	tables := mappingValue(root, "tables")
	rawTable := mappingValue(tables, tableName)
	rawFields := mappingValue(rawTable, "fields")
	if rawFields == nil || rawFields.Kind != yaml.MappingNode {
		return nil, nil, fmt.Errorf("collection %q has no fields mapping", tableName)
	}
	for _, field := range fields {
		raw := addedFieldYAML{
			Type:     string(field.Type),
			Required: field.Required,
			Default:  field.Default,
			Enum:     field.Enum,
		}
		encoded, err := yaml.Marshal(raw)
		if err != nil {
			return nil, nil, fmt.Errorf("encode field %q: %w", field.Name, err)
		}
		var value yaml.Node
		if err := yaml.Unmarshal(encoded, &value); err != nil {
			return nil, nil, fmt.Errorf("encode field %q: %w", field.Name, err)
		}
		rawFields.Content = append(rawFields.Content,
			&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: field.Name},
			value.Content[0],
		)
	}

	var output bytes.Buffer
	encoder := yaml.NewEncoder(&output)
	encoder.SetIndent(2)
	if err := encoder.Encode(&doc); err != nil {
		return nil, nil, fmt.Errorf("encode schema: %w", err)
	}
	if err := encoder.Close(); err != nil {
		return nil, nil, fmt.Errorf("encode schema: %w", err)
	}
	updated, err := Parse(bytes.NewReader(output.Bytes()))
	if err != nil {
		return nil, nil, fmt.Errorf("validate updated schema: %w", err)
	}
	return append([]byte(nil), output.Bytes()...), updated, nil
}

// WriteFileAtomic replaces an existing schema file only after the new contents
// have been fully written and synced in the same directory.
func WriteFileAtomic(path string, data []byte) error {
	info, err := os.Stat(path)
	if err != nil {
		return fmt.Errorf("stat schema: %w", err)
	}
	dir := filepath.Dir(path)
	temp, err := os.CreateTemp(dir, "."+filepath.Base(path)+"-*.tmp")
	if err != nil {
		return fmt.Errorf("create temporary schema: %w", err)
	}
	tempName := temp.Name()
	defer os.Remove(tempName)
	if err := temp.Chmod(info.Mode().Perm()); err != nil {
		_ = temp.Close()
		return fmt.Errorf("set schema permissions: %w", err)
	}
	if _, err := temp.Write(data); err != nil {
		_ = temp.Close()
		return fmt.Errorf("write schema: %w", err)
	}
	if err := temp.Sync(); err != nil {
		_ = temp.Close()
		return fmt.Errorf("sync schema: %w", err)
	}
	if err := temp.Close(); err != nil {
		return fmt.Errorf("close temporary schema: %w", err)
	}
	if err := os.Rename(tempName, path); err != nil {
		return fmt.Errorf("replace schema: %w", err)
	}
	if directory, err := os.Open(dir); err == nil {
		_ = directory.Sync()
		_ = directory.Close()
	}
	return nil
}

func validateAdditiveDefault(field *Field) error {
	if field.Default == nil {
		return nil
	}
	valid := false
	switch field.Type {
	case TypeText, TypeUUID, TypeEnum, TypeJSON:
		_, valid = field.Default.(string)
	case TypeInteger, TypeTimestamp:
		switch v := field.Default.(type) {
		case int, int64:
			valid = true
		case float64:
			valid = v >= math.MinInt64 && v < math.MaxInt64 && v == math.Trunc(v)
		}
	case TypeReal:
		switch field.Default.(type) {
		case int, int64, float64:
			valid = true
		}
	case TypeBoolean:
		switch field.Default.(type) {
		case bool:
			valid = true
		case float64:
			v := field.Default.(float64)
			valid = v == 0 || v == 1
		case int:
			v := field.Default.(int)
			valid = v == 0 || v == 1
		case int64:
			v := field.Default.(int64)
			valid = v == 0 || v == 1
		}
	}
	if !valid {
		return fmt.Errorf("field %q: default is not supported for type %q", field.Name, field.Type)
	}
	if field.Type == TypeEnum {
		value := field.Default.(string)
		found := false
		for _, option := range field.Enum {
			if option == value {
				found = true
				break
			}
		}
		if !found {
			return fmt.Errorf("field %q: default must match one of its enum options", field.Name)
		}
	}
	return nil
}

func mappingValue(node *yaml.Node, key string) *yaml.Node {
	if node == nil || node.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(node.Content); i += 2 {
		if node.Content[i].Value == key {
			return node.Content[i+1]
		}
	}
	return nil
}
