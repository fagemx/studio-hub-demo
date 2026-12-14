package billing

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

var (
	ErrInvalidAmount               = errors.New("credits amount must be positive")
	ErrInvalidInput                = errors.New("invalid billing input")
	ErrWalletNotFound              = errors.New("wallet not found")
	ErrInsufficientCredits         = errors.New("insufficient available credits")
	ErrIdempotencyConflict         = errors.New("idempotency key reused with different parameters")
	ErrReservationNotFound         = errors.New("credit reservation not found")
	ErrOrderOrRevisionNotFound     = errors.New("order_or_revision_not_found")
	ErrReservationAlreadyFinalized = errors.New("credit reservation already finalized")
	ErrRedeemCodeNotFound          = errors.New("redeem code not found")
	ErrRedeemCodeExpired           = errors.New("redeem code expired")
	ErrRedeemCodeExhausted         = errors.New("redeem code usage limit reached")
	ErrRedeemCodeAlreadyClaimed    = errors.New("redeem code already claimed by this workspace")
)

type ConservationMetrics interface {
	SetBillingInvariantHealthy(healthy bool)
}

type Service struct {
	db      *gorm.DB
	metrics ConservationMetrics
}

func NewService(gdb *gorm.DB) *Service {
	return &Service{db: gdb}
}

// WithMetrics attaches an optional metrics sink updated by conservation checks.
func (s *Service) WithMetrics(m ConservationMetrics) *Service {
	s.metrics = m
	return s
}

// GetWallet returns the current available and frozen credits for a workspace.
func (s *Service) GetWallet(ctx context.Context, workspaceID uuid.UUID) (Wallet, error) {
	return GetWalletTx(s.db.WithContext(ctx), workspaceID)
}

// GetWalletTx reads a workspace wallet on an existing transaction without acquiring a second pool connection.
func GetWalletTx(tx *gorm.DB, workspaceID uuid.UUID) (Wallet, error) {
	var w Wallet
	err := tx.Where("workspace_id = ?", workspaceID).First(&w).Error
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return Wallet{}, ErrWalletNotFound
		}
		return Wallet{}, err
	}
	return w, nil
}

// ListLedger returns recent append-only ledger entries newest-first.
func (s *Service) ListLedger(ctx context.Context, workspaceID uuid.UUID, limit int) ([]LedgerEntry, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	var entries []LedgerEntry
	err := s.db.WithContext(ctx).
		Where("workspace_id = ?", workspaceID).
		Order("created_at DESC, id DESC").
		Limit(limit).
		Find(&entries).Error
	return entries, err
}

type TopUpInput struct {
	WorkspaceID    uuid.UUID
	Credits        int64
	IdempotencyKey string
	Note           string
}

type TopUpResult struct {
	Wallet   Wallet      `json:"wallet"`
	Entry    LedgerEntry `json:"entry"`
	Replayed bool        `json:"replayed"`
}

// TopUp atomically adds credits to a workspace wallet with strict idempotency.
func (s *Service) TopUp(ctx context.Context, in TopUpInput) (TopUpResult, error) {
	if in.Credits <= 0 {
		return TopUpResult{}, ErrInvalidAmount
	}
	key := strings.TrimSpace(in.IdempotencyKey)
	if key == "" {
		return TopUpResult{}, fmt.Errorf("%w: idempotency_key is required", ErrInvalidInput)
	}

	var out TopUpResult
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		w, err := lockWallet(tx, in.WorkspaceID)
		if err != nil {
			return err
		}

		var existing LedgerEntry
		err = tx.Where("idempotency_key = ?", key).First(&existing).Error
		if err == nil {
			if existing.WorkspaceID != in.WorkspaceID || existing.EntryType != EntryTypeTopUp || existing.CreditsDelta != in.Credits {
				return ErrIdempotencyConflict
			}
			out = TopUpResult{Wallet: w, Entry: existing, Replayed: true}
			return nil
		}
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}

		now := time.Now().UTC()
		w.AvailableCredits += in.Credits
		w.UpdatedAt = now
		if err := tx.Save(&w).Error; err != nil {
			return err
		}

		entry := LedgerEntry{
			ID:             uuid.New(),
			WorkspaceID:    in.WorkspaceID,
			EntryType:      EntryTypeTopUp,
			CreditsDelta:   in.Credits,
			FrozenDelta:    0,
			AvailableAfter: w.AvailableCredits,
			FrozenAfter:    w.FrozenCredits,
			IdempotencyKey: key,
			Note:           strings.TrimSpace(in.Note),
			CreatedAt:      now,
		}
		if err := tx.Create(&entry).Error; err != nil {
			return err
		}
		out = TopUpResult{Wallet: w, Entry: entry, Replayed: false}
		return nil
	})
	return out, idempotencyError(err)
}

