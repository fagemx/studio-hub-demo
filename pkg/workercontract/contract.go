package workercontract

import (
	"encoding/json"
	"time"

	"github.com/google/uuid"
)

const (
	ModePreviewAnimatic = "preview_animatic"
	ModeRenderFinal     = "render_final"

	PriorityPaidCritical = 100
	PriorityPaidDefault  = 50
	PriorityFreePreview  = 10
)

// ClaimRequest is sent by any language worker (Go, Python, Node) to lease one job step.
type ClaimRequest struct {
	WorkerID       string   `json:"worker_id"`
	SupportedTypes []string `json:"supported_types"`
	LeaseSeconds   int      `json:"lease_seconds,omitempty"`
}

// OutputTargets holds presigned S3/R2 upload locations plus canonical storage keys.
type OutputTargets struct {
	VideoStorageKey    string `json:"video_storage_key"`
	VideoPutURL        string `json:"video_put_url,omitempty"`
	ManifestStorageKey string `json:"manifest_storage_key"`
	ManifestPutURL     string `json:"manifest_put_url,omitempty"`
	ReportStorageKey   string `json:"report_storage_key"`
	ReportPutURL       string `json:"report_put_url,omitempty"`
}

// JobEnvelope is the cross-language work order returned by Claim.
// It never carries host-local filesystem paths; all inputs/outputs use presigned object URLs.
type JobEnvelope struct {
	LeaseToken     string            `json:"lease_token"`
	JobID          uuid.UUID         `json:"job_id"`
	OrderID        uuid.UUID         `json:"order_id"`
	RevisionID     uuid.UUID         `json:"revision_id"`
	WorkspaceID    uuid.UUID         `json:"workspace_id"`
	StepKey        string            `json:"step_key"`
	LineSlug       string            `json:"line_slug"`
	WorkerType     string            `json:"worker_type"`
	Mode           string            `json:"mode"`
	Priority       int               `json:"priority"`
	NoSpend        bool              `json:"no_spend"`
	Aspect         string            `json:"aspect"`
	Attempt        int               `json:"attempt"`
	MaxAttempts    int               `json:"max_attempts"`
	LeaseExpiresAt time.Time         `json:"lease_expires_at"`
	Inputs         json.RawMessage   `json:"inputs"`
	AssetURLs      map[string]string `json:"asset_urls,omitempty"`
	OutputTargets  OutputTargets     `json:"output_targets"`
}

// HeartbeatRequest extends the active lease and streams progress updates to SSE subscribers.
type HeartbeatRequest struct {
	LeaseToken      string `json:"lease_token"`
	WorkerID        string `json:"worker_id"`
	ProgressPct     int    `json:"progress_pct"`
	ProgressMessage string `json:"progress_message"`
	ExtendSeconds   int    `json:"extend_seconds,omitempty"`
}

// CompleteRequest reports a finished job step along with actual cost and QC metadata.
type CompleteRequest struct {
	LeaseToken            string          `json:"lease_token"`
	WorkerID              string          `json:"worker_id"`
	VideoStorageKey       string          `json:"video_storage_key"`
	ManifestStorageKey    string          `json:"manifest_storage_key,omitempty"`
	ActualCredits         int64           `json:"actual_credits"`
	ProviderCostUSDMicros int64           `json:"provider_cost_usd_micros"`
	ProviderName          string          `json:"provider_name,omitempty"`
	QCReport              json.RawMessage `json:"qc_report,omitempty"`
}

// FailRequest reports a failed job step. Retryable failures are re-queued up to MaxAttempts.
type FailRequest struct {
	LeaseToken string `json:"lease_token"`
	WorkerID   string `json:"worker_id"`
	ErrorCode  string `json:"error_code"`
	Message    string `json:"message"`
	Retryable  bool   `json:"retryable"`
}
