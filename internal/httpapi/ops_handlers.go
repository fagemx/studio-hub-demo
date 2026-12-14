package httpapi

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/studio-hub/studio-hub/internal/billing"
	"github.com/studio-hub/studio-hub/internal/router"
)

const (
	opsQueryTimeout             = 2 * time.Second
	opsReconcileTimeout         = 15 * time.Second
	opsSpendDenialSpikeThresh   = 100
	opsMaxManualReconcileBatch  = 100
)

type OpsHealthResponse struct {
	Status             string                     `json:"status"`
	CheckedAt          string                     `json:"checked_at"`
	LedgerConservation billing.ConservationReport `json:"ledger_conservation"`
	Queues             OpsQueuesSnapshot          `json:"queues"`
	SelfHealing24h     OpsSelfHealing24h          `json:"self_healing_24h"`
	AttentionItems     []OpsAttentionItem         `json:"attention_items"`
}

type OpsQueuesSnapshot struct {
	OrderJobsQueued               int64 `gorm:"column:order_jobs_queued" json:"order_jobs_queued"`
	OrderJobsRunning              int64 `gorm:"column:order_jobs_running" json:"order_jobs_running"`
	ProjectJobsQueued             int64 `gorm:"column:project_jobs_queued" json:"project_jobs_queued"`
	ProjectJobsRunning            int64 `gorm:"column:project_jobs_running" json:"project_jobs_running"`
	AmbiguousInvocationsReserving int64 `gorm:"column:ambiguous_invocations_reserving" json:"ambiguous_invocations_reserving"`
	StuckInvocationsAttention     int64 `gorm:"column:stuck_invocations_attention" json:"stuck_invocations_attention"`
}

type OpsSelfHealing24h struct {
	ReconciledInFlight    int64 `gorm:"column:reconciled_inflight" json:"reconciled_inflight"`
	ReconciledNotFound    int64 `gorm:"column:reconciled_not_found" json:"reconciled_not_found"`
	ReaperLeaseRecoveries int64 `gorm:"column:reaper_lease_recoveries" json:"reaper_lease_recoveries"`
	SpendGateDenials      int64 `gorm:"column:spend_gate_denials" json:"spend_gate_denials"`
}

type OpsAttentionItem struct {
	Severity   string `json:"severity"`
	Code       string `json:"code"`
	Summary    string `json:"summary"`
	ActionHint string `json:"action_hint"`
}

type OpsReconcileRequest struct {
	BatchSize       int    `json:"batch_size,omitempty"`
	GraceAgeSeconds *int   `json:"grace_age_seconds,omitempty"`
	WorkspaceID     string `json:"workspace_id,omitempty"`
	Provider        string `json:"provider,omitempty"`
}

type OpsReconcileResponse struct {
	OK        bool                  `json:"ok"`
	Reconcile router.ReconcileStats `json:"reconcile"`
	Health    OpsHealthResponse     `json:"health"`
}

// requireAdminOpsToken enforces strict X-Admin-Token authentication for Wave 4
// admin ops diagnostics and manual reconcile routes.
// - Never accepts empty server AdminToken (fail closed -> 401 admin_auth_required).
// - Never accepts missing X-Admin-Token (401 admin_auth_required), ignoring Bearer/Cookie headers.
// - Compares via crypto/subtle.ConstantTimeCompare; mismatches return 403 invalid_admin_token.
// - Always sets Cache-Control: no-store.
func requireAdminOpsToken(adminToken string) gin.HandlerFunc {
	expected := strings.TrimSpace(adminToken)
	return func(c *gin.Context) {
		c.Header("Cache-Control", "no-store")
		provided := strings.TrimSpace(c.GetHeader("X-Admin-Token"))
		if expected == "" || provided == "" {
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{
				"error":   "admin_auth_required",
				"message": "valid X-Admin-Token header required",
			})
			return
		}
		if subtle.ConstantTimeCompare([]byte(provided), []byte(expected)) != 1 {
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{
				"error":   "invalid_admin_token",
				"message": "invalid X-Admin-Token header",
			})
			return
		}
		c.Next()
	}
}

