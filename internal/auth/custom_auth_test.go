package auth

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/doketfire/doketfire/internal/authn"
)

func TestSignInAnonymous(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	svc := newTestService(t, openAuthDB(t), Config{})

	result, err := svc.SignInAnonymous(ctx)
	if err != nil {
		t.Fatalf("SignInAnonymous: %v", err)
	}
	if !result.User.Anonymous || result.User.Email != "" || result.User.Role != "user" {
		t.Fatalf("anonymous user = %+v", result.User)
	}
	if result.Tokens.AccessToken == "" || result.Tokens.RefreshToken == "" {
		t.Fatalf("tokens = %+v", result.Tokens)
	}

	principal, err := svc.Authenticate(bearer(result.Tokens.AccessToken))
	if err != nil {
		t.Fatalf("Authenticate: %v", err)
	}
	if principal.ID != result.User.ID {
		t.Fatalf("principal = %+v, want sub %s", principal, result.User.ID)
	}

	// The reloaded record keeps the flag and the empty email.
	reloaded, err := svc.GetUser(ctx, result.User.ID)
	if err != nil {
		t.Fatalf("GetUser: %v", err)
	}
	if !reloaded.Anonymous || reloaded.Email != "" {
		t.Fatalf("reloaded = %+v", reloaded)
	}

	// Anonymous accounts have no password to guess.
	if _, err := svc.Login(ctx, LoginRequest{Email: "anon@example.com", Password: "whatever123"}); err == nil {
		t.Fatal("password login for anonymous account succeeded")
	}

	// Refresh rotation works for the guest session as well.
	tokens, err := svc.Refresh(ctx, result.Tokens.RefreshToken)
	if err != nil {
		t.Fatalf("Refresh: %v", err)
	}
	if tokens.AccessToken == "" {
		t.Fatal("refresh returned no access token")
	}
}

func TestCustomTokenRoundTrip(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	svc := newTestService(t, openAuthDB(t), Config{})
	admin := authn.Principal{ID: "admin1", Role: "admin"}

	raw, err := svc.CreateCustomToken(ctx, admin, "external-42",
		map[string]any{"tenant": "acme", "tier": "pro"}, 0)
	if err != nil {
		t.Fatalf("CreateCustomToken: %v", err)
	}
	if raw == "" {
		t.Fatal("empty custom token")
	}

	// A custom token must not work as an access token.
	if _, err := svc.Authenticate(bearer(raw)); err == nil {
		t.Fatal("custom token accepted as access token")
	}

	result, err := svc.ExchangeCustomToken(ctx, raw)
	if err != nil {
		t.Fatalf("ExchangeCustomToken: %v", err)
	}
	if result.User.ID != "external-42" || result.User.Anonymous || result.User.Email != "" {
		t.Fatalf("provisioned user = %+v", result.User)
	}

	principal, err := svc.Authenticate(bearer(result.Tokens.AccessToken))
	if err != nil {
		t.Fatalf("Authenticate exchanged token: %v", err)
	}
	if principal.ID != "external-42" {
		t.Fatalf("principal = %+v", principal)
	}
	if principal.Claims["tenant"] != "acme" || principal.Claims["tier"] != "pro" {
		t.Fatalf("claims = %+v, want propagated custom claims", principal.Claims)
	}

	// Exchanging again reuses the provisioned account.
	again, err := svc.ExchangeCustomToken(ctx, raw)
	if err != nil {
		t.Fatalf("second ExchangeCustomToken: %v", err)
	}
	if again.User.ID != result.User.ID || again.User.CreatedAt != result.User.CreatedAt {
		t.Fatalf("second exchange = %+v, want same account", again.User)
	}
}

func TestCustomTokenAuthorizationAndValidation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	svc := newTestService(t, openAuthDB(t), Config{})

	plainUser := authn.Principal{ID: "u1", Role: "user"}
	if _, err := svc.CreateCustomToken(ctx, plainUser, "x", nil, 0); err == nil {
		t.Fatal("plain user token minted a custom token")
	}
	if _, err := svc.CreateCustomToken(ctx, authn.Principal{}, "x", nil, 0); err == nil {
		t.Fatal("anonymous principal minted a custom token")
	}

	admin := authn.Principal{ID: "admin1", Role: "admin"}
	if _, err := svc.CreateCustomToken(ctx, admin, "x", map[string]any{"role": "admin"}, 0); err == nil {
		t.Fatal("reserved claim accepted")
	}
	if _, err := svc.CreateCustomToken(ctx, admin, "", nil, 0); err == nil {
		t.Fatal("empty uid accepted")
	}
	if _, err := svc.CreateCustomToken(ctx, admin, strings.Repeat("a", 129), nil, 0); err == nil {
		t.Fatal("overlong uid accepted")
	}
	if _, err := svc.CreateCustomToken(ctx, admin, "x", nil, 48*time.Hour); err == nil {
		t.Fatal("48h ttl accepted")
	}

	// API-key callers may mint.
	keyCaller := authn.Principal{ID: "owner1", KeyID: "key1", Role: "user"}
	raw, err := svc.CreateCustomToken(ctx, keyCaller, "via-key", nil, time.Minute)
	if err != nil {
		t.Fatalf("API key caller CreateCustomToken: %v", err)
	}
	if _, err := svc.ExchangeCustomToken(ctx, raw); err != nil {
		t.Fatalf("exchange via-key token: %v", err)
	}
}

func TestCustomTokenRejectsAccessAndExpiredTokens(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	svc := newTestService(t, openAuthDB(t), Config{})
	admin := authn.Principal{ID: "admin1", Role: "admin"}

	// A normal access token is not a custom token.
	reg, err := svc.Register(ctx, RegisterRequest{Email: "real@example.com", Password: "correct horse battery"})
	if err != nil {
		t.Fatalf("Register: %v", err)
	}
	if _, err := svc.ExchangeCustomToken(ctx, reg.Tokens.AccessToken); err == nil {
		t.Fatal("access token accepted as custom token")
	}

	// Neither is garbage.
	if _, err := svc.ExchangeCustomToken(ctx, "not-a-jwt"); err == nil {
		t.Fatal("garbage accepted as custom token")
	}

	// Expired custom tokens fail.
	raw, err := svc.CreateCustomToken(ctx, admin, "will-expire", nil, time.Minute)
	if err != nil {
		t.Fatalf("CreateCustomToken: %v", err)
	}
	parsed, _, err := new(jwt.Parser).ParseUnverified(raw, jwt.MapClaims{})
	if err != nil || parsed == nil {
		t.Fatalf("ParseUnverified: %v", err)
	}
	claims := parsed.Claims.(jwt.MapClaims)
	claims["exp"] = jwt.NewNumericDate(time.Now().Add(-time.Hour))
	resigned, err := jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString(svc.cfg.Secret)
	if err != nil {
		t.Fatalf("resign: %v", err)
	}
	if _, err := svc.ExchangeCustomToken(ctx, resigned); err == nil {
		t.Fatal("expired custom token accepted")
	}
}
