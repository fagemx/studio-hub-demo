package asset

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/studio-hub/studio-hub/internal/storage"
)

const (
	StatusPending = "PENDING"
	StatusReady   = "READY"

	MaxAssetSizeBytes             int64 = 200 * 1024 * 1024 // 200 MiB
	MaxPendingUploadsPerWorkspace int64 = 5
)

var (
	ErrInvalidInput          = errors.New("invalid asset input")
	ErrAssetNotFound         = errors.New("asset not found")
	ErrAssetTooLarge         = errors.New("asset exceeds 200MiB size limit")
	ErrTooManyPendingUploads = errors.New("too many uncommitted pending uploads for workspace")
	ErrUnsupportedMIME       = errors.New("detected file MIME type is not allowed")
	ErrUploadMissing         = errors.New("uploaded object not found in storage")
)

var validKinds = map[string]bool{
	"product":     true,
	"character":   true,
	"voice":       true,
	"audio":       true,
	"video":       true,
	"brand_theme": true,
	"reference":   true,
}

var allowedMIMEs = map[string]bool{
	"image/png":        true,
	"image/jpeg":       true,
	"image/webp":       true,
	"image/gif":        true,
	"video/mp4":        true,
	"video/quicktime":  true,
	"video/webm":       true,
	"audio/mpeg":       true,
	"audio/wav":        true,
	"audio/wave":       true,
	"audio/x-wav":      true,
	"audio/flac":       true,
	"audio/ogg":        true,
	"application/json": true,
}

type SubjectAsset struct {
	ID                uuid.UUID       `gorm:"type:uuid;primaryKey" json:"id"`
	WorkspaceID       uuid.UUID       `gorm:"type:uuid;not null" json:"workspace_id"`
	Kind              string          `gorm:"not null" json:"kind"`
	Name              string          `gorm:"not null" json:"name"`
	SHA256            string          `gorm:"column:sha256;not null" json:"sha256"`
	StorageKey        string          `gorm:"not null" json:"storage_key"`
	StagingStorageKey string          `gorm:"not null" json:"staging_storage_key,omitempty"`
	MIMEType          string          `gorm:"column:mime_type;not null" json:"mime_type"`
	SizeBytes         int64           `gorm:"not null" json:"size_bytes"`
	Status            string          `gorm:"not null" json:"status"`
	MetadataJSON      json.RawMessage `gorm:"column:metadata_json;type:jsonb;not null" json:"metadata"`
	CreatedAt         time.Time       `json:"created_at"`
	UpdatedAt         time.Time       `json:"updated_at"`
}

type Service struct {
	db    *gorm.DB
	store storage.ObjectStore
}

func NewService(gdb *gorm.DB, store storage.ObjectStore) *Service {
	return &Service{db: gdb, store: store}
}

type InitUploadInput struct {
	WorkspaceID uuid.UUID
	Kind        string
	Name        string
	SHA256      string
	SizeBytes   int64
	Metadata    map[string]any
}

type InitUploadResult struct {
	Asset        SubjectAsset           `json:"asset"`
	Deduplicated bool                   `json:"deduplicated"`
	UploadURL    string                 `json:"upload_url,omitempty"`
	UploadPost   *storage.PresignedPost `json:"upload_post,omitempty"`
}

// TenantBlobKey returns the strictly tenant-scoped object key for a workspace blob.
func TenantBlobKey(workspaceID uuid.UUID, sha256Hex string) string {
	return fmt.Sprintf("workspaces/%s/blobs/%s", workspaceID.String(), sha256Hex)
}

func TenantStagingKey(workspaceID, assetID uuid.UUID) string {
	return fmt.Sprintf("workspaces/%s/staging/%s", workspaceID.String(), assetID.String())
}

