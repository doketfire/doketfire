package auth

import (
	"context"
	"strings"
	"sync"
	"testing"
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
