package api

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"github.com/oklog/ulid/v2"

	"github.com/doketfire/doketfire/internal/apperr"
)

// handleAdminSQL executes one raw SQL statement for superusers (the SQL
// console). It is the deliberate escape hatch behind the declarative API —
// like Bosbase's superuser SQL endpoint — for inspection and repairs that the
// REST surface cannot express. Guardrails: a single statement per call, query
// results capped at maxAdminSQLRows, a short execution timeout, parameterized
// binding through "params", and an audit row that records only the verb and
// affected/returned row count (never the SQL text, which may carry literals).
const (
	maxAdminSQLRows = 1000
	adminSQLTimeout = 10 * time.Second
)

type adminSQLRequest struct {
	SQL    string `json:"sql"`
	Query  string `json:"query,omitempty"`
	Params []any  `json:"params,omitempty"`
}

func (s *Server) handleAdminSQL(w http.ResponseWriter, r *http.Request) {
	if s.db == nil {
		s.writeError(w, r, apperr.E("api.admin.sql", apperr.CodeInternal, "database is not configured", nil))
		return
	}
	var req adminSQLRequest
	if err := s.decodeJSON(w, r, &req); err != nil {
		s.writeError(w, r, err)
		return
	}
	statement := strings.TrimSpace(req.SQL)
	if statement == "" {
		statement = strings.TrimSpace(req.Query)
	}
	if statement == "" {
		s.writeError(w, r, apperr.E("api.admin.sql", apperr.CodeValidation, "sql is required", nil).
			WithDetail("field", "sql"))
		return
	}
	statement = strings.TrimSuffix(strings.TrimSpace(statement), ";")
	if hasMultipleStatements(statement) {
		s.writeError(w, r, apperr.E("api.admin.sql", apperr.CodeValidation,
			"only a single SQL statement is allowed per call", nil).WithDetail("field", "sql"))
		return
	}

	args := make([]any, 0, len(req.Params))
	for _, param := range req.Params {
		args = append(args, normalizeSQLParam(param))
	}

	ctx, cancel := context.WithTimeout(r.Context(), adminSQLTimeout)
	defer cancel()

	verb := statementVerb(statement)
	if isQueryVerb(verb) {
		columns, rows, truncated, err := s.queryAdminSQL(ctx, statement, args)
		if err != nil {
			s.writeError(w, r, apperr.E("api.admin.sql", apperr.CodeValidation, "sql execution failed", err))
			return
		}
		s.auditAdminSQL(r, verb, int64(len(rows)))
		writeJSON(w, http.StatusOK, map[string]any{
			"columns":   columns,
			"rows":      rows,
			"truncated": truncated,
		})
		return
	}

	res, err := s.db.ExecContext(ctx, statement, args...)
	if err != nil {
		s.writeError(w, r, apperr.E("api.admin.sql", apperr.CodeValidation, "sql execution failed", err))
		return
	}
	affected, _ := res.RowsAffected()
	s.auditAdminSQL(r, verb, affected)
	writeJSON(w, http.StatusOK, map[string]any{"affected": affected})
}

func (s *Server) queryAdminSQL(ctx context.Context, statement string, args []any) ([]string, [][]any, bool, error) {
	rows, err := s.db.QueryContext(ctx, statement, args...)
	if err != nil {
		return nil, nil, false, err
	}
	defer rows.Close()

	columns, err := rows.Columns()
	if err != nil {
		return nil, nil, false, err
	}
	out := make([][]any, 0, 64)
	truncated := false
	for rows.Next() {
		if len(out) >= maxAdminSQLRows {
			truncated = true
			break
		}
		values := make([]any, len(columns))
		holders := make([]any, len(columns))
		for i := range values {
			holders[i] = &values[i]
		}
		if err := rows.Scan(holders...); err != nil {
			return nil, nil, false, err
		}
		for i, value := range values {
			if raw, ok := value.([]byte); ok {
				values[i] = string(raw)
			}
		}
		out = append(out, values)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, false, err
	}
	return columns, out, truncated, nil
}

// auditAdminSQL records the execution without the SQL text. Best-effort: the
// request log already shows the endpoint was called.
func (s *Server) auditAdminSQL(r *http.Request, verb string, count int64) {
	if s.db == nil {
		return
	}
	metadata, _ := json.Marshal(map[string]any{"verb": verb, "rows": count})
	var actor any
	if id := s.principal(r).ID; id != "" {
		actor = id
	}
	_, _ = s.db.ExecContext(r.Context(), `
		INSERT INTO _dk_audit (id, actor_id, action, target, metadata, created_at)
		VALUES (?, ?, 'admin.sql', '', ?, ?)`,
		ulid.Make().String(), actor, string(metadata), time.Now().UTC().UnixMilli(),
	)
}

// hasMultipleStatements reports whether stmt contains a semicolon outside of
// single- or double-quoted literals (a trailing semicolon was already cut).
func hasMultipleStatements(stmt string) bool {
	inSingle, inDouble := false, false
	for i := 0; i < len(stmt); i++ {
		switch stmt[i] {
		case '\'':
			if inSingle && i+1 < len(stmt) && stmt[i+1] == '\'' {
				i++ // escaped quote inside a string literal
				continue
			}
			inSingle = !inSingle
		case '"':
			inDouble = !inDouble
		case ';':
			if !inSingle && !inDouble {
				return true
			}
		}
	}
	return false
}

func statementVerb(stmt string) string {
	end := 0
	for end < len(stmt) && !strings.ContainsRune(" \t\r\n(", rune(stmt[end])) {
		end++
	}
	return strings.ToUpper(stmt[:end])
}

func isQueryVerb(verb string) bool {
	switch verb {
	case "SELECT", "WITH", "PRAGMA", "EXPLAIN", "VALUES":
		return true
	}
	return false
}

// normalizeSQLParam converts integral JSON numbers to int64 so parameterized
// integers bind as INTEGER instead of REAL.
func normalizeSQLParam(param any) any {
	if f, ok := param.(float64); ok && f == float64(int64(f)) {
		return int64(f)
	}
	return param
}
