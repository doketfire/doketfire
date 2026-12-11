package auth

import (
	"context"
	"testing"

	"github.com/doketfire/doketfire/internal/apperr"
)

func TestOwnSessionsLifecycle(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	svc := newTestService(t, openAuthDB(t), Config{})

	reg, err := svc.Register(ctx, RegisterRequest{Email: "owner@example.com", Password: "correct horse battery"})
	if err != nil {
		t.Fatalf("Register: %v", err)
	}
	login, err := svc.Login(ctx, LoginRequest{Email: "owner@example.com", Password: "correct horse battery"})
	if err != nil {
		t.Fatalf("Login: %v", err)
	}

	sessions, err := svc.ListOwnSessions(ctx, reg.User.ID)
	if err != nil {
		t.Fatalf("ListOwnSessions: %v", err)
	}
	if len(sessions) != 2 {
		t.Fatalf("sessions = %d, want 2", len(sessions))
	}
	if sessions[0].ID == "" || sessions[0].Family == "" || sessions[0].CreatedAt == 0 || sessions[0].ExpiresAt <= sessions[0].CreatedAt {
		t.Fatalf("session[0] = %+v", sessions[0])
	}

	// Revoke the newest (login) session: its refresh token dies, the older
	// register session keeps working.
	newest := sessions[0].ID
	if err := svc.RevokeOwnSession(ctx, reg.User.ID, newest); err != nil {
		t.Fatalf("RevokeOwnSession: %v", err)
	}
	if _, err := svc.Refresh(ctx, login.Tokens.RefreshToken); err == nil {
		t.Fatal("revoked session refresh token still works")
	}
	rotated, err := svc.Refresh(ctx, reg.Tokens.RefreshToken)
	if err != nil {
		t.Fatalf("surviving session refresh: %v", err)
	}

	// Revoking all remaining sessions cuts off the rotated token too.
	revoked, err := svc.RevokeAllOwnSessions(ctx, reg.User.ID)
	if err != nil {
		t.Fatalf("RevokeAllOwnSessions: %v", err)
	}
	if revoked != 1 {
		t.Fatalf("revoked = %d, want 1 remaining active session", revoked)
	}
	if _, err := svc.Refresh(ctx, rotated.RefreshToken); err == nil {
		t.Fatal("refresh token works after revoke-all")
	}
	sessions, err = svc.ListOwnSessions(ctx, reg.User.ID)
	if err != nil {
		t.Fatalf("ListOwnSessions after revoke-all: %v", err)
	}
	if len(sessions) != 0 {
		t.Fatalf("sessions after revoke-all = %d, want 0", len(sessions))
	}
}

func TestRevokeOwnSessionOwnership(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	svc := newTestService(t, openAuthDB(t), Config{})

	owner, err := svc.Register(ctx, RegisterRequest{Email: "owner@example.com", Password: "correct horse battery"})
	if err != nil {
		t.Fatalf("Register owner: %v", err)
	}
	other, err := svc.Register(ctx, RegisterRequest{Email: "other@example.com", Password: "correct horse battery"})
	if err != nil {
		t.Fatalf("Register other: %v", err)
	}
	otherSessions, err := svc.ListOwnSessions(ctx, other.User.ID)
	if err != nil || len(otherSessions) != 1 {
		t.Fatalf("other sessions = %+v, %v", otherSessions, err)
	}

	// Cross-user revoke is a plain 404 and must not affect the victim.
	err = svc.RevokeOwnSession(ctx, owner.User.ID, otherSessions[0].ID)
	if !apperr.IsCode(err, apperr.CodeNotFound) {
		t.Fatalf("cross-user revoke error = %v, want CodeNotFound", err)
	}
	if _, err := svc.Refresh(ctx, other.Tokens.RefreshToken); err != nil {
		t.Fatalf("victim session was revoked by another user: %v", err)
	}

	// Unknown ids behave the same.
	if err := svc.RevokeOwnSession(ctx, owner.User.ID, "01UNKNOWN0000000000000000"); !apperr.IsCode(err, apperr.CodeNotFound) {
		t.Fatalf("unknown session error = %v, want CodeNotFound", err)
	}
}

// Regression: the admin session list joins _dk_users.email; accounts created
// without one (anonymous, custom-token provisioned) have NULL email and must
// not break the scan (the panel's session modal returned 500).
func TestListSessionsToleratesEmailLessAccounts(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	svc := newTestService(t, openAuthDB(t), Config{})

	anon, err := svc.SignInAnonymous(ctx)
	if err != nil {
		t.Fatalf("SignInAnonymous: %v", err)
	}
	if _, err := svc.Register(ctx, RegisterRequest{Email: "regular@example.com", Password: "correct horse battery"}); err != nil {
		t.Fatalf("Register: %v", err)
	}

	for _, kind := range []string{"", "user"} {
		sessions, err := svc.ListSessions(ctx, kind, 100)
		if err != nil {
			t.Fatalf("ListSessions(kind=%q): %v", kind, err)
		}
		found := false
		for _, session := range sessions {
			if session.UserID == anon.User.ID {
				found = true
				if session.Email != "" {
					t.Fatalf("anonymous session email = %q, want empty", session.Email)
				}
			}
		}
		if !found {
			t.Fatalf("anonymous session missing in ListSessions(kind=%q): %+v", kind, sessions)
		}
	}
}
