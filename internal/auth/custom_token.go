package auth

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/oklog/ulid/v2"

	"github.com/doketfire/doketfire/internal/apperr"
	"github.com/doketfire/doketfire/internal/authn"
	"github.com/doketfire/doketfire/internal/store"
)

// customTokenType marks single-purpose custom tokens (token_type claim). They
// are minted by a trusted backend with CreateCustomToken and exchanged once
// via ExchangeCustomToken — the analogue of Firebase Authentication's
// createCustomToken/signInWithCustomToken pair. Access-token parsing rejects
// them, so they can never be replayed as API credentials.
const customTokenType = "doketfire-custom-token"

const (
	// DefaultCustomTokenTTL is applied when CreateCustomToken gets ttl <= 0.
	DefaultCustomTokenTTL = time.Hour
	// MaxCustomTokenTTL bounds custom token lifetimes.
	MaxCustomTokenTTL     = 24 * time.Hour
	maxCustomUserIDLength = 128
	maxCustomClaims       = 32
)

// reservedCustomClaims must not be supplied by callers: the service owns them.
var reservedCustomClaims = map[string]struct{}{
	"iss": {}, "aud": {}, "sub": {}, "jti": {},
	"iat": {}, "nbf": {}, "exp": {},
	"token_type": {}, "role": {}, "email": {}, "scopes": {},
}

// registeredClaims are stripped from a custom token before its remaining
// claims are propagated into the exchanged access token.
var registeredClaims = []string{
	"iss", "aud", "sub", "jti", "iat", "nbf", "exp", "token_type",
}

// CreateCustomToken mints a short-lived custom token for userID, signed with
// the service secret. Only administrators and API-key callers (trusted
// backends) may mint; ordinary user access tokens are refused. The target
// account does not need to exist yet: ExchangeCustomToken provisions it on
// first use, mirroring Firebase custom-token uids.
func (s *Service) CreateCustomToken(ctx context.Context, caller authn.Principal, userID string, claims map[string]any, ttl time.Duration) (string, error) {
	if caller.ID == "" || (!isAdminAccount(caller.Role) && caller.KeyID == "") {
		return "", apperr.E("auth.custom_token.create", apperr.CodeForbidden,
			"only administrators and API keys can create custom tokens", nil)
	}
	uid, err := normalizeCustomUID(userID)
	if err != nil {
		return "", err
	}
	if len(claims) > maxCustomClaims {
		return "", apperr.E("auth.custom_token.create", apperr.CodeValidation,
			"too many custom claims", nil).WithDetail("field", "claims")
	}
	for key := range claims {
		if _, reserved := reservedCustomClaims[key]; reserved {
			return "", apperr.E("auth.custom_token.create", apperr.CodeValidation,
				"claim is reserved", nil).WithDetail("field", key)
		}
	}
	if ttl <= 0 {
		ttl = DefaultCustomTokenTTL
	}
	if ttl > MaxCustomTokenTTL {
		return "", apperr.E("auth.custom_token.create", apperr.CodeValidation,
			"custom token ttl exceeds the maximum", nil).WithDetail("field", "ttl")
	}

	now := s.now()
	tokenClaims := jwt.MapClaims{
		"iss":        s.cfg.Issuer,
		"aud":        jwt.ClaimStrings{s.cfg.Audience},
		"sub":        uid,
		"jti":        ulid.Make().String(),
		"token_type": customTokenType,
		"iat":        jwt.NewNumericDate(now),
		"nbf":        jwt.NewNumericDate(now),
		"exp":        jwt.NewNumericDate(now.Add(ttl)),
	}
	for key, value := range claims {
		tokenClaims[key] = value
	}

	raw, err := jwt.NewWithClaims(jwt.SigningMethodHS256, tokenClaims).SignedString(s.cfg.Secret)
	if err != nil {
		return "", fmt.Errorf("auth: sign custom token: %w", err)
	}
	if err := s.insertAudit(ctx, s.db, caller.ID, "auth.custom_token.create", uid,
		map[string]any{"ttl_seconds": int64(ttl / time.Second), "claims": len(claims)}); err != nil {
		return "", err
	}
	return raw, nil
}

