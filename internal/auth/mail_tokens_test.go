package auth

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/doketfire/doketfire/internal/apperr"
)

type capturedMail struct {
	to, subject, body string
}

type fakeMailer struct {
	mu   sync.Mutex
	sent []capturedMail
}

func (f *fakeMailer) Send(_ context.Context, to, subject, body string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sent = append(f.sent, capturedMail{to: to, subject: subject, body: body})
	return nil
}

func (f *fakeMailer) messages() []capturedMail {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]capturedMail(nil), f.sent...)
}

// tokenFromBody extracts the JWT from a rendered mail body (link or Token: line).
func tokenFromBody(t *testing.T, body string) string {
	t.Helper()
	for _, line := range strings.Split(body, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "Token: ") {
			return strings.TrimSpace(strings.TrimPrefix(line, "Token: "))
		}
		if idx := strings.Index(line, "token="); idx >= 0 {
			rest := line[idx+len("token="):]
			if end := strings.IndexAny(rest, " \t\r&"); end >= 0 {
				rest = rest[:end]
			}
			return rest
		}
	}
	t.Fatalf("no token found in mail body:\n%s", body)
	return ""
}

func newMailTestService(t *testing.T, fake *fakeMailer) *Service {
	t.Helper()
	return newTestService(t, openAuthDB(t), Config{
		Mailer:     fake,
		MailAppURL: "https://app.example.com",
	})
}

func TestPasswordResetFlow(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fake := &fakeMailer{}
	svc := newMailTestService(t, fake)

	reg, err := svc.Register(ctx, RegisterRequest{Email: "user@example.com", Password: "old correct horse"})
	if err != nil {
		t.Fatalf("Register: %v", err)
	}

	if err := svc.RequestPasswordReset(ctx, "user@example.com"); err != nil {
		t.Fatalf("RequestPasswordReset: %v", err)
	}
	mails := fake.messages()
	if len(mails) != 1 || mails[0].to != "user@example.com" || !strings.Contains(mails[0].subject, "password reset") {
		t.Fatalf("mails = %+v, want one reset mail", mails)
	}
	if !strings.Contains(mails[0].body, "https://app.example.com/reset?token=") {
		t.Fatalf("mail body missing reset link:\n%s", mails[0].body)
	}
	token := tokenFromBody(t, mails[0].body)

	// The reset token is not an access token.
	if _, err := svc.Authenticate(bearer(token)); err == nil {
		t.Fatal("reset token accepted as access token")
	}
	// Nor can it verify an email (purpose binding).
	if err := svc.ConfirmEmailVerification(ctx, token); err == nil {
		t.Fatal("reset token accepted for email verification")
	}

	if err := svc.ConfirmPasswordReset(ctx, token, "new correct horse"); err != nil {
		t.Fatalf("ConfirmPasswordReset: %v", err)
	}
	if _, err := svc.Login(ctx, LoginRequest{Email: "user@example.com", Password: "old correct horse"}); err == nil {
		t.Fatal("old password still works after reset")
	}
	if _, err := svc.Login(ctx, LoginRequest{Email: "user@example.com", Password: "new correct horse"}); err != nil {
		t.Fatalf("login with new password: %v", err)
	}
	// The reset revokes existing refresh sessions (SetPassword semantics).
	if _, err := svc.Refresh(ctx, reg.Tokens.RefreshToken); err == nil {
		t.Fatal("pre-reset refresh token still works after reset")
	}
}

func TestPasswordResetUnknownEmailIsSilent(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fake := &fakeMailer{}
	svc := newMailTestService(t, fake)
	if _, err := svc.Register(ctx, RegisterRequest{Email: "real@example.com", Password: "correct horse battery"}); err != nil {
		t.Fatalf("Register: %v", err)
	}

	if err := svc.RequestPasswordReset(ctx, "ghost@example.com"); err != nil {
		t.Fatalf("RequestPasswordReset(unknown) = %v, want nil (no enumeration)", err)
	}
	if got := len(fake.messages()); got != 0 {
		t.Fatalf("mails sent = %d, want 0 for unknown email", got)
	}
	if err := svc.RequestPasswordReset(ctx, "not-an-email"); err == nil {
		t.Fatal("malformed email accepted")
	}
	// Access tokens cannot be used as reset tokens.
	reg, _ := svc.Login(ctx, LoginRequest{Email: "real@example.com", Password: "correct horse battery"})
	if err := svc.ConfirmPasswordReset(ctx, reg.Tokens.AccessToken, "whatever12345"); err == nil {
		t.Fatal("access token accepted as reset token")
	}
}

