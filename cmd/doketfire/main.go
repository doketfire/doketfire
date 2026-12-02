// Command doketfire runs the v1 server and its maintenance commands.
package main

import (
	"context"
	"database/sql"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/doketfire/doketfire/internal/app"
	"github.com/doketfire/doketfire/internal/auth"
	"github.com/doketfire/doketfire/internal/config"
	"github.com/doketfire/doketfire/internal/schema"
	"github.com/doketfire/doketfire/internal/store/migrate"
	"github.com/doketfire/doketfire/internal/store/sqlite"
)

// version is overridden at build time with -ldflags "-X main.version=...".
var version = "dev"

const usage = `usage: doketfire <command> [options]

commands:
  serve       run the v1 HTTP server
  backup      create a SQLite backup (-out file)
  restore     restore a SQLite backup (-in file)
  check       validate config, schema and database
  superuser   create an administrator (-email, -password, -role)
  version     print the binary version
  help        print this message
`

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "doketfire:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) == 0 {
		return serveCommand(nil)
	}
	switch args[0] {
	case "version", "--version", "-v":
		fmt.Println(version)
		return nil
	case "help", "--help", "-h":
		fmt.Print(usage)
		return nil
	case "serve":
		return serveCommand(args[1:])
	case "backup":
		return backupCommand(args[1:])
	case "restore":
		return restoreCommand(args[1:])
	case "check":
		return checkCommand(args[1:])
	case "superuser":
		return superuserCommand(args[1:])
	default:
		return fmt.Errorf("unknown command %q", args[0])
	}
}

