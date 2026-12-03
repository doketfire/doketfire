package main

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/doketfire/doketfire/internal/schema"
	"github.com/doketfire/doketfire/internal/store/migrate"
	"github.com/doketfire/doketfire/internal/store/sqlite"
)

// minFreeBytes is the point where doctor warns that the data volume is too
// full for a healthy backup/restore cycle. It is not a hard capacity limit.
const minFreeBytes = 100 << 20 // 100 MiB

func doctorCommand(args []string) error {
	cfg, err := loadConfig(args)
	if err != nil {
		return fmt.Errorf("config: %w", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	fmt.Println("doketfire doctor")

	var failures []string
	pass := func(format string, args ...any) {
		fmt.Printf("ok    %s\n", fmt.Sprintf(format, args...))
	}
	fail := func(format string, args ...any) {
		msg := fmt.Sprintf(format, args...)
		fmt.Printf("FAIL  %s\n", msg)
		failures = append(failures, msg)
	}

	sch, err := schema.LoadFile(cfg.SchemaPath)
	if err != nil {
		fail("schema: %v", err)
		return doctorResult(failures)
	}
	if _, err := schema.OpenAPI(sch); err != nil {
		fail("schema generation: %v", err)
	} else {
		pass("schema %s", cfg.SchemaPath)
	}

	db, err := sqlite.Open(ctx, sqliteOpts(cfg))
	if err != nil {
		fail("database open: %v", err)
		return doctorResult(failures)
	}
	defer db.Close()
	if err := db.PingContext(ctx); err != nil {
		fail("database ping: %v", err)
		return doctorResult(failures)
	}
	pass("database connection")

	if err := checkSQLiteIntegrity(ctx, db); err != nil {
		fail("integrity: %v", err)
	} else {
		pass("SQLite integrity_check")
	}
	if err := checkForeignKeys(ctx, db); err != nil {
		fail("foreign keys: %v", err)
	} else {
		pass("SQLite foreign_key_check")
	}

	drift, err := migrate.CheckDrift(ctx, db, sch)
	if err != nil {
		fail("drift: %v", err)
	} else if drift.Drifted {
		fail("schema drift: %s", strings.Join(drift.Reasons, "; "))
	} else {
		pass("schema drift")
	}

	pending, err := pendingSystemMigrations(ctx, db)
	if err != nil {
		fail("migrations: %v", err)
	} else if len(pending) > 0 {
		fail("pending system migrations: %s", strings.Join(pending, ", "))
	} else {
		pass("system migrations")
	}

	checkDataDir := func(label, dir string) {
		if strings.TrimSpace(dir) == "" {
			fail("%s directory is not configured", label)
			return
		}
		abs, err := filepath.Abs(dir)
		if err != nil {
			fail("%s directory: %v", label, err)
			return
		}
		if err := ensureWritableDir(abs); err != nil {
			fail("%s directory %s: %v", label, abs, err)
			return
		}
		free, total, err := diskUsage(abs)
		if err != nil {
			fail("%s disk usage %s: %v", label, abs, err)
			return
		}
		if free < minFreeBytes {
			fail("%s disk space %s: only %s free of %s", label, abs, humanBytes(free), humanBytes(total))
			return
		}
		pass("%s directory %s (%s free of %s)", label, abs, humanBytes(free), humanBytes(total))
	}
	checkDataDir("database", filepath.Dir(cfg.Database.Path))
	if cfg.Storage.Driver == "local" {
		checkDataDir("storage", cfg.Storage.LocalDir)
	}

	return doctorResult(failures)
}

func doctorResult(failures []string) error {
	if len(failures) == 0 {
		fmt.Println("doctor: no problems found")
		return nil
	}
	return fmt.Errorf("doctor found %d problem(s)", len(failures))
}

func checkSQLiteIntegrity(ctx context.Context, db *sql.DB) error {
	rows, err := db.QueryContext(ctx, `PRAGMA integrity_check`)
	if err != nil {
		return err
	}
	defer rows.Close()
	var problems []string
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			return err
		}
		if line != "ok" {
			problems = append(problems, line)
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if len(problems) > 0 {
		return fmt.Errorf("%s", strings.Join(problems, "; "))
	}
	return nil
}

func checkForeignKeys(ctx context.Context, db *sql.DB) error {
	rows, err := db.QueryContext(ctx, `PRAGMA foreign_key_check`)
	if err != nil {
		return err
	}
	defer rows.Close()
	var violations int
	for rows.Next() {
		violations++
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if violations > 0 {
		return fmt.Errorf("%d violation(s)", violations)
	}
	return nil
}

func pendingSystemMigrations(ctx context.Context, db *sql.DB) ([]string, error) {
	var hasTable int
	if err := db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = '_dk_migrations'`,
	).Scan(&hasTable); err != nil {
		return nil, err
	}
	applied := make(map[int64]struct{})
	if hasTable > 0 {
		rows, err := db.QueryContext(ctx, `SELECT version FROM _dk_migrations`)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		for rows.Next() {
			var version int64
			if err := rows.Scan(&version); err != nil {
				return nil, err
			}
			applied[version] = struct{}{}
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	var pending []string
	for _, migration := range migrate.SystemMigrations() {
		if _, ok := applied[migration.Version]; !ok {
			pending = append(pending, fmt.Sprintf("%d/%s", migration.Version, migration.Name))
		}
	}
	return pending, nil
}

func ensureWritableDir(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	file, err := os.CreateTemp(dir, ".doketfire-doctor-*")
	if err != nil {
		return err
	}
	name := file.Name()
	if err := file.Close(); err != nil {
		os.Remove(name)
		return err
	}
	return os.Remove(name)
}

func humanBytes(v uint64) string {
	const unit = 1024
	if v < unit {
		return fmt.Sprintf("%d B", v)
	}
	div, exp := uint64(unit), 0
	for n := v / unit; n >= unit; n /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.2f %ciB", float64(v)/float64(div), "KMGTPE"[exp])
}