func TestEmailVerificationFlow(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fake := &fakeMailer{}
	svc := newMailTestService(t, fake)

	reg, err := svc.Register(ctx, RegisterRequest{Email: "verify@example.com", Password: "correct horse battery"})
	if err != nil {
		t.Fatalf("Register: %v", err)
	}
	if reg.User.Verified {
		t.Fatal("registered user unexpectedly verified")
	}

	if err := svc.RequestEmailVerification(ctx, reg.User.ID); err != nil {
		t.Fatalf("RequestEmailVerification: %v", err)
	}
	mails := fake.messages()
	if len(mails) != 1 || !strings.Contains(mails[0].subject, "verification") {
		t.Fatalf("mails = %+v, want one verification mail", mails)
	}
	token := tokenFromBody(t, mails[0].body)

	if err := svc.ConfirmEmailVerification(ctx, token); err != nil {
		t.Fatalf("ConfirmEmailVerification: %v", err)
	}
	user, err := svc.GetUser(ctx, reg.User.ID)
	if err != nil {
		t.Fatalf("GetUser: %v", err)
	}
	if !user.Verified {
		t.Fatal("user still unverified after confirm")
	}

	// Idempotent: a second request sends nothing.
	if err := svc.RequestEmailVerification(ctx, reg.User.ID); err != nil {
		t.Fatalf("second RequestEmailVerification: %v", err)
	}
	if got := len(fake.messages()); got != 1 {
		t.Fatalf("mails after idempotent request = %d, want 1", got)
	}

	// Email-less accounts cannot request verification.
	anon, err := svc.SignInAnonymous(ctx)
	if err != nil {
		t.Fatalf("SignInAnonymous: %v", err)
	}
	if err := svc.RequestEmailVerification(ctx, anon.User.ID); err == nil {
		t.Fatal("verification requested for email-less account")
	}
}

func TestMailFlowsRequireMailer(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	svc := newTestService(t, openAuthDB(t), Config{})
	reg, err := svc.Register(ctx, RegisterRequest{Email: "nomail@example.com", Password: "correct horse battery"})
	if err != nil {
		t.Fatalf("Register: %v", err)
	}
	if err := svc.RequestPasswordReset(ctx, "nomail@example.com"); err == nil ||
		!strings.Contains(err.Error(), "mail is not configured") {
		t.Fatalf("RequestPasswordReset without mailer = %v, want not-configured", err)
	}
	if err := svc.RequestEmailVerification(ctx, reg.User.ID); err == nil ||
		!strings.Contains(err.Error(), "mail is not configured") {
		t.Fatalf("RequestEmailVerification without mailer = %v, want not-configured", err)
	}
}

