package auth

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	"github.com/doketfire/doketfire/internal/apperr"
	"github.com/doketfire/doketfire/internal/store"
)

// OwnSession is the self-service view of one refresh-token session. It uses
// the public snake_case shape (unlike the camelCase admin Session) and never
// exposes refresh-token material. There is deliberately no "current" flag:
// access tokens carry a jti that is not linked to session rows, so the
// server cannot tell which listed session minted the caller's access token.
type OwnSession struct {
	ID         string `json:"id"`
	Family     string `json:"family_id"`
	CreatedAt  int64  `json:"created_at"`
	ExpiresAt  int64  `json:"expires_at"`
	LastUsedAt *int64 `json:"last_used_at,omitempty"`
}

// ListOwnSessions returns the caller's active (not revoked, not expired)
// sessions, newest first, capped at 100.
func (s *Service) ListOwnSessions(ctx context.Context, userID string) ([]OwnSession, error) {
	userID = strings.TrimSpace(userID)
	if userID == "" {
		return nil, apperr.E("auth.sessions", apperr.CodeValidation, "user id is required", nil)
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, family_id, created_at, expires_at, last_used_at
		FROM _dk_sessions
		WHERE user_id = ? AND revoked_at IS NULL AND expires_at > ?
		ORDER BY created_at DESC, id DESC
		LIMIT 100`, userID, s.now().UnixMilli())
	if err != nil {
		return nil, fmt.Errorf("auth: list own sessions: %w", err)
	}
	defer rows.Close()

	out := make([]OwnSession, 0, 8)
	for rows.Next() {
		var session OwnSession
		var lastUsed sql.NullInt64
		if err := rows.Scan(&session.ID, &session.Family, &session.CreatedAt, &session.ExpiresAt, &lastUsed); err != nil {
			return nil, fmt.Errorf("auth: scan own session: %w", err)
		}
		if lastUsed.Valid {
			value := lastUsed.Int64
			session.LastUsedAt = &value
		}
		out = append(out, session)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("auth: list own sessions: %w", err)
	}
	return out, nil
}

// RevokeOwnSession revokes one of the caller's sessions. Ownership is part
// of the UPDATE, so revoking someone else's session id is indistinguishable
// from an unknown id (404 and no side effects).
func (s *Service) RevokeOwnSession(ctx context.Context, userID, sessionID string) error {
	userID = strings.TrimSpace(userID)
	sessionID = strings.TrimSpace(sessionID)
	if userID == "" || sessionID == "" {
		return apperr.E("auth.sessions.revoke", apperr.CodeValidation, "user id and session id are required", nil)
	}
	ms := s.now().UnixMilli()
	return store.WithTx(ctx, s.db, func(tx *sql.Tx) error {
		result, err := tx.ExecContext(ctx, `
			UPDATE _dk_sessions SET revoked_at = ?
			WHERE id = ? AND user_id = ? AND revoked_at IS NULL`, ms, sessionID, userID)
		if err != nil {
			return fmt.Errorf("auth: revoke own session: %w", err)
		}
		affected, err := result.RowsAffected()
		if err != nil {
			return fmt.Errorf("auth: revoke own session: %w", err)
		}
		if affected == 0 {
			return apperr.E("auth.sessions.revoke", apperr.CodeNotFound, "session not found", nil)
		}
		return s.insertAudit(ctx, tx, userID, "auth.session.revoke", sessionID, map[string]any{"session_id": sessionID})
	})
}

// RevokeAllOwnSessions revokes every active session of the caller ("sign
// out everywhere"). Already-issued access tokens remain valid until their
// short expiry; refresh is cut off immediately.
func (s *Service) RevokeAllOwnSessions(ctx context.Context, userID string) (int64, error) {
	userID = strings.TrimSpace(userID)
	if userID == "" {
		return 0, apperr.E("auth.sessions.revoke_all", apperr.CodeValidation, "user id is required", nil)
	}
	ms := s.now().UnixMilli()
	var revoked int64
	err := store.WithTx(ctx, s.db, func(tx *sql.Tx) error {
		result, err := tx.ExecContext(ctx, `
			UPDATE _dk_sessions SET revoked_at = ?
			WHERE user_id = ? AND revoked_at IS NULL`, ms, userID)
		if err != nil {
			return fmt.Errorf("auth: revoke all own sessions: %w", err)
		}
		revoked, err = result.RowsAffected()
		if err != nil {
			return fmt.Errorf("auth: revoke all own sessions: %w", err)
		}
		return s.insertAudit(ctx, tx, userID, "auth.sessions.revoke_all", userID, map[string]any{"revoked": revoked})
	})
	if err != nil {
		return 0, err
	}
	return revoked, nil
}
