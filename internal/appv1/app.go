// Package appv1 wires the v1 services into the production HTTP server.
// It is the only application bootstrap used by the doketfire binary.
package appv1

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"mime"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/acme/autocert"

	"github.com/doketfire/doketfire/internal/apiv1"
	"github.com/doketfire/doketfire/internal/authv1"
	"github.com/doketfire/doketfire/internal/config"
	"github.com/doketfire/doketfire/internal/files"
	"github.com/doketfire/doketfire/internal/filesv1"
	"github.com/doketfire/doketfire/internal/policyv1"
	"github.com/doketfire/doketfire/internal/queryv1"
	"github.com/doketfire/doketfire/internal/realtimev1"
	"github.com/doketfire/doketfire/internal/schema"
	"github.com/doketfire/doketfire/internal/store/migrate"
	"github.com/doketfire/doketfire/internal/store/sqlite"
	"github.com/doketfire/doketfire/ui"
)

// App owns the v1 services and the HTTP listener.
type App struct {
	Config  config.Config
	Version string
	Logger  *slog.Logger
	DB      *sql.DB
	Files   *filesv1.Service
	Handler http.Handler
	HTTP    *http.Server

	runtime  *realtimev1.Runtime
	tlsCfg   *tls.Config
	certFile string
	keyFile  string
	cancel   context.CancelFunc
	wg       sync.WaitGroup
}

// New validates the configuration, prepares the database and builds every v1
// service. Callers own the returned app and must call Close.
func New(ctx context.Context, cfg config.Config, version string) (*App, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	if ctx == nil {
		ctx = context.Background()
	}
	logger := newLogger(cfg.Observability.LogLevel)
	secret, err := ensureSecret(cfg)
	if err != nil {
		return nil, err
	}
	cfg.Auth.JWTSecret = secret

	db, err := sqlite.Open(ctx, sqlite.Options{
		Path:         cfg.Database.Path,
		BusyTimeout:  cfg.Database.BusyTimeout,
		MaxOpenConns: cfg.Database.MaxOpenConns,
		Synchronous:  cfg.Database.Synchronous,
	})
	if err != nil {
		return nil, err
	}
	fail := func(err error) (*App, error) {
		_ = db.Close()
		return nil, err
	}

	if _, err := migrate.Apply(ctx, db, migrate.SystemMigrations()); err != nil {
		return fail(fmt.Errorf("apply system migrations: %w", err))
	}
	sch, err := schema.LoadFile(cfg.SchemaPath)
	if err != nil {
		return fail(fmt.Errorf("load schema %q: %w", cfg.SchemaPath, err))
	}
	if _, err := migrate.ApplySchema(ctx, db, sch); err != nil {
		return fail(fmt.Errorf("apply schema: %w", err))
	}
	report, err := migrate.CheckDrift(ctx, db, sch)
	if err != nil {
		return fail(fmt.Errorf("check schema drift: %w", err))
	}
	if report.Drifted {
		return fail(fmt.Errorf("schema drift: %s", strings.Join(report.Reasons, "; ")))
	}

	authSvc, err := authv1.New(db, authConfig(cfg))
	if err != nil {
		return fail(fmt.Errorf("auth service: %w", err))
	}
	policy, err := policyv1.New(sch)
	if err != nil {
		return fail(fmt.Errorf("policy engine: %w", err))
	}
	query, err := queryv1.New(db, sch, queryv1.Options{
		DefaultLimit: cfg.Query.DefaultLimit,
		MaxLimit:     cfg.Query.MaxLimit,
		Timeout:      cfg.Query.Timeout,
		CursorSecret: []byte(secret),
	})
	if err != nil {
		return fail(fmt.Errorf("query service: %w", err))
	}
	document, err := schema.OpenAPI(sch)
	if err != nil {
		return fail(fmt.Errorf("build openapi: %w", err))
	}
	rt, err := realtimev1.NewRuntime(ctx, db, sch, realtimeConfig(cfg))
	if err != nil {
		return fail(fmt.Errorf("realtime runtime: %w", err))
	}
	blobs, err := files.New(cfg.Storage.LocalDir, fileMaxSize(cfg))
	if err != nil {
		rt.Hub.Close()
		return fail(fmt.Errorf("file store: %w", err))
	}
	fileSvc, err := filesv1.New(db, blobs, filesv1.Options{
		DefaultMaxSize: fileMaxSize(cfg),
		Buckets:        fileBuckets(cfg),
	})
	if err != nil {
		rt.Hub.Close()
		return fail(fmt.Errorf("file service: %w", err))
	}
	apiHandler, err := apiv1.New(apiv1.Deps{
		Schema:      sch,
		Query:       query,
		Auth:        authSvc,
		AuthService: authSvc,
		Policy:      policy,
		Realtime:    rt,
		Files:       fileSvc,
		OpenAPI:     document,
		Config: apiv1.Config{
			MaxBodyBytes:   1 << 20,
			AllowedOrigins: cfg.Server.CORS,
		},
		Logger: logger,
	})
	if err != nil {
		rt.Hub.Close()
		return fail(fmt.Errorf("api: %w", err))
	}

	a := &App{
		Config:  cfg,
		Version: version,
		Logger:  logger,
		DB:      db,
		Files:   fileSvc,
		Handler: withUI(apiHandler),
		runtime: rt,
	}
	addr := cfg.Server.Addr
	switch cfg.Server.TLS.Mode {
	case "acme":
		cacheDir := cfg.Server.TLS.AutocertDir
		if cacheDir == "" {
			cacheDir = filepath.Join(filepath.Dir(cfg.Database.Path), "autocert")
		}
		manager := &autocert.Manager{
			Prompt:     autocert.AcceptTOS,
			HostPolicy: autocert.HostWhitelist(cfg.Server.TLS.Domain),
			Cache:      autocert.DirCache(cacheDir),
		}
		a.tlsCfg = manager.TLSConfig()
	case "manual":
		a.certFile = cfg.Server.TLS.Cert
		a.keyFile = cfg.Server.TLS.Key
	}
	a.HTTP = &http.Server{
		Addr:              addr,
		Handler:           a.Handler,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       60 * time.Second,
		// WriteTimeout stays zero because SSE streams are long-lived.
		IdleTimeout:    120 * time.Second,
		MaxHeaderBytes: 1 << 20,
		ErrorLog:       slog.NewLogLogger(logger.Handler(), slog.LevelError),
	}
	return a, nil
}

