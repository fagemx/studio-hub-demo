package bridge

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

const (
	// MaxDownloadBytes bounds downloaded preview/output artifacts to 500 MiB.
	MaxDownloadBytes int64 = 500 * 1024 * 1024
	// MaxUploadBytes aligns with Studio Hub's 200 MiB asset limit.
	MaxUploadBytes int64 = 200 * 1024 * 1024

	maxAPIResponseBytes int64 = 16 * 1024 * 1024

	OrderStatusDraft          = "DRAFT"
	OrderStatusPreviewQueued  = "PREVIEW_QUEUED"
	OrderStatusPreviewReady   = "PREVIEW_READY"
	OrderStatusPaidQueued     = "PAID_QUEUED"
	OrderStatusRendering      = "RENDERING"
	OrderStatusCompleted      = "COMPLETED"
	OrderStatusFailedRefunded = "FAILED_REFUNDED"
)

var (
	// ErrDownloadTooLarge is returned when a downloaded media stream exceeds MaxDownloadBytes.
	ErrDownloadTooLarge = errors.New("downloaded file exceeds maximum allowed size")
	// ErrUploadTooLarge is returned when a local asset exceeds MaxUploadBytes.
	ErrUploadTooLarge = errors.New("local file exceeds 200 MiB asset upload limit")
)

// APIError represents a non-2xx JSON or plain-text error returned by Studio Hub.
type APIError struct {
	StatusCode int    `json:"status_code"`
	Code       string `json:"error,omitempty"`
	Message    string `json:"message,omitempty"`
	RawBody    string `json:"-"`
}

func (e *APIError) Error() string {
	if e.Code != "" && e.Message != "" {
		return fmt.Sprintf("studio-hub API %d (%s): %s", e.StatusCode, e.Code, e.Message)
	}
	if e.Code != "" {
		return fmt.Sprintf("studio-hub API %d (%s)", e.StatusCode, e.Code)
	}
	if e.Message != "" {
		return fmt.Sprintf("studio-hub API %d: %s", e.StatusCode, e.Message)
	}
	return fmt.Sprintf("studio-hub API %d: %s", e.StatusCode, strings.TrimSpace(e.RawBody))
}

// ClientConfig configures the Studio Hub bridge HTTP client.
type ClientConfig struct {
	APIURL           string
	PublicWebURL     string
	Token            string
	HTTPClient       *http.Client
	MaxDownloadBytes int64 // optional test override; capped at MaxDownloadBytes (500 MiB)
}

// Client is a typed HTTP client for Studio Hub using a bridge_mcp Bearer token.
// By design and security policy, it NEVER implements spend approval endpoints.
type Client struct {
	apiURL           string
	publicWebURL     string
	token            string
	apiClient        *http.Client
	transferClient   *http.Client
	maxDownloadBytes int64
}

// NewClient creates a validated Studio Hub bridge HTTP client.
func NewClient(cfg ClientConfig) (*Client, error) {
	apiURL := strings.TrimRight(strings.TrimSpace(cfg.APIURL), "/")
	if apiURL == "" {
		return nil, errors.New("apiURL is required")
	}
	parsedAPI, err := url.Parse(apiURL)
	if err != nil || (parsedAPI.Scheme != "http" && parsedAPI.Scheme != "https") || parsedAPI.Host == "" {
		return nil, fmt.Errorf("invalid apiURL %q: must be http or https URL", cfg.APIURL)
	}

	webURL := strings.TrimRight(strings.TrimSpace(cfg.PublicWebURL), "/")
	if webURL == "" {
		webURL = apiURL
	} else {
		parsedWeb, err := url.Parse(webURL)
		if err != nil || (parsedWeb.Scheme != "http" && parsedWeb.Scheme != "https") || parsedWeb.Host == "" {
			return nil, fmt.Errorf("invalid publicWebURL %q: must be http or https URL", cfg.PublicWebURL)
		}
	}

	token := strings.TrimSpace(cfg.Token)
	if token == "" {
		return nil, errors.New("bridge token is required")
	}

	apiClient := cfg.HTTPClient
	transferClient := cfg.HTTPClient
	if apiClient == nil {
		apiClient = &http.Client{Timeout: 60 * time.Second}
		transferClient = &http.Client{Timeout: 30 * time.Minute}
	}
	// Copy the supplied client so adding transfer redirect restrictions never
	// mutates the caller's client or its API redirect policy.
	transferCopy := *transferClient
	previousRedirect := transferCopy.CheckRedirect
	transferCopy.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if req.URL.Scheme != "http" && req.URL.Scheme != "https" {
			return errors.New("object transfer redirect must use http or https")
		}
		if previousRedirect != nil {
			return previousRedirect(req, via)
		}
		if len(via) >= 10 {
			return errors.New("too many object transfer redirects")
		}
		return nil
	}
	transferClient = &transferCopy

	maxDL := MaxDownloadBytes
	if cfg.MaxDownloadBytes > 0 && cfg.MaxDownloadBytes < maxDL {
		maxDL = cfg.MaxDownloadBytes
	}

	return &Client{
		apiURL:           apiURL,
		publicWebURL:     webURL,
		token:            token,
		apiClient:        apiClient,
		transferClient:   transferClient,
		maxDownloadBytes: maxDL,
	}, nil
}

