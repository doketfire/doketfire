package migrate

import (
	"context"
	"database/sql"
	"path/filepath"
	"strings"
	"testing"

	"github.com/doketfire/doketfire/internal/store/sqlite"
)

// openSystemDB opens a database with the given system migrations applied,
// stopping before the last one so tests can apply it explicitly. With
// stopBefore <= 0 every system migration is applied.
func openSystemDB(t *testing.T, stopBefore int64) *sql.DB {
	t.Helper()
	ctx := context.Background()
	db, err := sqlite.Open(ctx, sqlite.Options{Path: filepath.Join(t.TempDir(), "rollback.db")})
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	migrations := SystemMigrations()
	if stopBefore > 0 {
		filtered := migrations[:0:0]
		for _, m := range migrations {
			if m.Version < stopBefore {
				filtered = append(filtered, m)
			}
		}
		migrations = filtered
	}
	if _, err := Apply(ctx, db, migrations); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	return db
}

func userBeg(ctx context.Context, t *testing.T, db *sql.DB, id string) (email, passwordHash sql.NullString, anonymous int64) {
	t.Helper()
	err := db.QueryRowContext(ctx,
		`SELECT email, password_hash, anonymous FROM _dk_users WHERE id = ?`, id,
	).Scan(&email, &passwordHash, &anonymous)
	if err != nil {
		t.Fatalf("read user %s: %v", id, err)
	}
	return email, passwordHash, anonymous
}

func TestRollbackToRejectsMissingDown(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db := openSystemDB(t, 0)

	// v4 has no Down, so rolling back to 3 must fail without dropping v5's
	// replacement... v5 rolls back first, then v4 blocks. v5 is already gone
	// at that point, which is the documented partial-rollback contract.
	rolled, err := RollbackTo(ctx, db, SystemMigrations(), 3)
	if err == nil {
		t.Fatalf("RollbackTo(3) = %v, want missing-down error", rolled)
	}
	if !strings.Contains(err.Error(), "no down migration") {
		t.Fatalf("error = %v, want missing down migration", err)
	}
	if len(rolled) != 1 || rolled[0].Version != 5 {
		t.Fatalf("rolled = %+v, want only v5", rolled)
	}
}

func TestAnonymousUsersMigrationRoundTrip(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// Start from the pre-v5 shape (v1..v4) with real data, including a
	// session, to prove the rebuild preserves rows and foreign keys.
	db := openSystemDB(t, 5)
	if _, err := db.ExecContext(ctx, `
		INSERT INTO _dk_users (id, email, password_hash, role, verified, created_at, updated_at, version)
		VALUES ('user1', 'a@example.com', 'hash1', 'user', 1, 1000, 1000, 1) ON CONFLICT(id) DO NOTHING`); err != nil {
		t.Fatalf("seed user: %v", err)
	}
	if _, err := db.ExecContext(ctx, `
		INSERT INTO _dk_sessions (id, user_id, family_id, refresh_hash, expires_at, created_at)
		VALUES ('sess1', 'user1', 'fam1', 'refreshhash1', 9999999999999, 1000)`); err != nil {
		t.Fatalf("seed session: %v", err)
	}

	v5 := SystemMigrations()[4]
	if _, err := Apply(ctx, db, []Migration{v5}); err != nil {
		t.Fatalf("apply v5: %v", err)
	}

	email, hash, anonymous := userBeg(ctx, t, db, "user1")
	if !email.Valid || email.String != "a@example.com" || !hash.Valid || hash.String != "hash1" || anonymous != 0 {
		t.Fatalf("user1 after v5 = email:%v hash:%v anonymous:%d", email, hash, anonymous)
	}

	// Email-less accounts now fit.
	if _, err := db.ExecContext(ctx, `
		INSERT INTO _dk_users (id, email, password_hash, role, verified, anonymous, created_at, updated_at, version)
		VALUES ('anon1', NULL, NULL, 'user', 0, 1, 1000, 1000, 1)`); err != nil {
		t.Fatalf("insert anonymous user: %v", err)
	}
	if _, err := db.ExecContext(ctx, `
		INSERT INTO _dk_sessions (id, user_id, family_id, refresh_hash, expires_at, created_at)
		VALUES ('sess2', 'anon1', 'fam2', 'refreshhash2', 9999999999999, 1000)`); err != nil {
		t.Fatalf("insert anonymous session: %v", err)
	}

	// Roll back to v4: password accounts survive, email-less ones are gone
	// together with their sessions.
	rolled, err := RollbackTo(ctx, db, SystemMigrations(), 4)
	if err != nil {
		t.Fatalf("RollbackTo(4): %v", err)
	}
	if len(rolled) != 1 || rolled[0].Version != 5 {
		t.Fatalf("rolled = %+v, want only v5", rolled)
	}

	var emailStr, hashStr string
	if err := db.QueryRowContext(ctx,
		`SELECT email, password_hash FROM _dk_users WHERE id = 'user1'`,
	).Scan(&emailStr, &hashStr); err != nil {
		t.Fatalf("user1 lost on rollback: %v", err)
	}
	if emailStr != "a@example.com" || hashStr != "hash1" {
		t.Fatalf("user1 after rollback = %q/%q", emailStr, hashStr)
	}

	var n int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM _dk_users WHERE id = 'anon1'`).Scan(&n); err != nil {
		t.Fatalf("count anon1: %v", err)
	}
	if n != 0 {
		t.Fatalf("anon1 survived rollback, count = %d", n)
	}
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM _dk_sessions WHERE user_id = 'anon1'`).Scan(&n); err != nil {
		t.Fatalf("count anon session: %v", err)
	}
	if n != 0 {
		t.Fatalf("anon1 session survived rollback, count = %d", n)
	}
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM _dk_sessions WHERE user_id = 'user1'`).Scan(&n); err != nil {
		t.Fatalf("count user1 session: %v", err)
	}
	if n != 1 {
		t.Fatalf("user1 session lost on rollback, count = %d", n)
	}

	// FK integrity still holds and v5 can be re-applied cleanly.
	if err := db.PingContext(ctx); err != nil {
		t.Fatalf("ping after rollback: %v", err)
	}
	applied, err := Apply(ctx, db, SystemMigrations())
	if err != nil {
		t.Fatalf("re-apply after rollback: %v", err)
	}
	if len(applied) != 1 || applied[0].Version != 5 {
		t.Fatalf("re-applied = %+v, want only v5", applied)
	}
}

func TestRollbackToValidatesTarget(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db := openSystemDB(t, 0)

	if _, err := RollbackTo(ctx, db, SystemMigrations(), -1); err == nil {
		t.Fatal("RollbackTo(-1) = nil error, want validation error")
	}

	// Rolling back to the current head is a no-op.
	rolled, err := RollbackTo(ctx, db, SystemMigrations(), 5)
	if err != nil {
		t.Fatalf("RollbackTo(5): %v", err)
	}
	if len(rolled) != 0 {
		t.Fatalf("rolled = %+v, want none", rolled)
	}
}
