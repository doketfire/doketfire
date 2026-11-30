// Package filesv1 stores file metadata in SQL and delegates blob bytes to a
// local or S3-compatible backend. Metadata is authoritative: without a row a
// blob is unreachable through the v1 API.
package filesv1

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"strings"
	"time"

	"github.com/oklog/ulid/v2"

	"github.com/doketfire/doketfire/internal/apperr"
	"github.com/doketfire/doketfire/internal/files"
	"github.com/doketfire/doketfire/internal/store"
)

const defaultBucket = "default"

// Bucket configures one logical file bucket.
type Bucket struct {
	Public       bool
	MaxSizeBytes int64
}

// Options configures the file service.
type Options struct {
	DefaultMaxSize int64
	Buckets        map[string]Bucket
}

// Service coordinates blob storage and file metadata.
type Service struct {
	db    store.DB
	blobs *files.Store
	opts  Options
	now   func() time.Time
}

// File describes a stored file.
type File struct {
	ID           string `json:"id"`
	Collection   string `json:"collection"`
	RecordID     string `json:"record_id"`
	Bucket       string `json:"bucket"`
	Name         string `json:"name"`
	OriginalName string `json:"original_name"`
	Size         int64  `json:"size"`
	ContentType  string `json:"content_type"`
	Checksum     string `json:"checksum"`
	UploadedBy   string `json:"uploaded_by,omitempty"`
	CreatedAt    int64  `json:"created_at"`
}

// UploadRequest is the input for Upload.
type UploadRequest struct {
	Collection string
	RecordID   string
	Bucket     string
	Filename   string
	Content    io.Reader
	UploadedBy string
}

// New creates a file service backed by db and blobs.
func New(db store.DB, blobs *files.Store, opts Options) (*Service, error) {
	if db == nil {
		return nil, errors.New("filesv1: database is required")
	}
	if blobs == nil {
		return nil, errors.New("filesv1: blob store is required")
	}
	if opts.DefaultMaxSize <= 0 {
		opts.DefaultMaxSize = blobs.MaxSize()
	}
	if opts.Buckets == nil {
		opts.Buckets = make(map[string]Bucket)
	}
	return &Service{db: db, blobs: blobs, opts: opts, now: time.Now}, nil
}

// Upload stores the blob and its metadata atomically from the caller's point
// of view: a metadata failure removes the newly written blob.
func (s *Service) Upload(ctx context.Context, req UploadRequest) (*File, error) {
	if req.Content == nil {
		return nil, apperr.E("files.upload", apperr.CodeValidation, "file content is required", nil)
	}
	bucket := strings.TrimSpace(req.Bucket)
	if bucket == "" {
		bucket = defaultBucket
	}
	cfg, ok := s.opts.Buckets[bucket]
	max := s.opts.DefaultMaxSize
	if ok && cfg.MaxSizeBytes > 0 {
		max = cfg.MaxSizeBytes
	}
	data, err := io.ReadAll(io.LimitReader(req.Content, max+1))
	if err != nil {
		return nil, apperr.E("files.upload", apperr.CodeValidation, "cannot read file", err)
	}
	if int64(len(data)) > max {
		return nil, apperr.E("files.upload", apperr.CodeValidation, "file exceeds bucket quota", nil).
			WithDetail("max_size_bytes", max)
	}

	blob, err := s.blobs.Save(req.Collection, req.RecordID, req.Filename, bytes.NewReader(data))
	if err != nil {
		return nil, apperr.E("files.upload", apperr.CodeValidation, "cannot store file", err)
	}
	sum := sha256.Sum256(data)
	file := File{
		ID:           ulid.Make().String(),
		Collection:   req.Collection,
		RecordID:     req.RecordID,
		Bucket:       bucket,
		Name:         blob.Name,
		OriginalName: blob.OriginalName,
		Size:         int64(len(data)),
		ContentType:  blob.ContentType,
		Checksum:     hex.EncodeToString(sum[:]),
		UploadedBy:   req.UploadedBy,
		CreatedAt:    s.now().UTC().UnixMilli(),
	}

	err = store.WithTx(ctx, s.db, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			INSERT INTO _dk_files
				(id, collection, record_id, bucket, name, original_name, size, content_type, checksum, uploaded_by, created_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			file.ID, file.Collection, file.RecordID, file.Bucket, file.Name, file.OriginalName,
			file.Size, file.ContentType, file.Checksum, nullable(file.UploadedBy), file.CreatedAt,
		)
		return err
	})
	if err != nil {
		_ = s.blobs.Delete(file.Collection, file.RecordID, file.Name)
		return nil, apperr.E("files.upload", apperr.CodeInternal, "cannot save file metadata", err)
	}
	return &file, nil
}