// Template mirrors GET /api/v1/catalog/templates entries.
type Template struct {
	ID               string         `json:"id"`
	Slug             string         `json:"slug"`
	LineSlug         string         `json:"line_slug"`
	Title            string         `json:"title"`
	Tagline          string         `json:"tagline"`
	Category         string         `json:"category"`
	Aspect           string         `json:"aspect"`
	PreviewVideoURL  string         `json:"preview_video_url,omitempty"`
	ThumbnailURL     string         `json:"thumbnail_url,omitempty"`
	DefaultInputs    map[string]any `json:"default_inputs,omitempty"`
	LockedParams     map[string]any `json:"locked_params,omitempty"`
	EstimatedCredits int64          `json:"estimated_credits"`
	Featured         bool           `json:"featured"`
	Active           bool           `json:"active"`
}

// PresignedPost mirrors storage.PresignedPost returned by POST /api/v1/assets/init.
type PresignedPost struct {
	URL        string            `json:"url"`
	FormFields map[string]string `json:"form_fields"`
	MaxBytes   int64             `json:"max_bytes"`
}

// SubjectAsset mirrors asset.SubjectAsset returned by asset endpoints.
type SubjectAsset struct {
	ID          string         `json:"id"`
	WorkspaceID string         `json:"workspace_id"`
	Kind        string         `json:"kind"`
	Name        string         `json:"name"`
	SHA256      string         `json:"sha256"`
	StorageKey  string         `json:"storage_key"`
	MIMEType    string         `json:"mime_type"`
	SizeBytes   int64          `json:"size_bytes"`
	Status      string         `json:"status"`
	Metadata    map[string]any `json:"metadata,omitempty"`
	CreatedAt   string         `json:"created_at,omitempty"`
	UpdatedAt   string         `json:"updated_at,omitempty"`
}

// InitUploadResponse mirrors POST /api/v1/assets/init.
type InitUploadResponse struct {
	Asset        SubjectAsset   `json:"asset"`
	Deduplicated bool           `json:"deduplicated"`
	UploadURL    string         `json:"upload_url,omitempty"`
	UploadPost   *PresignedPost `json:"upload_post,omitempty"`
}

// SyncAssetResult reports the outcome of SyncLocalAsset.
type SyncAssetResult struct {
	Asset        SubjectAsset `json:"asset" jsonschema:"Committed or deduplicated Studio Hub asset record"`
	Deduplicated bool         `json:"deduplicated" jsonschema:"True when SHA-256 already existed in workspace and upload was skipped"`
	Uploaded     bool         `json:"uploaded" jsonschema:"True when file bytes were uploaded and committed"`
	LocalPath    string       `json:"local_path" jsonschema:"Canonical local file path inside the sandbox"`
}

