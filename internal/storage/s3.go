package storage

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
)

var (
	ErrObjectNotFound = errors.New("object not found")
	ErrObjectTooLarge = errors.New("object exceeds verification size limit")
)

type ObjectMeta struct {
	SizeBytes    int64
	DetectedMIME string
	ETag         string
	SHA256       string
}

// PresignedPost carries an S3/MinIO/R2 multipart form policy with cryptographically
// enforced content-length-range bounds (prevents storage-bomb oversized uploads).
type PresignedPost struct {
	URL        string            `json:"url"`
	FormFields map[string]string `json:"form_fields"`
	MaxBytes   int64             `json:"max_bytes"`
}

// ObjectStore abstracts MinIO (local dev) and Cloudflare R2 / S3 (production).
type ObjectStore interface {
	EnsureBucket(ctx context.Context) error
	PresignPut(ctx context.Context, key string, ttl time.Duration) (string, error)
	PresignPost(ctx context.Context, key string, maxBytes int64, ttl time.Duration) (PresignedPost, error)
	PresignGet(ctx context.Context, key string, ttl time.Duration) (string, error)
	PresignGetInternal(ctx context.Context, key string, ttl time.Duration) (string, error)
	StatAndSniff(ctx context.Context, key string) (ObjectMeta, error)
	VerifyAndHash(ctx context.Context, key string, maxBytes int64) (ObjectMeta, error)
	CopyObject(ctx context.Context, sourceKey, destKey, contentType string) error
	DeleteObject(ctx context.Context, key string) error
	PutBytes(ctx context.Context, key, contentType string, data []byte) error
	Exists(ctx context.Context, key string) (bool, error)
}

type S3Config struct {
	Endpoint       string
	PublicEndpoint string
	Region         string
	AccessKey      string
	SecretKey      string
	Bucket         string
	UseSSL         bool
}

type S3Store struct {
	client       *minio.Client // all server-side operations and worker signatures
	publicClient *minio.Client // browser/bridge signatures only; never sends requests
	bucket       string
}

func NewS3Store(cfg S3Config) (*S3Store, error) {
	return newS3Store(cfg, nil)
}

func newS3Store(cfg S3Config, transport http.RoundTripper) (*S3Store, error) {
	if strings.TrimSpace(cfg.Endpoint) == "" || cfg.Bucket == "" {
		return nil, errors.New("s3 endpoint and bucket are required")
	}
	region := strings.TrimSpace(cfg.Region)
	if region == "" {
		region = "us-east-1"
	}
	cli, err := newS3Client(cfg.Endpoint, cfg, region, transport)
	if err != nil {
		return nil, fmt.Errorf("init internal s3 client: %w", err)
	}
	publicEndpoint := strings.TrimSpace(cfg.PublicEndpoint)
	if publicEndpoint == "" {
		publicEndpoint = cfg.Endpoint
	}
	publicClient, err := newS3Client(publicEndpoint, cfg, region, transport)
	if err != nil {
		return nil, fmt.Errorf("init public s3 signer: %w", err)
	}
	return &S3Store{client: cli, publicClient: publicClient, bucket: cfg.Bucket}, nil
}

func newS3Client(rawEndpoint string, cfg S3Config, region string, transport http.RoundTripper) (*minio.Client, error) {
	endpoint := strings.TrimSpace(rawEndpoint)
	useSSL := cfg.UseSSL
	if strings.Contains(endpoint, "://") {
		u, err := url.Parse(endpoint)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil ||
			(u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
			return nil, errors.New("s3 endpoint must be an HTTP(S) origin without credentials, path, query or fragment")
		}
		endpoint = u.Host
		useSSL = u.Scheme == "https"
	}
	return minio.New(endpoint, &minio.Options{
		Creds:  credentials.NewStaticV4(cfg.AccessKey, cfg.SecretKey, ""),
		Secure: useSSL,
		// An explicit region prevents presigning from probing a public hostname
		// that is intentionally reachable only from the user's browser/bridge.
		Region:    region,
		Transport: transport,
	})
}

func (s *S3Store) EnsureBucket(ctx context.Context) error {
	exists, err := s.client.BucketExists(ctx, s.bucket)
	if err != nil {
		return fmt.Errorf("check bucket %s: %w", s.bucket, err)
	}
	if exists {
		return nil
	}
	if err := s.client.MakeBucket(ctx, s.bucket, minio.MakeBucketOptions{}); err != nil {
		// Handle concurrent creation race gracefully.
		if exists2, err2 := s.client.BucketExists(ctx, s.bucket); err2 == nil && exists2 {
			return nil
		}
		return fmt.Errorf("create bucket %s: %w", s.bucket, err)
	}
	return nil
}

