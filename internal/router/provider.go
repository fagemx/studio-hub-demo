package router

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/google/uuid"
)

const (
	InvocationStatusReserving = "RESERVING"
	InvocationStatusInFlight  = "IN_FLIGHT"
	InvocationStatusSucceeded = "SUCCEEDED"
	InvocationStatusFailed    = "FAILED"

	PollStatusPending   = "PENDING"
	PollStatusRunning   = "RUNNING"
	PollStatusSucceeded = "SUCCEEDED"
	PollStatusFailed    = "FAILED"
)

var (
	ErrNoHealthyProvider          = errors.New("all video providers failed or circuit-open")
	ErrPaidProviderBlockedNoSpend = errors.New("paid provider blocked while no_spend=true")
	ErrSubmissionUnknown          = errors.New("provider submission requires reconciliation")
	// ErrSubmissionRejected may only be returned when the provider guarantees that
	// no task was accepted. Transport errors and timeouts do not provide that guarantee.
	ErrSubmissionRejected = errors.New("provider rejected submission without accepting a task")
	ErrProviderTaskFailed = errors.New("provider task failed terminally")
)

type ProviderInvocation struct {
	ID             uuid.UUID       `gorm:"type:uuid;primaryKey" json:"id"`
	JobStepID      uuid.UUID       `gorm:"type:uuid;not null" json:"job_step_id"`
	WorkspaceID    uuid.UUID       `gorm:"type:uuid;not null" json:"workspace_id"`
	Provider       string          `gorm:"not null" json:"provider"`
	ExternalTaskID string          `gorm:"not null" json:"external_task_id"`
	Status         string          `gorm:"not null" json:"status"`
	CostUSDMicros  int64           `gorm:"column:cost_usd_micros;not null" json:"cost_usd_micros"`
	IdempotencyKey string          `gorm:"uniqueIndex;not null" json:"idempotency_key"`
	ClaimOwner        string          `gorm:"not null" json:"claim_owner"`
	ClaimExpiresAt    *time.Time      `json:"claim_expires_at,omitempty"`
	ReconcileAttempts int             `gorm:"not null;default:0" json:"reconcile_attempts"`
	NextReconcileAt   *time.Time      `json:"next_reconcile_at,omitempty"`
	ReconciledAt      *time.Time      `json:"reconciled_at,omitempty"`
	RequestJSON       json.RawMessage `gorm:"column:request_json;type:jsonb;not null" json:"request_json"`
	ResponseJSON      json.RawMessage `gorm:"column:response_json;type:jsonb;not null" json:"response_json"`
	LastError         string          `gorm:"not null" json:"last_error"`
	CreatedAt         time.Time       `json:"created_at"`
	UpdatedAt         time.Time       `json:"updated_at"`
}

type GenerateRequest struct {
	IdempotencyKey string          `json:"idempotency_key"`
	JobStepID      uuid.UUID       `json:"job_step_id"`
	WorkspaceID    uuid.UUID       `json:"workspace_id"`
	LineSlug       string          `json:"line_slug"`
	Mode           string          `json:"mode"`
	Aspect         string          `json:"aspect"`
	NoSpend        bool            `json:"no_spend"`
	Inputs         json.RawMessage `json:"inputs"`
}

type SubmitResponse struct {
	ExternalTaskID         string `json:"external_task_id"`
	EstimatedCostUSDMicros int64  `json:"estimated_cost_usd_micros"`
}

type PollResponse struct {
	Status        string `json:"status"`
	ProgressPct   int    `json:"progress_pct"`
	VideoBytes    []byte `json:"-"`
	ContentType   string `json:"content_type"`
	CostUSDMicros int64  `json:"cost_usd_micros"`
	ErrorMessage  string `json:"error_message,omitempty"`
}

type VideoProvider interface {
	Name() string
	IsPaid() bool
	Submit(ctx context.Context, req GenerateRequest) (SubmitResponse, error)
	Poll(ctx context.Context, externalTaskID string) (PollResponse, error)
}

type ReconcileOutcome string

const (
	// Upstream confirms the IdempotencyKey was accepted and returns its ExternalTaskID.
	ReconcileOutcomeFound ReconcileOutcome = "FOUND"
	// Upstream definitively confirms no task exists for IdempotencyKey (safe to fail invocation & fallback/refund).
	ReconcileOutcomeNotFound ReconcileOutcome = "NOT_FOUND"
	// Transport timeout / 5xx / provider lacks lookup API -> keep RESERVING, back off safely.
	ReconcileOutcomeUnknown ReconcileOutcome = "UNKNOWN"
)

type ReconcileReport struct {
	Outcome                ReconcileOutcome `json:"outcome"`
	ExternalTaskID         string           `json:"external_task_id,omitempty"`
	EstimatedCostUSDMicros int64            `json:"estimated_cost_usd_micros,omitempty"`
	Detail                 string           `json:"detail,omitempty"`
}

// ReconcilableProvider is an optional, backward-compatible extension of VideoProvider
// allowing the reconciler to resolve ambiguous RESERVING submissions safely.
type ReconcilableProvider interface {
	VideoProvider
	ReconcileByIdempotencyKey(ctx context.Context, idempotencyKey string) (ReconcileReport, error)
}