// CreateOrderRequest mirrors POST /api/v1/orders.
type CreateOrderRequest struct {
	LineSlug     string         `json:"line_slug,omitempty" jsonschema:"Studio line slug (optional when template_slug is provided)"`
	TemplateSlug string         `json:"template_slug,omitempty" jsonschema:"Template slug from studio_list_templates"`
	Title        string         `json:"title,omitempty" jsonschema:"Optional display title for the order"`
	Aspect       string         `json:"aspect,omitempty" jsonschema:"Optional aspect ratio such as 9:16, 16:9, or 1:1"`
	Inputs       map[string]any `json:"inputs,omitempty" jsonschema:"Order inputs object (e.g. script_or_topic, product_name, selling_points, asset_ids)"`
}

// Order mirrors engine.Order.
type Order struct {
	ID                string `json:"id"`
	WorkspaceID       string `json:"workspace_id"`
	CreatedByUserID   string `json:"created_by_user_id"`
	LineSlug          string `json:"line_slug"`
	TemplateID        string `json:"template_id,omitempty"`
	Title             string `json:"title"`
	Aspect            string `json:"aspect"`
	CurrentRevisionID string `json:"current_revision_id,omitempty"`
	Status            string `json:"status"`
	LastError         string `json:"last_error,omitempty"`
	CreatedAt         string `json:"created_at,omitempty"`
	UpdatedAt         string `json:"updated_at,omitempty"`
}

// OrderRevision mirrors engine.OrderRevision.
type OrderRevision struct {
	ID                 string         `json:"id"`
	OrderID            string         `json:"order_id"`
	WorkspaceID        string         `json:"workspace_id"`
	RevNo              int            `json:"rev_no"`
	ParentRevisionID   string         `json:"parent_revision_id,omitempty"`
	Kind               string         `json:"kind"`
	Inputs             map[string]any `json:"inputs,omitempty"`
	PricingVersion     int            `json:"pricing_version"`
	QuoteCredits       int64          `json:"quote_credits"`
	QuoteHash          string         `json:"quote_hash"`
	QuoteExpiresAt     string         `json:"quote_expires_at,omitempty"`
	ReservationID      string         `json:"reservation_id,omitempty"`
	PreviewStorageKey  string         `json:"preview_storage_key,omitempty"`
	OutputStorageKey   string         `json:"output_storage_key,omitempty"`
	ManifestStorageKey string         `json:"manifest_storage_key,omitempty"`
	QCReport           map[string]any `json:"qc_report,omitempty"`
	CreatedAt          string         `json:"created_at,omitempty"`
}

// JobStep mirrors engine.JobStep.
type JobStep struct {
	ID              string         `json:"id"`
	OrderID         string         `json:"order_id"`
	RevisionID      string         `json:"revision_id"`
	WorkspaceID     string         `json:"workspace_id"`
	StepKey         string         `json:"step_key"`
	Mode            string         `json:"mode"`
	WorkerType      string         `json:"worker_type"`
	Priority        int            `json:"priority"`
	NoSpend         bool           `json:"no_spend"`
	Status          string         `json:"status"`
	LeasedBy        string         `json:"leased_by,omitempty"`
	LeaseExpiresAt  string         `json:"lease_expires_at,omitempty"`
	AvailableAt     string         `json:"available_at,omitempty"`
	ProgressPct     int            `json:"progress_pct"`
	ProgressMessage string         `json:"progress_message,omitempty"`
	Attempts        int            `json:"attempts"`
	MaxAttempts     int            `json:"max_attempts"`
	Payload         map[string]any `json:"payload,omitempty"`
	Result          map[string]any `json:"result,omitempty"`
	LastError       string         `json:"last_error,omitempty"`
	CreatedAt       string         `json:"created_at,omitempty"`
	UpdatedAt       string         `json:"updated_at,omitempty"`
	CompletedAt     string         `json:"completed_at,omitempty"`
}

// OrderDetail mirrors engine.OrderDetail plus explicit human workbench approval guidance.
type OrderDetail struct {
	Order               Order           `json:"order"`
	CurrentRevision     OrderRevision   `json:"current_revision"`
	Revisions           []OrderRevision `json:"revisions,omitempty"`
	Jobs                []JobStep       `json:"jobs,omitempty"`
	PreviewURL          string          `json:"preview_url,omitempty"`
	OutputURL           string          `json:"output_url,omitempty"`
	WorkbenchApproveURL string          `json:"workbench_approve_url,omitempty" jsonschema:"Browser URL where the human user must click Approve Spend once status is PREVIEW_READY"`
	HumanApprovalNotice string          `json:"human_approval_notice,omitempty" jsonschema:"Explicit human-in-the-loop spend gate guidance"`
}