func (s *S3Store) PresignPut(ctx context.Context, key string, ttl time.Duration) (string, error) {
	if ttl <= 0 {
		ttl = 15 * time.Minute
	}
	u, err := s.client.PresignedPutObject(ctx, s.bucket, key, ttl)
	if err != nil {
		return "", fmt.Errorf("presign put %s: %w", key, err)
	}
	return u.String(), nil
}

// PresignPost builds a signed S3 POST policy locking both the exact object key and
// content-length-range [1, maxBytes] at the storage gateway level.
func (s *S3Store) PresignPost(ctx context.Context, key string, maxBytes int64, ttl time.Duration) (PresignedPost, error) {
	if ttl <= 0 {
		ttl = 15 * time.Minute
	}
	if maxBytes <= 0 {
		return PresignedPost{}, errors.New("maxBytes must be positive")
	}
	policy := minio.NewPostPolicy()
	if err := policy.SetBucket(s.bucket); err != nil {
		return PresignedPost{}, err
	}
	if err := policy.SetKey(key); err != nil {
		return PresignedPost{}, err
	}
	if err := policy.SetExpires(time.Now().UTC().Add(ttl)); err != nil {
		return PresignedPost{}, err
	}
	if err := policy.SetContentLengthRange(1, maxBytes); err != nil {
		return PresignedPost{}, err
	}
	u, fields, err := s.publicClient.PresignedPostPolicy(ctx, policy)
	if err != nil {
		return PresignedPost{}, fmt.Errorf("presign post %s: %w", key, err)
	}
	return PresignedPost{
		URL:        u.String(),
		FormFields: fields,
		MaxBytes:   maxBytes,
	}, nil
}

func (s *S3Store) PresignGet(ctx context.Context, key string, ttl time.Duration) (string, error) {
	return s.presignGet(ctx, s.publicClient, key, ttl)
}

// PresignGetInternal returns an input URL for container workers. Browser and
// MCP consumers must keep using PresignGet, which signs the public endpoint.
func (s *S3Store) PresignGetInternal(ctx context.Context, key string, ttl time.Duration) (string, error) {
	return s.presignGet(ctx, s.client, key, ttl)
}

func (s *S3Store) presignGet(ctx context.Context, client *minio.Client, key string, ttl time.Duration) (string, error) {
	if ttl <= 0 {
		ttl = 30 * time.Minute
	}
	u, err := client.PresignedGetObject(ctx, s.bucket, key, ttl, nil)
	if err != nil {
		return "", fmt.Errorf("presign get %s: %w", key, err)
	}
	return u.String(), nil
}

func (s *S3Store) PutBytes(ctx context.Context, key, contentType string, data []byte) error {
	if contentType == "" {
		contentType = "application/octet-stream"
	}
	_, err := s.client.PutObject(ctx, s.bucket, key, bytes.NewReader(data), int64(len(data)), minio.PutObjectOptions{
		ContentType: contentType,
	})
	if err != nil {
		return fmt.Errorf("put object %s: %w", key, err)
	}
	return nil
}

