package project

import (
	"encoding/json"
	"time"

	"github.com/google/uuid"

	"github.com/studio-hub/studio-hub/internal/pack"
)

const (
	LibraryKindCharacter = "character"
	LibraryKindVoice     = "voice"
	LibraryKindHookCard  = "hook_card"
	LibraryKindStyleCard = "style_card"
	LibraryKindBrandKit  = "brand_kit"

	ProjectStatusActive   = "ACTIVE"
	ProjectStatusArchived = "ARCHIVED"

	ComposeStatusIdle      = "IDLE"
	ComposeStatusQueued    = "QUEUED"
	ComposeStatusComposing = "COMPOSING"
	ComposeStatusReady     = "READY"
	ComposeStatusFailed    = "FAILED"

	DocKindResearch   = "research"
	DocKindBrief      = "brief"
	DocKindOutline    = "outline"
	DocKindScript     = "script"
	DocKindStoryboard = "storyboard"
	DocKindTimeline   = "timeline"
	DocKindNotes      = "notes"

	TrackVideo   = "video"
	TrackVoice   = "voice"
	TrackOverlay = "overlay"
	TrackSFX     = "sfx"

	IntakeModeWorker      = "worker"
	IntakeModePackImport  = "pack_import"
	IntakeModeLocalUpload = "local_upload"

	TakeStatusQueued    = "QUEUED"
	TakeStatusRendering = "RENDERING"
	TakeStatusReady     = "READY"
	TakeStatusFailed    = "FAILED"

	JobStatusQueued    = "QUEUED"
	JobStatusRunning   = "RUNNING"
	JobStatusSucceeded = "SUCCEEDED"
	JobStatusFailed    = "FAILED"
)

type LibraryItem struct {
	ID             uuid.UUID       `gorm:"type:uuid;primaryKey" json:"id"`
	WorkspaceID    uuid.UUID       `gorm:"type:uuid;not null" json:"workspace_id"`
	Kind           string          `gorm:"not null" json:"kind"`
	Name           string          `gorm:"not null" json:"name"`
	Summary        string          `gorm:"not null" json:"summary"`
	TagsJSON       json.RawMessage `gorm:"column:tags_json;type:jsonb;not null" json:"tags"`
	SpecJSON       json.RawMessage `gorm:"column:spec_json;type:jsonb;not null" json:"spec"`
	PrimaryAssetID *uuid.UUID      `gorm:"type:uuid" json:"primary_asset_id,omitempty"`
	AssetIDsJSON   json.RawMessage `gorm:"column:asset_ids_json;type:jsonb;not null" json:"asset_ids"`
	CreatedAt      time.Time       `json:"created_at"`
	UpdatedAt      time.Time       `json:"updated_at"`
}

func (LibraryItem) TableName() string { return "library_items" }

type LibraryItemView struct {
	LibraryItem
	PrimaryAssetURL string `json:"primary_asset_url,omitempty"`
}

type Project struct {
	ID                      uuid.UUID       `gorm:"type:uuid;primaryKey" json:"id"`
	WorkspaceID             uuid.UUID       `gorm:"type:uuid;not null" json:"workspace_id"`
	CreatedByUserID         uuid.UUID       `gorm:"type:uuid;not null" json:"created_by_user_id"`
	PackSlug                string          `gorm:"not null" json:"pack_slug"`
	Title                   string          `gorm:"not null" json:"title"`
	Aspect                  string          `gorm:"not null" json:"aspect"`
	Status                  string          `gorm:"not null" json:"status"`
	SettingsJSON            json.RawMessage `gorm:"column:settings_json;type:jsonb;not null" json:"settings"`
	ActiveMasterStorageKey  string          `gorm:"not null" json:"active_master_storage_key"`
	ActiveMasterManifestKey string          `gorm:"not null" json:"active_master_manifest_key"`
	ActiveMasterRev         int             `gorm:"not null" json:"active_master_rev"`
	LastComposeStatus       string          `gorm:"not null" json:"last_compose_status"`
	LastComposeError        string          `gorm:"not null" json:"last_compose_error"`
	CreatedAt               time.Time       `json:"created_at"`
	UpdatedAt               time.Time       `json:"updated_at"`
}

