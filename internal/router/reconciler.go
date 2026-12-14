package router

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const (
	AuditActionReconcileRecoveredInFlight = "reconcile.recovered_inflight"
	AuditActionReconcileMarkedNotFound    = "reconcile.marked_not_found"

	defaultReconcileGraceAge  = 60 * time.Second
	defaultReconcileBatchSize = 20
	maxReconcileBatchSize     = 200
	maxReconcileBackoff       = 15 * time.Minute
	maxReconcileDetailRunes   = 400
)

// ReconcileOptions configures a single ReconcileStuckInvocations sweep.
type ReconcileOptions struct {
	// GraceAge controls minimum invocation age before reconciliation probes upstream.
	// - GraceAge == 0 defaults to 60s (production default).
	// - GraceAge < 0 means zero grace age (immediately eligible; useful in parallel tests).
	GraceAge time.Duration
	// BatchSize caps candidates inspected per sweep (default 20, max 200).
	BatchSize int
	// Optional scoping filters (nil/empty scans across all workspaces/providers).
	WorkspaceID *uuid.UUID
	Provider    string
}

// ReconcileStats summarizes outcomes applied by ReconcileStuckInvocations.
type ReconcileStats struct {
	Scanned           int `json:"scanned"`
	RecoveredInFlight int `json:"recovered_inflight"`
	MarkedNotFound    int `json:"marked_not_found"`
	UnknownBackoff    int `json:"unknown_backoff"`
	Skipped           int `json:"skipped"`
}

type reconcileCandidate struct {
	ID        uuid.UUID
	JobStepID uuid.UUID
}

type reconcileSnapshot struct {
	ID                uuid.UUID
	JobStepID         uuid.UUID
	WorkspaceID       uuid.UUID
	Provider          string
	IdempotencyKey    string
	ReconcileAttempts int
}

// ReconcileStuckInvocations safely resolves ambiguous RESERVING provider invocations
// using strict 4-phase locking (never holding DB locks across external provider calls)
// and strict global lock order: job_steps -> provider_invocations.
func (o *Orchestrator) ReconcileStuckInvocations(ctx context.Context, opts ReconcileOptions) (ReconcileStats, error) {
	if o == nil || o.db == nil {
		return ReconcileStats{}, errors.New("orchestrator database is not configured")
	}
	if err := ctx.Err(); err != nil {
		return ReconcileStats{}, err
	}

	graceAge := opts.GraceAge
	if graceAge == 0 {
		graceAge = defaultReconcileGraceAge
	} else if graceAge < 0 {
		graceAge = 0
	}

	batchSize := opts.BatchSize
	if batchSize <= 0 {
		batchSize = defaultReconcileBatchSize
	}
	if batchSize > maxReconcileBatchSize {
		batchSize = maxReconcileBatchSize
	}

	scanNow := time.Now().UTC()
	cutoff := scanNow.Add(-graceAge)

	// Phase 1: Candidate scan (read-only, no row locks).
	// Skip invocations whose parent job_step currently holds an active unexpired RUNNING lease
	// so we never race a live Submit() in progress.
	var candidates []reconcileCandidate
	q := o.db.WithContext(ctx).Table("provider_invocations AS pi").
		Select("pi.id, pi.job_step_id").
		Joins("JOIN job_steps js ON js.id = pi.job_step_id").
		Where("pi.status = ?", InvocationStatusReserving).
		Where("pi.created_at <= ?", cutoff).
		Where("(pi.next_reconcile_at IS NULL OR pi.next_reconcile_at <= ?)", scanNow).
		Where("NOT (js.status = 'RUNNING' AND (js.lease_expires_at IS NULL OR js.lease_expires_at > ? OR (pi.claim_expires_at IS NOT NULL AND pi.claim_expires_at > ?)))", scanNow, scanNow)
	if opts.WorkspaceID != nil && *opts.WorkspaceID != uuid.Nil {
		q = q.Where("pi.workspace_id = ?", *opts.WorkspaceID)
	}
	if prov := strings.TrimSpace(opts.Provider); prov != "" {
		q = q.Where("pi.provider = ?", prov)
	}
	if err := q.Order("pi.created_at ASC").Limit(batchSize).Scan(&candidates).Error; err != nil {
		return ReconcileStats{}, err
	}

	stats := ReconcileStats{Scanned: len(candidates)}
	for _, cand := range candidates {
		if err := ctx.Err(); err != nil {
			return stats, err
		}

		// Phase 2: Short DB tx locking job_steps FIRST (FOR UPDATE SKIP LOCKED),
		// then provider_invocations FOR UPDATE, snapshotting fields, and releasing locks
		// BEFORE any network call.
		snap, eligible, err := o.snapshotCandidateForReconcile(ctx, cand, graceAge)
		if err != nil {
			return stats, err
		}
		if !eligible {
			stats.Skipped++
			continue
		}

		// Phase 3: External provider lookup OUTSIDE any DB transaction.
		report := o.probeProviderForReconcile(ctx, snap)
		if err := ctx.Err(); err != nil {
			return stats, err
		}

		// Phase 4: Second fenced DB transaction (job_steps FOR UPDATE -> provider_invocations FOR UPDATE).
		applied, skipped, err := o.applyReconcileOutcome(ctx, snap, report)
		if err != nil {
			return stats, err
		}
		if skipped {
			stats.Skipped++
			continue
		}
		switch applied {
		case ReconcileOutcomeFound:
			stats.RecoveredInFlight++
			if o.metrics != nil {
				o.metrics.RecordReconcileOutcome("found")
			}
		case ReconcileOutcomeNotFound:
			stats.MarkedNotFound++
			if o.metrics != nil {
				o.metrics.RecordReconcileOutcome("not_found")
			}
		default:
			stats.UnknownBackoff++
			if o.metrics != nil {
				o.metrics.RecordReconcileOutcome("unknown")
			}
		}
	}

	return stats, nil
}

