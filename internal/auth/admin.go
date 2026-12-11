package auth

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/doketfire/doketfire/internal/apperr"
	"github.com/doketfire/doketfire/internal/store"
)

// Session is the administrative view of a refresh-token session. Only the
// metadata is exposed; refresh hashes never leave the database.
type Session struct {
	ID         string `json:"id"`
	Kind       string `json:"kind"`
	Collection string `json:"collection,omitempty"`
	UserID     string `json:"userId"`
	Email      string `json:"email"`
	Role       string `json:"role"`
	Family     string `json:"family"`
	CreatedAt  int64  `json:"createdAt"`
	ExpiresAt  int64  `json:"expiresAt"`
	RevokedAt  *int64 `json:"revokedAt,omitempty"`
	LastUsedAt *int64 `json:"lastUsedAt,omitempty"`
	Used       bool   `json:"used"`
}

// RevokeFilter selects the sessions to revoke. Exactly one field must be set:
// Family revokes a token family, UserID revokes every session of one user and
// All revokes every active session.
type RevokeFilter struct {
	Family string
	UserID string
	All    bool
}

// ListUsers returns every account, newest first.
func (s *Service) ListUsers(ctx context.Context) ([]User, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, email, role, verified, anonymous, created_at, updated_at, version
		FROM _dk_users
		ORDER BY created_at DESC, id DESC`)
	if err != nil {
		return nil, fmt.Errorf("auth: list users: %w", err)
	}
	defer rows.Close()

	users := make([]User, 0, 16)
	for rows.Next() {
		var user User
		var email sql.NullString
		var anonymous int64
		if err := rows.Scan(
			&user.ID, &email, &user.Role, &user.Verified, &anonymous,
			&user.CreatedAt, &user.UpdatedAt, &user.Version,
		); err != nil {
			return nil, fmt.Errorf("auth: scan user: %w", err)
		}
		user.Email = email.String
		user.Anonymous = anonymous != 0
		users = append(users, user)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("auth: list users: %w", err)
	}
	return users, nil
}

// ListSessions returns session metadata. kind filters by principal class:
// "admin" (admin/superuser roles), "user" (any other role) or "" for all.
func (s *Service) ListSessions(ctx context.Context, kind string, limit int) ([]Session, error) {
	if limit <= 0 {
		limit = 100
	}
	if limit > 1000 {
		limit = 1000
	}
	kind = strings.TrimSpace(kind)
	if kind != "" && kind != "admin" && kind != "user" {
		return nil, apperr.E("auth.sessions", apperr.CodeValidation, "invalid session kind", nil).
			WithDetail("field", "kind")
	}

	rows, err := s.db.QueryContext(ctx, `
		SELECT s.id, s.user_id, u.email, u.role, s.family_id,
		       s.created_at, s.expires_at, s.revoked_at, s.last_used_at
		FROM _dk_sessions s
		JOIN _dk_users u ON u.id = s.user_id
		WHERE ? = ''
		   OR (? = 'admin' AND u.role IN ('admin', 'superuser'))
		   OR (? = 'user' AND u.role NOT IN ('admin', 'superuser'))
		ORDER BY s.created_at DESC, s.id DESC
		LIMIT ?`,
		kind, kind, kind, limit)
	if err != nil {
		return nil, fmt.Errorf("auth: list sessions: %w", err)
	}
	defer rows.Close()

	out := make([]Session, 0, limit)
	for rows.Next() {
		var (
			session   Session
			email     sql.NullString // email-less accounts (anonymous/custom tokens) have NULL
			revokedAt sql.NullInt64
			lastUsed  sql.NullInt64
		)
		if err := rows.Scan(
			&session.ID, &session.UserID, &email, &session.Role,
			&session.Family, &session.CreatedAt, &session.ExpiresAt,
			&revokedAt, &lastUsed,
		); err != nil {
			return nil, fmt.Errorf("auth: scan session: %w", err)
		}
		session.Email = email.String
		if revokedAt.Valid {
			value := revokedAt.Int64
			session.RevokedAt = &value
		}
		if lastUsed.Valid {
			value := lastUsed.Int64
			session.LastUsedAt = &value
			session.Used = value > session.CreatedAt
		}
		session.Kind = "user"
		if session.Role == "admin" || session.Role == "superuser" {
			session.Kind = "admin"
		}
		out = append(out, session)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("auth: list sessions: %w", err)
	}
	return out, nil
}

// RevokeSessions revokes matching active sessions and returns how many were
// affected.
func (s *Service) RevokeSessions(ctx context.Context, filter RevokeFilter) (int64, error) {
	ms := s.now().UnixMilli()
	var (
		result sql.Result
		err    error
	)
	switch {
	case filter.Family != "":
		result, err = s.db.ExecContext(ctx, `
			UPDATE _dk_sessions SET revoked_at = ?
			WHERE family_id = ? AND revoked_at IS NULL`, ms, filter.Family)
	case filter.UserID != "":
		result, err = s.db.ExecContext(ctx, `
			UPDATE _dk_sessions SET revoked_at = ?
			WHERE user_id = ? AND revoked_at IS NULL`, ms, filter.UserID)
	case filter.All:
		result, err = s.db.ExecContext(ctx, `
			UPDATE _dk_sessions SET revoked_at = ?
			WHERE revoked_at IS NULL`, ms)
	default:
		return 0, apperr.E("auth.revoke_sessions", apperr.CodeValidation, "revoke filter is required", nil)
	}
	if err != nil {
		return 0, fmt.Errorf("auth: revoke sessions: %w", err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("auth: revoke sessions: %w", err)
	}
	return affected, nil
}

// SetPassword replaces a user's password and revokes every active refresh
// session in the same transaction.
func (s *Service) SetPassword(ctx context.Context, id, password string) error {
	id = strings.TrimSpace(id)
	if id == "" {
		return apperr.E("auth.set_password", apperr.CodeValidation, "user id is required", nil)
	}
	if err := ValidatePassword(password); err != nil {
		return apperr.E("auth.set_password", apperr.CodeValidation, err.Error(), err).
			WithDetail("field", "password")
	}
	hash, err := HashPassword(password, s.cfg.Argon2)
	if err != nil {
		return fmt.Errorf("auth: hash password: %w", err)
	}
	ms := s.now().UnixMilli()
	err = store.WithTx(ctx, s.db, func(tx *sql.Tx) error {
		result, err := tx.ExecContext(ctx, `
			UPDATE _dk_users
			SET password_hash = ?, updated_at = ?, version = version + 1
			WHERE id = ?`, hash, ms, id)
		if err != nil {
			return fmt.Errorf("auth: update password: %w", err)
		}
		affected, err := result.RowsAffected()
		if err != nil {
			return fmt.Errorf("auth: update password: %w", err)
		}
		if affected == 0 {
			return apperr.E("auth.set_password", apperr.CodeNotFound, "user not found", nil)
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE _dk_sessions SET revoked_at = ?
			WHERE user_id = ? AND revoked_at IS NULL`, ms, id); err != nil {
			return fmt.Errorf("auth: revoke user sessions: %w", err)
		}
		return s.insertAudit(ctx, tx, id, "user.password", id, nil)
	})
	if err != nil {
		return err
	}
	return nil
}

