package auth

import (
	"context"
	"crypto/subtle"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/oklog/ulid/v2"

	"github.com/doketfire/doketfire/internal/apperr"
	"github.com/doketfire/doketfire/internal/authn"
	"github.com/doketfire/doketfire/internal/store"
)

const apiKeyPrefix = "dk1_"

// CreateAPIKeyRequest is the input for a scoped API key.
type CreateAPIKeyRequest struct {
	Name   string   `json:"name"`
	Scopes []string `json:"scopes,omitempty"`
	TTL    time.Duration
}

// APIKey is the public representation of an API key.
type APIKey struct {
	ID         string   `json:"id"`
	UserID     string   `json:"user_id,omitempty"`
	Name       string   `json:"name"`
	Prefix     string   `json:"prefix"`
	Scopes     []string `json:"scopes"`
	ExpiresAt  *int64   `json:"expires_at,omitempty"`
	RevokedAt  *int64   `json:"revoked_at,omitempty"`
	LastUsedAt *int64   `json:"last_used_at,omitempty"`
	CreatedAt  int64    `json:"created_at"`
}

// CreatedAPIKey includes the plaintext token, which is shown only once.
type CreatedAPIKey struct {
	APIKey
	Token string `json:"token"`
}

// CreateAPIKey creates a scoped key for userID.
func (s *Service) CreateAPIKey(ctx context.Context, userID string, req CreateAPIKeyRequest) (*CreatedAPIKey, error) {
	name := strings.TrimSpace(req.Name)
	if name == "" || len(name) > 100 {
		return nil, apperr.E("auth.key", apperr.CodeValidation, "invalid key name", nil).
			WithDetail("field", "name")
	}
	scopes, err := normalizeScopes(req.Scopes)
	if err != nil {
		return nil, err
	}
	prefix := apiKeyPrefix + ulid.Make().String()
	secret, err := newAPIKeySecret()
	if err != nil {
		return nil, err
	}
	token := prefix + "." + secret
	data, err := json.Marshal(scopes)
	if err != nil {
		return nil, fmt.Errorf("auth: marshal scopes: %w", err)
	}

	ms := s.now().UnixMilli()
	var expiresAt any
	if req.TTL > 0 {
		expiresAt = ms + req.TTL.Milliseconds()
	}
	key := APIKey{
		ID:        ulid.Make().String(),
		UserID:    userID,
		Name:      name,
		Prefix:    prefix,
		Scopes:    scopes,
		ExpiresAt: ptrInt64(expiresAt),
		CreatedAt: ms,
	}

	err = store.WithTx(ctx, s.db, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO _dk_api_keys (id, user_id, name, prefix, key_hash, scopes, expires_at, created_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
			key.ID, userID, key.Name, key.Prefix, hashToken(token), string(data), expiresAt, key.CreatedAt,
		); err != nil {
			if isConflict(err) {
				return apperr.E("auth.key", apperr.CodeConflict, "api key already exists", err)
			}
			return fmt.Errorf("auth: insert api key: %w", err)
		}
		return s.insertAudit(ctx, tx, userID, "api_key.create", key.ID, map[string]any{"scopes": scopes})
	})
	if err != nil {
		return nil, err
	}
	return &CreatedAPIKey{APIKey: key, Token: token}, nil
}

