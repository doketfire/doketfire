package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestWebhookConfigValidation(t *testing.T) {
	t.Parallel()

	cfg := Default()
	cfg.Webhooks = []WebhookConfig{
		{Name: "crm", URL: "https://example.com/hook", Collections: []string{"posts"}, Actions: []string{"create", "delete"}, SecretEnv: "HOOK_SECRET"},
		{URL: "http://localhost:9000/hook"},
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("Validate valid webhooks: %v", err)
	}

	invalid := [][]WebhookConfig{
		{{URL: ""}},
		{{URL: "ftp://example.com/hook"}},
		{{URL: "https://example.com/hook", Actions: []string{"upsert"}}},
	}
	for _, hooks := range invalid {
		cfg.Webhooks = hooks
		if err := cfg.Validate(); err == nil {
			t.Errorf("Validate(%+v) succeeded, want error", hooks)
		}
	}
}

func TestWebhookConfigLoadFromYAML(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "config.yaml")
	body := `
schema_path: doketfire.yaml
webhooks:
  - name: crm
    url: https://example.com/hook
    collections: [posts, comments]
    actions: [create, update]
    secret_env: DOKET_WEBHOOK_CRM_SECRET
`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(cfg.Webhooks) != 1 {
		t.Fatalf("webhooks = %+v, want 1 entry", cfg.Webhooks)
	}
	hook := cfg.Webhooks[0]
	if hook.Name != "crm" || hook.URL != "https://example.com/hook" ||
		len(hook.Collections) != 2 || len(hook.Actions) != 2 || hook.SecretEnv != "DOKET_WEBHOOK_CRM_SECRET" {
		t.Fatalf("hook = %+v", hook)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("Validate loaded config: %v", err)
	}
}