// Run starts the realtime workers and the HTTP listener until ctx is done.
func (a *App) Run(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	runCtx, cancel := context.WithCancel(ctx)
	a.cancel = cancel

	a.wg.Add(1)
	go func() {
		defer a.wg.Done()
		if err := a.runtime.Run(runCtx); err != nil && !errors.Is(err, context.Canceled) {
			a.Logger.Error("realtime worker stopped", "err", err)
			cancel()
		}
	}()

	errCh := make(chan error, 1)
	a.wg.Add(1)
	go func() {
		defer a.wg.Done()
		var err error
		switch {
		case a.tlsCfg != nil:
			a.HTTP.TLSConfig = a.tlsCfg
			err = a.HTTP.ListenAndServeTLS("", "")
		case a.certFile != "":
			err = a.HTTP.ListenAndServeTLS(a.certFile, a.keyFile)
		default:
			err = a.HTTP.ListenAndServe()
		}
		if errors.Is(err, http.ErrServerClosed) {
			err = nil
		}
		errCh <- err
	}()

	select {
	case err := <-errCh:
		cancel()
		a.wg.Wait()
		return err
	case <-runCtx.Done():
		shutdownCtx, stop := context.WithTimeout(context.Background(), 10*time.Second)
		defer stop()
		err := a.HTTP.Shutdown(shutdownCtx)
		a.wg.Wait()
		if err != nil {
			return fmt.Errorf("http shutdown: %w", err)
		}
		return nil
	}
}

// Close stops realtime delivery and closes the database.
func (a *App) Close() error {
	if a == nil {
		return nil
	}
	if a.cancel != nil {
		a.cancel()
	}
	a.runtime.Hub.Close()
	a.wg.Wait()
	return a.DB.Close()
}

func newLogger(level string) *slog.Logger {
	var lvl slog.Level
	switch strings.ToLower(strings.TrimSpace(level)) {
	case "debug":
		lvl = slog.LevelDebug
	case "warn", "warning":
		lvl = slog.LevelWarn
	case "error":
		lvl = slog.LevelError
	default:
		lvl = slog.LevelInfo
	}
	return slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: lvl}))
}