// UserPatch is the mutable subset of an account used by the admin panel.
// Nil fields are left untouched.
type UserPatch struct {
	Email    *string
	Role     *string
	Verified *bool
	Password *string
}

// UpdateUser applies an administrative patch to an account. Changing the
// password or the role revokes every active refresh session so cached tokens
// cannot keep stale privileges.
func (s *Service) UpdateUser(ctx context.Context, id string, patch UserPatch) (*User, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return nil, apperr.E("auth.update_user", apperr.CodeValidation, "user id is required", nil)
	}
	current, err := s.GetUser(ctx, id)
	if err != nil {
		return nil, err
	}

	email := current.Email
	if patch.Email != nil {
		email, err = normalizeEmail(*patch.Email)
		if err != nil {
			return nil, err
		}
	}
	role := current.Role
	if patch.Role != nil {
		role = strings.TrimSpace(*patch.Role)
		if role == "" {
			return nil, apperr.E("auth.update_user", apperr.CodeValidation, "role is required", nil).
				WithDetail("field", "role")
		}
	}
	verified := current.Verified
	if patch.Verified != nil {
		verified = *patch.Verified
	}

	hash := ""
	passwordChanged := false
	if patch.Password != nil {
		if err := ValidatePassword(*patch.Password); err != nil {
			return nil, apperr.E("auth.update_user", apperr.CodeValidation, err.Error(), err).
				WithDetail("field", "password")
		}
		hash, err = HashPassword(*patch.Password, s.cfg.Argon2)
		if err != nil {
			return nil, fmt.Errorf("auth: hash password: %w", err)
		}
		passwordChanged = true
	}

	roleChanged := role != current.Role
	if roleChanged && isAdminAccount(current.Role) && !isAdminAccount(role) {
		count, err := s.CountAdmins(ctx)
		if err != nil {
			return nil, err
		}
		if count <= 1 {
			return nil, apperr.E("auth.update_user", apperr.CodeConflict,
				"at least one superuser is required", nil)
		}
	}

	ms := s.now().UnixMilli()
	verifiedValue := int64(0)
	if verified {
		verifiedValue = 1
	}
	err = store.WithTx(ctx, s.db, func(tx *sql.Tx) error {
		var (
			result sql.Result
			err    error
		)
		if passwordChanged {
			result, err = tx.ExecContext(ctx, `
				UPDATE _dk_users
				SET email = ?, role = ?, verified = ?, password_hash = ?,
				    updated_at = ?, version = version + 1
				WHERE id = ?`, email, role, verifiedValue, hash, ms, id)
		} else {
			result, err = tx.ExecContext(ctx, `
				UPDATE _dk_users
				SET email = ?, role = ?, verified = ?, updated_at = ?, version = version + 1
				WHERE id = ?`, email, role, verifiedValue, ms, id)
		}
		if err != nil {
			if isConflict(err) {
				return apperr.E("auth.update_user", apperr.CodeConflict, "email is already registered", err).
					WithDetail("field", "email")
			}
			return fmt.Errorf("auth: update user: %w", err)
		}
		affected, err := result.RowsAffected()
		if err != nil {
			return fmt.Errorf("auth: update user: %w", err)
		}
		if affected == 0 {
			return apperr.E("auth.update_user", apperr.CodeNotFound, "user not found", nil)
		}
		if passwordChanged || roleChanged {
			if _, err := tx.ExecContext(ctx, `
				UPDATE _dk_sessions SET revoked_at = ?
				WHERE user_id = ? AND revoked_at IS NULL`, ms, id); err != nil {
				return fmt.Errorf("auth: revoke user sessions: %w", err)
			}
		}
		metadata := map[string]any{"email": email, "role": role, "verified": verified}
		if passwordChanged {
			metadata["password"] = "changed"
		}
		return s.insertAudit(ctx, tx, id, "user.update", id, metadata)
	})
	if err != nil {
		return nil, err
	}
	return s.GetUser(ctx, id)
}

