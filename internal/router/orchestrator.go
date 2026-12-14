package router

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type CircuitConfig struct {
	FailureThreshold int
	Cooldown         time.Duration
	PollInterval     time.Duration
	MaxPollRounds    int
}

type circuitState struct {
	consecutiveFailures int
	openUntil           time.Time
}

type ExecuteResult struct {
	ProviderName    string `json:"provider_name"`
	ExternalTaskID  string `json:"external_task_id"`
	VideoBytes      []byte `json:"-"`
	ContentType     string `json:"content_type"`
	CostUSDMicros   int64  `json:"cost_usd_micros"`
	ResumedInFlight bool   `json:"resumed_in_flight"`
}

type ProgressFunc func(pct int, msg string)

type ReconcileMetrics interface {
	RecordReconcileOutcome(outcome string)
}

// Orchestrator routes video generation requests across an ordered provider chain
// with per-provider circuit breaking, automatic fallback, no_spend enforcement,
// and PostgreSQL-backed provider_invocations anti-duplicate-spend locking.
type Orchestrator struct {
	db        *gorm.DB
	providers []VideoProvider
	cfg       CircuitConfig
	metrics   ReconcileMetrics

	mu       sync.Mutex
	breakers map[string]*circuitState
}

func NewOrchestrator(gdb *gorm.DB, providers []VideoProvider, cfg CircuitConfig) *Orchestrator {
	if cfg.FailureThreshold <= 0 {
		cfg.FailureThreshold = 3
	}
	if cfg.Cooldown <= 0 {
		cfg.Cooldown = 30 * time.Second
	}
	if cfg.PollInterval <= 0 {
		cfg.PollInterval = 200 * time.Millisecond
	}
	if cfg.MaxPollRounds <= 0 {
		cfg.MaxPollRounds = 60
	}
	return &Orchestrator{
		db:        gdb,
		providers: providers,
		cfg:       cfg,
		breakers:  make(map[string]*circuitState),
	}
}

// WithMetrics attaches an optional metrics sink for reconciliation outcome counters.
func (o *Orchestrator) WithMetrics(m ReconcileMetrics) *Orchestrator {
	o.metrics = m
	return o
}

// HasMetrics reports whether a metrics sink is already attached to this orchestrator.
func (o *Orchestrator) HasMetrics() bool {
	return o != nil && o.metrics != nil
}

func (o *Orchestrator) providerByName(name string) VideoProvider {
	for _, p := range o.providers {
		if p != nil && p.Name() == name {
			return p
		}
	}
	return nil
}

