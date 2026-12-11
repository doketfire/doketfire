// Package auth implements v1 authentication on the SQL store: Argon2id
// passwords, HS256 access tokens, rotating refresh tokens, API keys and OAuth.
package auth

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/mail"
	"strings"
	"time"

	"github.com/oklog/ulid/v2"

	"github.com/doketfire/doketfire/internal/apperr"
	"github.com/doketfire/doketfire/internal/authn"
	"github.com/doketfire/doketfire/internal/store"
)

// Mailer delivers transactional email (password reset, verification).
// Implementations live outside this package (see internal/mailer) so auth
// stays transport-agnostic and testable with a fake.
type Mailer interface {
	Send(ctx context.Context, to, subject, body string) error
}

// Config controls token lifetimes, signing keys and external providers.
type Config struct {
	Secret     []byte
	AccessTTL  time.Duration
	RefreshTTL time.Duration
	Issuer     string
	Audience   string
	Argon2     Argon2Params
	OAuth      map[string]OAuthProviderConfig
	HTTPClient *http.Client
	StateTTL   time.Duration
	// Mailer delivers password-reset and verification emails. Nil disables
	// those flows; the endpoints then report that mail is not configured.
	Mailer Mailer
	// MailAppURL is the public base URL used to build reset/verify links in
	// emails. Empty means the email carries the bare token instead.
	MailAppURL string
}

// Service is the v1 authentication service.
type Service struct {
	db     store.DB
	cfg    Config
	now    func() time.Time
	client *http.Client
}

// New validates cfg and builds a service. The signing secret must contain at
// least 32 bytes; callers should load it from DOKET_AUTH_JWT_SECRET or an
// equivalent secret manager.
func New(db store.DB, cfg Config) (*Service, error) {
	if db == nil {
		return nil, errors.New("auth: database is required")
	}
	if len(cfg.Secret) < 32 {
		return nil, errors.New("auth: signing secret must be at least 32 bytes")
	}
	if cfg.AccessTTL <= 0 {
		cfg.AccessTTL = 15 * time.Minute
	}
	if cfg.RefreshTTL <= 0 {
		cfg.RefreshTTL = 30 * 24 * time.Hour
	}
	if cfg.RefreshTTL < cfg.AccessTTL {
		return nil, errors.New("auth: refresh ttl must be >= access ttl")
	}
	if strings.TrimSpace(cfg.Issuer) == "" {
		cfg.Issuer = "doketfire"
	}
	if strings.TrimSpace(cfg.Audience) == "" {
		cfg.Audience = "doketfire-api"
	}
	if cfg.StateTTL <= 0 {
		cfg.StateTTL = 10 * time.Minute
	}
	client := cfg.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}
	return &Service{
		db:     db,
		cfg:    cfg,
		now:    func() time.Time { return time.Now().UTC() },
		client: client,
	}, nil
}

// User is the public representation of an authenticated user. Email and the
// stored password hash may be empty for accounts created without either
// (anonymous sign-in, custom-token provisioning); such accounts are marked
// Anonymous only when they were created through anonymous sign-in.
type User struct {
	ID        string `json:"id"`
	Email     string `json:"email"`
	Role      string `json:"role"`
	Verified  bool   `json:"verified"`
	Anonymous bool   `json:"anonymous"`
	CreatedAt int64  `json:"created_at"`
	UpdatedAt int64  `json:"updated_at"`
	Version   int64  `json:"version"`

	passwordHash string
}

// RegisterRequest is the input for password registration.
type RegisterRequest struct {
	Email    string `json:"email"`
	Password string `json:"password"`
}

// LoginRequest is the input for password login.
type LoginRequest struct {
	Email    string `json:"email"`
	Password string `json:"password"`
}

// AuthResult combines a user with freshly issued tokens.
type AuthResult struct {
	User   User   `json:"user"`
	Tokens Tokens `json:"tokens"`
}

type execer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