func isAdminAccount(role string) bool {
	return role == "admin" || role == "superuser"
}

// DeleteUser removes an account. Sessions, API keys and file ownership rows
// cascade where the schema declares it; callers must protect the last admin.
func (s *Service) DeleteUser(ctx context.Context, id string) error {
	id = strings.TrimSpace(id)
	if id == "" {
		return apperr.E("auth.delete_user", apperr.CodeValidation, "user id is required", nil)
	}
	err := store.WithTx(ctx, s.db, func(tx *sql.Tx) error {
		result, err := tx.ExecContext(ctx, `DELETE FROM _dk_users WHERE id = ?`, id)
		if err != nil {
			return fmt.Errorf("auth: delete user: %w", err)
		}
		affected, err := result.RowsAffected()
		if err != nil {
			return fmt.Errorf("auth: delete user: %w", err)
		}
		if affected == 0 {
			return apperr.E("auth.delete_user", apperr.CodeNotFound, "user not found", nil)
		}
		return s.insertAudit(ctx, tx, id, "user.delete", id, nil)
	})
	return err
}

// CountAdmins returns the number of accounts with an administrative role.
func (s *Service) CountAdmins(ctx context.Context) (int64, error) {
	var count int64
	err := s.db.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM _dk_users WHERE role IN ('admin', 'superuser')`).Scan(&count)
	if err != nil {
		return 0, fmt.Errorf("auth: count admins: %w", err)
	}
	return count, nil
}

// GetUserByEmail is used by the admin API to explain conflicts before creating
// an account.
func (s *Service) GetUserByEmail(ctx context.Context, email string) (*User, error) {
	user, err := s.userByEmail(ctx, s.db, email)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, apperr.E("auth.user", apperr.CodeNotFound, "user not found", nil)
	}
	if err != nil {
		return nil, err
	}
	return &user, nil
}