func idempotencyError(err error) error {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" {
		return ErrIdempotencyConflict
	}
	return err
}

type CreateRedeemCodeInput struct {
	Code      string
	Credits   int64
	MaxUses   int
	ExpiresAt *time.Time
}

// CreateRedeemCode registers a top-up promo/prepaid code for beta monetization.
func (s *Service) CreateRedeemCode(ctx context.Context, in CreateRedeemCodeInput) (RedeemCode, error) {
	code := strings.ToUpper(strings.TrimSpace(in.Code))
	if code == "" {
		return RedeemCode{}, fmt.Errorf("%w: code is required", ErrInvalidInput)
	}
	if in.Credits <= 0 {
		return RedeemCode{}, ErrInvalidAmount
	}
	maxUses := in.MaxUses
	if maxUses <= 0 {
		maxUses = 1
	}

	rec := RedeemCode{
		Code:      code,
		Credits:   in.Credits,
		MaxUses:   maxUses,
		UsedCount: 0,
		ExpiresAt: in.ExpiresAt,
		CreatedAt: time.Now().UTC(),
	}
	if err := s.db.WithContext(ctx).Create(&rec).Error; err != nil {
		return RedeemCode{}, err
	}
	return rec, nil
}

// RedeemCode atomically claims a redeem code for a workspace (lock order: redeem_codes -> wallets).
func (s *Service) RedeemCode(ctx context.Context, workspaceID uuid.UUID, rawCode string) (TopUpResult, error) {
	code := strings.ToUpper(strings.TrimSpace(rawCode))
	if code == "" {
		return TopUpResult{}, fmt.Errorf("%w: code is required", ErrInvalidInput)
	}

	var out TopUpResult
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var rc RedeemCode
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("code = ?", code).First(&rc).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrRedeemCodeNotFound
			}
			return err
		}

		now := time.Now().UTC()
		if rc.ExpiresAt != nil && now.After(*rc.ExpiresAt) {
			return ErrRedeemCodeExpired
		}

		var claimCount int64
		if err := tx.Model(&RedeemCodeClaim{}).Where("code = ? AND workspace_id = ?", code, workspaceID).Count(&claimCount).Error; err != nil {
			return err
		}
		if claimCount > 0 {
			return ErrRedeemCodeAlreadyClaimed
		}
		if rc.UsedCount >= rc.MaxUses {
			return ErrRedeemCodeExhausted
		}

		w, err := lockWallet(tx, workspaceID)
		if err != nil {
			return err
		}

		rc.UsedCount++
		if err := tx.Save(&rc).Error; err != nil {
			return err
		}
		claim := RedeemCodeClaim{
			Code:        code,
			WorkspaceID: workspaceID,
			ClaimedAt:   now,
		}
		if err := tx.Create(&claim).Error; err != nil {
			return err
		}

		w.AvailableCredits += rc.Credits
		w.UpdatedAt = now
		if err := tx.Save(&w).Error; err != nil {
			return err
		}

		entry := LedgerEntry{
			ID:             uuid.New(),
			WorkspaceID:    workspaceID,
			EntryType:      EntryTypeRedeem,
			CreditsDelta:   rc.Credits,
			FrozenDelta:    0,
			AvailableAfter: w.AvailableCredits,
			FrozenAfter:    w.FrozenCredits,
			IdempotencyKey: fmt.Sprintf("redeem:%s:%s", code, workspaceID.String()),
			Note:           "redeem code " + code,
			CreatedAt:      now,
		}
		if err := tx.Create(&entry).Error; err != nil {
			return err
		}

		out = TopUpResult{Wallet: w, Entry: entry, Replayed: false}
		return nil
	})
	return out, err
}

type ReserveInput struct {
	WorkspaceID    uuid.UUID
	OrderID        uuid.UUID
	RevisionID     uuid.UUID
	Credits        int64
	IdempotencyKey string
	Note           string
}

type ReserveResult struct {
	Wallet      Wallet            `json:"wallet"`
	Reservation CreditReservation `json:"reservation"`
	Entry       LedgerEntry       `json:"entry"`
	Replayed    bool              `json:"replayed"`
}

