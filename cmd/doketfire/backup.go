package main

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/doketfire/doketfire/internal/config"
	"github.com/doketfire/doketfire/internal/schema"
	"github.com/doketfire/doketfire/internal/store/sqlite"
)

const (
	// maxBackupArtifactBytes bounds a single restored artifact so a crafted
	// manifest cannot turn restore into an unbounded disk write. Real backups
	// are expected to stay well below this limit.
	maxBackupArtifactBytes = 1 << 40 // 1 TiB
	maxBackupManifestBytes = 1 << 20 // 1 MiB
	maxBackupSchemaBytes   = 10 << 20
)

var sqliteFileHeader = []byte("SQLite format 3\x00")

type backupManifest struct {
	Format    string           `json:"format"`
	Version   int              `json:"version"`
	CreatedAt time.Time        `json:"created_at"`
	Database  backupArtifact   `json:"database"`
	Schema    backupArtifact   `json:"schema"`
	Files     []backupArtifact `json:"files"`
}

type backupArtifact struct {
	Path   string `json:"path"`
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
}

func createBackup(ctx context.Context, db *sql.DB, cfg config.Config, dst string) error {
	target, err := filepath.Abs(strings.TrimSpace(dst))
	if err != nil {
		return err
	}
	if strings.TrimSpace(dst) == "" {
		return fmt.Errorf("backup destination is required")
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
		return err
	}

	dbFile, err := os.CreateTemp(filepath.Dir(target), ".doketfire-db-*")
	if err != nil {
		return err
	}
	dbPath := dbFile.Name()
	if err := dbFile.Close(); err != nil {
		return err
	}
	if err := os.Remove(dbPath); err != nil {
		return err
	}
	defer os.Remove(dbPath)
	if _, err := db.ExecContext(ctx, `VACUUM INTO ?`, dbPath); err != nil {
		return fmt.Errorf("vacuum into backup: %w", err)
	}
	dbArtifact, err := artifactFromFile("database/app.db", dbPath)
	if err != nil {
		return err
	}

	schemaData, err := os.ReadFile(cfg.SchemaPath)
	if err != nil {
		return fmt.Errorf("read schema: %w", err)
	}
	schemaArtifact := backupArtifact{Path: "schema/doketfire.yaml", SHA256: sha256Hex(schemaData), Size: int64(len(schemaData))}

	archiveFile, err := os.CreateTemp(filepath.Dir(target), ".doketfire-backup-*")
	if err != nil {
		return err
	}
	archivePath := archiveFile.Name()
	defer os.Remove(archivePath)
	zw := zip.NewWriter(archiveFile)

	if err := addZipFile(zw, dbArtifact.Path, dbPath); err != nil {
		archiveFile.Close()
		return err
	}
	if err := addZipBytes(zw, schemaArtifact.Path, schemaData); err != nil {
		archiveFile.Close()
		return err
	}

	manifest := backupManifest{
		Format: "doketfire-backup", Version: 1, CreatedAt: time.Now().UTC(),
		Database: dbArtifact, Schema: schemaArtifact, Files: []backupArtifact{},
	}
	if strings.TrimSpace(cfg.Storage.LocalDir) != "" {
		root, err := filepath.Abs(cfg.Storage.LocalDir)
		if err != nil {
			archiveFile.Close()
			return err
		}
		// Never archive the backup's own temporary files. This matters when
		// -out points inside the storage directory.
		skip := map[string]struct{}{dbPath: {}, archivePath: {}, target: {}}
		err = filepath.WalkDir(root, func(path string, entry os.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if _, ok := skip[path]; ok {
				return nil
			}
			if entry.IsDir() {
				return nil
			}
			if strings.HasPrefix(entry.Name(), ".doketfire-") {
				return nil
			}
			info, err := entry.Info()
			if err != nil {
				return err
			}
			if !info.Mode().IsRegular() {
				return nil
			}
			rel, err := filepath.Rel(root, path)
			if err != nil {
				return err
			}
			name := "files/" + filepath.ToSlash(rel)
			artifact, err := artifactFromFile(name, path)
			if err != nil {
				return err
			}
			if err := addZipFile(zw, name, path); err != nil {
				return err
			}
			manifest.Files = append(manifest.Files, artifact)
			return nil
		})
		if err != nil && !os.IsNotExist(err) {
			archiveFile.Close()
			return fmt.Errorf("walk local storage: %w", err)
		}
	}

	manifestData, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		archiveFile.Close()
		return err
	}
	if err := addZipBytes(zw, "manifest.json", append(manifestData, '\n')); err != nil {
		archiveFile.Close()
		return err
	}
	if err := zw.Close(); err != nil {
		archiveFile.Close()
		return err
	}
	if err := archiveFile.Sync(); err != nil {
		archiveFile.Close()
		return err
	}
	if err := archiveFile.Close(); err != nil {
		return err
	}
	if err := os.Remove(target); err != nil && !os.IsNotExist(err) {
		return err
	}
	if err := os.Rename(archivePath, target); err != nil {
		return fmt.Errorf("install backup: %w", err)
	}
	fmt.Printf("backup written to %s\n", target)
	return nil
}