// Get returns one file's metadata.
func (s *Service) Get(ctx context.Context, id string) (*File, error) {
	row := s.db.QueryRowContext(ctx, `
		SELECT id, collection, record_id, bucket, name, original_name, size, content_type, checksum, uploaded_by, created_at
		FROM _dk_files WHERE id = ?`, id)
	file, err := scanFile(row.Scan)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, apperr.E("files.get", apperr.CodeNotFound, "file not found", nil)
		}
		return nil, apperr.E("files.get", apperr.CodeInternal, "cannot read file metadata", err)
	}
	return file, nil
}

// List returns all files attached to one record, oldest first.
func (s *Service) List(ctx context.Context, collection, recordID string) ([]File, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, collection, record_id, bucket, name, original_name, size, content_type, checksum, uploaded_by, created_at
		FROM _dk_files WHERE collection = ? AND record_id = ? ORDER BY created_at, id`, collection, recordID)
	if err != nil {
		return nil, apperr.E("files.list", apperr.CodeInternal, "cannot list files", err)
	}
	defer rows.Close()

	out := make([]File, 0, 8)
	for rows.Next() {
		file, err := scanFile(rows.Scan)
		if err != nil {
			return nil, apperr.E("files.list", apperr.CodeInternal, "cannot scan file", err)
		}
		out = append(out, *file)
	}
	if err := rows.Err(); err != nil {
		return nil, apperr.E("files.list", apperr.CodeInternal, "cannot list files", err)
	}
	return out, nil
}

// Open opens the blob for one file and returns its content type. Callers must
// close the returned handle.
func (s *Service) Open(ctx context.Context, id string) (*os.File, string, error) {
	file, err := s.Get(ctx, id)
	if err != nil {
		return nil, "", err
	}
	f, ctype, err := s.blobs.Open(file.Collection, file.RecordID, file.Name)
	if err != nil {
		if errors.Is(err, files.ErrNotFound) {
			return nil, "", apperr.E("files.open", apperr.CodeNotFound, "file not found", nil)
		}
		return nil, "", apperr.E("files.open", apperr.CodeInternal, "cannot open file", err)
	}
	return f, ctype, nil
}

// Delete removes metadata and then the blob. A blob left behind after a
// filesystem error is unreachable; it can be reclaimed by a maintenance job.
func (s *Service) Delete(ctx context.Context, id string) error {
	file, err := s.Get(ctx, id)
	if err != nil {
		return err
	}
	if _, err := s.db.ExecContext(ctx, `DELETE FROM _dk_files WHERE id = ?`, id); err != nil {
		return apperr.E("files.delete", apperr.CodeInternal, "cannot delete file metadata", err)
	}
	if err := s.blobs.Delete(file.Collection, file.RecordID, file.Name); err != nil {
		return apperr.E("files.delete", apperr.CodeInternal, "cannot delete file blob", err)
	}
	return nil
}

// DeleteRecord removes every file attached to a record after the record itself
// has been deleted. It is used by compensated writes.
func (s *Service) DeleteRecord(ctx context.Context, collection, recordID string) error {
	files, err := s.List(ctx, collection, recordID)
	if err != nil {
		return err
	}
	for _, file := range files {
		if err := s.Delete(ctx, file.ID); err != nil {
			return err
		}
	}
	return nil
}

func scanFile(scan func(...any) error) (*File, error) {
	var file File
	var uploadedBy sql.NullString
	err := scan(&file.ID, &file.Collection, &file.RecordID, &file.Bucket, &file.Name,
		&file.OriginalName, &file.Size, &file.ContentType, &file.Checksum, &uploadedBy, &file.CreatedAt)
	if err != nil {
		return nil, err
	}
	file.UploadedBy = uploadedBy.String
	return &file, nil
}

func nullable(s string) any {
	if s == "" {
		return nil
	}
	return s
}
