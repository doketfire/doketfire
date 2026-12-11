package mailer

import (
	"strings"
	"testing"
)

func TestNewSMTPValidation(t *testing.T) {
	t.Parallel()

	sender, err := NewSMTP("smtp.example.com", 0, "user", "pass", "no-reply@example.com")
	if err != nil {
		t.Fatalf("NewSMTP: %v", err)
	}
	if sender.Port != 587 {
		t.Fatalf("default port = %d, want 587", sender.Port)
	}

	invalid := []struct {
		host, from string
		port       int
	}{
		{"", "no-reply@example.com", 587},
		{"smtp.example.com", "", 587},
		{"smtp.example.com", "no-reply@example.com", 70000},
	}
	for _, tc := range invalid {
		if _, err := NewSMTP(tc.host, tc.port, "", "", tc.from); err == nil {
			t.Errorf("NewSMTP(%q, %d, %q) succeeded, want error", tc.host, tc.port, tc.from)
		}
	}
}

func TestBuildMessage(t *testing.T) {
	t.Parallel()
	msg := BuildMessage("no-reply@example.com", "user@example.com", "Doketfire password reset", "Token: abc\n")
	for _, want := range []string{
		"From: no-reply@example.com\r\n",
		"To: user@example.com\r\n",
		"Subject: Doketfire password reset\r\n",
		"Content-Type: text/plain; charset=utf-8\r\n",
		"Token: abc",
	} {
		if !strings.Contains(msg, want) {
			t.Errorf("message missing %q:\n%s", want, msg)
		}
	}
	if !strings.HasSuffix(msg, "\r\n") {
		t.Errorf("message should end with CRLF:\n%q", msg)
	}
}
