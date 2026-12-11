package app

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/doketfire/doketfire/internal/config"
)

const testSchema = `
version: 1
project: bootstrap
tables:
  posts:
    fields:
      title: { type: text, required: true }
    permissions:
      list: "true"
      read: "true"
      create: "true"
    realtime: true
`

func TestNewWiresV1Services(t *testing.T) {
	dir := t.TempDir()
	schemaPath := filepath.Join(dir, "doketfire.yaml")
	if err := os.WriteFile(schemaPath, []byte(testSchema), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := config.Default()
	cfg.SchemaPath = schemaPath
	cfg.Database.Path = filepath.Join(dir, "app.db")
	cfg.Auth.JWTSecret = "0123456789abcdef0123456789abcdef"

	app, err := New(context.Background(), cfg, "test")
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = app.Close() })

	var migrations int
	if err := app.DB.QueryRowContext(context.Background(),
		`SELECT COUNT(*) FROM _dk_migrations`).Scan(&migrations); err != nil {
		t.Fatalf("query migrations: %v", err)
	}
	if migrations != 5 {
		t.Fatalf("applied migrations = %d, want 5", migrations)
	}
	var tables int
	if err := app.DB.QueryRowContext(context.Background(),
		`SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = 'posts'`).Scan(&tables); err != nil {
		t.Fatalf("query schema: %v", err)
	}
	if tables != 1 {
		t.Fatalf("posts tables = %d, want 1", tables)
	}

	res := httptest.NewRecorder()
	app.Handler.ServeHTTP(res, httptest.NewRequest(http.MethodGet, "/api/health", nil))
	if res.Code != http.StatusOK {
		t.Fatalf("health status = %d, body %s", res.Code, res.Body.String())
	}

	res = httptest.NewRecorder()
	app.Handler.ServeHTTP(res, httptest.NewRequest(http.MethodGet, "/", nil))
	if res.Code != http.StatusFound || res.Header().Get("Location") != "/_/" {
		t.Fatalf("root status = %d, location = %q", res.Code, res.Header().Get("Location"))
	}

	res = httptest.NewRecorder()
	app.Handler.ServeHTTP(res, httptest.NewRequest(http.MethodGet, "/_/", nil))
	if res.Code != http.StatusOK {
		t.Fatalf("UI status = %d", res.Code)
	}
	if ct := res.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
		t.Fatalf("UI content type = %q", ct)
	}
	if csp := res.Header().Get("Content-Security-Policy"); !strings.Contains(csp, "frame-ancestors 'none'") {
		t.Fatalf("UI is missing the CSP: %q", csp)
	}
	if got := res.Header().Get("X-Frame-Options"); got != "DENY" {
		t.Fatalf("UI X-Frame-Options = %q", got)
	}
	assetPaths := regexp.MustCompile(`(?:src|href)="(/_/assets/[^"]+)"`).FindAllStringSubmatch(res.Body.String(), -1)
	if len(assetPaths) == 0 {
		t.Fatal("UI index does not reference any embedded assets")
	}
	for _, match := range assetPaths {
		asset := match[1]
		res = httptest.NewRecorder()
		app.Handler.ServeHTTP(res, httptest.NewRequest(http.MethodGet, asset, nil))
		if res.Code != http.StatusOK {
			t.Fatalf("UI asset %s status = %d", asset, res.Code)
		}
	}

	res = httptest.NewRecorder()
	app.Handler.ServeHTTP(res, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if res.Code != http.StatusOK {
		t.Fatalf("metrics status = %d, body %s", res.Code, res.Body.String())
	}
	metrics := res.Body.String()
	if !strings.Contains(metrics, `route="/api/health"`) {
		t.Fatalf("metrics missing the health request:\n%s", metrics)
	}
	if !strings.Contains(metrics, "doketfire_realtime_clients") ||
		!strings.Contains(metrics, "doketfire_realtime_lag") {
		t.Fatalf("metrics missing realtime gauges:\n%s", metrics)
	}

	app.Config.Database.OptimizeInterval = config.Duration(10 * time.Millisecond)
	optCtx, stopOptimizer := context.WithCancel(context.Background())
	optimizerDone := make(chan struct{})
	go func() {
		app.runOptimizer(optCtx)
		close(optimizerDone)
	}()
	select {
	case <-optimizerDone:
		t.Fatal("optimizer exited before shutdown")
	case <-time.After(30 * time.Millisecond):
	}
	stopOptimizer()
	select {
	case <-optimizerDone:
	case <-time.After(2 * time.Second):
		t.Fatal("optimizer did not stop")
	}
}

func TestEnsureSecretGeneratesAndReusesLocalKey(t *testing.T) {
	dir := t.TempDir()
	cfg := config.Default()
	cfg.Database.Path = filepath.Join(dir, "app.db")
	first, err := ensureSecret(cfg)
	if err != nil {
		t.Fatalf("ensureSecret: %v", err)
	}
	if len(first) < 32 {
		t.Fatalf("generated secret length = %d", len(first))
	}
	second, err := ensureSecret(cfg)
	if err != nil {
		t.Fatalf("second ensureSecret: %v", err)
	}
	if second != first {
		t.Fatal("generated signing secret changed between calls")
	}
	info, err := os.Stat(filepath.Join(dir, "jwt.secret"))
	if err != nil {
		t.Fatalf("stat secret: %v", err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Fatalf("secret mode = %v, want 0600", info.Mode().Perm())
	}
}
