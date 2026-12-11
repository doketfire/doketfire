package auth

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/doketfire/doketfire/internal/apperr"
)

func TestOAuthGenericProviderFlow(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/token":
			if err := r.ParseForm(); err != nil {
				t.Errorf("ParseForm: %v", err)
			}
			w.Header().Set("Content-Type", "application/json")
			switch r.Form.Get("code") {
			case "good-code":
				_, _ = w.Write([]byte(`{"access_token":"provider-token"}`))
			case "unverified-code":
				_, _ = w.Write([]byte(`{"access_token":"provider-token-2"}`))
			default:
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":"bad_code"}`))
			}
		case "/userinfo":
			w.Header().Set("Content-Type", "application/json")
			switch r.Header.Get("Authorization") {
			case "Bearer provider-token":
				_, _ = w.Write([]byte(`{"email":"oidc@example.test","email_verified":true,"sub":"42"}`))
			case "Bearer provider-token-2":
				_, _ = w.Write([]byte(`{"email":"nope@example.test","email_verified":false,"sub":"43"}`))
			default:
				w.WriteHeader(http.StatusUnauthorized)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	oidc := OAuthProviderConfig{
		ClientID: "oidc-client", ClientSecret: "secret", RedirectURL: "http://localhost/callback",
		AuthorizeURL: server.URL + "/authorize", TokenURL: server.URL + "/token", UserURL: server.URL + "/userinfo",
		Scopes: []string{"openid", "email"},
	}
	svc := newTestService(t, openAuthDB(t), Config{
		OAuth: map[string]OAuthProviderConfig{
			"oidc": oidc,
			"github": {ClientID: "gh", ClientSecret: "secret", RedirectURL: "http://localhost/callback",
				AuthorizeURL: server.URL + "/authorize", TokenURL: server.URL + "/token", UserURL: server.URL + "/userinfo"},
			"broken": {ClientID: "x", ClientSecret: "y", RedirectURL: "http://localhost/callback"},
		},
	})

	// Only usable providers are listed, sorted.
	providers := svc.OAuthProviders()
	if len(providers) != 2 || providers[0] != "github" || providers[1] != "oidc" {
		t.Fatalf("OAuthProviders = %v, want [github oidc]", providers)
	}

	// A provider without endpoints (and no built-in defaults) is misconfigured.
	if _, err := svc.BeginOAuth("broken"); !apperr.IsCode(err, apperr.CodeInternal) {
		t.Fatalf("BeginOAuth(broken) error = %v, want CodeInternal", err)
	}

	// Generic OIDC flow: email_verified claim gates sign-in.
	start, err := svc.BeginOAuth("OIDC")
	if err != nil {
		t.Fatalf("BeginOAuth(oidc): %v", err)
	}
	parsed, err := url.Parse(start.URL)
	if err != nil {
		t.Fatalf("parse auth url: %v", err)
	}
	if parsed.Query().Get("scope") != "openid email" {
		t.Fatalf("scope = %q, want configured scopes", parsed.Query().Get("scope"))
	}

	result, err := svc.CompleteOAuth(ctx, "oidc", "good-code", start.State)
	if err != nil {
		t.Fatalf("CompleteOAuth(oidc): %v", err)
	}
	if result.User.Email != "oidc@example.test" || !result.User.Verified {
		t.Fatalf("user = %+v, want verified oidc@example.test", result.User)
	}

	if _, err := svc.CompleteOAuth(ctx, "oidc", "unverified-code", start.State); !apperr.IsCode(err, apperr.CodeUnauthorized) {
		t.Fatalf("unverified email error = %v, want CodeUnauthorized", err)
	}
}

func TestOAuthProvidersEmptyByDefault(t *testing.T) {
	t.Parallel()
	svc := newTestService(t, openAuthDB(t), Config{})
	if providers := svc.OAuthProviders(); len(providers) != 0 {
		t.Fatalf("OAuthProviders = %v, want empty", providers)
	}
}
