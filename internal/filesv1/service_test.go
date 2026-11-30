package filesv1

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"path/filepath"
	"testing"
	"time"

	"github.com/doketfire/doketfire/internal/files"
	"github.com/doketfire/doketfire/internal/store/migrate"
	"github.com/doketfire/doketfire/internal/store/sqlite"
)

const testRecordID = "01ARZ3NDEKTSV4RRFFQ69G5FAV"

func newTestService(t *testing.T) *Service {
	t.Helper()
	ctx := context.Background()
	db, err := sqlite.Open(ctx, sqlite.Options{Path: filepath.Join(t.TempDir(), "files.db")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if _, err := migrate.Apply(ctx, db, migrate.SystemMigrations()); err != nil {
		t.Fatal(err)
	}
	blobs, err := files.New(filepath.Join(t.TempDir(), "blobs"), 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	svc, err := New(db, blobs, Options{
		DefaultMaxSize: 1 << 20,
		Buckets: map[string]Bucket{
			"small": {MaxSizeBytes: 4},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return svc
}

func TestUploadGetOpenListDelete(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	svc := newTestService(t)
	data := []byte("hello files")

	file, err := svc.Upload(ctx, UploadRequest{
		Collection: "posts",
		RecordID:   testRecordID,
		Filename:   "Report.PNG",
		Content:    bytes.NewReader(data),
		UploadedBy: "01ARZ3NDEKTSV4RRFFQ69G5FAV",
	})
	if err != nil {
		t.Fatalf("Upload: %v", err)
	}
	sum := sha256.Sum256(data)
	if file.Checksum != hex.EncodeToString(sum[:]) {
		t.Fatalf("checksum = %s", file.Checksum)
	}
	if file.Size != int64(len(data)) || file.Bucket != defaultBucket {
		t.Fatalf("unexpected metadata: %+v", file)
	}

	got, err := svc.Get(ctx, file.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.Name != file.Name || got.OriginalName != "Report.PNG" {
		t.Fatalf("unexpected stored names: %+v", got)
	}

	f, ctype, err := svc.Open(ctx, file.ID)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	read, err := io.ReadAll(f)
	if err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(read, data) || ctype == "" {
		t.Fatalf("blob = %q, content type = %q", read, ctype)
	}

	list, err := svc.List(ctx, "posts", testRecordID)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(list) != 1 || list[0].ID != file.ID {
		t.Fatalf("list = %+v", list)
	}

	if err := svc.Delete(ctx, file.ID); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, err := svc.Get(ctx, file.ID); err == nil {
		t.Fatal("deleted file is still readable")
	}
	if _, _, err := svc.Open(ctx, file.ID); err == nil {
		t.Fatal("deleted blob is still readable")
	}
}

func TestUploadEnforcesBucketQuota(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	svc := newTestService(t)
	_, err := svc.Upload(ctx, UploadRequest{
		Collection: "posts",
		RecordID:   testRecordID,
		Bucket:     "small",
		Filename:   "big.txt",
		Content:    bytes.NewReader([]byte("too long")),
	})
	if err == nil {
		t.Fatal("upload exceeded bucket quota")
	}
	list, err := svc.List(ctx, "posts", testRecordID)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 0 {
		t.Fatalf("failed upload left metadata: %+v", list)
	}
}

func TestUploadRejectsInvalidName(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	svc := newTestService(t)
	_, err := svc.Upload(ctx, UploadRequest{
		Collection: "posts",
		RecordID:   testRecordID,
		Filename:   "..",
		Content:    bytes.NewReader([]byte("x")),
	})
	if err == nil {
		t.Fatal("unsafe filename accepted")
	}
}

func TestUploadUsesInjectedClock(t *testing.T) {
	t.Parallel()
	svc := newTestService(t)
	fixed := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	svc.now = func() time.Time { return fixed }
	file, err := svc.Upload(context.Background(), UploadRequest{
		Collection: "posts",
		RecordID:   testRecordID,
		Filename:   "clock.txt",
		Content:    bytes.NewReader([]byte("x")),
	})
	if err != nil {
		t.Fatal(err)
	}
	if file.CreatedAt != fixed.UnixMilli() {
		t.Fatalf("created_at = %d, want %d", file.CreatedAt, fixed.UnixMilli())
	}
}