// ExchangeCustomToken verifies a custom token and issues a normal token pair
// for its subject, provisioning the account (email-less, non-anonymous) when
// it does not exist yet. Non-registered claims are propagated into the access
// token so CEL rules can read them as request.auth.claims.
func (s *Service) ExchangeCustomToken(ctx context.Context, raw string) (*AuthResult, error) {
	uid, extra, err := s.parseCustomToken(raw)
	if err != nil {
		return nil, err
	}

	var result *AuthResult
	err = store.WithTx(ctx, s.db, func(tx *sql.Tx) error {
		user, err := s.userByID(ctx, tx, uid)
		provisioned := false
		if errors.Is(err, sql.ErrNoRows) {
			ms := s.now().UnixMilli()
			user = User{
				ID:        uid,
				Role:      "user",
				CreatedAt: ms,
				UpdatedAt: ms,
				Version:   1,
			}
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO _dk_users (id, email, password_hash, role, verified, anonymous, created_at, updated_at, version)
				VALUES (?, NULL, NULL, ?, 0, 0, ?, ?, 1)`,
				user.ID, user.Role, user.CreatedAt, user.UpdatedAt,
			); err != nil {
				return fmt.Errorf("auth: provision custom-token user: %w", err)
			}
			provisioned = true
		} else if err != nil {
			return err
		}

		tokens, err := s.issueTokensWithClaims(ctx, tx, user, "", extra)
		if err != nil {
			return err
		}
		if err := s.insertAudit(ctx, tx, user.ID, "auth.custom_token.exchange", user.ID,
			map[string]any{"provisioned": provisioned}); err != nil {
			return err
		}
		result = &AuthResult{User: user, Tokens: tokens}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

func (s *Service) parseCustomToken(raw string) (string, map[string]any, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", nil, unauthorized("custom token is required")
	}
	parser := jwt.NewParser(jwt.WithValidMethods([]string{jwt.SigningMethodHS256.Alg()}))
	token, err := parser.ParseWithClaims(raw, jwt.MapClaims{}, func(t *jwt.Token) (any, error) {
		if t.Method.Alg() != jwt.SigningMethodHS256.Alg() {
			return nil, errors.New("unexpected signing method")
		}
		return s.cfg.Secret, nil
	})
	if err != nil || token == nil || !token.Valid {
		return "", nil, unauthorized("invalid custom token")
	}
	claims, ok := token.Claims.(jwt.MapClaims)
	if !ok {
		return "", nil, unauthorized("invalid custom token")
	}
	if claims["token_type"] != customTokenType {
		return "", nil, unauthorized("token is not a custom token")
	}
	iss, _ := claims["iss"].(string)
	if iss != s.cfg.Issuer {
		return "", nil, unauthorized("invalid custom token")
	}
	aud, _ := claims["aud"].([]any)
	audienceOK := false
	for _, value := range aud {
		if value == s.cfg.Audience {
			audienceOK = true
		}
	}
	if !audienceOK {
		return "", nil, unauthorized("invalid custom token")
	}
	if exp, err := claims.GetExpirationTime(); err != nil || exp == nil || exp.Before(s.now()) {
		return "", nil, unauthorized("custom token expired")
	}
	subject, _ := claims["sub"].(string)
	uid, err := normalizeCustomUID(subject)
	if err != nil {
		return "", nil, unauthorized("invalid custom token subject")
	}

	extra := make(map[string]any, len(claims))
	for key, value := range claims {
		if !slices.Contains(registeredClaims, key) {
			extra[key] = value
		}
	}
	if len(extra) == 0 {
		extra = nil
	}
	return uid, extra, nil
}

func normalizeCustomUID(uid string) (string, error) {
	uid = strings.TrimSpace(uid)
	if uid == "" || len(uid) > maxCustomUserIDLength {
		return "", apperr.E("auth.custom_token", apperr.CodeValidation,
			"user id must be between 1 and 128 characters", nil).WithDetail("field", "uid")
	}
	return uid, nil
}
