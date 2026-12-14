package asset_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"golang.org/x/crypto/bcrypt"
	"gorm.io/gorm"

	"github.com/studio-hub/studio-hub/internal/asset"
	"github.com/studio-hub/studio-hub/internal/auth"
	"github.com/studio-hub/studio-hub/internal/db"
	"github.com/studio-hub/studio-hub/internal/storage"
)

var tinyPNG = []byte{
	0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n',
	0, 0, 0, 0x0d, 'I', 'H', 'D', 'R',
	0, 0, 0, 1, 0, 0, 0, 1, 8, 2, 0, 0, 0, 0x90, 0x77, 0x53, 0xde,
}

type uploadFixture struct {
	db      *gorm.DB
	store   storage.ObjectStore
	ws      uuid.UUID
	service *asset.Service
}

func setupUpload(t *testing.T) uploadFixture {
	t.Helper()
	dsn := envDefault("STUDIO_DATABASE_URL", "postgres://studio:studio_dev_password@127.0.0.1:15432/studio_hub_test?sslmode=disable")
	gdb, err := db.Open(context.Background(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close(gdb) })
	if _, err := db.Migrate(context.Background(), gdb); err != nil {
		t.Fatal(err)
	}
	reg, err := auth.NewService(gdb).WithBcryptCost(bcrypt.MinCost).Register(context.Background(), auth.RegisterInput{
		Email: "upload-" + uuid.NewString() + "@example.test", Password: "test-upload-password",
	})
	if err != nil {
		t.Fatal(err)
	}
	store, err := storage.NewS3Store(storage.S3Config{
		Endpoint:  envDefault("STUDIO_S3_ENDPOINT", "http://127.0.0.1:19000"),
		AccessKey: envDefault("STUDIO_S3_ACCESS_KEY", "studio_minio_admin"),
		SecretKey: envDefault("STUDIO_S3_SECRET_KEY", "studio_minio_secret_123456"),
		Bucket:    envDefault("STUDIO_S3_BUCKET", "studio-hub-dev"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.EnsureBucket(context.Background()); err != nil {
		t.Fatal(err)
	}
	return uploadFixture{db: gdb, store: store, ws: reg.Workspace.ID, service: asset.NewService(gdb, store)}
}

func envDefault(name, fallback string) string {
	if value := os.Getenv(name); value != "" {
		return value
	}
	return fallback
}

func digest(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func (f uploadFixture) init(t *testing.T, declared []byte) asset.InitUploadResult {
	t.Helper()
	res, err := f.service.InitUpload(context.Background(), asset.InitUploadInput{
		WorkspaceID: f.ws, Kind: "product", Name: "tiny.png", SHA256: digest(declared), SizeBytes: int64(len(declared)),
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.UploadURL != "" || res.UploadPost == nil || res.UploadPost.FormFields["key"] != res.Asset.StagingStorageKey ||
		res.Asset.StagingStorageKey != asset.TenantStagingKey(f.ws, res.Asset.ID) || res.Asset.StagingStorageKey == res.Asset.StorageKey {
		t.Fatalf("upload credentials were not confined to staging: %+v", res)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = f.store.DeleteObject(ctx, res.Asset.StorageKey)
		_ = f.store.DeleteObject(ctx, res.Asset.StagingStorageKey)
	})
	return res
}

func postUpload(ctx context.Context, post *storage.PresignedPost, data []byte) error {
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	for name, value := range post.FormFields {
		if err := writer.WriteField(name, value); err != nil {
			return err
		}
	}
	part, err := writer.CreateFormFile("file", "tiny.png")
	if err != nil {
		return err
	}
	_, _ = part.Write(data)
	_ = writer.Close()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, post.URL, &body)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", writer.FormDataContentType())
	resp, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, resp.Body)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("upload returned HTTP %d", resp.StatusCode)
	}
	return nil
}

type hookedStore struct {
	storage.ObjectStore
	verified func(context.Context, string, int64) (storage.ObjectMeta, error)
	copy     func(context.Context, string, string, string) error
	remove   func(context.Context, string) error
}

func (s hookedStore) VerifyAndHash(ctx context.Context, key string, limit int64) (storage.ObjectMeta, error) {
	if s.verified != nil {
		return s.verified(ctx, key, limit)
	}
	return s.ObjectStore.VerifyAndHash(ctx, key, limit)
}

func (s hookedStore) CopyObject(ctx context.Context, source, dest, mime string) error {
	if s.copy != nil {
		return s.copy(ctx, source, dest, mime)
	}
	return s.ObjectStore.CopyObject(ctx, source, dest, mime)
}

func (s hookedStore) DeleteObject(ctx context.Context, key string) error {
	if s.remove != nil {
		return s.remove(ctx, key)
	}
	return s.ObjectStore.DeleteObject(ctx, key)
}

func TestCommitUploadSnapshotsVerifiedBytesAndIgnoresReplayedStaging(t *testing.T) {
	t.Parallel()
	f := setupUpload(t)
	init := f.init(t, tinyPNG)
	if err := postUpload(context.Background(), init.UploadPost, tinyPNG); err != nil {
		t.Fatal(err)
	}
	changed := append([]byte(nil), tinyPNG...)
	changed[len(changed)-1]++
	var verifiedKey string
	wrapped := hookedStore{ObjectStore: f.store, verified: func(ctx context.Context, key string, limit int64) (storage.ObjectMeta, error) {
		verifiedKey = key
		meta, err := f.store.VerifyAndHash(ctx, key, limit)
		if err == nil {
			// Replay a still-valid POST precisely between verification and
			// canonical publication. Only the private snapshot may be published.
			err = postUpload(ctx, init.UploadPost, changed)
		}
		return meta, err
	}}
	svc := asset.NewService(f.db, wrapped)
	ready, err := svc.CommitUpload(context.Background(), f.ws, init.Asset.ID)
	if err != nil {
		t.Fatal(err)
	}
	if ready.Status != asset.StatusReady || ready.MIMEType != "image/png" || verifiedKey == init.Asset.StagingStorageKey {
		t.Fatal("commit did not verify a private snapshot before READY")
	}
	meta, err := f.store.VerifyAndHash(context.Background(), ready.StorageKey, asset.MaxAssetSizeBytes)
	if err != nil || meta.SHA256 != digest(tinyPNG) {
		t.Fatalf("staging replacement changed canonical bytes: meta=%+v err=%v", meta, err)
	}
	if exists, err := f.store.Exists(context.Background(), verifiedKey); err != nil || exists {
		t.Fatalf("private snapshot was not cleaned: exists=%v err=%v", exists, err)
	}
	if err := postUpload(context.Background(), init.UploadPost, changed); err != nil {
		t.Fatal(err)
	}
	replayed, err := svc.CommitUpload(context.Background(), f.ws, init.Asset.ID)
	if err != nil || replayed.StorageKey != ready.StorageKey || replayed.SHA256 != ready.SHA256 {
		t.Fatalf("READY commit was not idempotent: err=%v", err)
	}
	meta, err = f.store.VerifyAndHash(context.Background(), ready.StorageKey, asset.MaxAssetSizeBytes)
	if err != nil || meta.SHA256 != digest(tinyPNG) {
		t.Fatal("replayed POST overwrote READY bytes")
	}
	dedup, err := svc.InitUpload(context.Background(), asset.InitUploadInput{
		WorkspaceID: f.ws, Kind: "product", Name: "same.png", SHA256: digest(tinyPNG), SizeBytes: int64(len(tinyPNG)),
	})
	if err != nil || !dedup.Deduplicated || dedup.UploadPost != nil || dedup.UploadURL != "" {
		t.Fatalf("READY dedup granted upload credentials: err=%v", err)
	}
}

func TestCommitUploadRejectsInvalidContentWithoutPublication(t *testing.T) {
	t.Parallel()
	changed := append([]byte(nil), tinyPNG...)
	changed[len(changed)-1]++
	cases := []struct {
		name               string
		declared, uploaded []byte
		want               error
	}{
		{"wrong_sha", tinyPNG, changed, asset.ErrInvalidInput},
		{"wrong_size", append(append([]byte(nil), tinyPNG...), 0), tinyPNG, asset.ErrInvalidInput},
		{"html", []byte("<html>unsafe</html>"), []byte("<html>unsafe</html>"), asset.ErrUnsupportedMIME},
		{"missing", tinyPNG, nil, asset.ErrUploadMissing},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := setupUpload(t)
			init := f.init(t, tc.declared)
			if tc.uploaded != nil {
				if err := postUpload(context.Background(), init.UploadPost, tc.uploaded); err != nil {
					t.Fatal(err)
				}
			}
			_, err := f.service.CommitUpload(context.Background(), f.ws, init.Asset.ID)
			if !errors.Is(err, tc.want) {
				t.Fatalf("commit error=%v; want %v", err, tc.want)
			}
			var row asset.SubjectAsset
			if err := f.db.First(&row, "id = ?", init.Asset.ID).Error; err != nil || row.Status != asset.StatusPending {
				t.Fatalf("rejected upload changed persisted status: row=%+v err=%v", row, err)
			}
			if exists, err := f.store.Exists(context.Background(), row.StorageKey); err != nil || exists {
				t.Fatalf("rejected upload published a canonical object: exists=%v err=%v", exists, err)
			}
		})
	}
}

