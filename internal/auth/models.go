package auth

import (
	"time"

	"github.com/google/uuid"
)

const (
	TokenKindWebSession = "web_session"
	TokenKindBridgeMCP  = "bridge_mcp"
	TokenKindAPIKey     = "api_key"

	SessionCookieName = "studio_session"
	CSRFHeaderName    = "X-CSRF-Token"
)

type User struct {
	ID           uuid.UUID `gorm:"type:uuid;primaryKey" json:"id"`
	Email        string    `gorm:"uniqueIndex;not null" json:"email"`
	DisplayName  string    `gorm:"not null" json:"display_name"`
	PasswordHash string    `gorm:"not null" json:"-"`
	CreatedAt    time.Time `json:"created_at"`
	UpdatedAt    time.Time `json:"updated_at"`
}

type Workspace struct {
	ID             uuid.UUID `gorm:"type:uuid;primaryKey" json:"id"`
	OwnerUserID    uuid.UUID `gorm:"type:uuid;not null" json:"owner_user_id"`
	Name           string    `gorm:"not null" json:"name"`
	PlanTier       string    `gorm:"not null" json:"plan_tier"`
	DailyFreeQuota int       `gorm:"not null" json:"daily_free_quota"`
	CreatedAt      time.Time `json:"created_at"`
	UpdatedAt      time.Time `json:"updated_at"`
}

type WorkspaceMember struct {
	WorkspaceID uuid.UUID `gorm:"type:uuid;primaryKey"`
	UserID      uuid.UUID `gorm:"type:uuid;primaryKey"`
	Role        string    `gorm:"not null"`
	CreatedAt   time.Time
}

type AuthToken struct {
	ID            uuid.UUID  `gorm:"type:uuid;primaryKey" json:"id"`
	UserID        uuid.UUID  `gorm:"type:uuid;not null" json:"user_id"`
	WorkspaceID   uuid.UUID  `gorm:"type:uuid;not null" json:"workspace_id"`
	TokenHash     string     `gorm:"uniqueIndex;not null" json:"-"`
	TokenKind     string     `gorm:"not null" json:"token_kind"`
	Label         string     `gorm:"not null" json:"label"`
	CSRFToken     string     `gorm:"not null" json:"-"`
	SpendAllowed  bool       `gorm:"not null" json:"spend_allowed"`
	DailySpendCap int64      `gorm:"not null" json:"daily_spend_cap"`
	ExpiresAt     time.Time  `gorm:"not null" json:"expires_at"`
	RevokedAt     *time.Time `json:"revoked_at,omitempty"`
	LastUsedAt    *time.Time `json:"last_used_at,omitempty"`
	CreatedAt     time.Time  `json:"created_at"`
}

type AuditEvent struct {
	ID          uuid.UUID  `gorm:"type:uuid;primaryKey" json:"id"`
	WorkspaceID *uuid.UUID `gorm:"type:uuid" json:"workspace_id,omitempty"`
	UserID      *uuid.UUID `gorm:"type:uuid" json:"user_id,omitempty"`
	TokenID     *uuid.UUID `gorm:"type:uuid" json:"token_id,omitempty"`
	TokenKind   string     `gorm:"not null" json:"token_kind"`
	Action      string     `gorm:"not null" json:"action"`
	Outcome     string     `gorm:"not null" json:"outcome"`
	HTTPStatus  int        `gorm:"not null" json:"http_status"`
	RemoteIP    string     `gorm:"not null" json:"remote_ip"`
	DetailJSON  string     `gorm:"type:jsonb;not null" json:"detail_json"`
	CreatedAt   time.Time  `json:"created_at"`
}

// Principal represents the verified caller extracted from either a web_session
// cookie or a Bearer token (bridge_mcp / api_key).
type Principal struct {
	UserID        uuid.UUID `json:"user_id"`
	WorkspaceID   uuid.UUID `json:"workspace_id"`
	TokenID       uuid.UUID `json:"token_id"`
	TokenKind     string    `json:"token_kind"`
	CSRFToken     string    `json:"-"`
	SpendAllowed  bool      `json:"spend_allowed"`
	DailySpendCap int64     `json:"daily_spend_cap"`
	ExpiresAt     time.Time `json:"expires_at"`
}

func (p Principal) CanApproveWebSpend() bool {
	return p.TokenKind == TokenKindWebSession && p.SpendAllowed
}