// Execute runs generation across configured providers. If an earlier attempt already
// created an IN_FLIGHT external_task_id for (job_step_id, provider), Execute NEVER
// calls Submit() a second time — it resumes polling the existing external_task_id.
func (o *Orchestrator) Execute(ctx context.Context, req GenerateRequest, onProgress ProgressFunc) (ExecuteResult, error) {
	if err := ctx.Err(); err != nil {
		return ExecuteResult{}, err
	}
	// A different provider must never be selected while an earlier provider may
	// still own an accepted task, even after worker restart or chain reordering.
	var active []ProviderInvocation
	if err := o.db.WithContext(ctx).Where("job_step_id = ? AND status <> ?", req.JobStepID, InvocationStatusFailed).
		Order("created_at ASC").Limit(2).Find(&active).Error; err != nil {
		return ExecuteResult{}, err
	}
	providers := o.providers
	if len(active) > 1 {
		return ExecuteResult{}, fmt.Errorf("%w: multiple active provider invocations", ErrSubmissionUnknown)
	}
	if len(active) == 1 {
		if active[0].WorkspaceID != req.WorkspaceID {
			return ExecuteResult{}, fmt.Errorf("%w: invocation workspace mismatch", ErrSubmissionUnknown)
		}
		providers = nil
		for i, p := range o.providers {
			if p.Name() == active[0].Provider {
				providers = o.providers[i:]
				break
			}
		}
		if len(providers) == 0 {
			return ExecuteResult{}, fmt.Errorf("%w: active provider is unavailable", ErrSubmissionUnknown)
		}
	}
	var lastErr error

	for _, p := range providers {
		if req.NoSpend && p.IsPaid() {
			if len(active) > 0 && active[0].Provider == p.Name() {
				return ExecuteResult{}, fmt.Errorf("%w: paid invocation requires reconciliation while no_spend=true", ErrSubmissionUnknown)
			}
			lastErr = fmt.Errorf("%w: %s", ErrPaidProviderBlockedNoSpend, p.Name())
			continue
		}

		idemKey := fmt.Sprintf("invoke:%s:%s", req.JobStepID.String(), p.Name())

		// Check whether an invocation already exists BEFORE consulting circuit breaker:
		// resuming an already-paid IN_FLIGHT poll must still be allowed.
		var existing ProviderInvocation
		err := o.db.WithContext(ctx).Where("idempotency_key = ?", idemKey).First(&existing).Error
		hasExisting := err == nil
		if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
			return ExecuteResult{}, err
		}

		if hasExisting && existing.Status == InvocationStatusFailed {
			// This provider already failed terminally on this step; move to fallback.
			lastErr = fmt.Errorf("provider %s previously failed: %s", p.Name(), existing.LastError)
			continue
		}

		if !hasExisting && o.isCircuitOpen(p.Name()) {
			lastErr = fmt.Errorf("provider %s circuit open", p.Name())
			continue
		}

		providerReq := req
		providerReq.IdempotencyKey = idemKey
		res, err := o.runSingleProvider(ctx, p, providerReq, idemKey, onProgress)
		if err == nil {
			o.recordSuccess(p.Name())
			return res, nil
		}

		lastErr = fmt.Errorf("provider %s: %w", p.Name(), err)
		if !errors.Is(err, ErrSubmissionRejected) && !errors.Is(err, ErrProviderTaskFailed) {
			return ExecuteResult{}, lastErr
		}
		o.recordFailure(p.Name())
	}

	if lastErr == nil {
		lastErr = ErrNoHealthyProvider
	}
	return ExecuteResult{}, fmt.Errorf("%w: %w", ErrNoHealthyProvider, lastErr)
}