func TestCommitUploadConcurrentReplaysPublishOnce(t *testing.T) {
	t.Parallel()
	f := setupUpload(t)
	init := f.init(t, tinyPNG)
	if err := postUpload(context.Background(), init.UploadPost, tinyPNG); err != nil {
		t.Fatal(err)
	}
	const callers = 5
	var arrived, published atomic.Int32
	barrier := make(chan struct{})
	wrapped := hookedStore{ObjectStore: f.store,
		verified: func(ctx context.Context, key string, limit int64) (storage.ObjectMeta, error) {
			meta, err := f.store.VerifyAndHash(ctx, key, limit)
			if err != nil {
				return meta, err
			}
			if arrived.Add(1) == callers {
				close(barrier)
			}
			select {
			case <-barrier:
				return meta, nil
			case <-ctx.Done():
				return storage.ObjectMeta{}, ctx.Err()
			}
		},
		copy: func(ctx context.Context, source, dest, mime string) error {
			if dest == init.Asset.StorageKey {
				published.Add(1)
			}
			return f.store.CopyObject(ctx, source, dest, mime)
		},
	}
	svc := asset.NewService(f.db, wrapped)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	var wg sync.WaitGroup
	errorsCh := make(chan error, callers)
	for i := 0; i < callers; i++ {
		wg.Go(func() {
			row, err := svc.CommitUpload(ctx, f.ws, init.Asset.ID)
			if err == nil && row.Status != asset.StatusReady {
				err = errors.New("commit was not READY")
			}
			errorsCh <- err
		})
	}
	wg.Wait()
	close(errorsCh)
	for err := range errorsCh {
		if err != nil {
			t.Fatal(err)
		}
	}
	if published.Load() != 1 {
		t.Fatalf("canonical publications=%d; want 1", published.Load())
	}
}

