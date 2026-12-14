package workercontract

import (
	"encoding/json"
	"time"

	"github.com/google/uuid"
)

const (
	ProjectJobKindShotRender     = "shot_render"
	ProjectJobKindProjectCompose = "project_compose"

	CapabilityStudioCard    = "studio.card"
	CapabilityStudioVoice   = "studio.voice"
	CapabilityStudioCompose = "studio.compose"
)

// ProjectClaimRequest leases one queued Project OS job matching any of the worker's capabilities.
type ProjectClaimRequest struct {
	WorkerID     string   `json:"worker_id"`
	Capabilities []string `json:"capabilities"`
	LeaseSeconds int      `json:"lease_seconds,omitempty"`
}

// ProjectOutputTargets provides presigned PUT URLs for a shot take or composed master video.
type ProjectOutputTargets struct {
	MediaStorageKey    string `json:"media_storage_key"`
	MediaPutURL        string `json:"media_put_url,omitempty"`
	ManifestStorageKey string `json:"manifest_storage_key"`
	ManifestPutURL     string `json:"manifest_put_url,omitempty"`
}

// ProjectJobEnvelope is the cross-language payload for rendering a single shot take or composing a project timeline.
type ProjectJobEnvelope struct {
	LeaseToken     string               `json:"lease_token"`
	JobID          uuid.UUID            `json:"job_id"`
	WorkspaceID    uuid.UUID            `json:"workspace_id"`
	ProjectID      uuid.UUID            `json:"project_id"`
	ShotID         *uuid.UUID           `json:"shot_id,omitempty"`
	TakeID         *uuid.UUID           `json:"take_id,omitempty"`
	JobKind        string               `json:"job_kind"`
	Capability     string               `json:"capability"`
	Provider       string               `json:"provider"`
	Aspect         string               `json:"aspect"`
	NoSpend        bool                 `json:"no_spend"`
	Attempt        int                  `json:"attempt"`
	MaxAttempts    int                  `json:"max_attempts"`
	LeaseExpiresAt time.Time            `json:"lease_expires_at"`
	Payload        json.RawMessage      `json:"payload"`
	AssetURLs      map[string]string    `json:"asset_urls,omitempty"`
	OutputTargets  ProjectOutputTargets `json:"output_targets"`
}

// ProjectCompleteRequest reports a completed shot take or composed master output.
type ProjectCompleteRequest struct {
	LeaseToken         string          `json:"lease_token"`
	WorkerID           string          `json:"worker_id"`
	MediaStorageKey    string          `json:"media_storage_key"`
	ManifestStorageKey string          `json:"manifest_storage_key,omitempty"`
	DurationMs         int             `json:"duration_ms,omitempty"`
	ProviderName       string          `json:"provider_name,omitempty"`
	Result             json.RawMessage `json:"result,omitempty"`
}
