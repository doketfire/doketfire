package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestMailConfigValidation(t *testing.T) {
	t.Parallel()

	cfg := Default()
	cfg.Mail = MailConfig{Host: "smtp.example.com", Port: 587, From: "no-reply@example.com", AppURL: "https://app.example.com"}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("Validate valid mail: %v", err)
	}

	cfg.Mail.From = "  "
	if err := cfg.Validate(); err == nil {
		t.Fatal("Validate mail host without from succeeded, want error")
	}
	cfg.Mail.From = "no-reply@example.com"
	cfg.Mail.Port = 70000
	if err := cfg.Validate(); err == nil {
		t.Fatal("Validate mail with out-of-range port succeeded, want error")
	}
}

func TestMailConfigLoadFromYAML(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "config.yaml")
	body := `
schema_path: doketfire.yaml
mail:
  host: smtp.example.com
  port: 587
  username: doketfire
  password_env: SMTP_PASSWORD
  from: no-reply@example.com
  app_url: https://app.example.com
`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Mail.Host != "smtp.example.com" || cfg.Mail.Port != 587 ||
		cfg.Mail.Username != "doketfire" || cfg.Mail.PasswordEnv != "SMTP_PASSWORD" ||
		cfg.Mail.From != "no-reply@example.com" || cfg.Mail.AppURL != "https://app.example.com" {
		t.Fatalf("mail = %+v", cfg.Mail)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("Validate loaded config: %v", err)
	}
}