type queryer interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// Register creates a password user and issues its first token pair.
func (s *Service) Register(ctx context.Context, req RegisterRequest) (*AuthResult, error) {
	email, err := normalizeEmail(req.Email)
	if err != nil {
		return nil, err
	}
	if err := ValidatePassword(req.Password); err != nil {
		return nil, apperr.E("auth.register", apperr.CodeValidation, err.Error(), err).
			WithDetail("field", "password")
	}
	hash, err := HashPassword(req.Password, s.cfg.Argon2)
	if err != nil {
		return nil, fmt.Errorf("auth: hash password: %w", err)
	}

	ms := s.now().UnixMilli()
	user := User{
		ID:           ulid.Make().String(),
		Email:        email,
		Role:         "user",
		Verified:     false,
		CreatedAt:    ms,
		UpdatedAt:    ms,
		Version:      1,
		passwordHash: hash,
	}

	var tokens Tokens
	err = store.WithTx(ctx, s.db, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			INSERT INTO _dk_users (id, email, password_hash, role, verified, created_at, updated_at, version)
			VALUES (?, ?, ?, ?, 0, ?, ?, 1)`,
			user.ID, user.Email, user.passwordHash, user.Role, user.CreatedAt, user.UpdatedAt,
		)
		if err != nil {
			if isConflict(err) {
				return apperr.E("auth.register", apperr.CodeConflict, "email is already registered", err).
					WithDetail("field", "email")
			}
			return fmt.Errorf("auth: insert user: %w", err)
		}
		tokens, err = s.issueTokens(ctx, tx, user, "")
		if err != nil {
			return err
		}
		return s.insertAudit(ctx, tx, user.ID, "user.register", user.ID, map[string]any{"email": email})
	})
	if err != nil {
		return nil, err
	}
	return &AuthResult{User: user, Tokens: tokens}, nil
}

// CreateUser creates a password user with an explicit role. It is used by the
// bootstrap CLI to provision the first administrator; it never issues tokens.
func (s *Service) CreateUser(ctx context.Context, email, password, role string) (*User, error) {
	email, err := normalizeEmail(email)
	if err != nil {
		return nil, err
	}
	if err := ValidatePassword(password); err != nil {
		return nil, apperr.E("auth.create_user", apperr.CodeValidation, err.Error(), err).
			WithDetail("field", "password")
	}
	role = strings.TrimSpace(role)
	if role == "" {
		role = "user"
	}
	hash, err := HashPassword(password, s.cfg.Argon2)
	if err != nil {
		return nil, fmt.Errorf("auth: hash password: %w", err)
	}
	ms := s.now().UnixMilli()
	user := User{
		ID:           ulid.Make().String(),
		Email:        email,
		Role:         role,
		Verified:     true,
		CreatedAt:    ms,
		UpdatedAt:    ms,
		Version:      1,
		passwordHash: hash,
	}
	err = store.WithTx(ctx, s.db, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO _dk_users (id, email, password_hash, role, verified, created_at, updated_at, version)
			VALUES (?, ?, ?, ?, 1, ?, ?, 1)`,
			user.ID, user.Email, user.passwordHash, user.Role, user.CreatedAt, user.UpdatedAt,
		); err != nil {
			if isConflict(err) {
				return apperr.E("auth.create_user", apperr.CodeConflict, "email is already registered", err).
					WithDetail("field", "email")
			}
			return fmt.Errorf("auth: insert user: %w", err)
		}
		return s.insertAudit(ctx, tx, user.ID, "user.create", user.ID, map[string]any{"email": email, "role": role})
	})
	if err != nil {
		return nil, err
	}
	return &user, nil
}

// Login verifies a password and issues a new token pair.
func (s *Service) Login(ctx context.Context, req LoginRequest) (*AuthResult, error) {
	email, err := normalizeEmail(req.Email)
	if err != nil {
		return nil, err
	}
	user, err := s.userByEmail(ctx, s.db, email)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, invalidCredentials()
	}
	if err != nil {
		return nil, err
	}
	if user.passwordHash == "" {
		// Email-less or password-less accounts (anonymous sign-in, custom
		// tokens) cannot authenticate with a password.
		return nil, invalidCredentials()
	}
	ok, err := VerifyPassword(user.passwordHash, req.Password)
	if err != nil || !ok {
		return nil, invalidCredentials()
	}

	var tokens Tokens
	err = store.WithTx(ctx, s.db, func(tx *sql.Tx) error {
		var err error
		tokens, err = s.issueTokens(ctx, tx, user, "")
		if err != nil {
			return err
		}
		return s.insertAudit(ctx, tx, user.ID, "user.login", user.ID, nil)
	})
	if err != nil {
		return nil, err
	}
	return &AuthResult{User: user, Tokens: tokens}, nil
}