// ListAPIKeys returns all keys owned by userID.
func (s *Service) ListAPIKeys(ctx context.Context, userID string) ([]APIKey, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, user_id, name, prefix, scopes, expires_at, revoked_at, last_used_at, created_at
		FROM _dk_api_keys WHERE user_id = ? ORDER BY created_at DESC, id DESC`, userID)
	if err != nil {
		return nil, fmt.Errorf("auth: list api keys: %w", err)
	}
	defer rows.Close()

	keys := make([]APIKey, 0, 8)
	for rows.Next() {
		key, err := scanAPIKey(rows)
		if err != nil {
			return nil, err
		}
		keys = append(keys, key)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("auth: read api keys: %w", err)
	}
	return keys, nil
}

// RevokeAPIKey revokes a key owned by userID.
func (s *Service) RevokeAPIKey(ctx context.Context, userID, id string) error {
	ms := s.now().UnixMilli()
	err := store.WithTx(ctx, s.db, func(tx *sql.Tx) error {
		result, err := tx.ExecContext(ctx, `
			UPDATE _dk_api_keys SET revoked_at = ?
			WHERE id = ? AND user_id = ? AND revoked_at IS NULL`, ms, id, userID)
		if err != nil {
			return fmt.Errorf("auth: revoke api key: %w", err)
		}
		n, err := result.RowsAffected()
		if err != nil {
			return fmt.Errorf("auth: revoke api key rows: %w", err)
		}
		if n == 0 {
			return apperr.E("auth.key", apperr.CodeNotFound, "api key not found", nil)
		}
		return s.insertAudit(ctx, tx, userID, "api_key.revoke", id, nil)
	})
	return err
}

func (s *Service) authenticateAPIKey(ctx context.Context, token string) (authn.Principal, error) {
	parts := strings.SplitN(token, ".", 2)
	if len(parts) != 2 || !strings.HasPrefix(parts[0], apiKeyPrefix) {
		return authn.Principal{}, unauthorized("invalid api key")
	}
	prefix := parts[0]
	want := hashToken(token)

	var id, userID, role, rawScopes string
	var email sql.NullString
	var expiresAt, revokedAt sql.NullInt64
	err := s.db.QueryRowContext(ctx, `
		SELECT k.id, k.user_id, u.role, u.email, k.scopes, k.expires_at, k.revoked_at
		FROM _dk_api_keys k JOIN _dk_users u ON u.id = k.user_id
		WHERE k.prefix = ?`, prefix,
	).Scan(&id, &userID, &role, &email, &rawScopes, &expiresAt, &revokedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return authn.Principal{}, unauthorized("invalid api key")
	}
	if err != nil {
		return authn.Principal{}, fmt.Errorf("auth: read api key: %w", err)
	}

	var got sql.NullString
	if err := s.db.QueryRowContext(ctx, `SELECT key_hash FROM _dk_api_keys WHERE id = ?`, id).Scan(&got); err != nil {
		return authn.Principal{}, fmt.Errorf("auth: read api key hash: %w", err)
	}
	if !got.Valid || subtle.ConstantTimeCompare([]byte(got.String), []byte(want)) != 1 {
		return authn.Principal{}, unauthorized("invalid api key")
	}
	ms := s.now().UnixMilli()
	if revokedAt.Valid || (expiresAt.Valid && expiresAt.Int64 <= ms) {
		return authn.Principal{}, unauthorized("api key is no longer valid")
	}

	var scopes []string
	if err := json.Unmarshal([]byte(rawScopes), &scopes); err != nil {
		return authn.Principal{}, fmt.Errorf("auth: decode api key scopes: %w", err)
	}
	if _, err := s.db.ExecContext(ctx, `UPDATE _dk_api_keys SET last_used_at = ? WHERE id = ?`, ms, id); err != nil {
		return authn.Principal{}, fmt.Errorf("auth: touch api key: %w", err)
	}
	return authn.Principal{
		ID:     userID,
		KeyID:  id,
		Role:   role,
		Email:  email.String,
		Scopes: scopes,
	}, nil
}

type keyScanner interface {
	Scan(dest ...any) error
}

func scanAPIKey(row keyScanner) (APIKey, error) {
	var k APIKey
	var scopes string
	var expiresAt, revokedAt, lastUsedAt sql.NullInt64
	if err := row.Scan(
		&k.ID, &k.UserID, &k.Name, &k.Prefix, &scopes,
		&expiresAt, &revokedAt, &lastUsedAt, &k.CreatedAt,
	); err != nil {
		return APIKey{}, fmt.Errorf("auth: scan api key: %w", err)
	}
	if err := json.Unmarshal([]byte(scopes), &k.Scopes); err != nil {
		return APIKey{}, fmt.Errorf("auth: decode api key scopes: %w", err)
	}
	k.ExpiresAt = nullInt64Ptr(expiresAt)
	k.RevokedAt = nullInt64Ptr(revokedAt)
	k.LastUsedAt = nullInt64Ptr(lastUsedAt)
	return k, nil
}

func normalizeScopes(raw []string) ([]string, error) {
	seen := make(map[string]struct{}, len(raw))
	out := make([]string, 0, len(raw))
	for _, scope := range raw {
		scope = strings.TrimSpace(scope)
		if scope == "" || len(scope) > 128 {
			return nil, apperr.E("auth.key", apperr.CodeValidation, "invalid scope", nil).
				WithDetail("field", "scopes")
		}
		if _, ok := seen[scope]; ok {
			continue
		}
		seen[scope] = struct{}{}
		out = append(out, scope)
	}
	slices.Sort(out)
	return out, nil
}

func ptrInt64(v any) *int64 {
	switch n := v.(type) {
	case int64:
		return &n
	default:
		return nil
	}
}

func nullInt64Ptr(v sql.NullInt64) *int64 {
	if !v.Valid {
		return nil
	}
	n := v.Int64
	return &n
}
