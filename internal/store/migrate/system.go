package migrate

// SystemMigrations returns the ordered, checksummed migrations for tables that
// are owned by Doketfire itself. They are applied before the declarative schema
// so that user tables can reference _dk_users.
func SystemMigrations() []Migration {
	return []Migration{
		{Version: 1, Name: "auth_tables", SQL: authTablesSQL},
		{Version: 2, Name: "realtime_outbox", SQL: realtimeOutboxSQL},
		{Version: 3, Name: "file_metadata", SQL: fileMetadataSQL},
		{Version: 4, Name: "panel_settings", SQL: settingsSQL},
		{Version: 5, Name: "anonymous_users", SQL: anonymousUsersSQL, Down: anonymousUsersDownSQL},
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

// fileMetadataSQL owns the metadata index for files stored by the v1 file
// service. Blob bytes live in the configured local or S3 backend; this table
// is the transactional source of truth for lookup, quotas and checksums.
const fileMetadataSQL = `CREATE TABLE IF NOT EXISTS _dk_files (
	id            TEXT PRIMARY KEY,
	collection    TEXT NOT NULL,
	record_id     TEXT NOT NULL,
	bucket        TEXT NOT NULL DEFAULT 'default',
	name          TEXT NOT NULL,
	original_name TEXT NOT NULL,
	size          INTEGER NOT NULL CHECK (size >= 0),
	content_type  TEXT NOT NULL,
	checksum      TEXT NOT NULL,
	uploaded_by   TEXT,
	created_at    INTEGER NOT NULL
) STRICT;

CREATE INDEX IF NOT EXISTS _dk_files_owner_idx ON _dk_files (collection, record_id);
CREATE INDEX IF NOT EXISTS _dk_files_bucket_idx ON _dk_files (bucket);`

// anonymousUsersSQL allows accounts without an email or password (anonymous
// sign-in and custom-token provisioning) by rebuilding _dk_users with nullable
// email/password_hash plus an `anonymous` flag. SQLite cannot relax NOT NULL
// in place, so the table is rebuilt. Because it runs inside the migration
// transaction, PRAGMA legacy_alter_table/foreign_keys cannot be toggled, so
// the child tables _dk_sessions and _dk_api_keys are rebuilt alongside: the
// new children reference _dk_users_new, the old tables are dropped while
// nothing references _dk_users, and renaming _dk_users_new rewrites the new
// children's REFERENCES to _dk_users. Multiple NULL emails are allowed by the
// UNIQUE column (SQLite treats NULLs as distinct), which is exactly what
// email-less accounts need.
const anonymousUsersSQL = `CREATE TABLE _dk_users_new (
	id            TEXT PRIMARY KEY,
	email         TEXT UNIQUE COLLATE NOCASE,
	password_hash TEXT,
	role          TEXT NOT NULL DEFAULT 'user',
	verified      INTEGER NOT NULL DEFAULT 0 CHECK (verified IN (0, 1)),
	anonymous     INTEGER NOT NULL DEFAULT 0 CHECK (anonymous IN (0, 1)),
	created_at    INTEGER NOT NULL,
	updated_at    INTEGER NOT NULL,
	version       INTEGER NOT NULL DEFAULT 1
) STRICT;
INSERT INTO _dk_users_new (id, email, password_hash, role, verified, anonymous, created_at, updated_at, version)
	SELECT id, email, password_hash, role, verified, 0, created_at, updated_at, version
	FROM _dk_users;
CREATE TABLE _dk_sessions_new (
	id           TEXT PRIMARY KEY,
	user_id      TEXT NOT NULL REFERENCES _dk_users_new(id) ON DELETE CASCADE,
	family_id    TEXT NOT NULL,
	refresh_hash TEXT NOT NULL UNIQUE,
	expires_at   INTEGER NOT NULL,
	revoked_at   INTEGER,
	created_at   INTEGER NOT NULL,
	last_used_at INTEGER
) STRICT;
INSERT INTO _dk_sessions_new (id, user_id, family_id, refresh_hash, expires_at, revoked_at, created_at, last_used_at)
	SELECT id, user_id, family_id, refresh_hash, expires_at, revoked_at, created_at, last_used_at
	FROM _dk_sessions;
CREATE TABLE _dk_api_keys_new (
	id           TEXT PRIMARY KEY,
	user_id      TEXT NOT NULL REFERENCES _dk_users_new(id) ON DELETE CASCADE,
	name         TEXT NOT NULL,
	prefix       TEXT NOT NULL UNIQUE,
	key_hash     TEXT NOT NULL UNIQUE,
	scopes       TEXT NOT NULL,
	expires_at   INTEGER,
	revoked_at   INTEGER,
	last_used_at INTEGER,
	created_at   INTEGER NOT NULL
) STRICT;
INSERT INTO _dk_api_keys_new (id, user_id, name, prefix, key_hash, scopes, expires_at, revoked_at, last_used_at, created_at)
	SELECT id, user_id, name, prefix, key_hash, scopes, expires_at, revoked_at, last_used_at, created_at
	FROM _dk_api_keys;
DROP TABLE _dk_sessions;
DROP TABLE _dk_api_keys;
DROP TABLE _dk_users;
ALTER TABLE _dk_users_new RENAME TO _dk_users;
ALTER TABLE _dk_sessions_new RENAME TO _dk_sessions;
ALTER TABLE _dk_api_keys_new RENAME TO _dk_api_keys;
CREATE INDEX IF NOT EXISTS _dk_sessions_family_idx ON _dk_sessions (family_id);
CREATE INDEX IF NOT EXISTS _dk_api_keys_user_idx ON _dk_api_keys (user_id);`

// anonymousUsersDownSQL reverses anonymousUsersSQL. Email-less accounts
// (anonymous and custom-token provisioned) cannot return to the v1 shape, so
// they and their sessions/API keys are removed; password accounts are kept.
// Rolling back is therefore lossy for those accounts only — documented here
// and in RollbackTo's contract.
const anonymousUsersDownSQL = `CREATE TABLE _dk_users_new (
	id            TEXT PRIMARY KEY,
	email         TEXT NOT NULL UNIQUE COLLATE NOCASE,
	password_hash TEXT NOT NULL,
	role          TEXT NOT NULL DEFAULT 'user',
	verified      INTEGER NOT NULL DEFAULT 0 CHECK (verified IN (0, 1)),
	created_at    INTEGER NOT NULL,
	updated_at    INTEGER NOT NULL,
	version       INTEGER NOT NULL DEFAULT 1
) STRICT;
INSERT INTO _dk_users_new (id, email, password_hash, role, verified, created_at, updated_at, version)
	SELECT id, email, password_hash, role, verified, created_at, updated_at, version
	FROM _dk_users
	WHERE email IS NOT NULL AND password_hash IS NOT NULL;
CREATE TABLE _dk_sessions_new (
	id           TEXT PRIMARY KEY,
	user_id      TEXT NOT NULL REFERENCES _dk_users_new(id) ON DELETE CASCADE,
	family_id    TEXT NOT NULL,
	refresh_hash TEXT NOT NULL UNIQUE,
	expires_at   INTEGER NOT NULL,
	revoked_at   INTEGER,
	created_at   INTEGER NOT NULL,
	last_used_at INTEGER
) STRICT;
INSERT INTO _dk_sessions_new (id, user_id, family_id, refresh_hash, expires_at, revoked_at, created_at, last_used_at)
	SELECT id, user_id, family_id, refresh_hash, expires_at, revoked_at, created_at, last_used_at
	FROM _dk_sessions
	WHERE user_id IN (SELECT id FROM _dk_users_new);
CREATE TABLE _dk_api_keys_new (
	id           TEXT PRIMARY KEY,
	user_id      TEXT NOT NULL REFERENCES _dk_users_new(id) ON DELETE CASCADE,
	name         TEXT NOT NULL,
	prefix       TEXT NOT NULL UNIQUE,
	key_hash     TEXT NOT NULL UNIQUE,
	scopes       TEXT NOT NULL,
	expires_at   INTEGER,
	revoked_at   INTEGER,
	last_used_at INTEGER,
	created_at   INTEGER NOT NULL
) STRICT;
INSERT INTO _dk_api_keys_new (id, user_id, name, prefix, key_hash, scopes, expires_at, revoked_at, last_used_at, created_at)
	SELECT id, user_id, name, prefix, key_hash, scopes, expires_at, revoked_at, last_used_at, created_at
	FROM _dk_api_keys
	WHERE user_id IN (SELECT id FROM _dk_users_new);
DROP TABLE _dk_sessions;
DROP TABLE _dk_api_keys;
DROP TABLE _dk_users;
ALTER TABLE _dk_users_new RENAME TO _dk_users;
ALTER TABLE _dk_sessions_new RENAME TO _dk_sessions;
ALTER TABLE _dk_api_keys_new RENAME TO _dk_api_keys;
CREATE INDEX IF NOT EXISTS _dk_sessions_family_idx ON _dk_sessions (family_id);
CREATE INDEX IF NOT EXISTS _dk_api_keys_user_idx ON _dk_api_keys (user_id);`

// settingsSQL stores the mutable panel settings as a single JSON row.
const settingsSQL = `CREATE TABLE IF NOT EXISTS _dk_settings (
	id         INTEGER PRIMARY KEY CHECK (id = 1),
	data       TEXT NOT NULL,
	updated_at INTEGER NOT NULL
) STRICT;`