func (s *S3Store) Exists(ctx context.Context, key string) (bool, error) {
	_, err := s.client.StatObject(ctx, s.bucket, key, minio.StatObjectOptions{})
	if err != nil {
		errResp := minio.ToErrorResponse(err)
		if errResp.Code == "NoSuchKey" || errResp.StatusCode == http.StatusNotFound {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// CopyObject snapshots a complete source object at the storage server. Callers
// publishing an upload must verify a private snapshot, never a mutable upload
// key that may be replaced after verification.
func (s *S3Store) CopyObject(ctx context.Context, sourceKey, destKey, contentType string) error {
	dest := minio.CopyDestOptions{Bucket: s.bucket, Object: destKey}
	if contentType != "" {
		dest.ReplaceMetadata = true
		dest.ContentType = contentType
	}
	_, err := s.client.CopyObject(ctx, dest, minio.CopySrcOptions{Bucket: s.bucket, Object: sourceKey})
	if err != nil {
		if resp := minio.ToErrorResponse(err); resp.Code == "NoSuchKey" || resp.StatusCode == http.StatusNotFound {
			return fmt.Errorf("copy source: %w", ErrObjectNotFound)
		}
		return fmt.Errorf("copy object: %w", err)
	}
	return nil
}

func (s *S3Store) DeleteObject(ctx context.Context, key string) error {
	if err := s.client.RemoveObject(ctx, s.bucket, key, minio.RemoveObjectOptions{}); err != nil {
		return fmt.Errorf("delete object: %w", err)
	}
	return nil
}

// VerifyAndHash reads the entire bounded object in one stream, computes SHA-256
// and sniffs that stream's leading bytes. It does not trust a client checksum or
// ETag as a SHA-256 digest. Publication callers pass a private immutable key.
func (s *S3Store) VerifyAndHash(ctx context.Context, key string, maxBytes int64) (ObjectMeta, error) {
	if maxBytes <= 0 || maxBytes == math.MaxInt64 {
		return ObjectMeta{}, errors.New("verification size limit must be positive and bounded")
	}
	info, err := s.client.StatObject(ctx, s.bucket, key, minio.StatObjectOptions{})
	if err != nil {
		if resp := minio.ToErrorResponse(err); resp.Code == "NoSuchKey" || resp.StatusCode == http.StatusNotFound {
			return ObjectMeta{}, ErrObjectNotFound
		}
		return ObjectMeta{}, fmt.Errorf("stat verified object: %w", err)
	}
	if info.Size > maxBytes {
		return ObjectMeta{}, ErrObjectTooLarge
	}
	obj, err := s.client.GetObject(ctx, s.bucket, key, minio.GetObjectOptions{})
	if err != nil {
		return ObjectMeta{}, fmt.Errorf("open verified object: %w", err)
	}
	defer func() { _ = obj.Close() }()
	meta, err := hashObjectStream(obj, maxBytes, info.ETag)
	if err != nil {
		return ObjectMeta{}, err
	}
	if meta.SizeBytes != info.Size {
		return ObjectMeta{}, fmt.Errorf("verified object size changed while reading: %w", io.ErrUnexpectedEOF)
	}
	return meta, nil
}

func hashObjectStream(reader io.Reader, maxBytes int64, etag string) (ObjectMeta, error) {
	reader = io.LimitReader(reader, maxBytes+1)
	header := make([]byte, 512)
	n, err := io.ReadFull(reader, header)
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		return ObjectMeta{}, fmt.Errorf("read verified object header: %w", err)
	}
	header = header[:n]
	hasher := sha256.New()
	_, _ = hasher.Write(header)
	rest, err := io.Copy(hasher, reader)
	if err != nil {
		return ObjectMeta{}, fmt.Errorf("hash object: %w", err)
	}
	size := int64(n) + rest
	if size > maxBytes {
		return ObjectMeta{}, ErrObjectTooLarge
	}
	return ObjectMeta{
		SizeBytes:    size,
		DetectedMIME: DetectMediaMIME(header),
		ETag:         etag,
		SHA256:       hex.EncodeToString(hasher.Sum(nil)),
	}, nil
}

func (s *S3Store) StatAndSniff(ctx context.Context, key string) (ObjectMeta, error) {
	info, err := s.client.StatObject(ctx, s.bucket, key, minio.StatObjectOptions{})
	if err != nil {
		errResp := minio.ToErrorResponse(err)
		if errResp.Code == "NoSuchKey" || errResp.StatusCode == http.StatusNotFound {
			return ObjectMeta{}, ErrObjectNotFound
		}
		return ObjectMeta{}, fmt.Errorf("stat object %s: %w", key, err)
	}

	opts := minio.GetObjectOptions{}
	if info.Size > 0 {
		end := int64(511)
		if info.Size-1 < end {
			end = info.Size - 1
		}
		_ = opts.SetRange(0, end)
	}
	obj, err := s.client.GetObject(ctx, s.bucket, key, opts)
	if err != nil {
		return ObjectMeta{}, fmt.Errorf("read header %s: %w", key, err)
	}
	defer func() { _ = obj.Close() }()

	header, err := io.ReadAll(io.LimitReader(obj, 512))
	if err != nil && !errors.Is(err, io.EOF) {
		return ObjectMeta{}, fmt.Errorf("sniff header %s: %w", key, err)
	}

	return ObjectMeta{
		SizeBytes:    info.Size,
		DetectedMIME: DetectMediaMIME(header),
		ETag:         info.ETag,
	}, nil
}

// DetectMediaMIME inspects leading magic bytes to identify real media types
// and reject executables/HTML/scripts disguised with image or video extensions.
func DetectMediaMIME(header []byte) string {
	// ISO Base Media File Format (MP4 / QuickTime MOV): bytes 4..8 == "ftyp"
	if len(header) >= 12 && string(header[4:8]) == "ftyp" {
		brand := string(header[8:12])
		if brand == "qt  " {
			return "video/quicktime"
		}
		return "video/mp4"
	}
	// FLAC audio
	if len(header) >= 4 && string(header[0:4]) == "fLaC" {
		return "audio/flac"
	}
	// JSON object / array (for brand_theme or manifest assets)
	trimmed := bytes.TrimSpace(header)
	if len(trimmed) > 0 && (trimmed[0] == '{' || trimmed[0] == '[') {
		return "application/json"
	}
	detected := http.DetectContentType(header)
	if idx := strings.Index(detected, ";"); idx >= 0 {
		detected = strings.TrimSpace(detected[:idx])
	}
	return detected
}
