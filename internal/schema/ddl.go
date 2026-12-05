package schema

import (
	"fmt"
	"math"
	"strconv"
	"strings"
)

// QuoteIdent quotes a SQLite identifier with double quotes, escaping embedded
// double quotes so identifiers derived from the IR cannot break SQL syntax.
func QuoteIdent(s string) string {
	return `"` + strings.ReplaceAll(s, `"`, `""`) + `"`
}

// Build generates deterministic SQLite DDL statements from a validated Schema IR.
func Build(s *Schema) ([]string, error) {
	if err := s.Validate(); err != nil {
		return nil, err
	}

	var out []string
	for _, t := range s.Tables {
		stmt, err := createTable(t)
		if err != nil {
			return nil, fmt.Errorf("table %q: %w", t.Name, err)
		}
		out = append(out, stmt)
		for _, idx := range t.Indexes {
			out = append(out, createIndex(t, idx))
		}
		out = append(out, realtimeTriggers(t)...)
	}
	return out, nil
}

// RealtimeTriggerNames returns the deterministic outbox trigger names for a
// table. Non-realtime tables have none.
func RealtimeTriggerNames(t *Table) []string {
	if t == nil || !t.Realtime {
		return nil
	}
	return []string{
		t.Name + "_dk_changes_ai",
		t.Name + "_dk_changes_au",
		t.Name + "_dk_changes_ad",
	}
}

func realtimeTriggers(t *Table) []string {
	names := RealtimeTriggerNames(t)
	if len(names) == 0 {
		return nil
	}
	columns := []string{"id", "created_at", "updated_at", "version"}
	for _, f := range t.Fields {
		columns = append(columns, f.Name)
	}
	return []string{
		changeTrigger(t, names[0], "AFTER INSERT", "NEW", "ai", "create", columns),
		changeTrigger(t, names[1], "AFTER UPDATE", "NEW", "au", "update", columns),
		changeTrigger(t, names[2], "AFTER DELETE", "OLD", "ad", "delete", columns),
	}
}

// changeTrigger writes the full row to _dk_changes in the same transaction as
// the collection write. JSON values are embedded as JSON; BLOB values are
// hex-encoded because SQLite's json_object cannot represent binary values.
func changeTrigger(t *Table, name, timing, alias, suffix, action string, columns []string) string {
	args := make([]string, 0, 2*len(columns))
	for _, col := range columns {
		expr := alias + "." + QuoteIdent(col)
		if f, ok := t.Field(col); ok {
			switch f.Type {
			case TypeJSON:
				expr = "json(" + expr + ")"
			case TypeBlob:
				expr = "hex(" + expr + ")"
			}
		}
		args = append(args, quoteString(col)+", "+expr)
	}
	return fmt.Sprintf(`CREATE TRIGGER %s %s ON %s BEGIN
  INSERT INTO "_dk_changes" ("collection", "record_id", "action", "payload", "created_at")
  VALUES (%s, %s."id", %s, json_object(%s), CAST(unixepoch('subsec') * 1000 AS INTEGER));
END;`,
		QuoteIdent(name), timing, QuoteIdent(t.Name),
		quoteString(t.Name), alias, quoteString(action), strings.Join(args, ", "))
}

func createTable(t *Table) (string, error) {
	cols := make([]string, 0, 4+len(t.Fields))
	cols = append(cols,
		`"id" TEXT PRIMARY KEY`,
		`"created_at" INTEGER NOT NULL`,
		`"updated_at" INTEGER NOT NULL`,
		`"version" INTEGER NOT NULL DEFAULT 1`,
	)
	for _, f := range t.Fields {
		col, err := columnSQL(f)
		if err != nil {
			return "", fmt.Errorf("field %q: %w", f.Name, err)
		}
		cols = append(cols, col)
	}
	return fmt.Sprintf("CREATE TABLE %s (\n  %s\n) STRICT;",
		QuoteIdent(t.Name), strings.Join(cols, ",\n  ")), nil
}