func artifactFromFile(name, diskPath string) (backupArtifact, error) {
	file, err := os.Open(diskPath)
	if err != nil {
		return backupArtifact{}, fmt.Errorf("read backup artifact %q: %w", diskPath, err)
	}
	defer file.Close()
	hash := sha256.New()
	size, err := io.Copy(hash, file)
	if err != nil {
		return backupArtifact{}, fmt.Errorf("hash backup artifact %q: %w", diskPath, err)
	}
	return backupArtifact{Path: name, SHA256: hex.EncodeToString(hash.Sum(nil)), Size: size}, nil
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func addZipBytes(zw *zip.Writer, name string, data []byte) error {
	header := &zip.FileHeader{Name: name, Method: zip.Deflate}
	header.SetMode(0o600)
	writer, err := zw.CreateHeader(header)
	if err != nil {
		return err
	}
	_, err = writer.Write(data)
	return err
}

func addZipFile(zw *zip.Writer, name, diskPath string) error {
	file, err := os.Open(diskPath)
	if err != nil {
		return err
	}
	defer file.Close()
	header := &zip.FileHeader{Name: name, Method: zip.Deflate}
	header.SetMode(0o600)
	writer, err := zw.CreateHeader(header)
	if err != nil {
		return err
	}
	_, err = io.Copy(writer, file)
	return err
}

func restoreBackup(ctx context.Context, cfg config.Config, src string) error {
	zr, zipErr := zip.OpenReader(src)
	if zipErr == nil {
		defer zr.Close()
		if err := restoreArchive(ctx, zr, cfg); err != nil {
			return err
		}
		fmt.Printf("restored %s from %s\n", cfg.Database.Path, src)
		return nil
	}

	// Stream legacy SQLite backups instead of loading the whole database into
	// memory. Only a real SQLite database is accepted; falling back for
	// arbitrary bytes would silently replace the live database with garbage
	// when a .dkbackup archive is corrupt.
	srcFile, err := os.Open(src)
	if err != nil {
		return fmt.Errorf("read backup: %w", err)
	}
	defer srcFile.Close()
	header := make([]byte, len(sqliteFileHeader))
	if _, err := io.ReadFull(srcFile, header); err != nil || !bytes.Equal(header, sqliteFileHeader) {
		return fmt.Errorf("read backup %s: not a Doketfire backup archive or SQLite database: %w", src, zipErr)
	}
	if _, err := srcFile.Seek(0, io.SeekStart); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(cfg.Database.Path), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(cfg.Database.Path), ".doketfire-restore-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := io.Copy(tmp, srcFile); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := validateDatabase(ctx, cfg, tmpPath, false); err != nil {
		return err
	}
	if err := removeSQLiteSidecars(cfg.Database.Path); err != nil {
		return err
	}
	if err := installTempFile(tmpPath, cfg.Database.Path); err != nil {
		return err
	}
	fmt.Printf("restored %s from %s\n", cfg.Database.Path, src)
	return nil
}