func serveCommand(args []string) error {
	cfgPath := configPath(args)
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	fs.StringVar(&cfgPath, "config", cfgPath, "optional runtime YAML config (defaults + DOKET_* env otherwise)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return fmt.Errorf("unexpected argument %q", fs.Arg(0))
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	app, err := app.New(ctx, cfg, version)
	if err != nil {
		return err
	}
	defer func() { _ = app.Close() }()
	return app.Run(ctx)
}

func configPath(args []string) string {
	// doketfire.yaml is the declarative schema. Runtime settings come from
	// flags, DOKET_* variables and an optional YAML file selected with
	// -config/DOKET_CONFIG; never from the schema file itself.
	path := envOr("DOKET_CONFIG", "")
	for i, arg := range args {
		switch {
		case arg == "-config" || arg == "--config":
			if i+1 < len(args) {
				path = args[i+1]
			}
		case strings.HasPrefix(arg, "-config="):
			path = strings.TrimPrefix(arg, "-config=")
		case strings.HasPrefix(arg, "--config="):
			path = strings.TrimPrefix(arg, "--config=")
		}
	}
	return path
}

func loadConfig(args []string) (config.Config, error) {
	return config.Load(configPath(args))
}

func backupCommand(args []string) error {
	cfg, err := loadConfig(args)
	if err != nil {
		return err
	}
	dst := envOr("DOKET_BACKUP", "backup.sqlite")
	cfgPath := configPath(args)
	fs := flag.NewFlagSet("backup", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	fs.StringVar(&cfgPath, "config", cfgPath, "optional runtime YAML config (defaults + DOKET_* env otherwise)")
	fs.StringVar(&dst, "out", dst, "destination SQLite backup file")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return fmt.Errorf("unexpected argument %q", fs.Arg(0))
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	db, err := sqlite.Open(ctx, sqliteOpts(cfg))
	if err != nil {
		return err
	}
	defer db.Close()
	return sqliteBackup(ctx, db, dst)
}

func sqliteBackup(ctx context.Context, db *sql.DB, dst string) error {
	target, err := filepath.Abs(strings.TrimSpace(dst))
	if err != nil {
		return err
	}
	if strings.TrimSpace(dst) == "" {
		return errors.New("backup destination is required")
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
		return err
	}
	tmp := fmt.Sprintf("%s.tmp-%d", target, time.Now().UnixNano())
	_ = os.Remove(tmp)
	defer os.Remove(tmp)
	if _, err := db.ExecContext(ctx, `VACUUM INTO ?`, tmp); err != nil {
		return fmt.Errorf("vacuum into backup: %w", err)
	}
	_ = os.Remove(target)
	if err := os.Rename(tmp, target); err != nil {
		return fmt.Errorf("install backup: %w", err)
	}
	fmt.Printf("backup written to %s\n", target)
	return nil
}

func restoreCommand(args []string) error {
	cfg, err := loadConfig(args)
	if err != nil {
		return err
	}
	src := envOr("DOKET_RESTORE", "backup.sqlite")
	cfgPath := configPath(args)
	fs := flag.NewFlagSet("restore", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	fs.StringVar(&cfgPath, "config", cfgPath, "optional runtime YAML config (defaults + DOKET_* env otherwise)")
	fs.StringVar(&src, "in", src, "source SQLite backup file")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return fmt.Errorf("unexpected argument %q", fs.Arg(0))
	}
	data, err := os.ReadFile(src)
	if err != nil {
		return fmt.Errorf("read backup: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(cfg.Database.Path), 0o700); err != nil {
		return err
	}
	tmp := fmt.Sprintf("%s.restore-%d", cfg.Database.Path, time.Now().UnixNano())
	defer os.Remove(tmp)
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	_ = os.Remove(cfg.Database.Path)
	if err := os.Rename(tmp, cfg.Database.Path); err != nil {
		return fmt.Errorf("install restored database: %w", err)
	}
	fmt.Printf("restored %s from %s\n", cfg.Database.Path, src)
	return nil
}

func checkCommand(args []string) error {
	cfg, err := loadConfig(args)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	db, err := sqlite.Open(ctx, sqliteOpts(cfg))
	if err != nil {
		return err
	}
	defer db.Close()
	if err := db.PingContext(ctx); err != nil {
		return fmt.Errorf("ping database: %w", err)
	}
	sch, err := schema.LoadFile(cfg.SchemaPath)
	if err != nil {
		return err
	}
	if _, err := schema.OpenAPI(sch); err != nil {
		return err
	}
	if _, err := migrate.CheckDrift(ctx, db, sch); err != nil {
		return err
	}
	fmt.Println("configuration, schema and database are valid")
	return nil
}

func superuserCommand(args []string) error {
	email := os.Getenv("DOKET_EMAIL")
	password := os.Getenv("DOKET_PASSWORD")
	role := envOr("DOKET_ROLE", "admin")
	cfgPath := configPath(args)
	fs := flag.NewFlagSet("superuser", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	fs.StringVar(&cfgPath, "config", cfgPath, "optional runtime YAML config (defaults + DOKET_* env otherwise)")
	fs.StringVar(&email, "email", email, "administrator email (or DOKET_EMAIL)")
	fs.StringVar(&password, "password", password, "administrator password (or DOKET_PASSWORD)")
	fs.StringVar(&role, "role", role, "administrator role")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return fmt.Errorf("unexpected argument %q", fs.Arg(0))
	}
	if strings.TrimSpace(email) == "" || password == "" {
		return errors.New("superuser requires -email and -password (or DOKET_EMAIL and DOKET_PASSWORD)")
	}

	cfg, err := loadConfig(args)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	db, err := sqlite.Open(ctx, sqliteOpts(cfg))
	if err != nil {
		return err
	}
	defer db.Close()
	if _, err := migrate.Apply(ctx, db, migrate.SystemMigrations()); err != nil {
		return fmt.Errorf("apply system migrations: %w", err)
	}
	sch, err := schema.LoadFile(cfg.SchemaPath)
	if err != nil {
		return err
	}
	if _, err := migrate.ApplySchema(ctx, db, sch); err != nil {
		return fmt.Errorf("apply schema: %w", err)
	}
	secret := envOr("DOKET_AUTH_JWT_SECRET", "bootstrap-only-secret-0123456789abcdef")
	if data, err := os.ReadFile(filepath.Join(filepath.Dir(cfg.Database.Path), "jwt.secret")); err == nil {
		if s := strings.TrimSpace(string(data)); len(s) >= 32 {
			secret = s
		}
	}
	svc, err := auth.New(db, auth.Config{
		Secret:   []byte(secret),
		Issuer:   cfg.Auth.Issuer,
		Audience: cfg.Auth.Audience,
	})
	if err != nil {
		return err
	}
	user, err := svc.CreateUser(ctx, email, password, role)
	if err != nil {
		return err
	}
	fmt.Printf("created %s user %s\n", user.Role, user.Email)
	return nil
}

func sqliteOpts(cfg config.Config) sqlite.Options {
	return sqlite.Options{
		Path:         cfg.Database.Path,
		BusyTimeout:  cfg.Database.BusyTimeout,
		MaxOpenConns: cfg.Database.MaxOpenConns,
		Synchronous:  cfg.Database.Synchronous,
	}
}

func envOr(key, fallback string) string {
	if v, ok := os.LookupEnv(key); ok && v != "" {
		return v
	}
	return fallback
}