func registerOpsRoutes(v1 *gin.RouterGroup, deps Dependencies) {
	ops := v1.Group("/admin/ops")
	ops.Use(requireAdminOpsToken(deps.Config.AdminToken))

	ops.GET("/health", func(c *gin.Context) {
		c.Header("Cache-Control", "no-store")
		resp, err := buildOpsHealth(c.Request.Context(), deps)
		if err != nil {
			respondInternalError(c, deps, "ops_health_failed", err)
			return
		}
		c.JSON(http.StatusOK, resp)
	})

	reconcileHandlers := make([]gin.HandlerFunc, 0, 2)
	if deps.RateLimiter != nil {
		reconcileHandlers = append(reconcileHandlers, deps.RateLimiter.Middleware("admin_ops_reconcile", 10, 60))
	}
	reconcileHandlers = append(reconcileHandlers, func(c *gin.Context) {
		c.Header("Cache-Control", "no-store")

		var req OpsReconcileRequest
		if c.Request.Body != nil {
			dec := json.NewDecoder(c.Request.Body)
			if err := dec.Decode(&req); err != nil && !errors.Is(err, io.EOF) {
				c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_json"})
				return
			}
		}

		opts := router.ReconcileOptions{
			BatchSize: req.BatchSize,
			Provider:  strings.TrimSpace(req.Provider),
		}
		if opts.BatchSize > opsMaxManualReconcileBatch {
			opts.BatchSize = opsMaxManualReconcileBatch
		}
		if req.GraceAgeSeconds != nil {
			if *req.GraceAgeSeconds <= 0 {
				opts.GraceAge = -1
			} else {
				opts.GraceAge = time.Duration(*req.GraceAgeSeconds) * time.Second
			}
		}
		if wsRaw := strings.TrimSpace(req.WorkspaceID); wsRaw != "" {
			wsID, err := uuid.Parse(wsRaw)
			if err != nil {
				c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_workspace_id"})
				return
			}
			opts.WorkspaceID = &wsID
		}

		if deps.DB == nil {
			respondInternalError(c, deps, "ops_db_unavailable", errors.New("database unavailable"))
			return
		}

		orch := deps.Orchestrator
		if orch == nil {
			c.JSON(http.StatusServiceUnavailable, gin.H{
				"error":   "reconciler_unavailable",
				"message": "provider reconciler is not configured on this server",
			})
			return
		}

		recCtx, cancel := context.WithTimeout(c.Request.Context(), opsReconcileTimeout)
		stats, err := orch.ReconcileStuckInvocations(recCtx, opts)
		cancel()
		if err != nil {
			respondInternalError(c, deps, "ops_reconcile_failed", err)
			return
		}
		if deps.Metrics != nil && !orch.HasMetrics() {
			deps.Metrics.AddReconcileOutcome("found", int64(stats.RecoveredInFlight))
			deps.Metrics.AddReconcileOutcome("not_found", int64(stats.MarkedNotFound))
			deps.Metrics.AddReconcileOutcome("unknown", int64(stats.UnknownBackoff))
		}

		health, err := buildOpsHealth(c.Request.Context(), deps)
		if err != nil {
			respondInternalError(c, deps, "ops_health_failed", err)
			return
		}
		c.JSON(http.StatusOK, OpsReconcileResponse{
			OK:        true,
			Reconcile: stats,
			Health:    health,
		})
	})

	ops.POST("/reconcile", reconcileHandlers...)
}