func isActiveRunningLease(jobStatus string, leaseExpiresAt, claimExpiresAt *time.Time, now time.Time) bool {
	if jobStatus != "RUNNING" {
		return false
	}
	if leaseExpiresAt == nil || leaseExpiresAt.After(now) {
		return true
	}
	if claimExpiresAt != nil && claimExpiresAt.After(now) {
		return true
	}
	return false
}

func (o *Orchestrator) snapshotCandidateForReconcile(ctx context.Context, cand reconcileCandidate, graceAge time.Duration) (reconcileSnapshot, bool, error) {
	var (
		snap     reconcileSnapshot
		eligible bool
	)
	err := o.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// Strict lock order: job_steps FIRST (FOR UPDATE SKIP LOCKED).
		var lockedJob struct {
			ID             uuid.UUID
			Status         string
			LeaseExpiresAt *time.Time
		}
		res := tx.Raw(`
			SELECT id, status, lease_expires_at FROM job_steps
			WHERE id = ?
			FOR UPDATE SKIP LOCKED
		`, cand.JobStepID).Scan(&lockedJob)
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 0 || lockedJob.ID == uuid.Nil {
			return nil
		}

		var inv ProviderInvocation
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
			Where("id = ? AND job_step_id = ?", cand.ID, cand.JobStepID).
			Take(&inv).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return nil
			}
			return err
		}

		now := time.Now().UTC()
		if isActiveRunningLease(lockedJob.Status, lockedJob.LeaseExpiresAt, inv.ClaimExpiresAt, now) {
			return nil
		}
		if inv.Status != InvocationStatusReserving {
			return nil
		}
		if graceAge > 0 && inv.CreatedAt.After(now.Add(-graceAge)) {
			return nil
		}
		if inv.NextReconcileAt != nil && inv.NextReconcileAt.After(now) {
			return nil
		}

		snap = reconcileSnapshot{
			ID:                inv.ID,
			JobStepID:         inv.JobStepID,
			WorkspaceID:       inv.WorkspaceID,
			Provider:          inv.Provider,
			IdempotencyKey:    inv.IdempotencyKey,
			ReconcileAttempts: inv.ReconcileAttempts,
		}
		eligible = true
		return nil
	})
	return snap, eligible, err
}