// ReserveCredits executes Phase 1 (available -> frozen) inside its own DB transaction.
func (s *Service) ReserveCredits(ctx context.Context, in ReserveInput) (ReserveResult, error) {
	var out ReserveResult
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var err error
		out, err = s.ReserveCreditsTx(tx, in)
		return err
	})
	return out, err
}

// ReserveCreditsTx executes Phase 1 inside a caller-managed DB transaction so order state
// and job_steps can be written atomically with zero dual-write risk.
func (s *Service) ReserveCreditsTx(tx *gorm.DB, in ReserveInput) (ReserveResult, error) {
	if in.Credits <= 0 {
		return ReserveResult{}, ErrInvalidAmount
	}
	if in.OrderID == uuid.Nil || in.RevisionID == uuid.Nil {
		return ReserveResult{}, fmt.Errorf("%w: order_id and revision_id are required", ErrInvalidInput)
	}
	key := strings.TrimSpace(in.IdempotencyKey)
	if key == "" {
		return ReserveResult{}, fmt.Errorf("%w: idempotency_key is required", ErrInvalidInput)
	}

	// Validate tenant-owned references before taking the wallet lock. Keep this
	// package independent of engine (which depends on billing).
	var order struct{ ID uuid.UUID }
	if err := tx.Table("orders").Clauses(clause.Locking{Strength: "UPDATE"}).
		Select("id").Where("id = ? AND workspace_id = ?", in.OrderID, in.WorkspaceID).Take(&order).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return ReserveResult{}, ErrOrderOrRevisionNotFound
		}
		return ReserveResult{}, err
	}
	var revision struct{ ID uuid.UUID }
	if err := tx.Table("order_revisions").Select("id").
		Where("id = ? AND order_id = ? AND workspace_id = ?", in.RevisionID, in.OrderID, in.WorkspaceID).Take(&revision).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return ReserveResult{}, ErrOrderOrRevisionNotFound
		}
		return ReserveResult{}, err
	}
	// Lock order: orders -> wallets -> credit_reservations.
	w, err := lockWallet(tx, in.WorkspaceID)
	if err != nil {
		return ReserveResult{}, err
	}

	var existingRes CreditReservation
	err = tx.Where("reserve_idempotency_key = ?", key).First(&existingRes).Error
	if err == nil {
		if existingRes.WorkspaceID != in.WorkspaceID ||
			existingRes.OrderID != in.OrderID ||
			existingRes.RevisionID != in.RevisionID ||
			existingRes.ReservedCredits != in.Credits {
			return ReserveResult{}, ErrIdempotencyConflict
		}
		var existingEntry LedgerEntry
		if err := tx.Where("idempotency_key = ?", key).First(&existingEntry).Error; err != nil {
			return ReserveResult{}, err
		}
		return ReserveResult{
			Wallet:      w,
			Reservation: existingRes,
			Entry:       existingEntry,
			Replayed:    true,
		}, nil
	}
	if !errors.Is(err, gorm.ErrRecordNotFound) {
		return ReserveResult{}, err
	}

	if w.AvailableCredits < in.Credits {
		return ReserveResult{}, ErrInsufficientCredits
	}

	now := time.Now().UTC()
	w.AvailableCredits -= in.Credits
	w.FrozenCredits += in.Credits
	w.UpdatedAt = now
	if err := tx.Save(&w).Error; err != nil {
		return ReserveResult{}, err
	}

	res := CreditReservation{
		ID:                    uuid.New(),
		WorkspaceID:           in.WorkspaceID,
		OrderID:               in.OrderID,
		RevisionID:            in.RevisionID,
		ReservedCredits:       in.Credits,
		SettledCredits:        0,
		Status:                ReservationStatusActive,
		ReserveIdempotencyKey: key,
		CreatedAt:             now,
	}
	if err := tx.Create(&res).Error; err != nil {
		return ReserveResult{}, idempotencyError(err)
	}

	orderID := in.OrderID
	revID := in.RevisionID
	resID := res.ID
	entry := LedgerEntry{
		ID:             uuid.New(),
		WorkspaceID:    in.WorkspaceID,
		OrderID:        &orderID,
		RevisionID:     &revID,
		ReservationID:  &resID,
		EntryType:      EntryTypeReserve,
		CreditsDelta:   -in.Credits,
		FrozenDelta:    in.Credits,
		AvailableAfter: w.AvailableCredits,
		FrozenAfter:    w.FrozenCredits,
		IdempotencyKey: key,
		Note:           strings.TrimSpace(in.Note),
		CreatedAt:      now,
	}
	if err := tx.Create(&entry).Error; err != nil {
		return ReserveResult{}, idempotencyError(err)
	}

	return ReserveResult{
		Wallet:      w,
		Reservation: res,
		Entry:       entry,
		Replayed:    false,
	}, nil
}

