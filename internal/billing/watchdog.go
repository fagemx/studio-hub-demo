package billing

import (
	"context"
	"errors"
	"time"
)

const conservationQueryTimeout = 2 * time.Second

// ConservationReport summarizes read-only credit ledger invariant verification.
type ConservationReport struct {
	Healthy                  bool  `json:"healthy"`
	NegativeWallets          int64 `json:"negative_wallets"`
	FrozenMismatchWorkspaces int64 `json:"frozen_mismatch_workspaces"`
	OrphanActiveReservations int64 `json:"orphan_active_reservations"`
}

// VerifyConservation checks all three ledger conservation invariants in a single
// MVCC-consistent read-only SQL query bounded by a 2-second timeout (respecting any
// tighter deadline on ctx).
func (s *Service) VerifyConservation(ctx context.Context) (ConservationReport, error) {
	if s == nil || s.db == nil {
		return ConservationReport{}, errors.New("billing service database is not configured")
	}

	qCtx, cancel := context.WithTimeout(ctx, conservationQueryTimeout)
	defer cancel()

	var row struct {
		NegativeWallets          int64 `gorm:"column:negative_wallets"`
		FrozenMismatchWorkspaces int64 `gorm:"column:frozen_mismatch_workspaces"`
		OrphanActiveReservations int64 `gorm:"column:orphan_active_reservations"`
	}
	err := s.db.WithContext(qCtx).Raw(`
		SELECT
			(SELECT COUNT(*) FROM wallets WHERE available_credits < 0 OR frozen_credits < 0) AS negative_wallets,
			(SELECT COUNT(*) FROM (
				SELECT COALESCE(w.workspace_id, r.workspace_id) AS workspace_id
				FROM wallets w
				FULL OUTER JOIN (
					SELECT workspace_id, COALESCE(SUM(reserved_credits), 0) AS active_reserved
					FROM credit_reservations
					WHERE status = 'ACTIVE'
					GROUP BY workspace_id
				) r ON r.workspace_id = w.workspace_id
				WHERE COALESCE(w.frozen_credits, 0) <> COALESCE(r.active_reserved, 0)
			) mismatch) AS frozen_mismatch_workspaces,
			(SELECT COUNT(*)
			 FROM credit_reservations cr
			 JOIN orders o ON o.id = cr.order_id
			 WHERE cr.status = 'ACTIVE'
			   AND o.status IN ('COMPLETED', 'FAILED_REFUNDED')) AS orphan_active_reservations
	`).Scan(&row).Error
	if err != nil {
		return ConservationReport{}, err
	}

	rep := ConservationReport{
		NegativeWallets:          row.NegativeWallets,
		FrozenMismatchWorkspaces: row.FrozenMismatchWorkspaces,
		OrphanActiveReservations: row.OrphanActiveReservations,
		Healthy:                  row.NegativeWallets == 0 && row.FrozenMismatchWorkspaces == 0 && row.OrphanActiveReservations == 0,
	}
	if s.metrics != nil {
		s.metrics.SetBillingInvariantHealthy(rep.Healthy)
	}
	return rep, nil
}