func TestEmailChangeFlow(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fake := &fakeMailer{}
	svc := newMailTestService(t, fake)

	reg, err := svc.Register(ctx, RegisterRequest{Email: "old@example.com", Password: "correct horse battery"})
	if err != nil {
		t.Fatalf("Register: %v", err)
	}
	if reg.User.Verified || reg.User.Version != 1 {
		t.Fatalf("registered user = %+v, want unverified version 1", reg.User)
	}

	// An API key created before the change must survive it.
	key, err := svc.CreateAPIKey(ctx, reg.User.ID, CreateAPIKeyRequest{Name: "ci", Scopes: []string{"records:read"}})
	if err != nil {
		t.Fatalf("CreateAPIKey: %v", err)
	}

	if err := svc.RequestEmailChange(ctx, reg.User.ID, "new@example.com"); err != nil {
		t.Fatalf("RequestEmailChange: %v", err)
	}
	mails := fake.messages()
	if len(mails) != 1 || mails[0].to != "new@example.com" || mails[0].subject != "Doketfire email change" {
		t.Fatalf("mails = %+v, want one email-change mail to the new address only", mails)
	}
	if !strings.Contains(mails[0].body, "https://app.example.com/change-email?token=") {
		t.Fatalf("mail body missing change-email link:\n%s", mails[0].body)
	}
	if !strings.Contains(mails[0].body, "change your login email") || !strings.Contains(mails[0].body, "sign out all sessions") {
		t.Fatalf("mail body missing warning:\n%s", mails[0].body)
	}
	token := tokenFromBody(t, mails[0].body)

	// Refresh works before confirm.
	refreshed, err := svc.Refresh(ctx, reg.Tokens.RefreshToken)
	if err != nil {
		t.Fatalf("Refresh before confirm: %v", err)
	}
	preConfirmRefresh := refreshed.RefreshToken

	if err := svc.ConfirmEmailChange(ctx, token); err != nil {
		t.Fatalf("ConfirmEmailChange: %v", err)
	}

	user, err := svc.GetUser(ctx, reg.User.ID)
	if err != nil {
		t.Fatalf("GetUser: %v", err)
	}
	if user.Email != "new@example.com" || !user.Verified || user.Version != 2 {
		t.Fatalf("user after confirm = %+v, want new@example.com verified version 2", user)
	}

	// Login with the new email works; the old email no longer resolves.
	if _, err := svc.Login(ctx, LoginRequest{Email: "new@example.com", Password: "correct horse battery"}); err != nil {
		t.Fatalf("login with new email: %v", err)
	}
	if _, err := svc.Login(ctx, LoginRequest{Email: "old@example.com", Password: "correct horse battery"}); err == nil {
		t.Fatal("login with old email still works after change")
	}

	// Sessions issued before confirm are revoked.
	if _, err := svc.Refresh(ctx, preConfirmRefresh); err == nil {
		t.Fatal("pre-confirm refresh token still works after confirm")
	}

	// API keys are not revoked by an email change.
	p, err := svc.Authenticate(bearer(key.Token))
	if err != nil {
		t.Fatalf("api key after email change: %v", err)
	}
	if p.ID != reg.User.ID || p.KeyID != key.ID {
		t.Fatalf("principal after email change = %+v", p)
	}

	// Audit row records both addresses.
	var metadata sql.NullString
	if err := svc.db.QueryRowContext(ctx,
		`SELECT metadata FROM _dk_audit WHERE action = 'user.email_changed' AND actor_id = ?`, reg.User.ID,
	).Scan(&metadata); err != nil {
		t.Fatalf("query audit: %v", err)
	}
	var payload map[string]any
	if err := json.Unmarshal([]byte(metadata.String), &payload); err != nil {
		t.Fatalf("decode audit metadata: %v", err)
	}
	if payload["email"] != "new@example.com" || payload["previous_email"] != "old@example.com" {
		t.Fatalf("audit metadata = %v, want new and previous emails", payload)
	}

	// Replaying the same token is harmless (sessions already revoked).
	if err := svc.ConfirmEmailChange(ctx, token); err != nil {
		t.Fatalf("replay ConfirmEmailChange: %v", err)
	}
}