type SettleInput struct {
	WorkspaceID           uuid.UUID
	ReservationID         uuid.UUID
	ActualCredits         int64
	ProviderCostUSDMicros int64
	IdempotencyKey        string
	Note                  string
}

type FinalizeResult struct {
	Wallet          Wallet            `json:"wallet"`
	Reservation     CreditReservation `json:"reservation"`
	Entry           LedgerEntry       `json:"entry"`
	ChargedCredits  int64             `json:"charged_credits"`
	ReleasedCredits int64             `json:"released_credits"`
	Replayed        bool              `json:"replayed"`
}

// SettleCredits finalizes an ACTIVE reservation (cap at reserved amount; refund any surplus).
func (s *Service) SettleCredits(ctx context.Context, in SettleInput) (FinalizeResult, error) {
	var out FinalizeResult
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var err error
		out, err = s.SettleCreditsTx(tx, in)
		return err
	})
	return out, err
}

// SettleCreditsTx runs Phase 2 settlement inside a caller-managed transaction.
// Lock order strictly follows wallets -> credit_reservations.
func (s *Service) SettleCreditsTx(tx *gorm.DB, in SettleInput) (FinalizeResult, error) {
	if in.ActualCredits < 0 || in.ProviderCostUSDMicros < 0 {
		return FinalizeResult{}, fmt.Errorf("%w: actual credits and provider cost cannot be negative", ErrInvalidInput)
	}
	key := strings.TrimSpace(in.IdempotencyKey)
	if key == "" {
		return FinalizeResult{}, fmt.Errorf("%w: idempotency_key is required", ErrInvalidInput)
	}

	w, err := lockWallet(tx, in.WorkspaceID)
	if err != nil {
		return FinalizeResult{}, err
	}

	var res CreditReservation
	err = tx.Clauses(clause.Locking{Strength: "UPDATE"}).
		Where("id = ? AND workspace_id = ?", in.ReservationID, in.WorkspaceID).
		First(&res).Error
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return FinalizeResult{}, ErrReservationNotFound
		}
		return FinalizeResult{}, err
	}

	if res.Status != ReservationStatusActive {
		if res.Status == ReservationStatusSettled && res.FinalizeIdempotencyKey != nil && *res.FinalizeIdempotencyKey == key {
			var existing LedgerEntry
			if err := tx.Where("idempotency_key = ?", key).First(&existing).Error; err != nil {
				return FinalizeResult{}, err
			}
			return FinalizeResult{
				Wallet:          w,
				Reservation:     res,
				Entry:           existing,
				ChargedCredits:  res.SettledCredits,
				ReleasedCredits: res.ReservedCredits - res.SettledCredits,
				Replayed:        true,
			}, nil
		}
		return FinalizeResult{}, ErrReservationAlreadyFinalized
	}

	// Quote-lock guarantee ("多退少不補"): never charge more than the locked reserved amount.
	charged := in.ActualCredits
	if charged > res.ReservedCredits {
		charged = res.ReservedCredits
	}
	released := res.ReservedCredits - charged

	now := time.Now().UTC()
	w.FrozenCredits -= res.ReservedCredits
	w.AvailableCredits += released
	w.UpdatedAt = now
	if err := tx.Save(&w).Error; err != nil {
		return FinalizeResult{}, err
	}

	res.Status = ReservationStatusSettled
	res.SettledCredits = charged
	res.FinalizeIdempotencyKey = &key
	res.FinalizedAt = &now
	if err := tx.Save(&res).Error; err != nil {
		return FinalizeResult{}, err
	}

	orderID := res.OrderID
	revID := res.RevisionID
	resID := res.ID
	entry := LedgerEntry{
		ID:                    uuid.New(),
		WorkspaceID:           in.WorkspaceID,
		OrderID:               &orderID,
		RevisionID:            &revID,
		ReservationID:         &resID,
		EntryType:             EntryTypeSettle,
		CreditsDelta:          released,
		FrozenDelta:           -res.ReservedCredits,
		AvailableAfter:        w.AvailableCredits,
		FrozenAfter:           w.FrozenCredits,
		ProviderCostUSDMicros: in.ProviderCostUSDMicros,
		IdempotencyKey:        key,
		Note:                  strings.TrimSpace(in.Note),
		CreatedAt:             now,
	}
	if err := tx.Create(&entry).Error; err != nil {
		return FinalizeResult{}, err
	}

	return FinalizeResult{
		Wallet:          w,
		Reservation:     res,
		Entry:           entry,
		ChargedCredits:  charged,
		ReleasedCredits: released,
		Replayed:        false,
	}, nil
}