// DownloadResult reports a sandbox-validated local artifact download.
type DownloadResult struct {
	OrderID   string `json:"order_id" jsonschema:"Order UUID"`
	Which     string `json:"which" jsonschema:"Artifact kind downloaded (preview or output)"`
	LocalPath string `json:"local_path" jsonschema:"Canonical local file path written inside the sandbox"`
	SizeBytes int64  `json:"size_bytes" jsonschema:"Downloaded file size in bytes"`
	SHA256    string `json:"sha256" jsonschema:"SHA-256 hex digest of the downloaded bytes"`
}

// ListTemplates fetches active templates from GET /api/v1/catalog/templates.
func (c *Client) ListTemplates(ctx context.Context, category string) ([]Template, error) {
	path := "/api/v1/catalog/templates"
	if cat := strings.TrimSpace(category); cat != "" {
		path += "?category=" + url.QueryEscape(cat)
	}
	var resp struct {
		Templates []Template `json:"templates"`
	}
	if err := c.doJSON(ctx, http.MethodGet, path, nil, &resp); err != nil {
		return nil, err
	}
	if resp.Templates == nil {
		return []Template{}, nil
	}
	return resp.Templates, nil
}

// SyncLocalAsset validates localPath inside sandbox, streams SHA-256 + file size,
// initializes upload via POST /api/v1/assets/init, uploads via multipart upload_post
// when not deduplicated, and commits via POST /api/v1/assets/:id/commit.
func (c *Client) SyncLocalAsset(ctx context.Context, sandbox *Sandbox, localPath, kind, name string) (SyncAssetResult, error) {
	if sandbox == nil {
		return SyncAssetResult{}, ErrEmptySandbox
	}
	f, resolvedPath, err := sandbox.openRead(localPath)
	if err != nil {
		return SyncAssetResult{}, fmt.Errorf("open local asset: %w", err)
	}
	defer func() { _ = f.Close() }()

	info, err := f.Stat()
	if err != nil {
		return SyncAssetResult{}, fmt.Errorf("stat local asset: %w", err)
	}
	if info.IsDir() {
		return SyncAssetResult{}, fmt.Errorf("local asset path %q is a directory", resolvedPath)
	}
	if info.Size() <= 0 {
		return SyncAssetResult{}, fmt.Errorf("local asset %q is empty", resolvedPath)
	}
	if info.Size() > MaxUploadBytes {
		return SyncAssetResult{}, fmt.Errorf("%w: %d bytes", ErrUploadTooLarge, info.Size())
	}

	hasher := sha256.New()
	sizeBytes, err := io.Copy(hasher, io.LimitReader(f, MaxUploadBytes+1))
	if err != nil {
		return SyncAssetResult{}, fmt.Errorf("hash local asset: %w", err)
	}
	if sizeBytes > MaxUploadBytes {
		return SyncAssetResult{}, fmt.Errorf("%w: %d bytes", ErrUploadTooLarge, sizeBytes)
	}
	sumHex := hex.EncodeToString(hasher.Sum(nil))

	resolvedKind := strings.ToLower(strings.TrimSpace(kind))
	if resolvedKind == "" {
		if inferred, ok := InferAssetKind(resolvedPath); ok {
			resolvedKind = inferred
		} else {
			resolvedKind = "reference"
		}
	}
	resolvedName := strings.TrimSpace(name)
	if resolvedName == "" {
		resolvedName = filepath.Base(resolvedPath)
	}

	initBody := map[string]any{
		"kind":       resolvedKind,
		"name":       resolvedName,
		"sha256":     sumHex,
		"size_bytes": sizeBytes,
		"metadata": map[string]any{
			"source":   "studio-bridge",
			"filename": filepath.Base(resolvedPath),
		},
	}

	var initResp InitUploadResponse
	if err := c.doJSON(ctx, http.MethodPost, "/api/v1/assets/init", initBody, &initResp); err != nil {
		return SyncAssetResult{}, err
	}

	if initResp.Deduplicated {
		return SyncAssetResult{
			Asset:        initResp.Asset,
			Deduplicated: true,
			Uploaded:     false,
			LocalPath:    resolvedPath,
		}, nil
	}

	if initResp.UploadPost == nil || strings.TrimSpace(initResp.UploadPost.URL) == "" {
		return SyncAssetResult{}, errors.New("studio-hub asset init did not return upload_post policy")
	}
	if initResp.UploadPost.MaxBytes > 0 && sizeBytes > initResp.UploadPost.MaxBytes {
		return SyncAssetResult{}, fmt.Errorf("%w: file size %d exceeds policy max_bytes %d", ErrUploadTooLarge, sizeBytes, initResp.UploadPost.MaxBytes)
	}

	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return SyncAssetResult{}, fmt.Errorf("rewind local asset for upload: %w", err)
	}
	if err := c.uploadPresignedPost(ctx, *initResp.UploadPost, filepath.Base(resolvedPath), f, sizeBytes); err != nil {
		return SyncAssetResult{}, err
	}

	var committed SubjectAsset
	commitPath := "/api/v1/assets/" + url.PathEscape(initResp.Asset.ID) + "/commit"
	if err := c.doJSON(ctx, http.MethodPost, commitPath, nil, &committed); err != nil {
		return SyncAssetResult{}, err
	}

	return SyncAssetResult{
		Asset:        committed,
		Deduplicated: false,
		Uploaded:     true,
		LocalPath:    resolvedPath,
	}, nil
}