func (o *Orchestrator) probeProviderForReconcile(ctx context.Context, snap reconcileSnapshot) ReconcileReport {
	prov := o.providerByName(snap.Provider)
	if prov == nil {
		return ReconcileReport{
			Outcome: ReconcileOutcomeUnknown,
			Detail:  "provider does not support reconciliation",
		}
	}
	rp, ok := prov.(ReconcilableProvider)
	if !ok {
		return ReconcileReport{
			Outcome: ReconcileOutcomeUnknown,
			Detail:  "provider does not support reconciliation",
		}
	}

	report, err := rp.ReconcileByIdempotencyKey(ctx, snap.IdempotencyKey)
	if err != nil {
		detail := strings.TrimSpace(report.Detail)
		if detail == "" {
			detail = err.Error()
		}
		return ReconcileReport{
			Outcome: ReconcileOutcomeUnknown,
			Detail:  detail,
		}
	}

	switch report.Outcome {
	case ReconcileOutcomeFound:
		report.ExternalTaskID = strings.TrimSpace(report.ExternalTaskID)
		if report.ExternalTaskID == "" {
			return ReconcileReport{
				Outcome: ReconcileOutcomeUnknown,
				Detail:  "provider returned FOUND without external_task_id",
			}
		}
		return report
	case ReconcileOutcomeNotFound:
		return report
	default:
		report.Outcome = ReconcileOutcomeUnknown
		return report
	}
}

func (o *Orchestrator) applyReconcileOutcome(ctx context.Context, snap reconcileSnapshot, report ReconcileReport) (ReconcileOutcome, bool, error) {
	var (
		applied ReconcileOutcome
		skipped bool
	)

	err := o.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// Strict lock order: job_steps FIRST -> provider_invocations.
		var job struct {
			ID             uuid.UUID
			Status         string
			LeaseExpiresAt *time.Time
		}
		if err := tx.Table("job_steps").
			Select("id, status, lease_expires_at").
			Clauses(clause.Locking{Strength: "UPDATE"}).
			Where("id = ?", snap.JobStepID).
			Take(&job).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				skipped = true
				return nil
			}
			return err
		}

		var inv ProviderInvocation
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
			Where("id = ? AND job_step_id = ?", snap.ID, snap.JobStepID).
			Take(&inv).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				skipped = true
				return nil
			}
			return err
		}

		txNow := time.Now().UTC()
		// Fenced verification: never overwrite if a live worker acquired an active
		// RUNNING lease or already moved this invocation out of RESERVING.
		if isActiveRunningLease(job.Status, job.LeaseExpiresAt, inv.ClaimExpiresAt, txNow) {
			skipped = true
			return nil
		}
		if inv.Status != InvocationStatusReserving {
			skipped = true
			return nil
		}
		switch report.Outcome {
		case ReconcileOutcomeFound:
			taskID := strings.TrimSpace(report.ExternalTaskID)
			if taskID == "" {
				skipped = true
				return nil
			}
			updates := map[string]any{
				"status":            InvocationStatusInFlight,
				"external_task_id":  taskID,
				"claim_owner":       uuid.NewString(),
				"reconciled_at":     txNow,
				"next_reconcile_at": nil,
				"last_error":        "",
				"updated_at":        txNow,
			}
			if report.EstimatedCostUSDMicros > 0 {
				updates["cost_usd_micros"] = report.EstimatedCostUSDMicros
			}
			res := tx.Model(&ProviderInvocation{}).
				Where("id = ? AND status = ?", inv.ID, InvocationStatusReserving).
				Updates(updates)
			if res.Error != nil {
				return res.Error
			}
			if res.RowsAffected != 1 {
				skipped = true
				return nil
			}
			if job.Status == "QUEUED" {
				if err := tx.Table("job_steps").
					Where("id = ? AND status = 'QUEUED'", job.ID).
					Updates(map[string]any{"available_at": txNow, "updated_at": txNow}).Error; err != nil {
					return err
				}
			}
			detailBytes, _ := json.Marshal(map[string]any{
				"invocation_id":    inv.ID.String(),
				"job_step_id":      inv.JobStepID.String(),
				"provider":         inv.Provider,
				"idempotency_key":  inv.IdempotencyKey,
				"external_task_id": taskID,
				"detail":           sanitizeReconcileDetail(report.Detail),
			})
			if err := insertReconcileAuditTx(tx, inv.WorkspaceID, AuditActionReconcileRecoveredInFlight, "RECOVERED", detailBytes, txNow); err != nil {
				return err
			}
			applied = ReconcileOutcomeFound

		case ReconcileOutcomeNotFound:
			detail := sanitizeReconcileDetail(report.Detail)
			lastErr := "reconciled not_found"
			if detail != "" {
				lastErr = "reconciled not_found: " + detail
			}
			updates := map[string]any{
				"status":            InvocationStatusFailed,
				"claim_owner":       uuid.NewString(),
				"reconciled_at":     txNow,
				"next_reconcile_at": nil,
				"last_error":        lastErr,
				"updated_at":        txNow,
			}
			res := tx.Model(&ProviderInvocation{}).
				Where("id = ? AND status = ?", inv.ID, InvocationStatusReserving).
				Updates(updates)
			if res.Error != nil {
				return res.Error
			}
			if res.RowsAffected != 1 {
				skipped = true
				return nil
			}
			if job.Status == "QUEUED" {
				if err := tx.Table("job_steps").
					Where("id = ? AND status = 'QUEUED'", job.ID).
					Updates(map[string]any{"available_at": txNow, "updated_at": txNow}).Error; err != nil {
					return err
				}
			}
			detailBytes, _ := json.Marshal(map[string]any{
				"invocation_id":   inv.ID.String(),
				"job_step_id":     inv.JobStepID.String(),
				"provider":        inv.Provider,
				"idempotency_key": inv.IdempotencyKey,
				"detail":          detail,
			})
			if err := insertReconcileAuditTx(tx, inv.WorkspaceID, AuditActionReconcileMarkedNotFound, "MARKED_NOT_FOUND", detailBytes, txNow); err != nil {
				return err
			}
			applied = ReconcileOutcomeNotFound

		default:
			// Prevent concurrent UNKNOWN probes from double-incrementing reconcile_attempts
			// off the same snapshot.
			if inv.ReconcileAttempts != snap.ReconcileAttempts {
				skipped = true
				return nil
			}
			attempts := inv.ReconcileAttempts + 1
			nextAt := txNow.Add(reconcileBackoff(attempts))
			detail := sanitizeReconcileDetail(report.Detail)
			lastErr := "reconcile unknown"
			if detail != "" {
				lastErr = "reconcile unknown: " + detail
			}
			res := tx.Model(&ProviderInvocation{}).
				Where("id = ? AND status = ? AND reconcile_attempts = ?", inv.ID, InvocationStatusReserving, snap.ReconcileAttempts).
				Updates(map[string]any{
					"reconcile_attempts": attempts,
					"next_reconcile_at":  nextAt,
					"last_error":         lastErr,
					"updated_at":         txNow,
				})
			if res.Error != nil {
				return res.Error
			}
			if res.RowsAffected != 1 {
				skipped = true
				return nil
			}
			applied = ReconcileOutcomeUnknown
		}
		return nil
	})
	return applied, skipped, err
}

