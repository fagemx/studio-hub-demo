package engine

import (
	"encoding/json"
	"time"

	"github.com/google/uuid"
)

const (
	OrderStatusDraft          = "DRAFT"
	OrderStatusPreviewQueued  = "PREVIEW_QUEUED"
	OrderStatusPreviewReady   = "PREVIEW_READY"
	OrderStatusPaidQueued     = "PAID_QUEUED"
	OrderStatusRendering      = "RENDERING"
	OrderStatusCompleted      = "COMPLETED"
	OrderStatusFailedRefunded = "FAILED_REFUNDED"

	RevisionKindInitial = "INITIAL"
	RevisionKindEdit    = "EDIT"
	RevisionKindReshoot = "RESHOOT"

	JobStatusQueued    = "QUEUED"
	JobStatusRunning   = "RUNNING"
	JobStatusSucceeded = "SUCCEEDED"
	JobStatusFailed    = "FAILED"
)

type Order struct {
	ID                uuid.UUID  `gorm:"type:uuid;primaryKey" json:"id"`
	WorkspaceID       uuid.UUID  `gorm:"type:uuid;not null" json:"workspace_id"`
	CreatedByUserID   uuid.UUID  `gorm:"type:uuid;not null" json:"created_by_user_id"`
	LineSlug          string     `gorm:"not null" json:"line_slug"`
	TemplateID        *uuid.UUID `gorm:"type:uuid" json:"template_id,omitempty"`
	Title             string     `gorm:"not null" json:"title"`
	Aspect            string     `gorm:"not null" json:"aspect"`
	CurrentRevisionID *uuid.UUID `gorm:"type:uuid" json:"current_revision_id,omitempty"`
	Status            string     `gorm:"not null" json:"status"`
	LastError         string     `gorm:"not null" json:"last_error"`
	CreatedAt         time.Time  `json:"created_at"`
	UpdatedAt         time.Time  `json:"updated_at"`
}

type OrderRevision struct {
	ID                 uuid.UUID       `gorm:"type:uuid;primaryKey" json:"id"`
	OrderID            uuid.UUID       `gorm:"type:uuid;not null" json:"order_id"`
	WorkspaceID        uuid.UUID       `gorm:"type:uuid;not null" json:"workspace_id"`
	RevNo              int             `gorm:"not null" json:"rev_no"`
	ParentRevisionID   *uuid.UUID      `gorm:"type:uuid" json:"parent_revision_id,omitempty"`
	Kind               string          `gorm:"not null" json:"kind"`
	InputsJSON         json.RawMessage `gorm:"column:inputs_json;type:jsonb;not null" json:"inputs"`
	PricingVersion     int             `gorm:"not null" json:"pricing_version"`
	QuoteCredits       int64           `gorm:"not null" json:"quote_credits"`
	QuoteHash          string          `gorm:"not null" json:"quote_hash"`
	QuoteExpiresAt     *time.Time      `json:"quote_expires_at,omitempty"`
	ReservationID      *uuid.UUID      `gorm:"type:uuid" json:"reservation_id,omitempty"`
	PreviewStorageKey  string          `gorm:"not null" json:"preview_storage_key"`
	OutputStorageKey   string          `gorm:"not null" json:"output_storage_key"`
	ManifestStorageKey string          `gorm:"not null" json:"manifest_storage_key"`
	QCReportJSON       json.RawMessage `gorm:"column:qc_report_json;type:jsonb;not null" json:"qc_report"`
	CreatedAt          time.Time       `json:"created_at"`
}

type JobStep struct {
	ID                  uuid.UUID       `gorm:"type:uuid;primaryKey" json:"id"`
	OrderID             uuid.UUID       `gorm:"type:uuid;not null" json:"order_id"`
	RevisionID          uuid.UUID       `gorm:"type:uuid;not null" json:"revision_id"`
	WorkspaceID         uuid.UUID       `gorm:"type:uuid;not null" json:"workspace_id"`
	StepKey             string          `gorm:"not null" json:"step_key"`
	Mode                string          `gorm:"not null" json:"mode"`
	WorkerType          string          `gorm:"not null" json:"worker_type"`
	Priority            int             `gorm:"not null" json:"priority"`
	NoSpend             bool            `gorm:"not null" json:"no_spend"`
	Status              string          `gorm:"not null" json:"status"`
	LeasedBy            string          `gorm:"not null" json:"leased_by"`
	LeaseToken          string          `gorm:"not null" json:"-"`
	ExpectedMediaKey    string          `gorm:"not null" json:"-"`
	ExpectedManifestKey string          `gorm:"not null" json:"-"`
	LeaseExpiresAt      *time.Time      `json:"lease_expires_at,omitempty"`
	AvailableAt         time.Time       `gorm:"not null" json:"available_at"`
	ProgressPct         int             `gorm:"not null" json:"progress_pct"`
	ProgressMessage     string          `gorm:"not null" json:"progress_message"`
	Attempts            int             `gorm:"not null" json:"attempts"`
	MaxAttempts         int             `gorm:"not null" json:"max_attempts"`
	PayloadJSON         json.RawMessage `gorm:"column:payload_json;type:jsonb;not null" json:"payload"`
	ResultJSON          json.RawMessage `gorm:"column:result_json;type:jsonb;not null" json:"result"`
	LastError           string          `gorm:"not null" json:"last_error"`
	CreatedAt           time.Time       `json:"created_at"`
	UpdatedAt           time.Time       `json:"updated_at"`
	CompletedAt         *time.Time      `json:"completed_at,omitempty"`
}

type OrderDetail struct {
	Order           Order           `json:"order"`
	CurrentRevision OrderRevision   `json:"current_revision"`
	Revisions       []OrderRevision `json:"revisions,omitempty"`
	Jobs            []JobStep       `json:"jobs,omitempty"`
	PreviewURL      string          `json:"preview_url,omitempty"`
	OutputURL       string          `json:"output_url,omitempty"`
}