// CreateOrder submits POST /api/v1/orders.
func (c *Client) CreateOrder(ctx context.Context, req CreateOrderRequest) (OrderDetail, error) {
	var detail OrderDetail
	if err := c.doJSON(ctx, http.MethodPost, "/api/v1/orders", req, &detail); err != nil {
		return OrderDetail{}, err
	}
	c.attachWorkbenchMetadata(&detail, detail.Order.ID)
	return detail, nil
}

// RequestPreview triggers a 0-credit preview animatic via POST /api/v1/orders/:id/preview.
func (c *Client) RequestPreview(ctx context.Context, orderID string) (JobStep, error) {
	oid := strings.TrimSpace(orderID)
	if oid == "" {
		return JobStep{}, errors.New("orderID is required")
	}
	var job JobStep
	path := "/api/v1/orders/" + url.PathEscape(oid) + "/preview"
	if err := c.doJSON(ctx, http.MethodPost, path, nil, &job); err != nil {
		return JobStep{}, err
	}
	return job, nil
}

// GetOrder fetches GET /api/v1/orders/:id and attaches WorkbenchApproveURL when PREVIEW_READY.
func (c *Client) GetOrder(ctx context.Context, orderID string) (OrderDetail, error) {
	oid := strings.TrimSpace(orderID)
	if oid == "" {
		return OrderDetail{}, errors.New("orderID is required")
	}
	var detail OrderDetail
	path := "/api/v1/orders/" + url.PathEscape(oid)
	if err := c.doJSON(ctx, http.MethodGet, path, nil, &detail); err != nil {
		return OrderDetail{}, err
	}
	c.attachWorkbenchMetadata(&detail, oid)
	return detail, nil
}

