package auth

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"

	"github.com/oklog/ulid/v2"

	"github.com/doketfire/doketfire/internal/apperr"
	"github.com/doketfire/doketfire/internal/store"
)

// OAuthProviderConfig configures a GitHub- or Google-style OAuth2 provider.
// Endpoint fields are optional overrides used by tests and self-hosted setups.
type OAuthProviderConfig struct {
	ClientID     string   `json:"client_id" yaml:"client_id"`
	ClientSecret string   `json:"client_secret" yaml:"client_secret"`
	RedirectURL  string   `json:"redirect_url" yaml:"redirect_url"`
	Scopes       []string `json:"scopes" yaml:"scopes"`
	AuthorizeURL string   `json:"authorize_url" yaml:"authorize_url"`
	TokenURL     string   `json:"token_url" yaml:"token_url"`
	UserURL      string   `json:"user_url" yaml:"user_url"`
	EmailsURL    string   `json:"emails_url" yaml:"emails_url"`
}

// OAuthStart is the redirect returned to callers beginning an OAuth flow.
type OAuthStart struct {
	Provider string `json:"provider"`
	URL      string `json:"url"`
	State    string `json:"state"`
}

type oauthEndpoints struct {
	authorize string
	token     string
	user      string
	emails    string
	scopes    []string
}

// BeginOAuth creates a signed, short-lived state and the provider auth URL.
func (s *Service) BeginOAuth(provider string) (*OAuthStart, error) {
	provider = strings.ToLower(strings.TrimSpace(provider))
	cfg, endpoints, err := s.oauthProvider(provider)
	if err != nil {
		return nil, err
	}

	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		return nil, fmt.Errorf("auth: generate oauth state: %w", err)
	}
	nonce := base64.RawURLEncoding.EncodeToString(buf)
	ts := s.now().UnixMilli()
	state := fmt.Sprintf("%s.%s.%s", nonce, strconv.FormatInt(ts, 10), s.signOAuthState(provider, nonce, ts))

	authURL, err := url.Parse(endpoints.authorize)
	if err != nil {
		return nil, fmt.Errorf("auth: invalid oauth authorize url: %w", err)
	}
	q := authURL.Query()
	q.Set("client_id", cfg.ClientID)
	q.Set("redirect_uri", cfg.RedirectURL)
	q.Set("response_type", "code")
	q.Set("scope", strings.Join(endpoints.scopes, " "))
	q.Set("state", state)
	authURL.RawQuery = q.Encode()

	return &OAuthStart{Provider: provider, URL: authURL.String(), State: state}, nil
}

// CompleteOAuth validates state, exchanges the code, loads a verified email
// and signs in (or creates) the corresponding user.
func (s *Service) CompleteOAuth(ctx context.Context, provider, code, state string) (*AuthResult, error) {
	provider = strings.ToLower(strings.TrimSpace(provider))
	cfg, endpoints, err := s.oauthProvider(provider)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(code) == "" {
		return nil, apperr.E("auth.oauth", apperr.CodeValidation, "code is required", nil).
			WithDetail("field", "code")
	}
	if err := s.validateOAuthState(provider, state); err != nil {
		return nil, err
	}

	accessToken, err := s.exchangeOAuthCode(ctx, cfg, endpoints.token, code)
	if err != nil {
		return nil, err
	}
	email, verified, err := s.fetchOAuthEmail(ctx, provider, endpoints, accessToken)
	if err != nil {
		return nil, err
	}
	if !verified {
		return nil, unauthorized("oauth email is not verified")
	}
	email, err = normalizeEmail(email)
	if err != nil {
		return nil, err
	}

	user, created, err := s.oauthUser(ctx, email)
	if err != nil {
		return nil, err
	}

	var tokens Tokens
	err = store.WithTx(ctx, s.db, func(tx *sql.Tx) error {
		if created {
			if _, err := tx.ExecContext(ctx, `
				UPDATE _dk_users SET verified = 1 WHERE id = ?`, user.ID); err != nil {
				return fmt.Errorf("auth: verify oauth user: %w", err)
			}
			user.Verified = true
		}
		var err error
		tokens, err = s.issueTokens(ctx, tx, user, "")
		if err != nil {
			return err
		}
		action := "oauth.login"
		if created {
			action = "oauth.register"
		}
		return s.insertAudit(ctx, tx, user.ID, action, user.ID, map[string]any{"provider": provider})
	})
	if err != nil {
		return nil, err
	}
	return &AuthResult{User: user, Tokens: tokens}, nil
}