func TestEmailChangeCrossPurposeRejections(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fake := &fakeMailer{}
	svc := newMailTestService(t, fake)

	reg, err := svc.Register(ctx, RegisterRequest{Email: "cross@example.com", Password: "correct horse battery"})
	if err != nil {
		t.Fatalf("Register: %v", err)
	}
	accessToken := reg.Tokens.AccessToken

	if err := svc.RequestPasswordReset(ctx, "cross@example.com"); err != nil {
		t.Fatalf("RequestPasswordReset: %v", err)
	}
	if err := svc.RequestEmailVerification(ctx, reg.User.ID); err != nil {
		t.Fatalf("RequestEmailVerification: %v", err)
	}
	if err := svc.RequestEmailChange(ctx, reg.User.ID, "cross-new@example.com"); err != nil {
		t.Fatalf("RequestEmailChange: %v", err)
	}
	mails := fake.messages()
	if len(mails) != 3 {
		t.Fatalf("mails = %d, want 3", len(mails))
	}
	resetToken := tokenFromBody(t, mails[0].body)
	verificationToken := tokenFromBody(t, mails[1].body)
	emailChangeToken := tokenFromBody(t, mails[2].body)

	// The email-change token is rejected everywhere else.
	if _, err := svc.Authenticate(bearer(emailChangeToken)); err == nil {
		t.Fatal("email-change token accepted as access token")
	}
	if err := svc.ConfirmPasswordReset(ctx, emailChangeToken, "new correct horse"); err == nil {
		t.Fatal("email-change token accepted for password reset")
	}
	if err := svc.ConfirmEmailVerification(ctx, emailChangeToken); err == nil {
		t.Fatal("email-change token accepted for email verification")
	}

	// Reset and verification tokens are rejected as email-change tokens and
	// as access tokens.
	for name, tok := range map[string]string{"reset": resetToken, "verification": verificationToken} {
		if _, err := svc.Authenticate(bearer(tok)); err == nil {
			t.Fatalf("%s token accepted as access token", name)
		}
		if err := svc.ConfirmEmailChange(ctx, tok); err == nil {
			t.Fatalf("%s token accepted for email change", name)
		}
	}
	if err := svc.ConfirmEmailVerification(ctx, resetToken); err == nil {
		t.Fatal("reset token accepted for email verification")
	}
	if err := svc.ConfirmPasswordReset(ctx, verificationToken, "new correct horse"); err == nil {
		t.Fatal("verification token accepted for password reset")
	}

	// Access tokens are rejected by every mail confirm endpoint.
	if err := svc.ConfirmEmailChange(ctx, accessToken); err == nil {
		t.Fatal("access token accepted for email change")
	}
	if err := svc.ConfirmPasswordReset(ctx, accessToken, "new correct horse"); err == nil {
		t.Fatal("access token accepted for password reset")
	}
	if err := svc.ConfirmEmailVerification(ctx, accessToken); err == nil {
		t.Fatal("access token accepted for email verification")
	}

	// An email-change-purpose token without a bound new_email is rejected.
	emptyBound, err := svc.signMailToken(reg.User, emailChangeTokenType, EmailChangeTokenTTL)
	if err != nil {
		t.Fatalf("signMailToken: %v", err)
	}
	if err := svc.ConfirmEmailChange(ctx, emptyBound); !apperr.IsCode(err, apperr.CodeUnauthorized) {
		t.Fatalf("ConfirmEmailChange(empty new_email) = %v, want unauthorized", err)
	}
	// A malformed bound new_email is rejected as unauthorized, not validation.
	malformedBound, err := svc.signEmailChangeToken(reg.User, "not-an-email")
	if err != nil {
		t.Fatalf("signEmailChangeToken: %v", err)
	}
	if err := svc.ConfirmEmailChange(ctx, malformedBound); !apperr.IsCode(err, apperr.CodeUnauthorized) {
		t.Fatalf("ConfirmEmailChange(malformed new_email) = %v, want unauthorized", err)
	}

	// None of the rejections changed the account.
	user, err := svc.GetUser(ctx, reg.User.ID)
	if err != nil {
		t.Fatalf("GetUser: %v", err)
	}
	if user.Email != "cross@example.com" {
		t.Fatalf("user email = %q after rejected confirms, want cross@example.com", user.Email)
	}
}

func TestEmailChangeExpiredToken(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fake := &fakeMailer{}
	svc := newMailTestService(t, fake)

	reg, err := svc.Register(ctx, RegisterRequest{Email: "expired@example.com", Password: "correct horse battery"})
	if err != nil {
		t.Fatalf("Register: %v", err)
	}
	if err := svc.RequestEmailChange(ctx, reg.User.ID, "expired-new@example.com"); err != nil {
		t.Fatalf("RequestEmailChange: %v", err)
	}
	token := tokenFromBody(t, fake.messages()[0].body)

	now := time.Now().UTC()
	svc.now = func() time.Time { return now.Add(EmailChangeTokenTTL + time.Hour) }
	if err := svc.ConfirmEmailChange(ctx, token); !apperr.IsCode(err, apperr.CodeUnauthorized) {
		t.Fatalf("ConfirmEmailChange(expired) = %v, want unauthorized", err)
	}
}