// Refresh rotates a refresh token. Reusing an already-rotated token revokes
// every session in its family and returns an unauthorized error.
func (s *Service) Refresh(ctx context.Context, raw string) (*Tokens, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, unauthorized("refresh token is required")
	}
	hash := hashToken(raw)
	ms := s.now().UnixMilli()
	reuse := false

	var tokens Tokens
	err := store.WithTx(ctx, s.db, func(tx *sql.Tx) error {
		var sessionID, userID, familyID string
		var expiresAt int64
		var revokedAt sql.NullInt64
		err := tx.QueryRowContext(ctx, `
			SELECT id, user_id, family_id, expires_at, revoked_at
			FROM _dk_sessions WHERE refresh_hash = ?`, hash,
		).Scan(&sessionID, &userID, &familyID, &expiresAt, &revokedAt)
		if errors.Is(err, sql.ErrNoRows) {
			return unauthorized("invalid refresh token")
		}
		if err != nil {
			return fmt.Errorf("auth: read session: %w", err)
		}

		if revokedAt.Valid {
			if _, err := tx.ExecContext(ctx, `
				UPDATE _dk_sessions SET revoked_at = ?
				WHERE family_id = ? AND revoked_at IS NULL`, ms, familyID); err != nil {
				return fmt.Errorf("auth: revoke session family: %w", err)
			}
			reuse = true
			return nil
		}
		if expiresAt <= ms {
			return unauthorized("refresh token expired")
		}

		user, err := s.userByID(ctx, tx, userID)
		if errors.Is(err, sql.ErrNoRows) {
			return unauthorized("invalid refresh token")
		}
		if err != nil {
			return err
		}

		if _, err := tx.ExecContext(ctx, `
			UPDATE _dk_sessions SET last_used_at = ?, revoked_at = ? WHERE id = ?`,
			ms, ms, sessionID); err != nil {
			return fmt.Errorf("auth: rotate refresh token: %w", err)
		}
		tokens, err = s.issueTokens(ctx, tx, user, familyID)
		if err != nil {
			return err
		}
		return s.insertAudit(ctx, tx, user.ID, "auth.refresh", user.ID, nil)
	})
	if err != nil {
		return nil, err
	}
	if reuse {
		return nil, unauthorized("refresh token reuse detected")
	}
	return &tokens, nil
}

