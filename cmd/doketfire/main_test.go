package main

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

const testSchema = `
version: 1
project: cli
tables:
  notes:
    fields:
      text: { type: text, required: true }
    permissions:
      list: "true"
      read: "true"
      create: "true"
    realtime: true
`

func TestRunVersionHelpAndUnknownCommand(t *testing.T) {
	for _, arg := range []string{"version", "--version", "-v", "help", "--help", "-h"} {
		if err := run([]string{arg}); err != nil {
			t.Fatalf("run(%q): %v", arg, err)
		}
	}
	if err := run([]string{"nonexistent-command"}); err == nil {
		t.Fatal("expected error for nonexistent command")
	}
}

func TestServeRejectsUnknownFlagsAndMissingConfig(t *testing.T) {
	if err := run([]string{"serve", "--invalid-unknown-flag"}); err == nil {
		t.Fatal("expected error for unknown flag")
	}
	if err := run([]string{"serve", "-config", filepath.Join(t.TempDir(), "missing.yaml")}); err == nil {
		t.Fatal("expected error for missing config")
	}
}

func TestCheckAndSuperuserCommands(t *testing.T) {
	dir := t.TempDir()
	cfgPath, _ := writeProject(t, dir, "app.db")
	args := []string{"-config", cfgPath}

	if err := run(append([]string{"superuser"}, append(args,
		"-email", "admin@example.com", "-password", "super-secret-123")...)); err != nil {
		t.Fatalf("create superuser: %v", err)
	}
	if err := run(append([]string{"check"}, args...)); err != nil {
		t.Fatalf("check: %v", err)
	}
	if err := run(append([]string{"superuser"}, append(args,
		"-email", "admin@example.com", "-password", "super-secret-123")...)); err == nil {
		t.Fatal("expected error for duplicate superuser")
	}
	if err := run([]string{"superuser", "-config", cfgPath}); err == nil {
		t.Fatal("expected error for superuser without credentials")
	}
}

func TestBackupAndRestoreCommands(t *testing.T) {
	dir := t.TempDir()
	cfgPath, _ := writeProject(t, dir, "app.db")
	if err := run([]string{"superuser", "-config", cfgPath,
		"-email", "admin@example.com", "-password", "super-secret-123"}); err != nil {
		t.Fatalf("create superuser: %v", err)
	}

	backup := filepath.Join(dir, "backup.sqlite")
	if err := run([]string{"backup", "-config", cfgPath, "-out", backup}); err != nil {
		t.Fatalf("backup: %v", err)
	}
	if st, err := os.Stat(backup); err != nil || st.Size() == 0 {
		t.Fatalf("backup file: %v", err)
	}

	restoredDir := filepath.Join(dir, "restored")
	restoredCfg, _ := writeProject(t, restoredDir, "app.db")
	if err := run([]string{"restore", "-config", restoredCfg, "-in", backup}); err != nil {
		t.Fatalf("restore: %v", err)
	}
	if err := run(append([]string{"check"}, "-config", restoredCfg)); err != nil {
		t.Fatalf("check restored database: %v", err)
	}
	if err := run([]string{"superuser", "-config", restoredCfg,
		"-email", "admin@example.com", "-password", "super-secret-123"}); err == nil {
		t.Fatal("restored database must still contain the administrator")
	}

	if err := run([]string{"restore", "-config", restoredCfg, "-in", filepath.Join(dir, "missing.sqlite")}); err == nil {
		t.Fatal("expected error for missing backup")
	}
}

func TestConfigPathDefaultsToNoFile(t *testing.T) {
	t.Setenv("DOKET_CONFIG", "")
	if got := configPath(nil); got != "" {
		t.Fatalf("default config path = %q, want empty (schema + defaults)", got)
	}
	t.Setenv("DOKET_CONFIG", "./custom.yaml")
	if got := configPath(nil); got != "./custom.yaml" {
		t.Fatalf("DOKET_CONFIG path = %q, want ./custom.yaml", got)
	}
	if got := configPath([]string{"-config", "./explicit.yaml"}); got != "./explicit.yaml" {
		t.Fatalf("explicit config path = %q", got)
	}
}

func TestEnvOr(t *testing.T) {
	t.Setenv("TEST_DK_VAR", "hello")
	if got := envOr("TEST_DK_VAR", "default"); got != "hello" {
		t.Fatalf("envOr = %q, want hello", got)
	}
	if got := envOr("TEST_DK_MISSING", "default"); got != "default" {
		t.Fatalf("envOr = %q, want default", got)
	}
}

func writeProject(t *testing.T, dir, dbName string) (string, string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	schemaPath := filepath.Join(dir, "doketfire.yaml")
	if err := os.WriteFile(schemaPath, []byte(testSchema), 0o600); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(dir, "config.yaml")
	cfg := fmt.Sprintf(`schema_path: %q
server:
  addr: 127.0.0.1:0
database:
  path: %q
auth:
  jwt_secret: 0123456789abcdef0123456789abcdef
`, schemaPath, filepath.Join(dir, dbName))
	if err := os.WriteFile(cfgPath, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	return cfgPath, schemaPath
}