func (o *Orchestrator) runSingleProvider(
	ctx context.Context,
	p VideoProvider,
	req GenerateRequest,
	idemKey string,
	onProgress ProgressFunc,
) (ExecuteResult, error) {
	inv, ownsSubmit, err := o.acquireInvocation(ctx, req, p.Name(), idemKey)
	if err != nil {
		return ExecuteResult{}, err
	}
	resumed := !ownsSubmit
	if ownsSubmit {
		sub, err := p.Submit(ctx, req)
		if err != nil {
			if errors.Is(err, ErrSubmissionRejected) {
				if saveErr := o.markInvocationFailed(ctx, &inv, "submit rejected: "+err.Error()); saveErr != nil {
					return ExecuteResult{}, saveErr
				}
				return ExecuteResult{}, err
			}
			return ExecuteResult{}, fmt.Errorf("%w: submit response unknown: %w", ErrSubmissionUnknown, err)
		}
		if sub.ExternalTaskID == "" {
			return ExecuteResult{}, fmt.Errorf("%w: provider returned empty external_task_id", ErrSubmissionUnknown)
		}
		// CRITICAL DURABILITY WRITE: Once upstream Submit() returned external_task_id,
		// we MUST persist it even if the caller's ctx just expired, or the next retry could double-bill!
		if err := o.updateOwnedInvocation(ctx, inv, []string{InvocationStatusReserving}, map[string]any{
			"external_task_id": sub.ExternalTaskID, "status": InvocationStatusInFlight,
			"cost_usd_micros": sub.EstimatedCostUSDMicros,
		}); err != nil {
			return ExecuteResult{}, err
		}
		inv.ExternalTaskID = sub.ExternalTaskID
		inv.Status = InvocationStatusInFlight
		inv.CostUSDMicros = sub.EstimatedCostUSDMicros
	}

	// Poll external_task_id until terminal state or context cancellation.
	for round := 0; round < o.cfg.MaxPollRounds; round++ {
		if err := ctx.Err(); err != nil {
			// Context cancelled (e.g., worker shutdown/lease expiry):
			// IMPORTANT: keep invocation IN_FLIGHT so the next attempt resumes Poll() without re-submitting!
			return ExecuteResult{}, fmt.Errorf("%w: polling interrupted: %w", ErrSubmissionUnknown, err)
		}

		poll, err := p.Poll(ctx, inv.ExternalTaskID)
		if err != nil {
			// Network hiccup during poll: keep retrying within poll rounds unless context dies.
			if round == o.cfg.MaxPollRounds-1 {
				return ExecuteResult{}, fmt.Errorf("%w: poll response unknown: %w", ErrSubmissionUnknown, err)
			}
		} else {
			if onProgress != nil && poll.ProgressPct > 0 {
				onProgress(poll.ProgressPct, fmt.Sprintf("%s polling (%d%%)", p.Name(), poll.ProgressPct))
			}
			switch poll.Status {
			case PollStatusSucceeded:
				respBytes, _ := json.Marshal(map[string]any{
					"status":       poll.Status,
					"content_type": poll.ContentType,
					"bytes":        len(poll.VideoBytes),
				})
				if poll.CostUSDMicros > 0 {
					inv.CostUSDMicros = poll.CostUSDMicros
				}
				if err := o.updateOwnedInvocation(ctx, inv,
					[]string{InvocationStatusInFlight, InvocationStatusSucceeded}, map[string]any{
						"status": InvocationStatusSucceeded, "response_json": respBytes,
						"cost_usd_micros": inv.CostUSDMicros, "last_error": "",
					}); err != nil {
					return ExecuteResult{}, err
				}
				return ExecuteResult{
					ProviderName:    p.Name(),
					ExternalTaskID:  inv.ExternalTaskID,
					VideoBytes:      poll.VideoBytes,
					ContentType:     poll.ContentType,
					CostUSDMicros:   inv.CostUSDMicros,
					ResumedInFlight: resumed,
				}, nil
			case PollStatusFailed:
				msg := poll.ErrorMessage
				if msg == "" {
					msg = "upstream provider reported failure"
				}
				if inv.Status == InvocationStatusSucceeded {
					return ExecuteResult{}, fmt.Errorf("%w: completed task is no longer retrievable", ErrSubmissionUnknown)
				}
				if err := o.markInvocationFailed(ctx, &inv, msg); err != nil {
					return ExecuteResult{}, err
				}
				return ExecuteResult{}, fmt.Errorf("%w: %s", ErrProviderTaskFailed, msg)
			}
		}

		timer := time.NewTimer(o.cfg.PollInterval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ExecuteResult{}, fmt.Errorf("%w: polling interrupted: %w", ErrSubmissionUnknown, ctx.Err())
		case <-timer.C:
		}
	}

	return ExecuteResult{}, fmt.Errorf("%w: poll timed out without a terminal response", ErrSubmissionUnknown)
}