func TestCommitUploadDatabaseFailureRemainsRetryable(t *testing.T) {
	t.Parallel()
	f := setupUpload(t)
	init := f.init(t, tinyPNG)
	if err := postUpload(context.Background(), init.UploadPost, tinyPNG); err != nil {
		t.Fatal(err)
	}
	forced := errors.New("forced asset update failure")
	callback := "test:asset-update-failure"
	if err := f.db.Callback().Update().Before("gorm:update").Register(callback, func(tx *gorm.DB) {
		if tx.Statement.Table == "subject_assets" {
			_ = tx.AddError(forced)
		}
	}); err != nil {
		t.Fatal(err)
	}
	_, err := f.service.CommitUpload(context.Background(), f.ws, init.Asset.ID)
	if !errors.Is(err, forced) {
		t.Fatalf("expected database failure, got %v", err)
	}
	if exists, err := f.store.Exists(context.Background(), init.Asset.StagingStorageKey); err != nil || !exists {
		t.Fatalf("failed database commit consumed staging: exists=%v err=%v", exists, err)
	}
	if err := f.db.Callback().Update().Remove(callback); err != nil {
		t.Fatal(err)
	}
	ready, err := f.service.CommitUpload(context.Background(), f.ws, init.Asset.ID)
	if err != nil || ready.Status != asset.StatusReady {
		t.Fatalf("commit retry failed: %v", err)
	}
}