func restoreArchive(ctx context.Context, zr *zip.ReadCloser, cfg config.Config) error {
	// Restoring onto a fresh host may not have the database directory yet.
	// MkdirTemp below needs its parent to exist.
	if err := os.MkdirAll(filepath.Dir(cfg.Database.Path), 0o700); err != nil {
		return err
	}
	manifestEntry, err := zipEntry(zr, "manifest.json")
	if err != nil {
		return err
	}
	reader, err := manifestEntry.Open()
	if err != nil {
		return err
	}
	manifestData, readErr := io.ReadAll(io.LimitReader(reader, maxBackupManifestBytes+1))
	reader.Close()
	if readErr != nil {
		return fmt.Errorf("read backup manifest: %w", readErr)
	}
	if len(manifestData) > maxBackupManifestBytes {
		return fmt.Errorf("backup manifest is too large")
	}
	var manifest backupManifest
	if err := json.Unmarshal(manifestData, &manifest); err != nil {
		return fmt.Errorf("decode backup manifest: %w", err)
	}
	if manifest.Format != "doketfire-backup" || manifest.Version != 1 {
		return fmt.Errorf("unsupported backup format %q version %d", manifest.Format, manifest.Version)
	}
	if manifest.Database.Path != "database/app.db" || manifest.Schema.Path != "schema/doketfire.yaml" {
		return fmt.Errorf("invalid backup manifest paths")
	}
	if manifest.Schema.Size < 0 || manifest.Schema.Size > maxBackupSchemaBytes {
		return fmt.Errorf("backup schema has invalid size %d", manifest.Schema.Size)
	}

	restoreDir, err := os.MkdirTemp(filepath.Dir(cfg.Database.Path), ".doketfire-restore-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(restoreDir)
	databaseTemp := filepath.Join(restoreDir, "database", "app.db")
	schemaTemp := filepath.Join(restoreDir, "schema", "doketfire.yaml")
	filesTemp := filepath.Join(restoreDir, "files")
	if err := os.MkdirAll(filesTemp, 0o700); err != nil {
		return err
	}

	if err := extractAndVerify(zr, manifest.Database, databaseTemp); err != nil {
		return err
	}
	if err := extractAndVerify(zr, manifest.Schema, schemaTemp); err != nil {
		return err
	}
	for _, artifact := range manifest.Files {
		if !validBackupFilePath(artifact.Path) {
			return fmt.Errorf("unsafe backup file path %q", artifact.Path)
		}
		rel := strings.TrimPrefix(artifact.Path, "files/")
		if err := extractAndVerify(zr, artifact, filepath.Join(filesTemp, filepath.FromSlash(rel))); err != nil {
			return err
		}
	}

	// Validate the schema and database before touching any live file. A bad
	// archive must fail closed with the current deployment untouched.
	schemaFile, err := os.Open(schemaTemp)
	if err != nil {
		return fmt.Errorf("open restored schema: %w", err)
	}
	_, schemaErr := schema.Parse(schemaFile)
	schemaFile.Close()
	if schemaErr != nil {
		return fmt.Errorf("invalid schema in backup: %w", schemaErr)
	}

	if err := validateDatabase(ctx, cfg, databaseTemp, true); err != nil {
		return err
	}

	if err := removeSQLiteSidecars(cfg.Database.Path); err != nil {
		return err
	}
	if err := installFile(databaseTemp, cfg.Database.Path, 0o600); err != nil {
		return err
	}
	if strings.TrimSpace(cfg.SchemaPath) != "" {
		if err := installFile(schemaTemp, cfg.SchemaPath, 0o600); err != nil {
			return err
		}
	}
	if strings.TrimSpace(cfg.Storage.LocalDir) != "" {
		if err := installDirectory(filesTemp, cfg.Storage.LocalDir); err != nil {
			return err
		}
	}
	return nil
}

func zipEntry(zr *zip.ReadCloser, name string) (*zip.File, error) {
	for _, file := range zr.File {
		if file.Name == name {
			return file, nil
		}
	}
	return nil, fmt.Errorf("backup archive entry %q not found", name)
}

func extractAndVerify(zr *zip.ReadCloser, artifact backupArtifact, dst string) error {
	if artifact.Size < 0 || artifact.Size > maxBackupArtifactBytes {
		return fmt.Errorf("backup artifact %q has invalid size %d", artifact.Path, artifact.Size)
	}
	entry, err := zipEntry(zr, artifact.Path)
	if err != nil {
		return err
	}
	reader, err := entry.Open()
	if err != nil {
		return err
	}
	defer reader.Close()
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return err
	}
	file, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	hash := sha256.New()
	size, copyErr := io.Copy(io.MultiWriter(file, hash), io.LimitReader(reader, artifact.Size+1))
	closeErr := file.Close()
	if copyErr != nil {
		return copyErr
	}
	if closeErr != nil {
		return closeErr
	}
	if size > artifact.Size {
		return fmt.Errorf("backup artifact %q exceeds declared size %d", artifact.Path, artifact.Size)
	}
	if size != artifact.Size {
		return fmt.Errorf("backup artifact %q size mismatch: got %d, want %d", artifact.Path, size, artifact.Size)
	}
	if got := hex.EncodeToString(hash.Sum(nil)); got != artifact.SHA256 {
		return fmt.Errorf("backup artifact %q checksum mismatch", artifact.Path)
	}
	return nil
}