// InitUpload deduplicates within a workspace and grants bounded multipart POST
// access to staging only. An upload credential never grants write access to a
// canonical READY object.
func (s *Service) InitUpload(ctx context.Context, in InitUploadInput) (InitUploadResult, error) {
	kind := strings.ToLower(strings.TrimSpace(in.Kind))
	if !validKinds[kind] {
		return InitUploadResult{}, fmt.Errorf("%w: unsupported kind %q", ErrInvalidInput, in.Kind)
	}
	sumHex := strings.ToLower(strings.TrimSpace(in.SHA256))
	if len(sumHex) != 64 {
		return InitUploadResult{}, fmt.Errorf("%w: sha256 must be 64 hex chars", ErrInvalidInput)
	}
	if _, err := hex.DecodeString(sumHex); err != nil {
		return InitUploadResult{}, fmt.Errorf("%w: invalid sha256 hex", ErrInvalidInput)
	}
	if in.SizeBytes <= 0 {
		return InitUploadResult{}, fmt.Errorf("%w: size_bytes must be positive", ErrInvalidInput)
	}
	if in.SizeBytes > MaxAssetSizeBytes {
		return InitUploadResult{}, ErrAssetTooLarge
	}

	var existing SubjectAsset
	err := s.db.WithContext(ctx).
		Where("workspace_id = ? AND sha256 = ?", in.WorkspaceID, sumHex).
		First(&existing).Error
	if err == nil {
		if existing.Status == StatusReady {
			return InitUploadResult{
				Asset:        existing,
				Deduplicated: true,
			}, nil
		}
		return s.pendingUpload(ctx, existing)
	}
	if !errors.Is(err, gorm.ErrRecordNotFound) {
		return InitUploadResult{}, err
	}

	// Cap uncommitted PENDING uploads per workspace to prevent orphaned storage exhaustion.
	var pendingCount int64
	if err := s.db.WithContext(ctx).Model(&SubjectAsset{}).
		Where("workspace_id = ? AND status = ? AND created_at >= ?", in.WorkspaceID, StatusPending, time.Now().UTC().Add(-24*time.Hour)).
		Count(&pendingCount).Error; err != nil {
		return InitUploadResult{}, err
	}
	if pendingCount >= MaxPendingUploadsPerWorkspace {
		return InitUploadResult{}, ErrTooManyPendingUploads
	}

	metaBytes := []byte("{}")
	if in.Metadata != nil {
		if b, err := json.Marshal(in.Metadata); err == nil {
			metaBytes = b
		}
	}

	now := time.Now().UTC()
	rec := SubjectAsset{
		ID:           uuid.New(),
		WorkspaceID:  in.WorkspaceID,
		Kind:         kind,
		Name:         strings.TrimSpace(in.Name),
		SHA256:       sumHex,
		StorageKey:   TenantBlobKey(in.WorkspaceID, sumHex),
		MIMEType:     "",
		SizeBytes:    in.SizeBytes,
		Status:       StatusPending,
		MetadataJSON: metaBytes,
		CreatedAt:    now,
		UpdatedAt:    now,
	}
	rec.StagingStorageKey = TenantStagingKey(in.WorkspaceID, rec.ID)
	if err := s.db.WithContext(ctx).Create(&rec).Error; err != nil {
		return InitUploadResult{}, err
	}

	return s.pendingUpload(ctx, rec)
}

func (s *Service) pendingUpload(ctx context.Context, rec SubjectAsset) (InitUploadResult, error) {
	if rec.StagingStorageKey == "" {
		// Pre-staging PENDING rows must be uploaded again to a fresh staging
		// location. Never verify or republish their old publicly writable key.
		rec.StagingStorageKey = TenantStagingKey(rec.WorkspaceID, rec.ID)
		if err := s.db.WithContext(ctx).Model(&SubjectAsset{}).
			Where("id = ? AND workspace_id = ? AND status = ?", rec.ID, rec.WorkspaceID, StatusPending).
			Update("staging_storage_key", rec.StagingStorageKey).Error; err != nil {
			return InitUploadResult{}, err
		}
	}
	post, err := s.store.PresignPost(ctx, rec.StagingStorageKey, rec.SizeBytes, 15*time.Minute)
	if err != nil {
		return InitUploadResult{}, err
	}
	return InitUploadResult{
		Asset:        rec,
		Deduplicated: false,
		UploadPost:   &post,
	}, nil
}

// PruneStalePending deletes uncommitted PENDING asset rows older than olderThan.
func (s *Service) PruneStalePending(ctx context.Context, olderThan time.Duration) (int64, error) {
	if olderThan <= 0 {
		olderThan = 24 * time.Hour
	}
	var removed []SubjectAsset
	res := s.db.WithContext(ctx).Clauses(clause.Returning{}).
		Where("status = ? AND created_at < ?", StatusPending, time.Now().UTC().Add(-olderThan)).
		Delete(&removed)
	if res.Error == nil {
		for _, rec := range removed {
			if rec.StagingStorageKey != "" {
				s.cleanupObject(ctx, rec.StagingStorageKey)
			}
		}
	}
	return res.RowsAffected, res.Error
}

