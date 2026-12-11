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
	"github.com/doketfire/doketfire/internal/store"
)

// Single-purpose email token types (the token_type JWT claim). Access-token
// parsing rejects every non-empty token_type, and each purpose is verified
// against its own endpoint, so tokens cannot cross purposes.
const (
	passwordResetTokenType     = "password-reset"
	emailVerificationTokenType = "email-verification"
	emailChangeTokenType       = "email-change"
)

// Lifetimes for email tokens.
const (
	PasswordResetTokenTTL     = 30 * time.Minute
	EmailVerificationTokenTTL = 72 * time.Hour
	EmailChangeTokenTTL       = time.Hour
)

// mailNotConfigured is returned by the request endpoints when no Mailer is
// wired: an operator configuration state, not a user error.
func mailNotConfigured() error {
	return apperr.E("auth.mail", apperr.CodeInternal, "mail is not configured", nil)
}

// RequestPasswordReset emails a reset token to the account owning email. To
// avoid account enumeration it succeeds silently when no such account
// exists (and for email-less accounts it never matches); mail transport
// errors are returned so operators notice a broken SMTP configuration.
func (s *Service) RequestPasswordReset(ctx context.Context, email string) error {
	if s.cfg.Mailer == nil {
		return mailNotConfigured()
	}
	normalized, err := normalizeEmail(email)
	if err != nil {
		return err
	}
	user, err := s.userByEmail(ctx, s.db, normalized)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if user.Email == "" {
		return nil
	}
	token, err := s.signMailToken(user, passwordResetTokenType, PasswordResetTokenTTL)
	if err != nil {
		return err
	}
	body := mailBody(s.cfg.MailAppURL, "/reset", token,
		"Use this token to choose a new password. It expires soon and can be used once (a successful reset revokes all sessions).")
	return s.sendMail(ctx, user.Email, "Doketfire password reset", body)
}

// ConfirmPasswordReset verifies a reset token and replaces the password via
// SetPassword, which also revokes every refresh session.
func (s *Service) ConfirmPasswordReset(ctx context.Context, rawToken, newPassword string) error {
	uid, err := s.parseMailToken(rawToken, passwordResetTokenType)
	if err != nil {
		return err
	}
	return s.SetPassword(ctx, uid, newPassword)
}

// RequestEmailVerification emails a verification token to the account. It is
// idempotent: already-verified accounts are a silent no-op.
func (s *Service) RequestEmailVerification(ctx context.Context, userID string) error {
	if s.cfg.Mailer == nil {
		return mailNotConfigured()
	}
	user, err := s.userByID(ctx, s.db, strings.TrimSpace(userID))
	if errors.Is(err, sql.ErrNoRows) {
		return apperr.E("auth.verification.request", apperr.CodeNotFound, "user not found", err)
	}
	if err != nil {
		return err
	}
	if user.Verified {
		return nil
	}
	if user.Email == "" {
		return apperr.E("auth.verification.request", apperr.CodeValidation,
			"account has no email address to verify", nil)
	}
	token, err := s.signMailToken(user, emailVerificationTokenType, EmailVerificationTokenTTL)
	if err != nil {
		return err
	}
	body := mailBody(s.cfg.MailAppURL, "/verify", token,
		"Confirm this email address to finish setting up your account.")
	return s.sendMail(ctx, user.Email, "Doketfire email verification", body)
}

// ConfirmEmailVerification verifies a verification token and marks the
// account verified.
func (s *Service) ConfirmEmailVerification(ctx context.Context, rawToken string) error {
	uid, err := s.parseMailToken(rawToken, emailVerificationTokenType)
	if err != nil {
		return err
	}
	ms := s.now().UnixMilli()
	return store.WithTx(ctx, s.db, func(tx *sql.Tx) error {
		result, err := tx.ExecContext(ctx, `
			UPDATE _dk_users SET verified = 1, updated_at = ?, version = version + 1
			WHERE id = ?`, ms, uid)
		if err != nil {
			return fmt.Errorf("auth: mark user verified: %w", err)
		}
		affected, err := result.RowsAffected()
		if err != nil {
			return fmt.Errorf("auth: mark user verified: %w", err)
		}
		if affected == 0 {
			return apperr.E("auth.verification.confirm", apperr.CodeNotFound, "user not found", nil)
		}
		return s.insertAudit(ctx, tx, uid, "user.verified", uid, nil)
	})
}