func validBackupFilePath(name string) bool {
	if !strings.HasPrefix(name, "files/") {
		return false
	}
	rel := filepath.FromSlash(strings.TrimPrefix(name, "files/"))
	if rel == "" || filepath.IsAbs(rel) || filepath.VolumeName(rel) != "" {
		return false
	}
	clean := filepath.Clean(rel)
	return clean != ".." && !strings.HasPrefix(clean, ".."+string(filepath.Separator))
}

func installFile(src, dst string, mode os.FileMode) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(dst), ".doketfire-install-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	if err := tmp.Chmod(mode); err != nil {
		tmp.Close()
		return err
	}
	if _, err := io.Copy(tmp, in); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return installTempFile(tmpPath, dst)
}

// installTempFile moves a prepared temp file into place. Rename is atomic when
// the destination does not exist (or on Unix where rename replaces files). On
// Windows the existing destination is moved aside first and restored if the
// final rename fails, so a failed restore never leaves the path missing.
func installTempFile(tmpPath, dst string) error {
	if err := os.Rename(tmpPath, dst); err == nil {
		return nil
	}
	backup := fmt.Sprintf("%s.old-%d", dst, time.Now().UnixNano())
	if err := os.Rename(dst, backup); err != nil {
		if !os.IsNotExist(err) {
			return fmt.Errorf("prepare install %s: %w", dst, err)
		}
		if err := os.Rename(tmpPath, dst); err != nil {
			return fmt.Errorf("install restored file %s: %w", dst, err)
		}
		return nil
	}
	if err := os.Rename(tmpPath, dst); err != nil {
		_ = os.Rename(backup, dst)
		return fmt.Errorf("install restored file %s: %w", dst, err)
	}
	_ = os.Remove(backup)
	return nil
}

func installDirectory(src, dst string) error {
	parent := filepath.Dir(dst)
	if err := os.MkdirAll(parent, 0o700); err != nil {
		return err
	}
	tmp, err := os.MkdirTemp(parent, ".doketfire-files-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	if err := copyDirectory(src, tmp); err != nil {
		return err
	}
	return installTempDir(tmp, dst)
}

func installTempDir(tmp, dst string) error {
	if err := os.Rename(tmp, dst); err == nil {
		return nil
	}
	backup := fmt.Sprintf("%s.old-%d", dst, time.Now().UnixNano())
	if err := os.Rename(dst, backup); err != nil {
		if !os.IsNotExist(err) {
			return fmt.Errorf("prepare install %s: %w", dst, err)
		}
		if err := os.Rename(tmp, dst); err != nil {
			return fmt.Errorf("install restored files: %w", err)
		}
		return nil
	}
	if err := os.Rename(tmp, dst); err != nil {
		_ = os.Rename(backup, dst)
		return fmt.Errorf("install restored files: %w", err)
	}
	_ = os.RemoveAll(backup)
	return nil
}

func validateDatabase(ctx context.Context, cfg config.Config, path string, requireMigrations bool) error {
	dbCfg := cfg
	dbCfg.Database.Path = path
	db, err := sqlite.Open(ctx, sqliteOpts(dbCfg))
	if err != nil {
		return fmt.Errorf("open restored database: %w", err)
	}
	defer func() {
		_ = db.Close()
		_ = removeSQLiteSidecars(path)
	}()
	if err := db.PingContext(ctx); err != nil {
		return fmt.Errorf("ping restored database: %w", err)
	}
	var check string
	if err := db.QueryRowContext(ctx, `PRAGMA quick_check`).Scan(&check); err != nil {
		return fmt.Errorf("check restored database: %w", err)
	}
	if check != "ok" {
		return fmt.Errorf("restored database failed integrity check: %s", check)
	}
	if requireMigrations {
		var migrations int
		if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM _dk_migrations`).Scan(&migrations); err != nil {
			return fmt.Errorf("restored database is not a Doketfire database: %w", err)
		}
	}
	return nil
}

// removeSQLiteSidecars clears WAL/journal state belonging to the previous
// database. Leaving an old -wal behind would let SQLite replay stale pages
// into the freshly restored database.
func removeSQLiteSidecars(path string) error {
	for _, suffix := range []string{"-wal", "-shm", "-journal"} {
		if err := os.Remove(path + suffix); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("remove stale SQLite file %s: %w", path+suffix, err)
		}
	}
	return nil
}

func copyDirectory(src, dst string) error {
	return filepath.WalkDir(src, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if entry.IsDir() {
			return os.MkdirAll(target, 0o700)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		return os.WriteFile(target, data, 0o600)
	})
}