func (s *Service) oauthProvider(name string) (OAuthProviderConfig, oauthEndpoints, error) {
	cfg, ok := s.cfg.OAuth[name]
	if !ok {
		return OAuthProviderConfig{}, oauthEndpoints{}, apperr.E("auth.oauth", apperr.CodeValidation,
			"oauth provider is not configured", nil).WithDetail("provider", name)
	}
	cfg.ClientID = strings.TrimSpace(cfg.ClientID)
	cfg.ClientSecret = strings.TrimSpace(cfg.ClientSecret)
	cfg.RedirectURL = strings.TrimSpace(cfg.RedirectURL)
	if cfg.ClientID == "" || cfg.ClientSecret == "" || cfg.RedirectURL == "" {
		return OAuthProviderConfig{}, oauthEndpoints{}, apperr.E("auth.oauth", apperr.CodeInternal,
			"oauth provider is misconfigured", nil).WithDetail("provider", name)
	}
	endpoints := oauthEndpoints_fromConfig(name, cfg)
	for _, endpoint := range []string{endpoints.authorize, endpoints.token, endpoints.user} {
		parsed, err := url.Parse(endpoint)
		if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
			return OAuthProviderConfig{}, oauthEndpoints{}, apperr.E("auth.oauth", apperr.CodeInternal,
				"oauth provider is misconfigured: endpoint URLs are required", nil).WithDetail("provider", name)
		}
	}
	return cfg, endpoints, nil
}