// RequestEmailChange emails an email-change token to the new address. To
// avoid account enumeration it is a silent no-op when the new address is the
// account's current email or is already owned by another account. Email-less
// (anonymous) accounts may request a change: possession of the new inbox is
// proven at confirm time.
func (s *Service) RequestEmailChange(ctx context.Context, userID, newEmail string) error {
	if s.cfg.Mailer == nil {
		return mailNotConfigured()
	}
	normalized, err := normalizeEmail(newEmail)
	if err != nil {
		return err
	}
	user, err := s.userByID(ctx, s.db, strings.TrimSpace(userID))
	if errors.Is(err, sql.ErrNoRows) {
		return apperr.E("auth.email_change.request", apperr.CodeNotFound, "user not found", err)
	}
	if err != nil {
		return err
	}
	if strings.EqualFold(normalized, user.Email) {
		return nil
	}
	owner, err := s.userByEmail(ctx, s.db, normalized)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if err == nil && owner.ID != user.ID {
		return nil
	}
	token, err := s.signEmailChangeToken(user, normalized)
	if err != nil {
		return err
	}
	body := mailBody(s.cfg.MailAppURL, "/change-email", token,
		"Confirm this email change. Confirming will change your login email to this new address and sign out all sessions.")
	return s.sendMail(ctx, normalized, "Doketfire email change", body)
}

