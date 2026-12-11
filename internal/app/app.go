// Package app wires the v1 services into the production HTTP server.
// It is the only application bootstrap used by the doketfire binary.
package app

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

	"github.com/doketfire/doketfire/internal/admin"
	"github.com/doketfire/doketfire/internal/api"
	"github.com/doketfire/doketfire/internal/auth"
	"github.com/doketfire/doketfire/internal/config"
	"github.com/doketfire/doketfire/internal/files"
	"github.com/doketfire/doketfire/internal/jobs"
	"github.com/doketfire/doketfire/internal/mailer"
	"github.com/doketfire/doketfire/internal/policy"
	"github.com/doketfire/doketfire/internal/query"
	"github.com/doketfire/doketfire/internal/realtime"
	"github.com/doketfire/doketfire/internal/schema"
	"github.com/doketfire/doketfire/internal/store/migrate"
	"github.com/doketfire/doketfire/internal/store/sqlite"
	"github.com/doketfire/doketfire/ui"
)

// App owns the v1 services and the HTTP listener.
// optimizeTimeout bounds PRAGMA optimize so shutdown cannot hang on a busy DB.
const optimizeTimeout = 30 * time.Second

type App struct {
	Config  config.Config
	Version string
	Logger  *slog.Logger
	DB      *sql.DB
	Files   *files.Service
	Handler http.Handler
	HTTP    *http.Server

	runtime   *realtime.Runtime
	scheduler *jobs.Scheduler
	tlsCfg    *tls.Config
	certFile  string
	keyFile   string
	cancel    context.CancelFunc
	wg        sync.WaitGroup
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

	acfg, err := authConfig(cfg)
	if err != nil {
		return fail(fmt.Errorf("auth config: %w", err))
	}
	authSvc, err := auth.New(db, acfg)
	if err != nil {
		return fail(fmt.Errorf("auth service: %w", err))
	}
	pol, err := policy.New(sch)
	if err != nil {
		return fail(fmt.Errorf("policy engine: %w", err))
	}
	querySvc, err := query.New(db, sch, query.Options{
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
	rt, err := realtime.NewRuntime(ctx, db, sch, realtimeConfig(cfg))
	if err != nil {
		return fail(fmt.Errorf("realtime runtime: %w", err))
	}
	if len(cfg.Webhooks) > 0 {
		hookConfigs := make([]realtime.WebhookConfig, 0, len(cfg.Webhooks))
		for _, hook := range cfg.Webhooks {
			secret := hook.Secret
			if hook.SecretEnv != "" {
				secret = os.Getenv(hook.SecretEnv)
			}
			hookConfigs = append(hookConfigs, realtime.WebhookConfig{
				Name:        hook.Name,
				URL:         hook.URL,
				Collections: hook.Collections,
				Actions:     hook.Actions,
				Secret:      secret,
			})
		}
		hooks, err := realtime.NewWebhooks(hookConfigs, realtime.WebhookOptions{})
		if err != nil {
			rt.Hub.Close()
			return fail(fmt.Errorf("webhooks: %w", err))
		}
		rt.Publisher.SetOnPublish(hooks.Handle)
	}
	var scheduler *jobs.Scheduler
	if jobList := jobsConfig(cfg); len(jobList) > 0 {
		scheduler, err = jobs.New(jobList, jobs.Options{
			RunSQL: func(ctx context.Context, stmt string) error {
				_, err := db.ExecContext(ctx, stmt)
				return err
			},
			Post:   jobs.HTTPPoster(http.DefaultClient),
			Logger: logger,
		})
		if err != nil {
			rt.Hub.Close()
			return fail(fmt.Errorf("jobs scheduler: %w", err))
		}
	}
	blobs, err := files.New(cfg.Storage.LocalDir, fileMaxSize(cfg))
	if err != nil {
		rt.Hub.Close()
		return fail(fmt.Errorf("file store: %w", err))
	}
	fileSvc, err := files.NewService(db, blobs, files.Options{
		DefaultMaxSize: fileMaxSize(cfg),
		Buckets:        fileBuckets(cfg),
	})
	if err != nil {
		rt.Hub.Close()
		return fail(fmt.Errorf("file service: %w", err))
	}
	adminSvc, err := admin.New(ctx, db, sch, querySvc, authSvc, pol, admin.Options{
		Version:      version,
		DBPath:       cfg.Database.Path,
		CORSOrigins:  cfg.Server.CORS,
		LogRetention: 500,
	})
	if err != nil {
		rt.Hub.Close()
		return fail(fmt.Errorf("admin service: %w", err))
	}
	apiHandler, err := api.New(api.Deps{
		Schema:      sch,
		SchemaPath:  cfg.SchemaPath,
		Query:       querySvc,
		Auth:        authSvc,
		AuthService: authSvc,
		Admin:       adminSvc,
		Policy:      pol,
		Realtime:    rt,
		Files:       fileSvc,
		DB:          db,
		OpenAPI:     document,
		Config: api.Config{
			MaxBodyBytes:   1 << 20,
			TrustProxy:     cfg.Server.TrustProxy,
			Metrics:        cfg.Observability.Metrics,
			AllowedOrigins: cfg.Server.CORS,
		},
		Logger: logger,
	})
	if err != nil {
		rt.Hub.Close()
		return fail(fmt.Errorf("api: %w", err))
	}

	a := &App{
		Config:    cfg,
		Version:   version,
		Logger:    logger,
		DB:        db,
		Files:     fileSvc,
		Handler:   withUI(apiHandler),
		runtime:   rt,
		scheduler: scheduler,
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

	a.wg.Add(1)
	go func() {
		defer a.wg.Done()
		a.runOptimizer(runCtx)
	}()

	if a.scheduler != nil {
		a.wg.Add(1)
		go func() {
			defer a.wg.Done()
			if err := a.scheduler.Run(runCtx); err != nil && !errors.Is(err, context.Canceled) {
				a.Logger.Error("jobs scheduler stopped", "err", err)
				cancel()
			}
		}()
	}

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

// runOptimizer refreshes SQLite planner statistics periodically and once at
// shutdown, as recommended by PRAGMA optimize. An interval of zero disables
// the scheduler; callers that never call Run skip it entirely.
func (a *App) runOptimizer(ctx context.Context) {
	interval := time.Duration(a.Config.Database.OptimizeInterval)
	if interval <= 0 {
		return
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			a.optimizeDatabase(context.Background())
			return
		case <-ticker.C:
			a.optimizeDatabase(ctx)
		}
	}
}

func (a *App) optimizeDatabase(parent context.Context) {
	ctx, cancel := context.WithTimeout(parent, optimizeTimeout)
	defer cancel()
	if _, err := a.DB.ExecContext(ctx, "PRAGMA optimize"); err != nil && !errors.Is(err, context.Canceled) {
		a.Logger.Warn("database optimize failed", "err", err)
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

func authConfig(cfg config.Config) (auth.Config, error) {
	oauth := make(map[string]auth.OAuthProviderConfig, len(cfg.Auth.OAuth))
	for name, p := range cfg.Auth.OAuth {
		oauth[strings.ToLower(name)] = auth.OAuthProviderConfig{
			ClientID:     p.ClientID,
			ClientSecret: p.ClientSecret,
			RedirectURL:  p.RedirectURL,
			Scopes:       p.Scopes,
			AuthorizeURL: p.AuthorizeURL,
			TokenURL:     p.TokenURL,
			UserURL:      p.UserURL,
			EmailsURL:    p.EmailsURL,
		}
	}
	out := auth.Config{
		Secret:     []byte(cfg.Auth.JWTSecret),
		AccessTTL:  cfg.Auth.AccessTTL,
		RefreshTTL: cfg.Auth.RefreshTTL,
		Issuer:     cfg.Auth.Issuer,
		Audience:   cfg.Auth.Audience,
		OAuth:      oauth,
		MailAppURL: cfg.Mail.AppURL,
	}
	if cfg.Mail.Host != "" {
		password := cfg.Mail.Password
		if cfg.Mail.PasswordEnv != "" {
			password = os.Getenv(cfg.Mail.PasswordEnv)
		}
		sender, err := mailer.NewSMTP(cfg.Mail.Host, cfg.Mail.Port, cfg.Mail.Username, password, cfg.Mail.From)
		if err != nil {
			return auth.Config{}, err
		}
		out.Mailer = sender
	}
	return out, nil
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

func fileBuckets(cfg config.Config) map[string]files.Bucket {
	buckets := make(map[string]files.Bucket, len(cfg.Storage.Buckets)+1)
	buckets["default"] = files.Bucket{MaxSizeBytes: fileMaxSize(cfg)}
	for name, bucket := range cfg.Storage.Buckets {
		buckets[name] = files.Bucket{
			Public:       bucket.Public,
			MaxSizeBytes: bucket.MaxSizeBytes,
		}
	}
	return buckets
}

// jobsConfig converts the operator-configured jobs into scheduler jobs.
// Empty means no scheduler is built and startup behavior is unchanged.
func jobsConfig(cfg config.Config) []jobs.Job {
	out := make([]jobs.Job, 0, len(cfg.Jobs))
	for _, job := range cfg.Jobs {
		out = append(out, jobs.Job{
			Name:  job.Name,
			Every: time.Duration(job.Every),
			SQL:   job.SQL,
			URL:   job.URL,
		})
	}
	return out
}

func realtimeConfig(cfg config.Config) realtime.Config {
	return realtime.Config{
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

// EnsureSecret reads the signing key from the config/env or creates a local
// 32-byte key in the data directory. A generated key is persisted so tokens
// survive restarts; it is never logged. Exported so one-off commands (the
// superuser bootstrap) resolve the secret exactly like the server does.
func EnsureSecret(cfg config.Config) (string, error) {
	return ensureSecret(cfg)
}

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
// paths are handled by internal/api, so the panel and the API share one listener.
func withUI(apiHandler http.Handler) http.Handler {
	mux := http.NewServeMux()
	mux.Handle("/api/", apiHandler)
	mux.Handle("/metrics", apiHandler)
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
	return api.SecurityHeaders(mux)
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