// acquireInvocation serializes provider selection by job, then durably assigns
// the one process permitted to Submit. Expiry is diagnostic, never proof that an
// earlier upstream request stopped; RESERVING is only recoverable by reconciliation.
func (o *Orchestrator) acquireInvocation(ctx context.Context, req GenerateRequest, provider, idemKey string) (ProviderInvocation, bool, error) {
	var inv ProviderInvocation
	var ownsSubmit bool
	err := o.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var job struct{ ID uuid.UUID }
		if err := tx.Table("job_steps").Clauses(clause.Locking{Strength: "UPDATE"}).
			Where("id = ? AND workspace_id = ?", req.JobStepID, req.WorkspaceID).Take(&job).Error; err != nil {
			return err
		}
		var active []ProviderInvocation
		if err := tx.Where("job_step_id = ? AND status <> ?", req.JobStepID, InvocationStatusFailed).
			Limit(2).Find(&active).Error; err != nil {
			return err
		}
		if len(active) > 1 || (len(active) == 1 && active[0].IdempotencyKey != idemKey) {
			return fmt.Errorf("%w: another invocation may already have accepted this job", ErrSubmissionUnknown)
		}
		if len(active) == 1 {
			inv = active[0]
			if inv.WorkspaceID != req.WorkspaceID || inv.ExternalTaskID == "" ||
				(inv.Status != InvocationStatusInFlight && inv.Status != InvocationStatusSucceeded) {
				return fmt.Errorf("%w: existing submission result is unknown", ErrSubmissionUnknown)
			}
			return nil
		}
		// A definitive FAILED invocation is immutable and must not be resubmitted.
		var count int64
		if err := tx.Model(&ProviderInvocation{}).Where("idempotency_key = ?", idemKey).Count(&count).Error; err != nil {
			return err
		}
		if count != 0 {
			return ErrProviderTaskFailed
		}
		reqBytes, err := json.Marshal(req)
		if err != nil {
			return err
		}
		now := time.Now().UTC()
		expires := now.Add(2 * time.Minute)
		if deadline, ok := ctx.Deadline(); ok && deadline.Before(expires) {
			expires = deadline
		}
		inv = ProviderInvocation{
			ID: uuid.New(), JobStepID: req.JobStepID, WorkspaceID: req.WorkspaceID,
			Provider: provider, Status: InvocationStatusReserving, IdempotencyKey: idemKey,
			ClaimOwner: uuid.NewString(), ClaimExpiresAt: &expires,
			RequestJSON: reqBytes, ResponseJSON: json.RawMessage(`{}`), CreatedAt: now, UpdatedAt: now,
		}
		if err := tx.Create(&inv).Error; err != nil {
			return err
		}
		ownsSubmit = true
		return nil
	})
	return inv, ownsSubmit, err
}

func (o *Orchestrator) updateOwnedInvocation(ctx context.Context, inv ProviderInvocation, statuses []string, updates map[string]any) error {
	saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	updates["updated_at"] = time.Now().UTC()
	res := o.db.WithContext(saveCtx).Model(&ProviderInvocation{}).
		Where("id = ? AND claim_owner = ? AND status IN ?", inv.ID, inv.ClaimOwner, statuses).Updates(updates)
	if res.Error != nil {
		return fmt.Errorf("%w: persist owned invocation: %w", ErrSubmissionUnknown, res.Error)
	}
	if res.RowsAffected != 1 {
		return fmt.Errorf("%w: invocation ownership or status changed", ErrSubmissionUnknown)
	}
	return nil
}

func (o *Orchestrator) markInvocationFailed(ctx context.Context, inv *ProviderInvocation, msg string) error {
	return o.updateOwnedInvocation(ctx, *inv, []string{inv.Status}, map[string]any{
		"status": InvocationStatusFailed, "last_error": msg,
	})
}

func (o *Orchestrator) isCircuitOpen(name string) bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	st, ok := o.breakers[name]
	if !ok {
		return false
	}
	return time.Now().UTC().Before(st.openUntil)
}

func (o *Orchestrator) recordSuccess(name string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if st, ok := o.breakers[name]; ok {
		st.consecutiveFailures = 0
		st.openUntil = time.Time{}
	}
}

func (o *Orchestrator) recordFailure(name string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	st, ok := o.breakers[name]
	if !ok {
		st = &circuitState{}
		o.breakers[name] = st
	}
	st.consecutiveFailures++
	if st.consecutiveFailures >= o.cfg.FailureThreshold {
		st.openUntil = time.Now().UTC().Add(o.cfg.Cooldown)
	}
}
