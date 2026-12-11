package auth

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/oklog/ulid/v2"

	"github.com/doketfire/doketfire/internal/store"
)

// SignInAnonymous creates a guest account with no email and no password and
// issues its first token pair. It is the analogue of Firebase Authentication's
// signInAnonymously: the account can be used immediately and carries the
// "user" role, so collection rules decide what guests may do. The account
// cannot later log in with a password (Login rejects empty password hashes);
// linking it to a permanent identity is out of scope for this method.
func (s *Service) SignInAnonymous(ctx context.Context) (*AuthResult, error) {
	ms := s.now().UnixMilli()
	user := User{
		ID:        ulid.Make().String(),
		Role:      "user",
		Anonymous: true,
		CreatedAt: ms,
		UpdatedAt: ms,
		Version:   1,
	}

	var tokens Tokens
	err := store.WithTx(ctx, s.db, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO _dk_users (id, email, password_hash, role, verified, anonymous, created_at, updated_at, version)
			VALUES (?, NULL, NULL, ?, 0, 1, ?, ?, 1)`,
			user.ID, user.Role, user.CreatedAt, user.UpdatedAt,
		); err != nil {
			return fmt.Errorf("auth: insert anonymous user: %w", err)
		}
		var err error
		tokens, err = s.issueTokens(ctx, tx, user, "")
		if err != nil {
			return err
		}
		return s.insertAudit(ctx, tx, user.ID, "user.anonymous", user.ID, nil)
	})
	if err != nil {
		return nil, err
	}
	return &AuthResult{User: user, Tokens: tokens}, nil
}