func authConfig(cfg config.Config) authv1.Config {
	oauth := make(map[string]authv1.OAuthProviderConfig, len(cfg.Auth.OAuth))
	for name, p := range cfg.Auth.OAuth {
		oauth[name] = authv1.OAuthProviderConfig{
			ClientID:     p.ClientID,
			ClientSecret: p.ClientSecret,
			RedirectURL:  p.RedirectURL,
			Scopes:       p.Scopes,
		}
	}
	return authv1.Config{
		Secret:     []byte(cfg.Auth.JWTSecret),
		AccessTTL:  cfg.Auth.AccessTTL,
		RefreshTTL: cfg.Auth.RefreshTTL,
		Issuer:     cfg.Auth.Issuer,
		Audience:   cfg.Auth.Audience,
		OAuth:      oauth,
	}
}

func fileMaxSize(cfg config.Config) int64 {
	var max int64
	for _, bucket := range cfg.Storage.Buckets {
		if bucket.MaxSizeBytes > max {
			max = bucket.MaxSizeBytes
		}
	}
	return max
}

func fileBuckets(cfg config.Config) map[string]filesv1.Bucket {
	buckets := make(map[string]filesv1.Bucket, len(cfg.Storage.Buckets)+1)
	buckets["default"] = filesv1.Bucket{MaxSizeBytes: fileMaxSize(cfg)}
	for name, bucket := range cfg.Storage.Buckets {
		buckets[name] = filesv1.Bucket{
			Public:       bucket.Public,
			MaxSizeBytes: bucket.MaxSizeBytes,
		}
	}
	return buckets
}

func realtimeConfig(cfg config.Config) realtimev1.Config {
	return realtimev1.Config{
		PollInterval:    cfg.Realtime.PollInterval,
		BatchLimit:      cfg.Realtime.BatchLimit,
		Heartbeat:       cfg.Realtime.Heartbeat,
		Buffer:          cfg.Realtime.Buffer,
		Ring:            cfg.Realtime.Ring,
		CleanupInterval: cfg.Realtime.CleanupInterval,
		RetentionDays:   cfg.Realtime.RetentionDays,
		RetentionRows:   cfg.Realtime.RetentionRows,
	}
}

// ensureSecret reads the signing key from the config/env or creates a local
// 32-byte key in the data directory. A generated key is persisted so tokens
// survive restarts; it is never logged.
func ensureSecret(cfg config.Config) (string, error) {
	if s := strings.TrimSpace(cfg.Auth.JWTSecret); s != "" {
		return s, nil
	}
	dir := filepath.Dir(cfg.Database.Path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", fmt.Errorf("create data directory: %w", err)
	}
	keyPath := filepath.Join(dir, "jwt.secret")
	if data, err := os.ReadFile(keyPath); err == nil {
		s := strings.TrimSpace(string(data))
		if len(s) < 32 {
			return "", fmt.Errorf("%s: signing secret must be at least 32 bytes", keyPath)
		}
		return s, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("read signing secret: %w", err)
	}
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("generate signing secret: %w", err)
	}
	s := hex.EncodeToString(buf)
	if err := os.WriteFile(keyPath, []byte(s), 0o600); err != nil {
		return "", fmt.Errorf("write signing secret: %w", err)
	}
	return s, nil
}

// withUI serves the embedded Svelte panel and redirects the root to it. API
// paths are handled by apiv1, so the panel and the API share one listener.
func withUI(api http.Handler) http.Handler {
	mux := http.NewServeMux()
	mux.Handle("/api/", api)
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		http.Redirect(w, r, "/_/", http.StatusFound)
	})
	mux.Handle("/_/", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		serveUI(w, r, ui.FS())
	}))
	return mux
}

func serveUI(w http.ResponseWriter, r *http.Request, files fs.FS) {
	rel := strings.TrimPrefix(r.URL.Path, "/_/")
	rel = strings.TrimPrefix(path.Clean("/"+rel), "/")
	if rel == "" || rel == "." {
		rel = "index.html"
	}
	f, err := files.Open(rel)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || st.IsDir() {
		http.NotFound(w, r)
		return
	}
	if ct := mime.TypeByExtension(path.Ext(rel)); ct != "" {
		w.Header().Set("Content-Type", ct)
	}
	w.Header().Set("Cache-Control", "no-cache")
	if rs, ok := f.(io.ReadSeeker); ok {
		http.ServeContent(w, r, rel, st.ModTime(), rs)
		return
	}
	data, err := io.ReadAll(f)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	http.ServeContent(w, r, rel, st.ModTime(), bytes.NewReader(data))
}