func (Project) TableName() string { return "projects" }

type ProjectDoc struct {
	ID              uuid.UUID       `gorm:"type:uuid;primaryKey" json:"id"`
	ProjectID       uuid.UUID       `gorm:"type:uuid;not null" json:"project_id"`
	WorkspaceID     uuid.UUID       `gorm:"type:uuid;not null" json:"workspace_id"`
	DocKind         string          `gorm:"not null" json:"doc_kind"`
	RevNo           int             `gorm:"not null" json:"rev_no"`
	Title           string          `gorm:"not null" json:"title"`
	ContentMD       string          `gorm:"column:content_md;not null" json:"content_md"`
	StructuredJSON  json.RawMessage `gorm:"column:structured_json;type:jsonb;not null" json:"structured"`
	UpdatedBySource string          `gorm:"not null" json:"updated_by_source"`
	CreatedAt       time.Time       `json:"created_at"`
}

func (ProjectDoc) TableName() string { return "project_docs" }

type ProjectShot struct {
	ID              uuid.UUID       `gorm:"type:uuid;primaryKey" json:"id"`
	ProjectID       uuid.UUID       `gorm:"type:uuid;not null" json:"project_id"`
	WorkspaceID     uuid.UUID       `gorm:"type:uuid;not null" json:"workspace_id"`
	ShotKey         string          `gorm:"not null" json:"shot_key"`
	SortOrder       int             `gorm:"not null" json:"sort_order"`
	Title           string          `gorm:"not null" json:"title"`
	Track           string          `gorm:"not null" json:"track"`
	DurationMs      int             `gorm:"not null" json:"duration_ms"`
	Capability      string          `gorm:"not null" json:"capability"`
	Provider        string          `gorm:"not null" json:"provider"`
	Prompt          string          `gorm:"not null" json:"prompt"`
	Narration       string          `gorm:"not null" json:"narration"`
	CharacterItemID *uuid.UUID      `gorm:"type:uuid" json:"character_item_id,omitempty"`
	VoiceItemID     *uuid.UUID      `gorm:"type:uuid" json:"voice_item_id,omitempty"`
	ParamsJSON      json.RawMessage `gorm:"column:params_json;type:jsonb;not null" json:"params"`
	ActiveTakeID    *uuid.UUID      `gorm:"type:uuid" json:"active_take_id,omitempty"`
	SourceDocRev    int             `gorm:"not null" json:"source_doc_rev"`
	Stale           bool            `gorm:"not null" json:"stale"`
	CreatedAt       time.Time       `json:"created_at"`
	UpdatedAt       time.Time       `json:"updated_at"`
}

func (ProjectShot) TableName() string { return "project_shots" }

type ShotTake struct {
	ID                 uuid.UUID       `gorm:"type:uuid;primaryKey" json:"id"`
	ProjectID          uuid.UUID       `gorm:"type:uuid;not null" json:"project_id"`
	ShotID             uuid.UUID       `gorm:"type:uuid;not null" json:"shot_id"`
	WorkspaceID        uuid.UUID       `gorm:"type:uuid;not null" json:"workspace_id"`
	TakeNo             int             `gorm:"not null" json:"take_no"`
	IntakeMode         string          `gorm:"not null" json:"intake_mode"`
	Capability         string          `gorm:"not null" json:"capability"`
	Provider           string          `gorm:"not null" json:"provider"`
	Status             string          `gorm:"not null" json:"status"`
	AssetID            *uuid.UUID      `gorm:"type:uuid" json:"asset_id,omitempty"`
	StorageKey         string          `gorm:"not null" json:"storage_key"`
	ManifestStorageKey string          `gorm:"not null" json:"manifest_storage_key"`
	DurationMs         int             `gorm:"not null" json:"duration_ms"`
	CostCredits        int64           `gorm:"not null" json:"cost_credits"`
	SourceRecipeJSON   json.RawMessage `gorm:"column:source_recipe_json;type:jsonb;not null" json:"source_recipe"`
	JobID              *uuid.UUID      `gorm:"type:uuid" json:"job_id,omitempty"`
	ErrorMessage       string          `gorm:"not null" json:"error_message"`
	CreatedAt          time.Time       `json:"created_at"`
	UpdatedAt          time.Time       `json:"updated_at"`
}