// ConfirmEmailChange verifies an email-change token and replaces the account
// email (marking it verified, since control of the new inbox is proven) and
// revokes every refresh session in the same transaction. API keys are not
// revoked.
func (s *Service) ConfirmEmailChange(ctx context.Context, rawToken string) error {
	uid, newEmail, err := s.parseEmailChangeToken(rawToken)
	if err != nil {
		return err
	}
	ms := s.now().UnixMilli()
	return store.WithTx(ctx, s.db, func(tx *sql.Tx) error {
		user, err := s.userByID(ctx, tx, uid)
		if errors.Is(err, sql.ErrNoRows) {
			return apperr.E("auth.email_change.confirm", apperr.CodeNotFound, "user not found", nil)
		}
		if err != nil {
			return err
		}
		oldEmail := user.Email
		result, err := tx.ExecContext(ctx, `
			UPDATE _dk_users SET email = ?, verified = 1, updated_at = ?, version = version + 1
			WHERE id = ?`, newEmail, ms, uid)
		if err != nil {
			if isConflict(err) {
				return apperr.E("auth.email_change.confirm", apperr.CodeConflict, "email is already registered", err).
					WithDetail("field", "email")
			}
			return fmt.Errorf("auth: change user email: %w", err)
		}
		affected, err := result.RowsAffected()
		if err != nil {
			return fmt.Errorf("auth: change user email: %w", err)
		}
		if affected == 0 {
			return apperr.E("auth.email_change.confirm", apperr.CodeNotFound, "user not found", nil)
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE _dk_sessions SET revoked_at = ?
			WHERE user_id = ? AND revoked_at IS NULL`, ms, uid); err != nil {
			return fmt.Errorf("auth: revoke user sessions: %w", err)
		}
		return s.insertAudit(ctx, tx, uid, "user.email_changed", uid, map[string]any{
			"email":          newEmail,
			"previous_email": oldEmail,
		})
	})
}

func (s *Service) sendMail(ctx context.Context, to, subject, body string) error {
	if err := s.cfg.Mailer.Send(ctx, to, subject, body); err != nil {
		return fmt.Errorf("auth: send email: %w", err)
	}
	return nil
}

// mailBody renders the plain-text body. With an app URL it carries a link;
// either way the raw token is present for clients that prefer deep links.
func mailBody(appURL, path, token, explanation string) string {
	var b strings.Builder
	b.WriteString(explanation + "\n\n")
	if strings.TrimSpace(appURL) != "" {
		b.WriteString(strings.TrimSuffix(strings.TrimSpace(appURL), "/") + path + "?token=" + token + "\n\n")
	}
	b.WriteString("Token: " + token + "\n")
	return b.String()
}

func (s *Service) signMailToken(user User, purpose string, ttl time.Duration) (string, error) {
	return s.signMailTokenWithNewEmail(user, purpose, ttl, "")
}

// signEmailChangeToken signs an email-change token bound to newEmail (the
// new_email claim), which confirm requires.
func (s *Service) signEmailChangeToken(user User, newEmail string) (string, error) {
	return s.signMailTokenWithNewEmail(user, emailChangeTokenType, EmailChangeTokenTTL, newEmail)
}

func (s *Service) signMailTokenWithNewEmail(user User, purpose string, ttl time.Duration, newEmail string) (string, error) {
	now := s.now()
	claims := accessClaims{
		RegisteredClaims: jwt.RegisteredClaims{
			Issuer:    s.cfg.Issuer,
			Audience:  jwt.ClaimStrings{s.cfg.Audience},
			Subject:   user.ID,
			ID:        ulid.Make().String(),
			IssuedAt:  jwt.NewNumericDate(now),
			NotBefore: jwt.NewNumericDate(now),
			ExpiresAt: jwt.NewNumericDate(now.Add(ttl)),
		},
		Email:     user.Email,
		TokenType: purpose,
		NewEmail:  newEmail,
	}
	raw, err := jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString(s.cfg.Secret)
	if err != nil {
		return "", fmt.Errorf("auth: sign %s token: %w", purpose, err)
	}
	return raw, nil
}

func (s *Service) parseMailToken(raw, purpose string) (string, error) {
	claims, err := s.parseMailTokenClaims(raw, purpose)
	if err != nil {
		return "", err
	}
	return claims.Subject, nil
}

// parseEmailChangeToken verifies an email-change token and returns its
// subject and normalized new_email claim. An empty or malformed new_email
// claim is unauthorized: only tokens minted by RequestEmailChange bind a
// target address.
func (s *Service) parseEmailChangeToken(raw string) (string, string, error) {
	claims, err := s.parseMailTokenClaims(raw, emailChangeTokenType)
	if err != nil {
		return "", "", err
	}
	if strings.TrimSpace(claims.NewEmail) == "" {
		return "", "", unauthorized("invalid token")
	}
	normalized, err := normalizeEmail(claims.NewEmail)
	if err != nil {
		return "", "", unauthorized("invalid token")
	}
	return claims.Subject, normalized, nil
}

func (s *Service) parseMailTokenClaims(raw, purpose string) (*accessClaims, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, unauthorized("token is required")
	}
	parser := jwt.NewParser(jwt.WithValidMethods([]string{jwt.SigningMethodHS256.Alg()}))
	token, err := parser.ParseWithClaims(raw, &accessClaims{}, func(t *jwt.Token) (any, error) {
		if t.Method.Alg() != jwt.SigningMethodHS256.Alg() {
			return nil, errors.New("unexpected signing method")
		}
		return s.cfg.Secret, nil
	})
	if err != nil || token == nil || !token.Valid {
		return nil, unauthorized("invalid token")
	}
	claims, ok := token.Claims.(*accessClaims)
	if !ok || claims.Subject == "" {
		return nil, unauthorized("invalid token")
	}
	if claims.TokenType != purpose {
		return nil, unauthorized("token is not a " + purpose + " token")
	}
	if claims.Issuer != s.cfg.Issuer || !slices.Contains(claims.Audience, s.cfg.Audience) {
		return nil, unauthorized("invalid token")
	}
	if claims.ExpiresAt == nil || claims.ExpiresAt.Before(s.now()) {
		return nil, unauthorized("token expired")
	}
	return claims, nil
}
