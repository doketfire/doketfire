package migrate

// SystemMigrations returns the ordered, checksummed migrations for tables that
// are owned by Doketfire itself. They are applied before the declarative schema
// so that user tables can reference _dk_users.
func SystemMigrations() []Migration {
	return []Migration{
		{Version: 1, Name: "auth_tables", SQL: authTablesSQL},
		{Version: 2, Name: "realtime_outbox", SQL: realtimeOutboxSQL},
	}
}

const authTablesSQL = `CREATE TABLE IF NOT EXISTS _dk_users (
	id            TEXT PRIMARY KEY,
	email         TEXT NOT NULL UNIQUE COLLATE NOCASE,
	password_hash TEXT NOT NULL,
	role          TEXT NOT NULL DEFAULT 'user',
	verified      INTEGER NOT NULL DEFAULT 0 CHECK (verified IN (0, 1)),
	created_at    INTEGER NOT NULL,
	updated_at    INTEGER NOT NULL,
	version       INTEGER NOT NULL DEFAULT 1
) STRICT;

CREATE TABLE IF NOT EXISTS _dk_sessions (
	id           TEXT PRIMARY KEY,
	user_id      TEXT NOT NULL REFERENCES _dk_users(id) ON DELETE CASCADE,
	family_id    TEXT NOT NULL,
	refresh_hash TEXT NOT NULL UNIQUE,
	expires_at   INTEGER NOT NULL,
	revoked_at   INTEGER,
	created_at   INTEGER NOT NULL,
	last_used_at INTEGER
) STRICT;

CREATE INDEX IF NOT EXISTS _dk_sessions_family_idx ON _dk_sessions (family_id);

CREATE TABLE IF NOT EXISTS _dk_api_keys (
	id           TEXT PRIMARY KEY,
	user_id      TEXT NOT NULL REFERENCES _dk_users(id) ON DELETE CASCADE,
	name         TEXT NOT NULL,
	prefix       TEXT NOT NULL UNIQUE,
	key_hash     TEXT NOT NULL UNIQUE,
	scopes       TEXT NOT NULL,
	expires_at   INTEGER,
	revoked_at   INTEGER,
	last_used_at INTEGER,
	created_at   INTEGER NOT NULL
) STRICT;

CREATE INDEX IF NOT EXISTS _dk_api_keys_user_idx ON _dk_api_keys (user_id);

CREATE TABLE IF NOT EXISTS _dk_audit (
	id         TEXT PRIMARY KEY,
	actor_id   TEXT,
	action     TEXT NOT NULL,
	target     TEXT NOT NULL,
	metadata   TEXT,
	created_at INTEGER NOT NULL
) STRICT;`

// realtimeOutboxSQL owns the transactional outbox consumed by the v1 SSE
// publisher. Triggers that populate it are generated from the schema IR, so
// only collections marked realtime: true write rows here.
const realtimeOutboxSQL = `CREATE TABLE IF NOT EXISTS _dk_changes (
	seq        INTEGER PRIMARY KEY AUTOINCREMENT,
	collection TEXT NOT NULL,
	record_id  TEXT NOT NULL,
	action     TEXT NOT NULL CHECK (action IN ('create', 'update', 'delete')),
	payload    TEXT NOT NULL,
	created_at INTEGER NOT NULL
) STRICT;

CREATE INDEX IF NOT EXISTS _dk_changes_created_at_idx ON _dk_changes (created_at);`
