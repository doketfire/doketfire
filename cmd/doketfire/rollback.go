package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"time"

	"github.com/doketfire/doketfire/internal/store/migrate"
	"github.com/doketfire/doketfire/internal/store/sqlite"
)

// rollbackCommand rolls system migrations back to the requested version. It
// only touches migrations that define Down SQL; declarative user-schema
// changes are not versioned here. Stop the server first (SQLite allows one
// process per database file), and note that starting the server with this
// binary re-applies any rolled-back system migrations on boot — rollback is
// meant to pair with the previous binary/release.
func rollbackCommand(args []string) error {
	cfg, err := loadConfig(args)
	if err != nil {
		return err
	}
	var to int64 = -1
	cfgPath := configPath(args)
	fs := flag.NewFlagSet("rollback", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	fs.StringVar(&cfgPath, "config", cfgPath, "optional runtime YAML config (defaults + DOKET_* env otherwise)")
	fs.Int64Var(&to, "to", -1, "target system migration version (required)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return fmt.Errorf("unexpected argument %q", fs.Arg(0))
	}
	if to < 0 {
		return fmt.Errorf("rollback requires -to <version> (0 rolls back every reversible migration)")
	}

	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	db, err := sqlite.Open(ctx, sqliteOpts(cfg))
	if err != nil {
		return err
	}
	defer db.Close()

	rolled, err := migrate.RollbackTo(ctx, db, migrate.SystemMigrations(), to)
	for _, m := range rolled {
		fmt.Printf("rolled back version %d (%s)\n", m.Version, m.Name)
	}
	if err != nil {
		return err
	}
	if len(rolled) == 0 {
		fmt.Printf("already at or below version %d; nothing rolled back\n", to)
	}
	return nil
}