func (ShotTake) TableName() string { return "shot_takes" }

type ProjectJob struct {
	ID                  uuid.UUID       `gorm:"type:uuid;primaryKey" json:"id"`
	WorkspaceID         uuid.UUID       `gorm:"type:uuid;not null" json:"workspace_id"`
	ProjectID           uuid.UUID       `gorm:"type:uuid;not null" json:"project_id"`
	ShotID              *uuid.UUID      `gorm:"type:uuid" json:"shot_id,omitempty"`
	TakeID              *uuid.UUID      `gorm:"type:uuid" json:"take_id,omitempty"`
	JobKind             string          `gorm:"not null" json:"job_kind"`
	Capability          string          `gorm:"not null" json:"capability"`
	Provider            string          `gorm:"not null" json:"provider"`
	Priority            int             `gorm:"not null" json:"priority"`
	NoSpend             bool            `gorm:"not null" json:"no_spend"`
	Status              string          `gorm:"not null" json:"status"`
	LeasedBy            string          `gorm:"not null" json:"leased_by"`
	LeaseToken          string          `gorm:"not null" json:"-"`
	ExpectedMediaKey    string          `gorm:"not null" json:"-"`
	ExpectedManifestKey string          `gorm:"not null" json:"-"`
	LeaseExpiresAt      *time.Time      `json:"lease_expires_at,omitempty"`
	AvailableAt         time.Time       `json:"available_at"`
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

func (ProjectJob) TableName() string { return "project_jobs" }

// View models returned by API

type ShotTakeView struct {
	ShotTake
	MediaURL string `json:"media_url,omitempty"`
}

type ProjectShotView struct {
	ProjectShot
	Takes      []ShotTakeView `json:"takes"`
	ActiveTake *ShotTakeView  `json:"active_take,omitempty"`
}

type ProjectSummary struct {
	Project
	PackName      string `json:"pack_name,omitempty"`
	ShotCount     int    `json:"shot_count"`
	ReadyShots    int    `json:"ready_shots"`
	StaleShots    int    `json:"stale_shots"`
	MasterURL     string `json:"master_url,omitempty"`
	TotalDuration int    `json:"total_duration_ms"`
}

type ProjectDetail struct {
	Project           Project           `json:"project"`
	Pack              *pack.PackSpec    `json:"pack,omitempty"`
	Docs              []ProjectDoc      `json:"docs"`
	DocRevisionCounts map[string]int    `json:"doc_revision_counts"`
	Shots             []ProjectShotView `json:"shots"`
	LibraryItems      []LibraryItemView `json:"library_items"`
	RecentJobs        []ProjectJob      `json:"recent_jobs"`
	MasterURL         string            `json:"master_url,omitempty"`
	ManifestURL       string            `json:"manifest_url,omitempty"`
}

// HandoffPack is exported for external platforms (e.g. Jimeng Web UI, ComfyUI, local voice apps)
// so creators can generate externally and re-attach results as a tracked ShotTake with full provenance.
type HandoffPack struct {
	Version        string            `json:"version"`
	ProjectID      uuid.UUID         `json:"project_id"`
	ProjectTitle   string            `json:"project_title"`
	PackSlug       string            `json:"pack_slug"`
	Aspect         string            `json:"aspect"`
	ShotID         uuid.UUID         `json:"shot_id"`
	ShotKey        string            `json:"shot_key"`
	ShotTitle      string            `json:"shot_title"`
	TargetProvider string            `json:"target_provider"`
	Capability     string            `json:"capability"`
	DurationMs     int               `json:"duration_ms"`
	CompiledPrompt string            `json:"compiled_prompt"`
	Narration      string            `json:"narration"`
	DocRevisions   map[string]int    `json:"doc_revisions"`
	Character      *LibraryItemView  `json:"character,omitempty"`
	Voice          *LibraryItemView  `json:"voice,omitempty"`
	ReferenceURLs  map[string]string `json:"reference_urls,omitempty"`
	Params         json.RawMessage   `json:"params"`
	ReturnHint     string            `json:"return_hint"`
	GeneratedAt    time.Time         `json:"generated_at"`
}