func TestCommitUploadCleanupFailureDoesNotUndoReady(t *testing.T) {
	t.Parallel()
	f := setupUpload(t)
	init := f.init(t, tinyPNG)
	if err := postUpload(context.Background(), init.UploadPost, tinyPNG); err != nil {
		t.Fatal(err)
	}
	var snapshot string
	var cleanupBeforeReady bool
	wrapped := hookedStore{ObjectStore: f.store,
		copy: func(ctx context.Context, source, dest, mime string) error {
			if strings.Contains(dest, "/upload-snapshots/") {
				snapshot = dest
			}
			return f.store.CopyObject(ctx, source, dest, mime)
		},
		remove: func(ctx context.Context, key string) error {
			if key == init.Asset.StagingStorageKey {
				var row asset.SubjectAsset
				if err := f.db.First(&row, "id = ?", init.Asset.ID).Error; err != nil || row.Status != asset.StatusReady {
					cleanupBeforeReady = true
					return errors.New("staging cleanup ran before READY commit")
				}
			}
			return errors.New("simulated storage cleanup failure")
		},
	}
	t.Cleanup(func() {
		if snapshot != "" {
			_ = f.store.DeleteObject(context.Background(), snapshot)
		}
	})
	svc := asset.NewService(f.db, wrapped)
	ready, err := svc.CommitUpload(context.Background(), f.ws, init.Asset.ID)
	if err != nil || ready.Status != asset.StatusReady {
		t.Fatalf("cleanup failure undid publication: %v", err)
	}
	if cleanupBeforeReady {
		t.Fatal("staging cleanup ran before READY was committed")
	}
	if _, err := svc.CommitUpload(context.Background(), f.ws, init.Asset.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.CommitUpload(context.Background(), uuid.New(), init.Asset.ID); !errors.Is(err, asset.ErrAssetNotFound) {
		t.Fatalf("foreign workspace commit error=%v", err)
	}
}

func TestResolveAssetURLsUsesExplicitAudienceAndTenantFilter(t *testing.T) {
	t.Parallel()
	f := setupUpload(t)
	other, err := auth.NewService(f.db).WithBcryptCost(bcrypt.MinCost).Register(context.Background(), auth.RegisterInput{
		Email: "url-peer-" + uuid.NewString() + "@example.test", Password: "test-upload-password",
	})
	if err != nil {
		t.Fatal(err)
	}
	rows := []asset.SubjectAsset{
		{ID: uuid.New(), WorkspaceID: f.ws, Kind: "product", Name: "owned", SHA256: digest(tinyPNG), SizeBytes: 33, Status: asset.StatusReady, MetadataJSON: []byte(`{}`)},
		{ID: uuid.New(), WorkspaceID: other.Workspace.ID, Kind: "product", Name: "foreign", SHA256: digest(tinyPNG), SizeBytes: 33, Status: asset.StatusReady, MetadataJSON: []byte(`{}`)},
		{ID: uuid.New(), WorkspaceID: f.ws, Kind: "product", Name: "pending", SHA256: digest([]byte("pending")), SizeBytes: 7, Status: asset.StatusPending, MetadataJSON: []byte(`{}`)},
	}
	for i := range rows {
		rows[i].StorageKey = asset.TenantBlobKey(rows[i].WorkspaceID, rows[i].SHA256)
		if err := f.db.Create(&rows[i]).Error; err != nil {
			t.Fatal(err)
		}
	}
	signer, err := storage.NewS3Store(storage.S3Config{
		Endpoint: "http://private.invalid:9000", PublicEndpoint: "https://assets.invalid:19000", Region: "us-east-1",
		Bucket: "studio-test", AccessKey: "test-access", SecretKey: "test-secret",
	})
	if err != nil {
		t.Fatal(err)
	}
	svc := asset.NewService(f.db, signer)
	ids := []uuid.UUID{rows[0].ID, rows[1].ID, rows[2].ID, uuid.New()}
	for _, tc := range []struct {
		name, host string
		resolve    func(context.Context, uuid.UUID, []uuid.UUID) (map[string]string, error)
	}{
		{"public", "assets.invalid:19000", svc.ResolvePresignedURLs},
		{"internal", "private.invalid:9000", svc.ResolvePresignedURLsInternal},
	} {
		urls, err := tc.resolve(context.Background(), f.ws, ids)
		if err != nil || len(urls) != 1 {
			t.Fatalf("%s leaked missing/foreign/pending assets: urls=%v err=%v", tc.name, urls, err)
		}
		u, err := url.Parse(urls[rows[0].ID.String()])
		if err != nil || u.Host != tc.host {
			t.Fatalf("%s signed the wrong audience", tc.name)
		}
	}
}

func TestResolveEmptyAssetIDsNeedsNoStore(t *testing.T) {
	t.Parallel()
	svc := asset.NewService(nil, nil)
	if urls, err := svc.ResolvePresignedURLs(context.Background(), uuid.New(), nil); err != nil || urls != nil {
		t.Fatal("empty public asset list required storage")
	}
	if urls, err := svc.ResolvePresignedURLsInternal(context.Background(), uuid.New(), nil); err != nil || urls != nil {
		t.Fatal("empty worker asset list required storage")
	}
}
