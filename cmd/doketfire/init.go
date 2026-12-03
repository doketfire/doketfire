package main

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
)

const initSchema = `version: 1
project: my-doketfire-app

tables:
  todos:
    fields:
      title: { type: text, required: true, max: 200 }
      done: { type: boolean, default: false }
    indexes:
      - fields: [done, created_at]
    permissions:
      list: "true"
      read: "true"
      create: "request.auth != null"
      update: "request.auth != null"
      delete: "request.auth != null"
    realtime: true
`

const initConfig = `schema_path: doketfire.yaml
server:
  addr: 127.0.0.1:8090
database:
  engine: sqlite
  path: ./data/app.db
storage:
  driver: local
  local_dir: ./data/files
`

const initGitignore = `/data/
/backups/
*.db
*.db-shm
*.db-wal
*.dkbackup
.env
`

const initReadme = `# Doketfire project

1. Create an administrator:

   doketfire superuser -config config.yaml -email admin@example.com -password 'choose-a-long-password'

2. Start the server:

   doketfire serve -config config.yaml

Open http://127.0.0.1:8090/_/ to use the admin panel. Keep schema changes in doketfire.yaml; config.yaml only holds runtime settings.
`

// initCommand creates a project without overwriting user files.
func initCommand(args []string) error {
	fs := flag.NewFlagSet("init", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 1 {
		return fmt.Errorf("init accepts at most one directory")
	}
	dir := "."
	if fs.NArg() == 1 {
		dir = fs.Arg(0)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create project directory: %w", err)
	}

	files := []struct {
		name string
		data string
		mode os.FileMode
	}{
		{"doketfire.yaml", initSchema, 0o600},
		{"config.yaml", initConfig, 0o600},
		{".gitignore", initGitignore, 0o644},
		{"README.md", initReadme, 0o644},
	}
	for _, file := range files {
		if _, err := os.Lstat(filepath.Join(dir, file.name)); err == nil {
			return fmt.Errorf("refusing to overwrite %s", filepath.Join(dir, file.name))
		} else if !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("inspect %s: %w", filepath.Join(dir, file.name), err)
		}
	}
	for _, file := range files {
		path := filepath.Join(dir, file.name)
		if err := os.WriteFile(path, []byte(file.data), file.mode); err != nil {
			return fmt.Errorf("write %s: %w", path, err)
		}
	}
	fmt.Printf("initialized Doketfire project in %s\n", dir)
	return nil
}
