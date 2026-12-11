package auth

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/oklog/ulid/v2"

	"github.com/doketfire/doketfire/internal/apperr"
	"github.com/doketfire/doketfire/internal/authn"
)

type accessClaims struct {
	jwt.RegisteredClaims
	Role      string         `json:"role,omitempty"`
	Email     string         `json:"email,omitempty"`
	Scopes    []string       `json:"scopes,omitempty"`
	Claims    map[string]any `json:"claims,omitempty"`
	TokenType string         `json:"token_type,omitempty"`
	NewEmail  string         `json:"new_email,omitempty"`
}

// Tokens is the response returned by register, login and refresh.
type Tokens struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	TokenType    string `json:"token_type"`
	ExpiresIn    int64  `json:"expires_in"`
}

func (s *Service) signAccessToken(user User, scopes []string) (string, int64, error) {
	return s.signAccessTokenWithClaims(user, scopes, nil)
}

// signAccessTokenWithClaims additionally embeds caller-supplied claims (from a
// custom token exchange) so policy rules can read them as request.auth.claims.
func (s *Service) signAccessTokenWithClaims(user User, scopes []string, extra map[string]any) (string, int64, error) {
	now := s.now()
	expires := now.Add(s.cfg.AccessTTL)
	claims := accessClaims{
		RegisteredClaims: jwt.RegisteredClaims{
			Issuer:    s.cfg.Issuer,
			Audience:  jwt.ClaimStrings{s.cfg.Audience},
			Subject:   user.ID,
			ID:        ulid.Make().String(),
			IssuedAt:  jwt.NewNumericDate(now),
			NotBefore: jwt.NewNumericDate(now),
			ExpiresAt: jwt.NewNumericDate(expires),
		},
		Role:   user.Role,
		Email:  user.Email,
		Scopes: scopes,
		Claims: extra,
	}
	raw, err := jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString(s.cfg.Secret)
	if err != nil {
		return "", 0, fmt.Errorf("auth: sign access token: %w", err)
	}
	return raw, int64(s.cfg.AccessTTL / time.Second), nil
}

func (s *Service) parseAccessToken(raw string) (authn.Principal, error) {
	var zero authn.Principal
	parser := jwt.NewParser(jwt.WithValidMethods([]string{jwt.SigningMethodHS256.Alg()}))
	token, err := parser.ParseWithClaims(raw, &accessClaims{}, func(t *jwt.Token) (any, error) {
		if t.Method.Alg() != jwt.SigningMethodHS256.Alg() {
			return nil, errors.New("unexpected signing method")
		}
		return s.cfg.Secret, nil
	})
	if err != nil || token == nil || !token.Valid {
		return zero, unauthorized("invalid access token")
	}
	claims, ok := token.Claims.(*accessClaims)
	if !ok || claims.Subject == "" {
		return zero, unauthorized("invalid access token")
	}
	if claims.TokenType != "" {
		// Single-purpose tokens (custom tokens, password-reset and
		// verification tokens) share the signing secret but are never
		// accepted as access tokens; each must go through its own endpoint.
		return zero, unauthorized("single-purpose token cannot be used as an access token")
	}
	if claims.Issuer != s.cfg.Issuer || !slices.Contains(claims.Audience, s.cfg.Audience) {
		return zero, unauthorized("invalid access token")
	}
	if claims.ExpiresAt == nil || claims.ExpiresAt.Before(s.now()) {
		return zero, unauthorized("access token expired")
	}
	return authn.Principal{
		ID:     claims.Subject,
		Role:   claims.Role,
		Email:  claims.Email,
		Scopes: append([]string(nil), claims.Scopes...),
		Claims: claims.Claims,
	}, nil
}

func newRefreshToken() (string, string, error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", "", fmt.Errorf("auth: generate refresh token: %w", err)
	}
	raw := base64.RawURLEncoding.EncodeToString(buf)
	return raw, hashToken(raw), nil
}

func newAPIKeySecret() (string, error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("auth: generate api key: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

func hashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

func bearerToken(header string) (string, bool) {
	parts := strings.Fields(header)
	if len(parts) != 2 || !strings.EqualFold(parts[0], "Bearer") {
		return "", false
	}
	return parts[1], true
}

func unauthorized(message string) error {
	return apperr.E("auth", apperr.CodeUnauthorized, message, nil)
}