// OAuthProviders returns the sorted names of usable OAuth providers:
// configured with credentials and resolvable endpoints. Misconfigured
// entries are omitted (they would fail at BeginOAuth anyway). It backs
// GET /api/auth/methods so clients render exactly the options on offer.
func (s *Service) OAuthProviders() []string {
	names := make([]string, 0, len(s.cfg.OAuth))
	for name := range s.cfg.OAuth {
		if _, _, err := s.oauthProvider(name); err == nil {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	return names
}

func oauthEndpoints_fromConfig(name string, cfg OAuthProviderConfig) oauthEndpoints {
	out := oauthEndpoints{
		authorize: cfg.AuthorizeURL,
		token:     cfg.TokenURL,
		user:      cfg.UserURL,
		emails:    cfg.EmailsURL,
		scopes:    cfg.Scopes,
	}
	defaults := oauthDefaults(name)
	if out.authorize == "" {
		out.authorize = defaults.authorize
	}
	if out.token == "" {
		out.token = defaults.token
	}
	if out.user == "" {
		out.user = defaults.user
	}
	if out.emails == "" {
		out.emails = defaults.emails
	}
	if len(out.scopes) == 0 {
		out.scopes = defaults.scopes
	}
	return out
}

func oauthDefaults(name string) oauthEndpoints {
	switch name {
	case "github":
		return oauthEndpoints{
			authorize: "https://github.com/login/oauth/authorize",
			token:     "https://github.com/login/oauth/access_token",
			user:      "https://api.github.com/user",
			emails:    "https://api.github.com/user/emails",
			scopes:    []string{"read:user", "user:email"},
		}
	case "google":
		return oauthEndpoints{
			authorize: "https://accounts.google.com/o/oauth2/v2/auth",
			token:     "https://oauth2.googleapis.com/token",
			user:      "https://www.googleapis.com/oauth2/v2/userinfo",
			scopes:    []string{"openid", "email", "profile"},
		}
	default:
		return oauthEndpoints{}
	}
}

func (s *Service) signOAuthState(provider, nonce string, ts int64) string {
	mac := hmac.New(sha256.New, s.cfg.Secret)
	_, _ = fmt.Fprintf(mac, "%s:%s:%d", provider, nonce, ts)
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

func (s *Service) validateOAuthState(provider, state string) error {
	parts := strings.Split(state, ".")
	if len(parts) != 3 {
		return unauthorized("invalid oauth state")
	}
	ts, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil {
		return unauthorized("invalid oauth state")
	}
	want := s.signOAuthState(provider, parts[0], ts)
	if !hmac.Equal([]byte(want), []byte(parts[2])) {
		return unauthorized("invalid oauth state")
	}
	if delta := s.now().UnixMilli() - ts; delta < 0 || delta > s.cfg.StateTTL.Milliseconds() {
		return unauthorized("oauth state expired")
	}
	return nil
}

func (s *Service) exchangeOAuthCode(ctx context.Context, cfg OAuthProviderConfig, tokenURL, code string) (string, error) {
	form := url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"client_id":     {cfg.ClientID},
		"client_secret": {cfg.ClientSecret},
		"redirect_uri":  {cfg.RedirectURL},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, tokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return "", fmt.Errorf("auth: build oauth token request: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	resp, err := s.client.Do(req)
	if err != nil {
		return "", fmt.Errorf("auth: oauth token request: %w", err)
	}
	defer resp.Body.Close()

	var payload struct {
		AccessToken      string `json:"access_token"`
		Error            string `json:"error"`
		ErrorDescription string `json:"error_description"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&payload); err != nil {
		return "", fmt.Errorf("auth: decode oauth token response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 || payload.AccessToken == "" {
		message := payload.ErrorDescription
		if message == "" {
			message = payload.Error
		}
		if message == "" {
			message = "oauth token exchange failed"
		}
		return "", unauthorized(message)
	}
	return payload.AccessToken, nil
}

func (s *Service) fetchOAuthEmail(ctx context.Context, provider string, endpoints oauthEndpoints, token string) (string, bool, error) {
	raw, err := s.oauthGet(ctx, endpoints.user, token)
	if err != nil {
		return "", false, err
	}
	profile, ok := raw.(map[string]any)
	if !ok {
		return "", false, unauthorized("invalid oauth profile")
	}
	email, _ := profile["email"].(string)
	// Generic OIDC/Google-style verification claims. Providers without an
	// explicit verified flag fail closed (CompleteOAuth rejects them);
	// GitHub keeps its dedicated emails-endpoint handling below.
	verified := false
	if flag, ok := profile["email_verified"].(bool); ok && flag {
		verified = true
	}
	if flag, ok := profile["verified_email"].(bool); ok && flag {
		verified = true
	}
	if provider == "github" {
		verified = true
		if email == "" && endpoints.emails != "" {
			emails, err := s.oauthGet(ctx, endpoints.emails, token)
			if err != nil {
				return "", false, err
			}
			email, verified = selectGitHubEmail(emails)
		}
	}
	return email, verified, nil
}

func selectGitHubEmail(payload any) (string, bool) {
	list, ok := payload.([]any)
	if !ok {
		return "", false
	}
	var fallback string
	for _, item := range list {
		entry, ok := item.(map[string]any)
		if !ok {
			continue
		}
		email, _ := entry["email"].(string)
		primary, _ := entry["primary"].(bool)
		verified, _ := entry["verified"].(bool)
		if email == "" || !verified {
			continue
		}
		if primary {
			return email, true
		}
		if fallback == "" {
			fallback = email
		}
	}
	return fallback, fallback != ""
}

func (s *Service) oauthGet(ctx context.Context, target, token string) (any, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return nil, fmt.Errorf("auth: build oauth profile request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "doketfire")
	resp, err := s.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("auth: oauth profile request: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, unauthorized("oauth profile request failed")
	}
	var payload any
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&payload); err != nil {
		return nil, fmt.Errorf("auth: decode oauth profile response: %w", err)
	}
	return payload, nil
}

func (s *Service) oauthUser(ctx context.Context, email string) (User, bool, error) {
	user, err := s.userByEmail(ctx, s.db, email)
	if err == nil {
		return user, false, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return User{}, false, err
	}

	secret := make([]byte, 32)
	if _, err := rand.Read(secret); err != nil {
		return User{}, false, fmt.Errorf("auth: generate oauth password: %w", err)
	}
	hash, err := HashPassword(base64.RawURLEncoding.EncodeToString(secret), s.cfg.Argon2)
	if err != nil {
		return User{}, false, err
	}
	ms := s.now().UnixMilli()
	user = User{
		ID:           ulid.Make().String(),
		Email:        email,
		Role:         "user",
		Verified:     true,
		CreatedAt:    ms,
		UpdatedAt:    ms,
		Version:      1,
		passwordHash: hash,
	}

	var conflict bool
	err = store.WithTx(ctx, s.db, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			INSERT INTO _dk_users (id, email, password_hash, role, verified, created_at, updated_at, version)
			VALUES (?, ?, ?, ?, 1, ?, ?, 1)`,
			user.ID, user.Email, user.passwordHash, user.Role, user.CreatedAt, user.UpdatedAt,
		)
		if err != nil {
			if isConflict(err) {
				conflict = true
				return nil
			}
			return fmt.Errorf("auth: insert oauth user: %w", err)
		}
		return nil
	})
	if err != nil {
		return User{}, false, err
	}
	if conflict {
		user, err := s.userByEmail(ctx, s.db, email)
		if err != nil {
			return User{}, false, err
		}
		return user, false, nil
	}
	return user, true, nil
}