func insertReconcileAuditTx(tx *gorm.DB, workspaceID uuid.UUID, action, outcome string, detailJSON []byte, now time.Time) error {
	if len(detailJSON) == 0 {
		detailJSON = []byte("{}")
	}
	return tx.Exec(`
		INSERT INTO audit_events (id, workspace_id, token_kind, action, outcome, http_status, remote_ip, detail_json, created_at)
		VALUES (?, ?, 'system', ?, ?, 200, '', ?::jsonb, ?)
	`, uuid.New(), workspaceID, action, outcome, string(detailJSON), now).Error
}

func reconcileBackoff(attempts int) time.Duration {
	if attempts <= 1 {
		return 10 * time.Second
	}
	if attempts >= 10 {
		return maxReconcileBackoff
	}
	d := time.Duration(attempts*attempts) * 10 * time.Second
	if d > maxReconcileBackoff {
		return maxReconcileBackoff
	}
	return d
}

func sanitizeReconcileDetail(raw string) string {
	s := strings.TrimSpace(strings.ReplaceAll(strings.ReplaceAll(raw, "\r", " "), "\n", " "))
	if utf8.RuneCountInString(s) <= maxReconcileDetailRunes {
		return s
	}
	runes := []rune(s)
	return string(runes[:maxReconcileDetailRunes])
}