// DownloadOutput fetches the order, resolves preview_url or output_url, and downloads
// the artifact atomically (.tmp -> rename) with a hard <= 500 MiB LimitReader into a
// sandbox-validated local path.
func (c *Client) DownloadOutput(ctx context.Context, sandbox *Sandbox, orderID, which, destRelOrAbsPath string) (DownloadResult, error) {
	if sandbox == nil {
		return DownloadResult{}, ErrEmptySandbox
	}
	oid := strings.TrimSpace(orderID)
	if oid == "" {
		return DownloadResult{}, errors.New("orderID is required")
	}

	normalizedWhich := strings.ToLower(strings.TrimSpace(which))
	switch normalizedWhich {
	case "", "output", "final", "preview":
	default:
		return DownloadResult{}, fmt.Errorf("invalid artifact kind %q: must be 'preview' or 'output'", which)
	}
	if normalizedWhich == "final" {
		normalizedWhich = "output"
	}

	// Validate destination path before making network calls whenever a path was explicitly provided.
	explicitDest := strings.TrimSpace(destRelOrAbsPath)
	var prevalidatedDest string
	if explicitDest != "" {
		resolved, err := sandbox.ResolveWrite(explicitDest)
		if err != nil {
			return DownloadResult{}, err
		}
		prevalidatedDest = resolved
	}

	detail, err := c.GetOrder(ctx, oid)
	if err != nil {
		return DownloadResult{}, err
	}

	selectedWhich := normalizedWhich
	if selectedWhich == "" {
		if strings.TrimSpace(detail.OutputURL) != "" {
			selectedWhich = "output"
		} else {
			selectedWhich = "preview"
		}
	}

	var targetURL string
	switch selectedWhich {
	case "preview":
		targetURL = strings.TrimSpace(detail.PreviewURL)
		if targetURL == "" {
			return DownloadResult{}, fmt.Errorf("order %s has no preview_url available (status=%s)", oid, detail.Order.Status)
		}
	case "output":
		targetURL = strings.TrimSpace(detail.OutputURL)
		if targetURL == "" {
			return DownloadResult{}, fmt.Errorf("order %s has no output_url available (status=%s)", oid, detail.Order.Status)
		}
	}

	parsedURL, err := url.Parse(targetURL)
	if err != nil || (parsedURL.Scheme != "http" && parsedURL.Scheme != "https") {
		return DownloadResult{}, fmt.Errorf("invalid media download URL %q", targetURL)
	}

	destPath := prevalidatedDest
	if destPath == "" {
		safeOrder := sanitizeFilenameToken(oid)
		destPath, err = sandbox.ResolveWrite(fmt.Sprintf("%s-%s.mp4", safeOrder, selectedWhich))
		if err != nil {
			return DownloadResult{}, err
		}
	}

	parent, destName, destPath, err := sandbox.prepareWrite(destPath)
	if err != nil {
		return DownloadResult{}, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
	if err != nil {
		return DownloadResult{}, fmt.Errorf("build download request: %w", err)
	}
	// Never attach Studio Hub Bearer credentials to presigned object-storage URLs.
	resp, err := c.transferClient.Do(req)
	if err != nil {
		return DownloadResult{}, fmt.Errorf("download %s: %w", selectedWhich, err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return DownloadResult{}, fmt.Errorf("download %s failed with HTTP %d: %s", selectedWhich, resp.StatusCode, strings.TrimSpace(string(snippet)))
	}
	if resp.ContentLength > c.maxDownloadBytes {
		return DownloadResult{}, fmt.Errorf("%w: content-length %d > %d", ErrDownloadTooLarge, resp.ContentLength, c.maxDownloadBytes)
	}

	tmp, tmpName, err := createRootTemp(parent, destName)
	if err != nil {
		return DownloadResult{}, fmt.Errorf("create temp download file: %w", err)
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = parent.Remove(tmpName)
		}
	}()

	hasher := sha256.New()
	limited := io.LimitReader(resp.Body, c.maxDownloadBytes+1)
	written, copyErr := io.Copy(io.MultiWriter(tmp, hasher), limited)
	if copyErr != nil {
		_ = tmp.Close()
		return DownloadResult{}, fmt.Errorf("stream download to disk: %w", copyErr)
	}
	if written > c.maxDownloadBytes {
		_ = tmp.Close()
		return DownloadResult{}, fmt.Errorf("%w: stream exceeded %d bytes", ErrDownloadTooLarge, c.maxDownloadBytes)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return DownloadResult{}, fmt.Errorf("sync temp download file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return DownloadResult{}, fmt.Errorf("close temp download file: %w", err)
	}
	if err := parent.Rename(tmpName, destName); err != nil {
		return DownloadResult{}, fmt.Errorf("atomic rename download: %w", err)
	}
	cleanup = false

	return DownloadResult{
		OrderID:   oid,
		Which:     selectedWhich,
		LocalPath: destPath,
		SizeBytes: written,
		SHA256:    hex.EncodeToString(hasher.Sum(nil)),
	}, nil
}

func (c *Client) attachWorkbenchMetadata(detail *OrderDetail, fallbackOrderID string) {
	if detail == nil {
		return
	}
	oid := strings.TrimSpace(detail.Order.ID)
	if oid == "" {
		oid = strings.TrimSpace(fallbackOrderID)
	}
	if detail.Order.Status == OrderStatusPreviewReady && oid != "" {
		detail.WorkbenchApproveURL = c.publicWebURL + "/orders/" + url.PathEscape(oid)
		detail.HumanApprovalNotice = fmt.Sprintf(
			"Preview is ready. Paid spend confirmation is strictly restricted to the browser workbench (never via MCP). Ask the human user to open %s and click Approve Spend.",
			detail.WorkbenchApproveURL,
		)
	}
}

func (c *Client) uploadPresignedPost(ctx context.Context, post PresignedPost, filename string, fileReader io.Reader, fileSize int64) error {
	parsedURL, err := url.Parse(strings.TrimSpace(post.URL))
	if err != nil || (parsedURL.Scheme != "http" && parsedURL.Scheme != "https") {
		return fmt.Errorf("invalid upload_post URL %q", post.URL)
	}

	// Build exact multipart preamble and epilogue so we can stream directly from disk
	// with a known Content-Length (required by S3/MinIO/R2 content-length-range policies).
	var preamble bytes.Buffer
	mw := multipart.NewWriter(&preamble)

	// S3/MinIO POST policies require all policy form_fields BEFORE the "file" part.
	keys := make([]string, 0, len(post.FormFields))
	for k := range post.FormFields {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if err := mw.WriteField(k, post.FormFields[k]); err != nil {
			return fmt.Errorf("write multipart field %q: %w", k, err)
		}
	}
	if _, err := mw.CreateFormFile("file", filename); err != nil {
		return fmt.Errorf("create multipart file header: %w", err)
	}

	contentType := mw.FormDataContentType()
	epilogue := []byte("\r\n--" + mw.Boundary() + "--\r\n")
	totalLen := int64(preamble.Len()) + fileSize + int64(len(epilogue))

	body := io.MultiReader(
		bytes.NewReader(preamble.Bytes()),
		io.LimitReader(fileReader, fileSize),
		bytes.NewReader(epilogue),
	)

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, post.URL, body)
	if err != nil {
		return fmt.Errorf("build multipart upload request: %w", err)
	}
	req.Header.Set("Content-Type", contentType)
	req.ContentLength = totalLen

	// Do NOT send Studio Hub Bearer token to presigned object storage URL.
	resp, err := c.transferClient.Do(req)
	if err != nil {
		return fmt.Errorf("upload via presigned POST: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("presigned upload failed with HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(snippet)))
	}
	return nil
}

