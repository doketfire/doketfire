package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeConfigFile(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	return path
}

func TestOAuthGenericProviderYAML(t *testing.T) {
	t.Parallel()
	path := writeConfigFile(t, `
schema_path: doketfire.yaml
auth:
  oauth:
    oidc:
      client_id: oidc-id
      client_secret: oidc-secret
      redirect_url: http://localhost:8090/api/auth/oauth/oidc/callback
      scopes: [openid, email]
      authorize_url: https://idp.example.com/authorize
      token_url: https://idp.example.com/token
      user_url: https://idp.example.com/userinfo
`)
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	provider, ok := cfg.Auth.OAuth["oidc"]
	if !ok {
		t.Fatalf("oauth providers = %+v, want oidc entry", cfg.Auth.OAuth)
	}
	if provider.AuthorizeURL != "https://idp.example.com/authorize" ||
		provider.TokenURL != "https://idp.example.com/token" ||
		provider.UserURL != "https://idp.example.com/userinfo" ||
		len(provider.Scopes) != 2 {
		t.Fatalf("provider = %+v", provider)
	}
}

func TestOAuthCustomProviderRequiresEndpoints(t *testing.T) {
	t.Parallel()
	path := writeConfigFile(t, `
schema_path: doketfire.yaml
auth:
  oauth:
    oidc:
      client_id: oidc-id
      client_secret: oidc-secret
      redirect_url: http://localhost/callback
`)
	if _, err := Load(path); err == nil || !strings.Contains(err.Error(), "authorize_url") {
		t.Fatalf("Load(custom provider without endpoints) error = %v, want endpoints required", err)
	}

	// Built-in providers only need credentials (endpoints have defaults).
	cfg := Default()
	cfg.Auth.OAuth = map[string]OAuthProviderConfig{
		"github": {ClientID: "id", ClientSecret: "secret", RedirectURL: "http://localhost/callback"},
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("Validate github-only provider: %v", err)
	}
}

func TestOAuthEnvOverrideForCustomProvider(t *testing.T) {
	// Not parallel: t.Setenv forbids parallel tests.
	path := writeConfigFile(t, `
schema_path: doketfire.yaml
auth:
  oauth:
    oidc:
      client_id: yaml-id
      client_secret: yaml-secret
      redirect_url: http://localhost/callback
      authorize_url: https://idp.example.com/authorize
      token_url: https://idp.example.com/token
      user_url: https://idp.example.com/userinfo
`)
	t.Setenv("DOKET_AUTH_OIDC_CLIENT_ID", "env-id")
	t.Setenv("DOKET_AUTH_OIDC_TOKEN_URL", "https://idp.example.com/oauth/token")

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	provider := cfg.Auth.OAuth["oidc"]
	if provider.ClientID != "env-id" {
		t.Fatalf("client_id = %q, want env override env-id", provider.ClientID)
	}
	if provider.TokenURL != "https://idp.example.com/oauth/token" {
		t.Fatalf("token_url = %q, want env override", provider.TokenURL)
	}
	if provider.ClientSecret != "yaml-secret" {
		t.Fatalf("client_secret = %q, want yaml value preserved", provider.ClientSecret)
	}
}