func columnSQL(f *Field) (string, error) {
	qName := QuoteIdent(f.Name)
	parts := []string{qName, sqlType(f.Type)}
	if f.Required {
		parts = append(parts, "NOT NULL")
	}
	if f.Unique {
		parts = append(parts, "UNIQUE")
	}
	if f.Default != nil {
		lit, err := literalSQL(f.Default)
		if err != nil {
			return "", err
		}
		parts = append(parts, "DEFAULT "+lit)
	}
	if f.Type == TypeBoolean {
		parts = append(parts, "CHECK ("+qName+" IN (0, 1))")
	}
	if len(f.Enum) > 0 {
		parts = append(parts, "CHECK ("+qName+" IN ("+quoteStringList(f.Enum)+"))")
	}
	if check := rangeCheckSQL(qName, f); check != "" {
		parts = append(parts, check)
	}
	if f.Ref != nil {
		parts = append(parts, fmt.Sprintf("REFERENCES %s(%s) ON DELETE %s",
			QuoteIdent(f.Ref.Table), QuoteIdent(f.Ref.Field), f.Ref.OnDelete))
	}
	return strings.Join(parts, " "), nil
}

// ColumnDefinition returns the SQLite definition for a field column.
func ColumnDefinition(f *Field) (string, error) { return columnSQL(f) }

func rangeCheckSQL(qName string, f *Field) string {
	if f.Min == nil && f.Max == nil {
		return ""
	}
	var subject string
	var formatVal func(float64) string
	switch f.Type {
	case TypeText:
		subject = "length(" + qName + ")"
		formatVal = func(v float64) string {
			return strconv.FormatInt(int64(math.Trunc(v)), 10)
		}
	case TypeInteger:
		subject = qName
		formatVal = func(v float64) string {
			return strconv.FormatInt(int64(math.Trunc(v)), 10)
		}
	case TypeReal:
		subject = qName
		formatVal = func(v float64) string {
			return strconv.FormatFloat(v, 'g', -1, 64)
		}
	default:
		return ""
	}

	switch {
	case f.Min != nil && f.Max != nil:
		return fmt.Sprintf("CHECK (%s BETWEEN %s AND %s)", subject, formatVal(*f.Min), formatVal(*f.Max))
	case f.Min != nil:
		return fmt.Sprintf("CHECK (%s >= %s)", subject, formatVal(*f.Min))
	default:
		return fmt.Sprintf("CHECK (%s <= %s)", subject, formatVal(*f.Max))
	}
}

func createIndex(t *Table, idx Index) string {
	cols := make([]string, 0, len(idx.Fields))
	for _, f := range idx.Fields {
		col := QuoteIdent(f.Name)
		if f.Desc {
			col += " DESC"
		}
		cols = append(cols, col)
	}
	unique := ""
	if idx.Unique {
		unique = "UNIQUE "
	}
	where := ""
	if idx.Where != "" {
		where = " WHERE " + idx.Where
	}
	return fmt.Sprintf("CREATE %sINDEX %s ON %s (%s)%s;",
		unique, QuoteIdent(idx.Name), QuoteIdent(t.Name), strings.Join(cols, ", "), where)
}

func sqlType(t FieldType) string {
	switch t {
	case TypeInteger, TypeBoolean, TypeTimestamp:
		return "INTEGER"
	case TypeReal:
		return "REAL"
	case TypeBlob:
		return "BLOB"
	case TypeJSON, TypeText, TypeUUID, TypeEnum:
		return "TEXT"
	default:
		return "TEXT"
	}
}

func literalSQL(v any) (string, error) {
	switch x := v.(type) {
	case string:
		return quoteString(x), nil
	case bool:
		if x {
			return "1", nil
		}
		return "0", nil
	case int:
		return strconv.Itoa(x), nil
	case int64:
		return strconv.FormatInt(x, 10), nil
	case uint64:
		return strconv.FormatUint(x, 10), nil
	case float64:
		return strconv.FormatFloat(x, 'g', -1, 64), nil
	default:
		return "", fmt.Errorf("unsupported default value type %T", v)
	}
}

func quoteString(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}

func quoteStringList(values []string) string {
	quoted := make([]string, len(values))
	for i, v := range values {
		quoted[i] = quoteString(v)
	}
	return strings.Join(quoted, ", ")
}
