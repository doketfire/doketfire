package main

import (
	"archive/zip"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/doketfire/doketfire/internal/store/sqlite"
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

func TestInitCommandCreatesSafeProjectScaffold(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "project")
	if err := run([]string{"init", dir}); err != nil {
		t.Fatalf("init: %v", err)
	}
	for _, name := range []string{"doketfire.yaml", "config.yaml", ".gitignore", "README.md"} {
		if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
			t.Fatalf("generated %s: %v", name, err)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "data")); !os.IsNotExist(err) {
		t.Fatalf("init must not create runtime data: %v", err)
	}
	if err := run([]string{"init", dir}); err == nil {
		t.Fatal("expected init to refuse overwriting generated files")
	}
	if err := run([]string{"init", dir, "extra"}); err == nil {
		t.Fatal("expected init to reject multiple directories")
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

func TestHealthcheckCommand(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/ready" {
			t.Fatalf("unexpected path %q", r.URL.Path)
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	if err := run([]string{"healthcheck", "-url", server.URL + "/api/ready"}); err != nil {
		t.Fatalf("healthcheck: %v", err)
	}

	unhealthy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer unhealthy.Close()
	if err := run([]string{"healthcheck", "-url", unhealthy.URL}); err == nil {
		t.Fatal("expected healthcheck to fail on 503")
	}
	closed := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	closedURL := closed.URL
	closed.Close()
	if err := run([]string{"healthcheck", "-url", closedURL}); err == nil {
		t.Fatal("expected healthcheck to fail on connection error")
	}
}

func TestDoctorHealthyProject(t *testing.T) {
	dir := t.TempDir()
	cfgPath, _ := writeProject(t, dir, "app.db")
	if err := run([]string{"superuser", "-config", cfgPath,
		"-email", "admin@example.com", "-password", "super-secret-123"}); err != nil {
		t.Fatalf("create superuser: %v", err)
	}
	if err := run([]string{"doctor", "-config", cfgPath}); err != nil {
		t.Fatalf("doctor: %v", err)
	}
}

func TestDoctorDetectsSchemaDrift(t *testing.T) {
	dir := t.TempDir()
	cfgPath, _ := writeProject(t, dir, "app.db")
	if err := run([]string{"superuser", "-config", cfgPath,
		"-email", "admin@example.com", "-password", "super-secret-123"}); err != nil {
		t.Fatalf("create superuser: %v", err)
	}
	db, err := sqlite.Open(context.Background(), sqlite.Options{Path: filepath.Join(dir, "app.db")})
	if err != nil {
		t.Fatalf("open database: %v", err)
	}
	if _, err := db.ExecContext(context.Background(), `DROP TABLE notes`); err != nil {
		db.Close()
		t.Fatalf("drop table: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close database: %v", err)
	}
	if err := run([]string{"doctor", "-config", cfgPath}); err == nil {
		t.Fatal("expected doctor to report schema drift")
	}
}

func TestDoctorDetectsPendingMigrations(t *testing.T) {
	dir := t.TempDir()
	cfgPath, _ := writeProject(t, dir, "app.db")
	if err := run([]string{"superuser", "-config", cfgPath,
		"-email", "admin@example.com", "-password", "super-secret-123"}); err != nil {
		t.Fatalf("create superuser: %v", err)
	}
	db, err := sqlite.Open(context.Background(), sqlite.Options{Path: filepath.Join(dir, "app.db")})
	if err != nil {
		t.Fatalf("open database: %v", err)
	}
	if _, err := db.ExecContext(context.Background(), `DELETE FROM _dk_migrations WHERE version = 4`); err != nil {
		db.Close()
		t.Fatalf("delete migration: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close database: %v", err)
	}
	if err := run([]string{"doctor", "-config", cfgPath}); err == nil {
		t.Fatal("expected doctor to report a pending migration")
	}
}

func TestBackupAndRestoreCommands(t *testing.T) {
	dir := t.TempDir()
	cfgPath, _ := writeProject(t, dir, "app.db")
	localDir := filepath.Join(dir, "files")
	if err := os.MkdirAll(localDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(localDir, "hello.txt"), []byte("hello"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := run([]string{"superuser", "-config", cfgPath,
		"-email", "admin@example.com", "-password", "super-secret-123"}); err != nil {
		t.Fatalf("create superuser: %v", err)
	}

	backup := filepath.Join(dir, "backup.dkbackup")
	if err := run([]string{"backup", "-config", cfgPath, "-out", backup}); err != nil {
		t.Fatalf("backup: %v", err)
	}
	if st, err := os.Stat(backup); err != nil || st.Size() == 0 {
		t.Fatalf("backup file: %v", err)
	}
	zr, err := zip.OpenReader(backup)
	if err != nil {
		t.Fatalf("open backup archive: %v", err)
	}
	defer zr.Close()
	manifestFile, err := findZipFile(zr, "manifest.json")
	if err != nil {
		t.Fatal(err)
	}
	manifestReader, err := manifestFile.Open()
	if err != nil {
		t.Fatal(err)
	}
	var manifest backupManifest
	if err := json.NewDecoder(manifestReader).Decode(&manifest); err != nil {
		manifestReader.Close()
		t.Fatalf("decode manifest: %v", err)
	}
	manifestReader.Close()
	if manifest.Format != "doketfire-backup" || manifest.Version != 1 {
		t.Fatalf("unexpected manifest: %+v", manifest)
	}
	for _, entry := range []string{"database/app.db", "schema/doketfire.yaml", "files/hello.txt"} {
		if _, err := findZipFile(zr, entry); err != nil {
			t.Fatal(err)
		}
	}

	restoredDir := filepath.Join(dir, "restored")
	restoredCfg, _ := writeProject(t, restoredDir, "app.db")
	for _, suffix := range []string{"-wal", "-shm"} {
		if err := os.WriteFile(filepath.Join(restoredDir, "app.db"+suffix), []byte("stale"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := run([]string{"restore", "-config", restoredCfg, "-in", backup}); err != nil {
		t.Fatalf("restore: %v", err)
	}
	for _, suffix := range []string{"-wal", "-shm"} {
		if _, err := os.Stat(filepath.Join(restoredDir, "app.db"+suffix)); !os.IsNotExist(err) {
			t.Fatalf("stale SQLite sidecar app.db%s was not removed", suffix)
		}
	}
	if data, err := os.ReadFile(filepath.Join(restoredDir, "files", "hello.txt")); err != nil || string(data) != "hello" {
		t.Fatalf("restored file: data=%q err=%v", data, err)
	}
	if err := run(append([]string{"check"}, "-config", restoredCfg)); err != nil {
		t.Fatalf("check restored database: %v", err)
	}
	if err := run([]string{"superuser", "-config", restoredCfg,
		"-email", "admin@example.com", "-password", "super-secret-123"}); err == nil {
		t.Fatal("restored database must still contain the administrator")
	}

	if err := run([]string{"restore", "-config", restoredCfg, "-in", filepath.Join(dir, "missing.dkbackup")}); err == nil {
		t.Fatal("expected error for missing backup")
	}
}

func TestBackupDestinationInsideStorageIsNotArchived(t *testing.T) {
	dir := t.TempDir()
	cfgPath, _ := writeProject(t, dir, "app.db")
	localDir := filepath.Join(dir, "files")
	if err := os.MkdirAll(localDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(localDir, "hello.txt"), []byte("hello"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := run([]string{"superuser", "-config", cfgPath,
		"-email", "admin@example.com", "-password", "super-secret-123"}); err != nil {
		t.Fatalf("create superuser: %v", err)
	}

	backup := filepath.Join(localDir, "backup.dkbackup")
	if err := run([]string{"backup", "-config", cfgPath, "-out", backup}); err != nil {
		t.Fatalf("backup: %v", err)
	}
	zr, err := zip.OpenReader(backup)
	if err != nil {
		t.Fatalf("open backup: %v", err)
	}
	defer zr.Close()
	for _, entry := range zr.File {
		if entry.Name == "files/backup.dkbackup" || strings.Contains(entry.Name, ".doketfire-") {
			t.Fatalf("backup archived its own temporary file %q", entry.Name)
		}
	}
}

func TestRestoreCreatesMissingDatabaseDirectory(t *testing.T) {
	dir := t.TempDir()
	cfgPath, _ := writeProject(t, dir, "app.db")
	if err := run([]string{"superuser", "-config", cfgPath,
		"-email", "admin@example.com", "-password", "super-secret-123"}); err != nil {
		t.Fatalf("create superuser: %v", err)
	}
	backup := filepath.Join(dir, "backup.dkbackup")
	if err := run([]string{"backup", "-config", cfgPath, "-out", backup}); err != nil {
		t.Fatalf("backup: %v", err)
	}

	// The restored project has no data directory yet, as on a fresh host.
	fresh := filepath.Join(dir, "fresh")
	if err := os.MkdirAll(fresh, 0o700); err != nil {
		t.Fatal(err)
	}
	freshCfg := filepath.Join(fresh, "config.yaml")
	cfg := fmt.Sprintf(`schema_path: %q
database:
  path: %q
auth:
  jwt_secret: 0123456789abcdef0123456789abcdef
storage:
  driver: local
  local_dir: %q
`, filepath.Join(fresh, "doketfire.yaml"), filepath.Join(fresh, "data", "app.db"), filepath.Join(fresh, "data", "files"))
	if err := os.WriteFile(freshCfg, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := run([]string{"restore", "-config", freshCfg, "-in", backup}); err != nil {
		t.Fatalf("restore into missing directory: %v", err)
	}
	if err := run([]string{"check", "-config", freshCfg}); err != nil {
		t.Fatalf("check restored database: %v", err)
	}
}

func TestRestoreLegacySQLiteFile(t *testing.T) {
	dir := t.TempDir()
	cfgPath, _ := writeProject(t, dir, "app.db")
	if err := run([]string{"superuser", "-config", cfgPath,
		"-email", "admin@example.com", "-password", "super-secret-123"}); err != nil {
		t.Fatalf("create superuser: %v", err)
	}
	ctx := context.Background()
	db, err := sqlite.Open(ctx, sqlite.Options{Path: filepath.Join(dir, "app.db")})
	if err != nil {
		t.Fatalf("open database: %v", err)
	}
	raw := filepath.Join(dir, "panel-backup.db")
	if _, err := db.ExecContext(ctx, `VACUUM INTO ?`, raw); err != nil {
		db.Close()
		t.Fatalf("vacuum into: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close database: %v", err)
	}

	if err := run([]string{"restore", "-config", cfgPath, "-in", raw}); err != nil {
		t.Fatalf("restore raw SQLite file: %v", err)
	}
	if err := run([]string{"check", "-config", cfgPath}); err != nil {
		t.Fatalf("check restored database: %v", err)
	}
	if err := run([]string{"superuser", "-config", cfgPath,
		"-email", "admin@example.com", "-password", "super-secret-123"}); err == nil {
		t.Fatal("restored database must still contain the administrator")
	}
}

func TestRestoreRejectsNonSQLiteInput(t *testing.T) {
	dir := t.TempDir()
	cfgPath, _ := writeProject(t, dir, "app.db")
	if err := run([]string{"superuser", "-config", cfgPath,
		"-email", "admin@example.com", "-password", "super-secret-123"}); err != nil {
		t.Fatalf("create superuser: %v", err)
	}

	bad := filepath.Join(dir, "corrupt.dkbackup")
	if err := os.WriteFile(bad, []byte("this is not a backup"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := run([]string{"restore", "-config", cfgPath, "-in", bad}); err == nil {
		t.Fatal("expected error for non-SQLite input")
	}
	// The failed restore must not replace the live database.
	if err := run([]string{"check", "-config", cfgPath}); err != nil {
		t.Fatalf("check after rejected restore: %v", err)
	}
	if err := run([]string{"superuser", "-config", cfgPath,
		"-email", "admin@example.com", "-password", "super-secret-123"}); err == nil {
		t.Fatal("live database was overwritten by a rejected restore")
	}
}

func findZipFile(zr *zip.ReadCloser, name string) (*zip.File, error) {
	for _, file := range zr.File {
		if file.Name == name {
			return file, nil
		}
	}
	return nil, fmt.Errorf("archive entry %q not found", name)
}

func TestRestoreRejectsUnsafeArchivePath(t *testing.T) {
	dir := t.TempDir()
	cfgPath, _ := writeProject(t, dir, "app.db")
	archivePath := filepath.Join(dir, "unsafe.dkbackup")
	file, err := os.Create(archivePath)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(file)
	dbData := []byte("database")
	schemaData := []byte(testSchema)
	evil := []byte("evil")
	for name, data := range map[string][]byte{
		"database/app.db":       dbData,
		"schema/doketfire.yaml": schemaData,
		"files/../escaped.txt":  evil,
	} {
		if err := addZipBytes(zw, name, data); err != nil {
			t.Fatal(err)
		}
	}
	manifest := backupManifest{
		Format:  "doketfire-backup",
		Version: 1,
		Database: backupArtifact{
			Path: "database/app.db", SHA256: sha256Hex(dbData), Size: int64(len(dbData)),
		},
		Schema: backupArtifact{
			Path: "schema/doketfire.yaml", SHA256: sha256Hex(schemaData), Size: int64(len(schemaData)),
		},
		Files: []backupArtifact{{
			Path: "files/../escaped.txt", SHA256: sha256Hex(evil), Size: int64(len(evil)),
		}},
	}
	manifestData, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	if err := addZipBytes(zw, "manifest.json", manifestData); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}

	if err := run([]string{"restore", "-config", cfgPath, "-in", archivePath}); err == nil {
		t.Fatal("expected error for unsafe archive path")
	}
	if _, err := os.Stat(filepath.Join(dir, "escaped.txt")); !os.IsNotExist(err) {
		t.Fatal("unsafe archive path escaped the restore directory")
	}
}

func TestExtractAndVerifyRejectsChecksumMismatch(t *testing.T) {
	archivePath := filepath.Join(t.TempDir(), "tampered.dkbackup")
	file, err := os.Create(archivePath)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(file)
	if err := addZipBytes(zw, "database/app.db", []byte("tampered")); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	zr, err := zip.OpenReader(archivePath)
	if err != nil {
		t.Fatal(err)
	}
	defer zr.Close()
	err = extractAndVerify(zr, backupArtifact{
		Path: "database/app.db", SHA256: sha256Hex([]byte("expected")), Size: 8,
	}, filepath.Join(t.TempDir(), "app.db"))
	if err == nil {
		t.Fatal("expected checksum mismatch")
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
storage:
  driver: local
  local_dir: %q
`, schemaPath, filepath.Join(dir, dbName), filepath.Join(dir, "files"))
	if err := os.WriteFile(cfgPath, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	return cfgPath, schemaPath
}