// Logout revokes the refresh token session if it exists. It is idempotent:
// unknown, expired or already-revoked tokens are treated as logged out.
func (s *Service) Logout(ctx context.Context, raw string) error {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	hash := hashToken(raw)
	ms := s.now().UnixMilli()
	return store.WithTx(ctx, s.db, func(tx *sql.Tx) error {
		var sessionID, userID string
		var revokedAt sql.NullInt64
		err := tx.QueryRowContext(ctx, `
			SELECT id, user_id, revoked_at
			FROM _dk_sessions WHERE refresh_hash = ?`, hash,
		).Scan(&sessionID, &userID, &revokedAt)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("auth: read session for logout: %w", err)
		}
		if revokedAt.Valid {
			return nil
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE _dk_sessions SET revoked_at = ?, last_used_at = ?
			WHERE id = ? AND revoked_at IS NULL`, ms, ms, sessionID); err != nil {
			return fmt.Errorf("auth: revoke session on logout: %w", err)
		}
		return s.insertAudit(ctx, tx, userID, "auth.logout", userID, map[string]any{"session_id": sessionID})
	})
}

// Authenticate implements api.Authenticator for both JWT access tokens and
// API keys.
func (s *Service) Authenticate(r *http.Request) (authn.Principal, error) {
	raw, ok := bearerToken(r.Header.Get("Authorization"))
	if !ok {
		return authn.Principal{}, unauthorized("missing bearer token")
	}
	if strings.HasPrefix(raw, apiKeyPrefix) {
		return s.authenticateAPIKey(r.Context(), raw)
	}
	return s.parseAccessToken(raw)
}

// GetUser returns a user by ID.
func (s *Service) GetUser(ctx context.Context, id string) (*User, error) {
	user, err := s.userByID(ctx, s.db, id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, apperr.E("auth.user", apperr.CodeNotFound, "user not found", err)
	}
	if err != nil {
		return nil, err
	}
	return &user, nil
}

func (s *Service) issueTokens(ctx context.Context, exec execer, user User, familyID string) (Tokens, error) {
	return s.issueTokensWithClaims(ctx, exec, user, familyID, nil)
}

func (s *Service) issueTokensWithClaims(ctx context.Context, exec execer, user User, familyID string, extra map[string]any) (Tokens, error) {
	if familyID == "" {
		familyID = ulid.Make().String()
	}
	refresh, hash, err := newRefreshToken()
	if err != nil {
		return Tokens{}, err
	}
	ms := s.now().UnixMilli()
	_, err = exec.ExecContext(ctx, `
		INSERT INTO _dk_sessions (id, user_id, family_id, refresh_hash, expires_at, created_at)
		VALUES (?, ?, ?, ?, ?, ?)`,
		ulid.Make().String(), user.ID, familyID, hash,
		ms+s.cfg.RefreshTTL.Milliseconds(), ms,
	)
	if err != nil {
		return Tokens{}, fmt.Errorf("auth: insert session: %w", err)
	}
	access, expiresIn, err := s.signAccessTokenWithClaims(user, nil, extra)
	if err != nil {
		return Tokens{}, err
	}
	return Tokens{
		AccessToken:  access,
		RefreshToken: refresh,
		TokenType:    "Bearer",
		ExpiresIn:    expiresIn,
	}, nil
}

const userColumns = `id, email, password_hash, role, verified, anonymous, created_at, updated_at, version`

func (s *Service) userByEmail(ctx context.Context, q queryer, email string) (User, error) {
	return scanUser(q.QueryRowContext(ctx, `
		SELECT `+userColumns+`
		FROM _dk_users WHERE email = ? COLLATE NOCASE`, email))
}

func (s *Service) userByID(ctx context.Context, q queryer, id string) (User, error) {
	return scanUser(q.QueryRowContext(ctx, `
		SELECT `+userColumns+`
		FROM _dk_users WHERE id = ?`, id))
}

func scanUser(row *sql.Row) (User, error) {
	var u User
	var email, passwordHash sql.NullString
	var verified, anonymous int64
	err := row.Scan(
		&u.ID, &email, &passwordHash, &u.Role, &verified, &anonymous,
		&u.CreatedAt, &u.UpdatedAt, &u.Version,
	)
	if err != nil {
		return User{}, err
	}
	u.Email = email.String
	u.passwordHash = passwordHash.String
	u.Verified = verified != 0
	u.Anonymous = anonymous != 0
	return u, nil
}

func (s *Service) insertAudit(ctx context.Context, exec execer, actor, action, target string, metadata any) error {
	var raw any
	if metadata != nil {
		data, err := json.Marshal(metadata)
		if err != nil {
			return fmt.Errorf("auth: marshal audit metadata: %w", err)
		}
		raw = string(data)
	}
	_, err := exec.ExecContext(ctx, `
		INSERT INTO _dk_audit (id, actor_id, action, target, metadata, created_at)
		VALUES (?, ?, ?, ?, ?, ?)`,
		ulid.Make().String(), nullable(actor), action, target, raw, s.now().UnixMilli(),
	)
	if err != nil {
		return fmt.Errorf("auth: insert audit: %w", err)
	}
	return nil
}

func nullable(v string) any {
	if v == "" {
		return nil
	}
	return v
}

func normalizeEmail(raw string) (string, error) {
	email := strings.ToLower(strings.TrimSpace(raw))
	if email == "" || strings.ContainsAny(email, " \t\r\n") {
		return "", apperr.E("auth", apperr.CodeValidation, "invalid email address", nil).
			WithDetail("field", "email")
	}
	addr, err := mail.ParseAddress(email)
	if err != nil || addr.Address != email {
		return "", apperr.E("auth", apperr.CodeValidation, "invalid email address", nil).
			WithDetail("field", "email")
	}
	return email, nil
}

func invalidCredentials() error {
	return unauthorized("invalid email or password")
}

func isConflict(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "unique constraint") || strings.Contains(msg, "constraint failed")
}