func TestEmailChangeRequestSilentCases(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fake := &fakeMailer{}
	svc := newMailTestService(t, fake)

	reg, err := svc.Register(ctx, RegisterRequest{Email: "owner@example.com", Password: "correct horse battery"})
	if err != nil {
		t.Fatalf("Register: %v", err)
	}
	if _, err := svc.Register(ctx, RegisterRequest{Email: "taken@example.com", Password: "correct horse battery"}); err != nil {
		t.Fatalf("Register taken: %v", err)
	}

	// New address already owned by another account: silent, no mail.
	if err := svc.RequestEmailChange(ctx, reg.User.ID, "taken@example.com"); err != nil {
		t.Fatalf("RequestEmailChange(taken) = %v, want nil (silent)", err)
	}
	// New address is the current address: silent, no mail.
	if err := svc.RequestEmailChange(ctx, reg.User.ID, "OWNER@example.com"); err != nil {
		t.Fatalf("RequestEmailChange(current) = %v, want nil (silent)", err)
	}
	if got := len(fake.messages()); got != 0 {
		t.Fatalf("mails sent = %d, want 0 for silent cases", got)
	}

	// Malformed new email is a validation error carrying field=email.
	err = svc.RequestEmailChange(ctx, reg.User.ID, "not-an-email")
	if !apperr.IsCode(err, apperr.CodeValidation) {
		t.Fatalf("RequestEmailChange(malformed) = %v, want validation", err)
	}
	var appErr *apperr.Error
	if !errors.As(err, &appErr) || appErr.Details["field"] != "email" {
		t.Fatalf("RequestEmailChange(malformed) details = %+v, want field=email", err)
	}

	// Unknown principal is a 404.
	if err := svc.RequestEmailChange(ctx, "01missinguser0000000000", "fresh@example.com"); !apperr.IsCode(err, apperr.CodeNotFound) {
		t.Fatalf("RequestEmailChange(gone user) = %v, want not found", err)
	}
}