func buildOpsHealth(ctx context.Context, deps Dependencies) (OpsHealthResponse, error) {
	if deps.DB == nil {
		return OpsHealthResponse{}, errors.New("database unavailable")
	}

	billSvc := deps.Billing
	if billSvc == nil {
		billSvc = billing.NewService(deps.DB)
	}
	conservation, err := billSvc.VerifyConservation(ctx)
	if err != nil {
		return OpsHealthResponse{}, err
	}
	if deps.Metrics != nil {
		deps.Metrics.SetBillingInvariantHealthy(conservation.Healthy)
	}

	qCtx, cancel := context.WithTimeout(ctx, opsQueryTimeout)
	defer cancel()

	var queues OpsQueuesSnapshot
	if err := deps.DB.WithContext(qCtx).Raw(`
		SELECT
			(SELECT COUNT(*) FROM job_steps WHERE status = 'QUEUED') AS order_jobs_queued,
			(SELECT COUNT(*) FROM job_steps WHERE status = 'RUNNING') AS order_jobs_running,
			(SELECT COUNT(*) FROM project_jobs WHERE status = 'QUEUED') AS project_jobs_queued,
			(SELECT COUNT(*) FROM project_jobs WHERE status = 'RUNNING') AS project_jobs_running,
			(SELECT COUNT(*) FROM provider_invocations WHERE status = 'RESERVING') AS ambiguous_invocations_reserving,
			(SELECT COUNT(*) FROM provider_invocations WHERE status = 'RESERVING' AND reconcile_attempts >= 3) AS stuck_invocations_attention
	`).Scan(&queues).Error; err != nil {
		return OpsHealthResponse{}, err
	}

	var selfHealing OpsSelfHealing24h
	if err := deps.DB.WithContext(qCtx).Raw(`
		SELECT
			COUNT(*) FILTER (WHERE action = 'reconcile.recovered_inflight') AS reconciled_inflight,
			COUNT(*) FILTER (WHERE action = 'reconcile.marked_not_found') AS reconciled_not_found,
			COUNT(*) FILTER (WHERE action IN ('reaper.lease_recovered', 'job.reaped', 'reaper.lease_recovery')) AS reaper_lease_recoveries,
			COUNT(*) FILTER (WHERE outcome = 'DENIED_403' AND action IN ('approve_spend', 'dispatch_paid_shot_take')) AS spend_gate_denials
		FROM audit_events
		WHERE created_at >= NOW() - INTERVAL '24 hours'
	`).Scan(&selfHealing).Error; err != nil {
		return OpsHealthResponse{}, err
	}

	attention := make([]OpsAttentionItem, 0)
	if !conservation.Healthy {
		attention = append(attention, OpsAttentionItem{
			Severity:   "critical",
			Code:       "LEDGER_CONSERVATION_VIOLATION",
			Summary:    fmt.Sprintf("Ledger conservation violated (negative_wallets=%d, frozen_mismatch_workspaces=%d, orphan_active_reservations=%d)", conservation.NegativeWallets, conservation.FrozenMismatchWorkspaces, conservation.OrphanActiveReservations),
			ActionHint: "Inspect wallets, credit_reservations, and ledger_entries immediately",
		})
	}
	if queues.StuckInvocationsAttention > 0 {
		attention = append(attention, OpsAttentionItem{
			Severity:   "warn",
			Code:       "INVOCATION_RECONCILE_PENDING",
			Summary:    fmt.Sprintf("%d upstream provider submission awaiting reconciliation (attempts>=3)", queues.StuckInvocationsAttention),
			ActionHint: "Verify upstream provider status or inspect provider_invocations",
		})
	}
	if selfHealing.SpendGateDenials >= opsSpendDenialSpikeThresh {
		attention = append(attention, OpsAttentionItem{
			Severity:   "warn",
			Code:       "SPEND_GATE_DENIAL_SPIKE",
			Summary:    fmt.Sprintf("%d spend-gate denials recorded in the last 24h", selfHealing.SpendGateDenials),
			ActionHint: "Audit non-web callers attempting paid spend confirmation",
		})
	}

	status := "healthy"
	if !conservation.Healthy {
		status = "critical"
	} else {
		for _, item := range attention {
			if item.Severity == "critical" {
				status = "critical"
				break
			}
			if item.Severity == "warn" {
				status = "degraded"
			}
		}
	}

	return OpsHealthResponse{
		Status:             status,
		CheckedAt:          time.Now().UTC().Format(time.RFC3339),
		LedgerConservation: conservation,
		Queues:             queues,
		SelfHealing24h:     selfHealing,
		AttentionItems:     attention,
	}, nil
}