func (c *Client) doJSON(ctx context.Context, method, path string, reqBody any, dst any) error {
	var bodyReader io.Reader
	if reqBody != nil {
		raw, err := json.Marshal(reqBody)
		if err != nil {
			return fmt.Errorf("marshal request body: %w", err)
		}
		bodyReader = bytes.NewReader(raw)
	}

	req, err := http.NewRequestWithContext(ctx, method, c.apiURL+path, bodyReader)
	if err != nil {
		return fmt.Errorf("create request %s %s: %w", method, path, err)
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Accept", "application/json")
	if reqBody != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := c.apiClient.Do(req)
	if err != nil {
		return fmt.Errorf("request %s %s: %w", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()

	rawResp, err := io.ReadAll(io.LimitReader(resp.Body, maxAPIResponseBytes))
	if err != nil {
		return fmt.Errorf("read response %s %s: %w", method, path, err)
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		apiErr := &APIError{
			StatusCode: resp.StatusCode,
			RawBody:    string(rawResp),
		}
		_ = json.Unmarshal(rawResp, apiErr)
		return apiErr
	}

	if dst != nil && len(bytes.TrimSpace(rawResp)) > 0 {
		if err := json.Unmarshal(rawResp, dst); err != nil {
			return fmt.Errorf("decode response %s %s: %w", method, path, err)
		}
	}
	return nil
}

func sanitizeFilenameToken(s string) string {
	var b strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
		}
	}
	if b.Len() == 0 {
		return "order"
	}
	return b.String()
}