func TestEmailChangeConflictAtConfirm(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fake := &fakeMailer{}
	svc := newMailTestService(t, fake)

	reg, err := svc.Register(ctx, RegisterRequest{Email: "race@example.com", Password: "correct horse battery"})
	if err != nil {
		t.Fatalf("Register: %v", err)
	}
	if err := svc.RequestEmailChange(ctx, reg.User.ID, "raced@example.com"); err != nil {
		t.Fatalf("RequestEmailChange: %v", err)
	}
	token := tokenFromBody(t, fake.messages()[0].body)

	// Simulate the race: another account registers the target between
	// request and confirm.
	if _, err := svc.Register(ctx, RegisterRequest{Email: "raced@example.com", Password: "correct horse battery"}); err != nil {
		t.Fatalf("Register raced: %v", err)
	}

	err = svc.ConfirmEmailChange(ctx, token)
	if !apperr.IsCode(err, apperr.CodeConflict) {
		t.Fatalf("ConfirmEmailChange(conflict) = %v, want conflict", err)
	}
	var appErr *apperr.Error
	if !errors.As(err, &appErr) || appErr.Details["field"] != "email" ||
		appErr.Message != "email is already registered" {
		t.Fatalf("ConfirmEmailChange(conflict) = %+v, want field=email already-registered", err)
	}

	// The failed confirm rolled back: email unchanged, sessions intact.
	user, err := svc.GetUser(ctx, reg.User.ID)
	if err != nil {
		t.Fatalf("GetUser: %v", err)
	}
	if user.Email != "race@example.com" {
		t.Fatalf("user email = %q after conflict, want race@example.com", user.Email)
	}
	if _, err := svc.Refresh(ctx, reg.Tokens.RefreshToken); err != nil {
		t.Fatalf("refresh after failed confirm (sessions must be intact): %v", err)
	}
	var audits int
	if err := svc.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM _dk_audit WHERE action = 'user.email_changed' AND actor_id = ?`, reg.User.ID,
	).Scan(&audits); err != nil {
		t.Fatalf("query audit count: %v", err)
	}
	if audits != 0 {
		t.Fatalf("user.email_changed audits = %d, want 0 after conflict rollback", audits)
	}
}

func TestEmailChangeAnonymousAccount(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fake := &fakeMailer{}
	svc := newMailTestService(t, fake)

	anon, err := svc.SignInAnonymous(ctx)
	if err != nil {
		t.Fatalf("SignInAnonymous: %v", err)
	}
	if anon.User.Email != "" {
		t.Fatalf("anonymous user email = %q, want empty", anon.User.Email)
	}

	if err := svc.RequestEmailChange(ctx, anon.User.ID, "anon-new@example.com"); err != nil {
		t.Fatalf("RequestEmailChange(anonymous): %v", err)
	}
	mails := fake.messages()
	if len(mails) != 1 || mails[0].to != "anon-new@example.com" {
		t.Fatalf("mails = %+v, want one mail to the new address", mails)
	}
	token := tokenFromBody(t, mails[0].body)
	if err := svc.ConfirmEmailChange(ctx, token); err != nil {
		t.Fatalf("ConfirmEmailChange(anonymous): %v", err)
	}
	user, err := svc.GetUser(ctx, anon.User.ID)
	if err != nil {
		t.Fatalf("GetUser: %v", err)
	}
	if user.Email != "anon-new@example.com" || !user.Verified || user.Version != 2 {
		t.Fatalf("anonymous user after confirm = %+v, want new email verified version 2", user)
	}
	var metadata sql.NullString
	if err := svc.db.QueryRowContext(ctx,
		`SELECT metadata FROM _dk_audit WHERE action = 'user.email_changed' AND actor_id = ?`, anon.User.ID,
	).Scan(&metadata); err != nil {
		t.Fatalf("query audit: %v", err)
	}
	var payload map[string]any
	if err := json.Unmarshal([]byte(metadata.String), &payload); err != nil {
		t.Fatalf("decode audit metadata: %v", err)
	}
	if payload["email"] != "anon-new@example.com" || payload["previous_email"] != "" {
		t.Fatalf("audit metadata = %v, want new email and empty previous_email", payload)
	}
}

func TestEmailChangeRequiresMailer(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	svc := newTestService(t, openAuthDB(t), Config{})
	reg, err := svc.Register(ctx, RegisterRequest{Email: "nomail-change@example.com", Password: "correct horse battery"})
	if err != nil {
		t.Fatalf("Register: %v", err)
	}
	if err := svc.RequestEmailChange(ctx, reg.User.ID, "nomail-new@example.com"); err == nil ||
		!strings.Contains(err.Error(), "mail is not configured") {
		t.Fatalf("RequestEmailChange without mailer = %v, want not-configured", err)
	}
}

func TestEmailChangeAPIKeyRegressionEmailLessAccount(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	svc := newMailTestService(t, &fakeMailer{})

	anon, err := svc.SignInAnonymous(ctx)
	if err != nil {
		t.Fatalf("SignInAnonymous: %v", err)
	}
	created, err := svc.CreateAPIKey(ctx, anon.User.ID, CreateAPIKeyRequest{
		Name: "anon-key", Scopes: []string{"records:read"},
	})
	if err != nil {
		t.Fatalf("CreateAPIKey: %v", err)
	}
	if !strings.HasPrefix(created.Token, "dk1_") {
		t.Fatalf("api key token = %q, want dk1_ prefix", created.Token)
	}
	// Regression (G12): a NULL email must not break API-key authentication.
	p, err := svc.Authenticate(bearer(created.Token))
	if err != nil {
		t.Fatalf("Authenticate api key for email-less account: %v", err)
	}
	if p.ID != anon.User.ID || p.KeyID != created.ID || p.Email != "" {
		t.Fatalf("principal = %+v, want anonymous user with empty email", p)
	}
}
