package billing

import (
	"time"

	"github.com/google/uuid"
)

const (
	EntryTypeTopUp   = "TOPUP"
	EntryTypeRedeem  = "REDEEM"
	EntryTypeReserve = "RESERVE"
	EntryTypeSettle  = "SETTLE"
	EntryTypeRefund  = "REFUND"

	ReservationStatusActive   = "ACTIVE"
	ReservationStatusSettled  = "SETTLED"
	ReservationStatusRefunded = "REFUNDED"
)

type Wallet struct {
	WorkspaceID      uuid.UUID `gorm:"type:uuid;primaryKey" json:"workspace_id"`
	AvailableCredits int64     `gorm:"not null" json:"available_credits"`
	FrozenCredits    int64     `gorm:"not null" json:"frozen_credits"`
	UpdatedAt        time.Time `json:"updated_at"`
}

type CreditReservation struct {
	ID                     uuid.UUID  `gorm:"type:uuid;primaryKey" json:"id"`
	WorkspaceID            uuid.UUID  `gorm:"type:uuid;not null" json:"workspace_id"`
	OrderID                uuid.UUID  `gorm:"type:uuid;not null" json:"order_id"`
	RevisionID             uuid.UUID  `gorm:"type:uuid;not null" json:"revision_id"`
	ReservedCredits        int64      `gorm:"not null" json:"reserved_credits"`
	SettledCredits         int64      `gorm:"not null" json:"settled_credits"`
	Status                 string     `gorm:"not null" json:"status"`
	ReserveIdempotencyKey  string     `gorm:"uniqueIndex;not null" json:"reserve_idempotency_key"`
	FinalizeIdempotencyKey *string    `gorm:"uniqueIndex" json:"finalize_idempotency_key,omitempty"`
	CreatedAt              time.Time  `json:"created_at"`
	FinalizedAt            *time.Time `json:"finalized_at,omitempty"`
}

type LedgerEntry struct {
	ID                    uuid.UUID  `gorm:"type:uuid;primaryKey" json:"id"`
	WorkspaceID           uuid.UUID  `gorm:"type:uuid;not null" json:"workspace_id"`
	OrderID               *uuid.UUID `gorm:"type:uuid" json:"order_id,omitempty"`
	RevisionID            *uuid.UUID `gorm:"type:uuid" json:"revision_id,omitempty"`
	ReservationID         *uuid.UUID `gorm:"type:uuid" json:"reservation_id,omitempty"`
	EntryType             string     `gorm:"not null" json:"entry_type"`
	CreditsDelta          int64      `gorm:"not null" json:"credits_delta"`
	FrozenDelta           int64      `gorm:"not null" json:"frozen_delta"`
	AvailableAfter        int64      `gorm:"not null" json:"available_after"`
	FrozenAfter           int64      `gorm:"not null" json:"frozen_after"`
	ProviderCostUSDMicros int64      `gorm:"column:provider_cost_usd_micros;not null" json:"provider_cost_usd_micros"`
	IdempotencyKey        string     `gorm:"uniqueIndex;not null" json:"idempotency_key"`
	Note                  string     `gorm:"not null" json:"note"`
	CreatedAt             time.Time  `json:"created_at"`
}

type RedeemCode struct {
	Code      string     `gorm:"primaryKey" json:"code"`
	Credits   int64      `gorm:"not null" json:"credits"`
	MaxUses   int        `gorm:"not null" json:"max_uses"`
	UsedCount int        `gorm:"not null" json:"used_count"`
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
	CreatedAt time.Time  `json:"created_at"`
}

type RedeemCodeClaim struct {
	Code        string    `gorm:"primaryKey" json:"code"`
	WorkspaceID uuid.UUID `gorm:"type:uuid;primaryKey" json:"workspace_id"`
	ClaimedAt   time.Time `json:"claimed_at"`
}