type RefundInput struct {
	WorkspaceID    uuid.UUID
	ReservationID  uuid.UUID
	IdempotencyKey string
	Note           string
}

// RefundCredits releases an entire ACTIVE reservation back to available credits.
func (s *Service) RefundCredits(ctx context.Context, in RefundInput) (FinalizeResult, error) {
	var out FinalizeResult
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var err error
		out, err = s.RefundCreditsTx(tx, in)
		return err
	})
	return out, err
}

// RefundCreditsTx runs Phase 2 full refund inside a caller-managed transaction.
func (s *Service) RefundCreditsTx(tx *gorm.DB, in RefundInput) (FinalizeResult, error) {
	key := strings.TrimSpace(in.IdempotencyKey)
	if key == "" {
		return FinalizeResult{}, fmt.Errorf("%w: idempotency_key is required", ErrInvalidInput)
	}

	w, err := lockWallet(tx, in.WorkspaceID)
	if err != nil {
		return FinalizeResult{}, err
	}

	var res CreditReservation
	err = tx.Clauses(clause.Locking{Strength: "UPDATE"}).
		Where("id = ? AND workspace_id = ?", in.ReservationID, in.WorkspaceID).
		First(&res).Error
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return FinalizeResult{}, ErrReservationNotFound
		}
		return FinalizeResult{}, err
	}

	if res.Status != ReservationStatusActive {
		if res.Status == ReservationStatusRefunded && res.FinalizeIdempotencyKey != nil && *res.FinalizeIdempotencyKey == key {
			var existing LedgerEntry
			if err := tx.Where("idempotency_key = ?", key).First(&existing).Error; err != nil {
				return FinalizeResult{}, err
			}
			return FinalizeResult{
				Wallet:          w,
				Reservation:     res,
				Entry:           existing,
				ChargedCredits:  0,
				ReleasedCredits: res.ReservedCredits,
				Replayed:        true,
			}, nil
		}
		return FinalizeResult{}, ErrReservationAlreadyFinalized
	}

	now := time.Now().UTC()
	w.FrozenCredits -= res.ReservedCredits
	w.AvailableCredits += res.ReservedCredits
	w.UpdatedAt = now
	if err := tx.Save(&w).Error; err != nil {
		return FinalizeResult{}, err
	}

	res.Status = ReservationStatusRefunded
	res.SettledCredits = 0
	res.FinalizeIdempotencyKey = &key
	res.FinalizedAt = &now
	if err := tx.Save(&res).Error; err != nil {
		return FinalizeResult{}, err
	}

	orderID := res.OrderID
	revID := res.RevisionID
	resID := res.ID
	entry := LedgerEntry{
		ID:             uuid.New(),
		WorkspaceID:    in.WorkspaceID,
		OrderID:        &orderID,
		RevisionID:     &revID,
		ReservationID:  &resID,
		EntryType:      EntryTypeRefund,
		CreditsDelta:   res.ReservedCredits,
		FrozenDelta:    -res.ReservedCredits,
		AvailableAfter: w.AvailableCredits,
		FrozenAfter:    w.FrozenCredits,
		IdempotencyKey: key,
		Note:           strings.TrimSpace(in.Note),
		CreatedAt:      now,
	}
	if err := tx.Create(&entry).Error; err != nil {
		return FinalizeResult{}, err
	}

	return FinalizeResult{
		Wallet:          w,
		Reservation:     res,
		Entry:           entry,
		ChargedCredits:  0,
		ReleasedCredits: res.ReservedCredits,
		Replayed:        false,
	}, nil
}

func lockWallet(tx *gorm.DB, workspaceID uuid.UUID) (Wallet, error) {
	var w Wallet
	err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
		Where("workspace_id = ?", workspaceID).
		First(&w).Error
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return Wallet{}, ErrWalletNotFound
		}
		return Wallet{}, err
	}
	return w, nil
}