// CommitUpload snapshots mutable staging, verifies that private snapshot, and
// publishes the same verified bytes. A valid staging POST may be replayed at any
// point without changing the snapshot or canonical object.
func (s *Service) CommitUpload(ctx context.Context, workspaceID, assetID uuid.UUID) (SubjectAsset, error) {
	var rec SubjectAsset
	err := s.db.WithContext(ctx).
		Where("id = ? AND workspace_id = ?", assetID, workspaceID).
		First(&rec).Error
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return SubjectAsset{}, ErrAssetNotFound
		}
		return SubjectAsset{}, err
	}
	if rec.Status == StatusReady {
		return rec, nil
	}
	if rec.StagingStorageKey == "" {
		return SubjectAsset{}, ErrUploadMissing
	}
	snapshotKey := fmt.Sprintf("workspaces/%s/upload-snapshots/%s/%s", workspaceID, assetID, uuid.NewString())
	defer s.cleanupObject(ctx, snapshotKey)
	err = s.store.CopyObject(ctx, rec.StagingStorageKey, snapshotKey, "")
	if err != nil {
		if errors.Is(err, storage.ErrObjectNotFound) {
			// Another concurrent commit may already have published and removed
			// staging. Replaying that successful commit remains idempotent.
			var ready SubjectAsset
			if loadErr := s.db.WithContext(ctx).
				Where("id = ? AND workspace_id = ? AND status = ?", assetID, workspaceID, StatusReady).
				First(&ready).Error; loadErr == nil {
				return ready, nil
			}
			return SubjectAsset{}, ErrUploadMissing
		}
		return SubjectAsset{}, err
	}
	meta, err := s.store.VerifyAndHash(ctx, snapshotKey, MaxAssetSizeBytes)
	if err != nil {
		if errors.Is(err, storage.ErrObjectTooLarge) {
			return SubjectAsset{}, ErrAssetTooLarge
		}
		return SubjectAsset{}, err
	}
	if err := verifyUploadMeta(rec, meta); err != nil {
		return SubjectAsset{}, err
	}

	var committed SubjectAsset
	err = s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var current SubjectAsset
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
			Where("id = ? AND workspace_id = ?", assetID, workspaceID).First(&current).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrAssetNotFound
			}
			return err
		}
		if current.Status == StatusReady {
			committed = current
			return nil
		}
		if err := verifyUploadMeta(current, meta); err != nil {
			return err
		}
		canonicalKey := TenantBlobKey(workspaceID, current.SHA256)
		if err := s.store.CopyObject(ctx, snapshotKey, canonicalKey, meta.DetectedMIME); err != nil {
			return err
		}
		current.StorageKey = canonicalKey
		current.MIMEType = meta.DetectedMIME
		current.Status = StatusReady
		current.UpdatedAt = time.Now().UTC()
		if err := tx.Model(&SubjectAsset{}).Where("id = ?", current.ID).Updates(map[string]any{
			"storage_key": current.StorageKey,
			"mime_type":   current.MIMEType,
			"status":      current.Status,
			"updated_at":  current.UpdatedAt,
		}).Error; err != nil {
			return err
		}
		committed = current
		return nil
	})
	if err != nil {
		return SubjectAsset{}, err
	}
	// READY is committed before deleting staging. A database failure never
	// consumes the client's only uploaded copy, and cleanup failures never turn
	// a successful publication into an ambiguous error.
	s.cleanupObject(ctx, rec.StagingStorageKey)
	return committed, nil
}

func verifyUploadMeta(rec SubjectAsset, meta storage.ObjectMeta) error {
	if meta.SizeBytes <= 0 || meta.SizeBytes > MaxAssetSizeBytes {
		return ErrAssetTooLarge
	}
	if !allowedMIMEs[meta.DetectedMIME] {
		return fmt.Errorf("%w: %s", ErrUnsupportedMIME, meta.DetectedMIME)
	}
	if meta.SizeBytes != rec.SizeBytes {
		return fmt.Errorf("%w: uploaded size does not match declaration", ErrInvalidInput)
	}
	if meta.SHA256 != rec.SHA256 {
		return fmt.Errorf("%w: uploaded SHA-256 does not match declaration", ErrInvalidInput)
	}
	return nil
}

func (s *Service) cleanupObject(ctx context.Context, key string) {
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	_ = s.store.DeleteObject(cleanupCtx, key)
}

func (s *Service) ListAssets(ctx context.Context, workspaceID uuid.UUID, kind string) ([]SubjectAsset, error) {
	q := s.db.WithContext(ctx).Where("workspace_id = ? AND status = ?", workspaceID, StatusReady)
	if k := strings.TrimSpace(kind); k != "" {
		q = q.Where("kind = ?", k)
	}
	var out []SubjectAsset
	err := q.Order("created_at DESC").Limit(200).Find(&out).Error
	return out, err
}

// ResolvePresignedURLs maps asset IDs strictly owned by workspaceID to short-lived GET URLs.
func (s *Service) ResolvePresignedURLs(ctx context.Context, workspaceID uuid.UUID, ids []uuid.UUID) (map[string]string, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	return s.resolvePresignedURLs(ctx, workspaceID, ids, s.store.PresignGet)
}

// ResolvePresignedURLsInternal preserves tenant checks while signing input URLs
// for workers on the private object-storage network.
func (s *Service) ResolvePresignedURLsInternal(ctx context.Context, workspaceID uuid.UUID, ids []uuid.UUID) (map[string]string, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	return s.resolvePresignedURLs(ctx, workspaceID, ids, s.store.PresignGetInternal)
}

func (s *Service) resolvePresignedURLs(ctx context.Context, workspaceID uuid.UUID, ids []uuid.UUID,
	sign func(context.Context, string, time.Duration) (string, error)) (map[string]string, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	var assets []SubjectAsset
	if err := s.db.WithContext(ctx).
		Where("workspace_id = ? AND status = ? AND id IN ?", workspaceID, StatusReady, ids).
		Find(&assets).Error; err != nil {
		return nil, err
	}
	urls := make(map[string]string, len(assets))
	for _, a := range assets {
		u, err := sign(ctx, a.StorageKey, 30*time.Minute)
		if err != nil {
			return nil, err
		}
		urls[a.ID.String()] = u
	}
	return urls, nil
}
