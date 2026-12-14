package router_test

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"golang.org/x/crypto/bcrypt"
	"gorm.io/gorm"

	"github.com/studio-hub/studio-hub/internal/auth"
	"github.com/studio-hub/studio-hub/internal/billing"
	"github.com/studio-hub/studio-hub/internal/catalog"
	"github.com/studio-hub/studio-hub/internal/engine"
	"github.com/studio-hub/studio-hub/internal/metrics"
	"github.com/studio-hub/studio-hub/internal/router"
	"github.com/studio-hub/studio-hub/internal/router/mock"
	"github.com/studio-hub/studio-hub/pkg/workercontract"
)

type paidOrderFixture struct {
	gdb        *gorm.DB
	billingSvc *billing.Service
	engineSvc  *engine.Service
	wsID       uuid.UUID
	orderID    uuid.UUID
	workerType string
	jobID      uuid.UUID
	quoteCreds int64
}

// setupPaidOrderFixture builds an isolated workspace + custom worker_type + paid render_final job
// with active frozen credits, without external object storage dependency (store=nil validates keys only).
func setupPaidOrderFixture(t *testing.T, initialCredits int64) paidOrderFixture {
	t.Helper()
	gdb, _, _ := openRouterTestDB(t)
	ctx := context.Background()

	reg, err := auth.NewService(gdb).WithBcryptCost(bcrypt.MinCost).Register(ctx, auth.RegisterInput{
		Email:    fmt.Sprintf("reconcile-paid-%s@example.test", uuid.NewString()),
		Password: "reconcile-password-123",
	})
	if err != nil {
		t.Fatalf("register: %v", err)
	}

	billSvc := billing.NewService(gdb)
	if _, err := billSvc.TopUp(ctx, billing.TopUpInput{
		WorkspaceID:    reg.Workspace.ID,
		Credits:        initialCredits,
		IdempotencyKey: "topup-" + uuid.NewString(),
		Note:           "reconcile test funding",
	}); err != nil {
		t.Fatalf("topup: %v", err)
	}

	catSvc := catalog.NewService(gdb)
	if err := catSvc.SeedDefaults(ctx); err != nil {
		t.Fatalf("seed catalog: %v", err)
	}
	baseLine, err := catSvc.GetLine(ctx, "ecom-short-v1")
	if err != nil {
		t.Fatalf("get base line: %v", err)
	}
	workerType := "reconcile-wt:" + uuid.NewString()
	baseLine.Slug = workerType
	baseLine.WorkerType = workerType
	if err := gdb.Create(&baseLine).Error; err != nil {
		t.Fatalf("create isolated line: %v", err)
	}

	engSvc := engine.NewService(engine.Deps{
		DB:               gdb,
		Catalog:          catSvc,
		Billing:          billSvc,
		NoSpend:          true,
		RetryBackoffBase: 30 * time.Second, // Deliberately non-zero to verify reconciler resets available_at=now!
	})

	ord, err := engSvc.CreateOrder(ctx, engine.CreateOrderInput{
		WorkspaceID: reg.Workspace.ID,
		UserID:      reg.User.ID,
		LineSlug:    workerType,
		Aspect:      "9:16",
		Inputs: map[string]any{
			"product_name":   "Reconcile Widget",
			"selling_points": "Zero duplicate billing and automatic recovery",
		},
	})
	if err != nil {
		t.Fatalf("create order: %v", err)
	}

	if _, err := engSvc.RequestPreview(ctx, reg.Workspace.ID, ord.Order.ID); err != nil {
		t.Fatalf("request preview: %v", err)
	}
	prevEnv, err := engSvc.ClaimJob(ctx, workercontract.ClaimRequest{
		WorkerID:       "preview-worker",
		SupportedTypes: []string{workerType},
		LeaseSeconds:   60,
	})
	if err != nil || prevEnv == nil {
		t.Fatalf("claim preview job: env=%v err=%v", prevEnv, err)
	}
	prevDone, err := engSvc.CompleteJob(ctx, prevEnv.JobID, workercontract.CompleteRequest{
		LeaseToken:         prevEnv.LeaseToken,
		WorkerID:           "preview-worker",
		VideoStorageKey:    prevEnv.OutputTargets.VideoStorageKey,
		ManifestStorageKey: prevEnv.OutputTargets.ManifestStorageKey,
		ProviderName:       "preview-mock",
	})
	if err != nil {
		t.Fatalf("complete preview job: %v", err)
	}

	approved, err := engSvc.ApproveSpend(ctx, engine.ApproveSpendInput{
		WorkspaceID:    reg.Workspace.ID,
		OrderID:        ord.Order.ID,
		QuoteHash:      prevDone.CurrentRevision.QuoteHash,
		IdempotencyKey: "approve-" + uuid.NewString(),
	})
	if err != nil {
		t.Fatalf("approve spend: %v", err)
	}

	return paidOrderFixture{
		gdb:        gdb,
		billingSvc: billSvc,
		engineSvc:  engSvc,
		wsID:       reg.Workspace.ID,
		orderID:    ord.Order.ID,
		workerType: workerType,
		jobID:      approved.Job.ID,
		quoteCreds: prevDone.CurrentRevision.QuoteCredits,
	}
}

func TestReconciler_FoundResumesPollAndSettlesCredits(t *testing.T) {
	t.Parallel()
	const initialCredits = int64(500)
	f := setupPaidOrderFixture(t, initialCredits)
	ctx := context.Background()

	primary := mock.New(mock.Options{
		Name:                    "mock-reconcile-found",
		IsPaid:                  false,
		PollSteps:               1,
		CostUSDMicros:           320_000,
		SubmitAmbiguousFirst:    1,
		SubmitAmbiguousAccepted: true, // Upstream accepted, transport timed out!
	})
	reg := metrics.NewRegistry(nil)
	orch := router.NewOrchestrator(f.gdb, []router.VideoProvider{primary}, router.CircuitConfig{
		PollInterval:  5 * time.Millisecond,
		MaxPollRounds: 5,
	}).WithMetrics(reg)

	// 1. Worker attempt 1 claims job -> Submit returns ambiguous transport error -> job requeued with 30s backoff.
	env1, err := f.engineSvc.ClaimJob(ctx, workercontract.ClaimRequest{
		WorkerID:       "worker-1",
		SupportedTypes: []string{f.workerType},
		LeaseSeconds:   60,
	})
	if err != nil || env1 == nil {
		t.Fatalf("claim attempt 1: env=%v err=%v", env1, err)
	}
	_, execErr := orch.Execute(ctx, router.GenerateRequest{
		JobStepID:   env1.JobID,
		WorkspaceID: env1.WorkspaceID,
		LineSlug:    env1.LineSlug,
		Mode:        env1.Mode,
		Aspect:      env1.Aspect,
		NoSpend:     true,
		Inputs:      env1.Inputs,
	}, nil)
	if !errors.Is(execErr, router.ErrSubmissionUnknown) {
		t.Fatalf("expected ErrSubmissionUnknown on ambiguous submit, got %v", execErr)
	}
	failedStep, err := f.engineSvc.FailJob(ctx, env1.JobID, workercontract.FailRequest{
		LeaseToken: env1.LeaseToken,
		WorkerID:   "worker-1",
		ErrorCode:  "provider_unknown",
		Message:    execErr.Error(),
		Retryable:  true,
	})
	if err != nil || failedStep.Status != engine.JobStatusQueued {
		t.Fatalf("expected job requeued after ambiguous submit, got step=%+v err=%v", failedStep, err)
	}
	if !failedStep.AvailableAt.After(time.Now().UTC().Add(5 * time.Second)) {
		t.Fatalf("expected backoff delay on available_at before reconcile, got %v", failedStep.AvailableAt)
	}

	// Verify invocation is stuck in RESERVING.
	var inv router.ProviderInvocation
	if err := f.gdb.Where("job_step_id = ?", env1.JobID).First(&inv).Error; err != nil {
		t.Fatalf("load invocation: %v", err)
	}
	if inv.Status != router.InvocationStatusReserving || inv.ExternalTaskID != "" {
		t.Fatalf("expected RESERVING without external_task_id, got %+v", inv)
	}

	// 2. Reconciler sweeps with GraceAge < 0 (immediate in test, zero time.Sleep!).
	stats, err := orch.ReconcileStuckInvocations(ctx, router.ReconcileOptions{
		GraceAge:    -1,
		BatchSize:   10,
		WorkspaceID: &f.wsID,
	})
	if err != nil {
		t.Fatalf("reconcile sweep: %v", err)
	}
	if stats.Scanned != 1 || stats.RecoveredInFlight != 1 || stats.MarkedNotFound != 0 || stats.UnknownBackoff != 0 || stats.Skipped != 0 {
		t.Fatalf("unexpected reconcile stats: %+v", stats)
	}
	if primary.ReconcileCalls() != 1 {
		t.Fatalf("expected 1 ReconcileByIdempotencyKey call, got %d", primary.ReconcileCalls())
	}

	// Verify DB row transitioned to IN_FLIGHT with ExternalTaskID, ReconciledAt, and job_steps.available_at reset!
	if err := f.gdb.Where("id = ?", inv.ID).First(&inv).Error; err != nil {
		t.Fatalf("reload invocation: %v", err)
	}
	if inv.Status != router.InvocationStatusInFlight || inv.ExternalTaskID == "" || inv.ReconciledAt == nil || inv.CostUSDMicros != 320_000 {
		t.Fatalf("expected IN_FLIGHT with task_id, reconciled_at, cost=320000; got %+v", inv)
	}

	// Verify audit_events logged reconcile.recovered_inflight.
	var auditCount int64
	if err := f.gdb.Model(&auth.AuditEvent{}).
		Where("workspace_id = ? AND action = ?", f.wsID, router.AuditActionReconcileRecoveredInFlight).
		Count(&auditCount).Error; err != nil || auditCount != 1 {
		t.Fatalf("expected 1 %s audit event, got count=%d err=%v", router.AuditActionReconcileRecoveredInFlight, auditCount, err)
	}

	// 3. Worker attempt 2 can claim IMMEDIATELY (available_at reset to now) and resumes Poll() without calling Submit() again!
	env2, err := f.engineSvc.ClaimJob(ctx, workercontract.ClaimRequest{
		WorkerID:       "worker-2",
		SupportedTypes: []string{f.workerType},
		LeaseSeconds:   60,
	})
	if err != nil || env2 == nil {
		t.Fatalf("expected immediate claim after reconcile reset available_at: env=%v err=%v", env2, err)
	}
	res, err := orch.Execute(ctx, router.GenerateRequest{
		JobStepID:   env2.JobID,
		WorkspaceID: env2.WorkspaceID,
		LineSlug:    env2.LineSlug,
		Mode:        env2.Mode,
		Aspect:      env2.Aspect,
		NoSpend:     true,
		Inputs:      env2.Inputs,
	}, nil)
	if err != nil {
		t.Fatalf("attempt 2 execute failed: %v", err)
	}
	if !res.ResumedInFlight {
		t.Fatalf("expected ResumedInFlight=true after FOUND reconciliation")
	}
	if primary.SubmitCalls() != 1 {
		t.Fatalf("CRITICAL: Submit() called %d times instead of 1!", primary.SubmitCalls())
	}

	// 4. CompleteJob settles credits accurately and maintains wallet conservation.
	done, err := f.engineSvc.CompleteJob(ctx, env2.JobID, workercontract.CompleteRequest{
		LeaseToken:            env2.LeaseToken,
		WorkerID:              "worker-2",
		VideoStorageKey:       env2.OutputTargets.VideoStorageKey,
		ManifestStorageKey:    env2.OutputTargets.ManifestStorageKey,
		ProviderCostUSDMicros: res.CostUSDMicros,
		ProviderName:          res.ProviderName,
	})
	if err != nil {
		t.Fatalf("complete job after reconcile: %v", err)
	}
	if done.Order.Status != engine.OrderStatusCompleted {
		t.Fatalf("expected COMPLETED order, got %s", done.Order.Status)
	}

	w, err := f.billingSvc.GetWallet(ctx, f.wsID)
	if err != nil {
		t.Fatalf("get wallet: %v", err)
	}
	if w.FrozenCredits != 0 || w.AvailableCredits != initialCredits-f.quoteCreds {
		t.Fatalf("expected available=%d frozen=0 after settle, got available=%d frozen=%d",
			initialCredits-f.quoteCreds, w.AvailableCredits, w.FrozenCredits)
	}
	rep, err := f.billingSvc.VerifyConservation(ctx)
	if err != nil || !rep.Healthy {
		t.Fatalf("wallet conservation broken after FOUND recovery: rep=%+v err=%v", rep, err)
	}
}

func TestReconciler_NotFoundRoutesToFallbackAndSettles(t *testing.T) {
	t.Parallel()
	const initialCredits = int64(500)
	f := setupPaidOrderFixture(t, initialCredits)
	ctx := context.Background()

	primary := mock.New(mock.Options{
		Name:                    "mock-primary-notfound",
		IsPaid:                  false,
		PollSteps:               1,
		SubmitAmbiguousFirst:    1,
		SubmitAmbiguousAccepted: false, // Upstream never created task -> NOT_FOUND!
	})
	fallback := mock.New(mock.Options{
		Name:          "mock-fallback-ok",
		IsPaid:        false,
		PollSteps:     1,
		CostUSDMicros: 120_000,
	})
	orch := router.NewOrchestrator(f.gdb, []router.VideoProvider{primary, fallback}, router.CircuitConfig{
		PollInterval:  5 * time.Millisecond,
		MaxPollRounds: 5,
	})

	env1, err := f.engineSvc.ClaimJob(ctx, workercontract.ClaimRequest{
		WorkerID:       "worker-1",
		SupportedTypes: []string{f.workerType},
		LeaseSeconds:   60,
	})
	if err != nil || env1 == nil {
		t.Fatalf("claim 1: %v", err)
	}
	_, execErr := orch.Execute(ctx, router.GenerateRequest{
		JobStepID:   env1.JobID,
		WorkspaceID: env1.WorkspaceID,
		LineSlug:    env1.LineSlug,
		Mode:        env1.Mode,
		Aspect:      env1.Aspect,
		NoSpend:     true,
		Inputs:      env1.Inputs,
	}, nil)
	if !errors.Is(execErr, router.ErrSubmissionUnknown) {
		t.Fatalf("expected ErrSubmissionUnknown, got %v", execErr)
	}
	if fallback.SubmitCalls() != 0 {
		t.Fatalf("fallback must NOT run before reconciliation resolves RESERVING")
	}
	if _, err := f.engineSvc.FailJob(ctx, env1.JobID, workercontract.FailRequest{
		LeaseToken: env1.LeaseToken,
		WorkerID:   "worker-1",
		ErrorCode:  "provider_unknown",
		Message:    execErr.Error(),
		Retryable:  true,
	}); err != nil {
		t.Fatalf("fail job 1: %v", err)
	}

	// Reconcile resolves NOT_FOUND -> marks primary FAILED & wakes job immediately.
	stats, err := orch.ReconcileStuckInvocations(ctx, router.ReconcileOptions{
		GraceAge:    -1,
		BatchSize:   10,
		WorkspaceID: &f.wsID,
	})
	if err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if stats.Scanned != 1 || stats.MarkedNotFound != 1 || stats.RecoveredInFlight != 0 {
		t.Fatalf("unexpected stats: %+v", stats)
	}

	var auditCount int64
	if err := f.gdb.Model(&auth.AuditEvent{}).
		Where("workspace_id = ? AND action = ?", f.wsID, router.AuditActionReconcileMarkedNotFound).
		Count(&auditCount).Error; err != nil || auditCount != 1 {
		t.Fatalf("expected 1 %s audit event, got count=%d err=%v", router.AuditActionReconcileMarkedNotFound, auditCount, err)
	}

	// Worker attempt 2 claims immediately and routes cleanly to fallback provider!
	env2, err := f.engineSvc.ClaimJob(ctx, workercontract.ClaimRequest{
		WorkerID:       "worker-2",
		SupportedTypes: []string{f.workerType},
		LeaseSeconds:   60,
	})
	if err != nil || env2 == nil {
		t.Fatalf("claim 2 after NOT_FOUND reconcile: env=%v err=%v", env2, err)
	}
	res, err := orch.Execute(ctx, router.GenerateRequest{
		JobStepID:   env2.JobID,
		WorkspaceID: env2.WorkspaceID,
		LineSlug:    env2.LineSlug,
		Mode:        env2.Mode,
		Aspect:      env2.Aspect,
		NoSpend:     true,
		Inputs:      env2.Inputs,
	}, nil)
	if err != nil {
		t.Fatalf("fallback execute failed: %v", err)
	}
	if res.ProviderName != fallback.Name() || primary.SubmitCalls() != 1 || fallback.SubmitCalls() != 1 {
		t.Fatalf("expected fallback execution: res=%+v primary=%d fallback=%d", res, primary.SubmitCalls(), fallback.SubmitCalls())
	}

	if _, err := f.engineSvc.CompleteJob(ctx, env2.JobID, workercontract.CompleteRequest{
		LeaseToken:            env2.LeaseToken,
		WorkerID:              "worker-2",
		VideoStorageKey:       env2.OutputTargets.VideoStorageKey,
		ManifestStorageKey:    env2.OutputTargets.ManifestStorageKey,
		ProviderCostUSDMicros: res.CostUSDMicros,
		ProviderName:          res.ProviderName,
	}); err != nil {
		t.Fatalf("complete fallback job: %v", err)
	}

	rep, err := f.billingSvc.VerifyConservation(ctx)
	if err != nil || !rep.Healthy {
		t.Fatalf("wallet conservation broken: rep=%+v err=%v", rep, err)
	}
}

func TestReconciler_NotFoundWithoutFallbackRefundsFrozenCredits(t *testing.T) {
	t.Parallel()
	const initialCredits = int64(500)
	f := setupPaidOrderFixture(t, initialCredits)
	ctx := context.Background()

	primary := mock.New(mock.Options{
		Name:                    "mock-solo-notfound",
		IsPaid:                  false,
		SubmitAmbiguousFirst:    1,
		SubmitAmbiguousAccepted: false,
	})
	orch := router.NewOrchestrator(f.gdb, []router.VideoProvider{primary}, router.CircuitConfig{})

	env1, err := f.engineSvc.ClaimJob(ctx, workercontract.ClaimRequest{
		WorkerID:       "worker-1",
		SupportedTypes: []string{f.workerType},
		LeaseSeconds:   60,
	})
	if err != nil || env1 == nil {
		t.Fatalf("claim 1: %v", err)
	}
	_, execErr := orch.Execute(ctx, router.GenerateRequest{
		JobStepID:   env1.JobID,
		WorkspaceID: env1.WorkspaceID,
		NoSpend:     true,
		Inputs:      env1.Inputs,
	}, nil)
	if !errors.Is(execErr, router.ErrSubmissionUnknown) {
		t.Fatalf("expected ErrSubmissionUnknown, got %v", execErr)
	}
	if _, err := f.engineSvc.FailJob(ctx, env1.JobID, workercontract.FailRequest{
		LeaseToken: env1.LeaseToken,
		WorkerID:   "worker-1",
		ErrorCode:  "provider_unknown",
		Message:    execErr.Error(),
		Retryable:  true,
	}); err != nil {
		t.Fatalf("fail 1: %v", err)
	}

	stats, err := orch.ReconcileStuckInvocations(ctx, router.ReconcileOptions{
		GraceAge:    -1,
		WorkspaceID: &f.wsID,
	})
	if err != nil || stats.MarkedNotFound != 1 {
		t.Fatalf("expected MarkedNotFound=1, got stats=%+v err=%v", stats, err)
	}

	// Next worker claims -> no remaining healthy providers -> terminal failure triggers atomic REFUND!
	env2, err := f.engineSvc.ClaimJob(ctx, workercontract.ClaimRequest{
		WorkerID:       "worker-2",
		SupportedTypes: []string{f.workerType},
		LeaseSeconds:   60,
	})
	if err != nil || env2 == nil {
		t.Fatalf("claim 2: env=%v err=%v", env2, err)
	}
	_, execErr2 := orch.Execute(ctx, router.GenerateRequest{
		JobStepID:   env2.JobID,
		WorkspaceID: env2.WorkspaceID,
		NoSpend:     true,
		Inputs:      env2.Inputs,
	}, nil)
	if !errors.Is(execErr2, router.ErrNoHealthyProvider) {
		t.Fatalf("expected ErrNoHealthyProvider when solo provider already reconciled NOT_FOUND, got %v", execErr2)
	}
	step, err := f.engineSvc.FailJob(ctx, env2.JobID, workercontract.FailRequest{
		LeaseToken: env2.LeaseToken,
		WorkerID:   "worker-2",
		ErrorCode:  "no_healthy_provider",
		Message:    execErr2.Error(),
		Retryable:  false, // Terminal: all providers exhausted
	})
	if err != nil || step.Status != engine.JobStatusFailed {
		t.Fatalf("expected terminal FAILED job step, got step=%+v err=%v", step, err)
	}

	detail, err := f.engineSvc.GetOrder(ctx, f.wsID, f.orderID)
	if err != nil || detail.Order.Status != engine.OrderStatusFailedRefunded {
		t.Fatalf("expected FAILED_REFUNDED order, got status=%s err=%v", detail.Order.Status, err)
	}
	w, err := f.billingSvc.GetWallet(ctx, f.wsID)
	if err != nil {
		t.Fatalf("get wallet: %v", err)
	}
	if w.AvailableCredits != initialCredits || w.FrozenCredits != 0 {
		t.Fatalf("expected full refund available=%d frozen=0, got available=%d frozen=%d",
			initialCredits, w.AvailableCredits, w.FrozenCredits)
	}
	rep, err := f.billingSvc.VerifyConservation(ctx)
	if err != nil || !rep.Healthy {
		t.Fatalf("wallet conservation broken after NOT_FOUND refund: rep=%+v err=%v", rep, err)
	}
}

func TestReconciler_10ConcurrentGoroutinesSingleTransitionAndAudit(t *testing.T) {
	t.Parallel()
	gdb, wsID, jobID := openRouterTestDB(t)
	ctx := context.Background()

	primary := mock.New(mock.Options{
		Name:                    "mock-concurrent-reconcile",
		SubmitAmbiguousFirst:    1,
		SubmitAmbiguousAccepted: true,
		CostUSDMicros:           111_000,
	})
	orch := router.NewOrchestrator(gdb, []router.VideoProvider{primary}, router.CircuitConfig{})

	if _, err := orch.Execute(ctx, invocationRequest(wsID, jobID), nil); !errors.Is(err, router.ErrSubmissionUnknown) {
		t.Fatalf("expected ErrSubmissionUnknown, got %v", err)
	}

	const workers = 10
	var (
		totalRecovered atomic.Int32
		totalNotFound  atomic.Int32
		totalUnknown   atomic.Int32
		wg             sync.WaitGroup
		start          = make(chan struct{})
	)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			st, err := orch.ReconcileStuckInvocations(ctx, router.ReconcileOptions{
				GraceAge:    -1,
				BatchSize:   10,
				WorkspaceID: &wsID,
			})
			if err != nil {
				t.Errorf("concurrent reconcile failed: %v", err)
				return
			}
			totalRecovered.Add(int32(st.RecoveredInFlight))
			totalNotFound.Add(int32(st.MarkedNotFound))
			totalUnknown.Add(int32(st.UnknownBackoff))
		}()
	}
	close(start)
	wg.Wait()

	if totalRecovered.Load() != 1 || totalNotFound.Load() != 0 || totalUnknown.Load() != 0 {
		t.Fatalf("expected exactly 1 transition across %d concurrent goroutines, got recovered=%d not_found=%d unknown=%d",
			workers, totalRecovered.Load(), totalNotFound.Load(), totalUnknown.Load())
	}

	var auditCount int64
	if err := gdb.Model(&auth.AuditEvent{}).
		Where("workspace_id = ? AND action = ?", wsID, router.AuditActionReconcileRecoveredInFlight).
		Count(&auditCount).Error; err != nil || auditCount != 1 {
		t.Fatalf("expected exactly 1 audit event (zero duplicates), got count=%d err=%v", auditCount, err)
	}
}

func TestReconciler_10ConcurrentGoroutinesUnknownSingleIncrement(t *testing.T) {
	t.Parallel()
	gdb, wsID, jobID := openRouterTestDB(t)
	ctx := context.Background()
	t.Cleanup(func() {
		_ = gdb.Model(&router.ProviderInvocation{}).Where("workspace_id = ?", wsID).Update("status", router.InvocationStatusFailed).Error
	})

	primary := mock.New(mock.Options{
		Name:                 "mock-concurrent-unknown",
		SubmitAmbiguousFirst: 1,
		ReconcileOutcome:     router.ReconcileOutcomeUnknown,
		ReconcileDetail:      "upstream transient 502",
	})
	orch := router.NewOrchestrator(gdb, []router.VideoProvider{primary}, router.CircuitConfig{})

	if _, err := orch.Execute(ctx, invocationRequest(wsID, jobID), nil); !errors.Is(err, router.ErrSubmissionUnknown) {
		t.Fatalf("expected ErrSubmissionUnknown, got %v", err)
	}

	const workers = 10
	var (
		totalUnknown atomic.Int32
		wg           sync.WaitGroup
		start        = make(chan struct{})
	)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			st, err := orch.ReconcileStuckInvocations(ctx, router.ReconcileOptions{
				GraceAge:    -1,
				BatchSize:   10,
				WorkspaceID: &wsID,
			})
			if err != nil {
				t.Errorf("concurrent unknown reconcile failed: %v", err)
				return
			}
			totalUnknown.Add(int32(st.UnknownBackoff))
		}()
	}
	close(start)
	wg.Wait()

	if totalUnknown.Load() != 1 {
		t.Fatalf("expected exactly 1 UNKNOWN backoff application across %d goroutines, got %d", workers, totalUnknown.Load())
	}
	var inv router.ProviderInvocation
	if err := gdb.Where("job_step_id = ?", jobID).First(&inv).Error; err != nil {
		t.Fatalf("load inv: %v", err)
	}
	if inv.Status != router.InvocationStatusReserving || inv.ReconcileAttempts != 1 {
		t.Fatalf("expected RESERVING with reconcile_attempts=1, got %+v", inv)
	}
}

func TestReconciler_UnknownAndNonReconcilableBackoffAndStuckAttention(t *testing.T) {
	t.Parallel()
	t.Run("unknown_and_empty_found_backoff_to_attention", func(t *testing.T) {
		t.Parallel()
		gdb, wsID, jobID := openRouterTestDB(t)
		ctx := context.Background()
		t.Cleanup(func() {
			// Clean up stuck test invocation so shared dev DB stays clean for unrelated ops health checks.
			_ = gdb.Model(&router.ProviderInvocation{}).Where("workspace_id = ?", wsID).Update("status", router.InvocationStatusFailed).Error
		})

		var callNum atomic.Int32
		p := mock.New(mock.Options{
			Name:                 "mock-unknown-backoff",
			SubmitAmbiguousFirst: 1,
			ReconcileFn: func(_ context.Context, _ string) (router.ReconcileReport, error) {
				switch callNum.Add(1) {
				case 1:
					// Transient upstream timeout error -> UNKNOWN
					return router.ReconcileReport{}, errors.New("upstream 503 timeout")
				case 2:
					// Malformed FOUND with empty ExternalTaskID -> MUST be downgraded to UNKNOWN!
					return router.ReconcileReport{Outcome: router.ReconcileOutcomeFound, ExternalTaskID: "   "}, nil
				default:
					return router.ReconcileReport{Outcome: router.ReconcileOutcomeUnknown, Detail: "still pending"}, nil
				}
			},
		})
		orch := router.NewOrchestrator(gdb, []router.VideoProvider{p}, router.CircuitConfig{})

		if _, err := orch.Execute(ctx, invocationRequest(wsID, jobID), nil); !errors.Is(err, router.ErrSubmissionUnknown) {
			t.Fatalf("expected ErrSubmissionUnknown, got %v", err)
		}

		expectedMinBackoffs := []time.Duration{10 * time.Second, 40 * time.Second, 90 * time.Second}
		for i, minBackoff := range expectedMinBackoffs {
			if i > 0 {
				// Make next_reconcile_at due without sleeping.
				if err := gdb.Model(&router.ProviderInvocation{}).
					Where("job_step_id = ?", jobID).
					Update("next_reconcile_at", time.Now().UTC().Add(-time.Second)).Error; err != nil {
					t.Fatalf("backdate next_reconcile_at: %v", err)
				}
			}

			before := time.Now().UTC()
			st, err := orch.ReconcileStuckInvocations(ctx, router.ReconcileOptions{
				GraceAge:    -1,
				WorkspaceID: &wsID,
			})
			if err != nil {
				t.Fatalf("attempt %d reconcile: %v", i+1, err)
			}
			if st.UnknownBackoff != 1 || st.RecoveredInFlight != 0 || st.MarkedNotFound != 0 {
				t.Fatalf("attempt %d expected UnknownBackoff=1, got %+v", i+1, st)
			}

			var inv router.ProviderInvocation
			if err := gdb.Where("job_step_id = ?", jobID).First(&inv).Error; err != nil {
				t.Fatalf("load inv: %v", err)
			}
			if inv.Status != router.InvocationStatusReserving {
				t.Fatalf("attempt %d must preserve RESERVING, got %s", i+1, inv.Status)
			}
			if inv.ReconcileAttempts != i+1 {
				t.Fatalf("attempt %d expected reconcile_attempts=%d, got %d", i+1, i+1, inv.ReconcileAttempts)
			}
			if inv.NextReconcileAt == nil || inv.NextReconcileAt.Before(before.Add(minBackoff-2*time.Second)) {
				t.Fatalf("attempt %d expected next_reconcile_at >= +%v, got %v (before=%v)", i+1, minBackoff, inv.NextReconcileAt, before)
			}

			// Immediate re-sweep while next_reconcile_at is in the future must NOT touch it.
			stSkip, err := orch.ReconcileStuckInvocations(ctx, router.ReconcileOptions{
				GraceAge:    -1,
				WorkspaceID: &wsID,
			})
			if err != nil || stSkip.Scanned != 0 {
				t.Fatalf("attempt %d immediate re-sweep should scan 0 while backed off, got %+v err=%v", i+1, stSkip, err)
			}
		}

		// After 3 failed attempts, it MUST surface in stuck_invocations_attention (reconcile_attempts >= 3).
		var stuckCount int64
		if err := gdb.Table("provider_invocations").
			Where("workspace_id = ? AND status = 'RESERVING' AND reconcile_attempts >= 3", wsID).
			Count(&stuckCount).Error; err != nil || stuckCount != 1 {
			t.Fatalf("expected 1 stuck attention invocation, got count=%d err=%v", stuckCount, err)
		}
	})

	t.Run("non_reconcilable_provider_treated_as_unknown", func(t *testing.T) {
		t.Parallel()
		gdb, wsID, jobID := openRouterTestDB(t)
		ctx := context.Background()
		t.Cleanup(func() {
			_ = gdb.Model(&router.ProviderInvocation{}).Where("workspace_id = ?", wsID).Update("status", router.InvocationStatusFailed).Error
		})

		// controlledProvider does NOT implement ReconcilableProvider.
		nonRec := &controlledProvider{
			name: "legacy-non-reconcilable",
			submit: func(context.Context, router.GenerateRequest) (router.SubmitResponse, error) {
				return router.SubmitResponse{}, errors.New("network drop")
			},
		}
		orch := router.NewOrchestrator(gdb, []router.VideoProvider{nonRec}, router.CircuitConfig{})
		if _, err := orch.Execute(ctx, invocationRequest(wsID, jobID), nil); !errors.Is(err, router.ErrSubmissionUnknown) {
			t.Fatalf("expected ErrSubmissionUnknown, got %v", err)
		}

		st, err := orch.ReconcileStuckInvocations(ctx, router.ReconcileOptions{
			GraceAge:    -1,
			WorkspaceID: &wsID,
		})
		if err != nil || st.UnknownBackoff != 1 {
			t.Fatalf("expected UnknownBackoff=1 for non-reconcilable provider, got %+v err=%v", st, err)
		}
		var inv router.ProviderInvocation
		if err := gdb.Where("job_step_id = ?", jobID).First(&inv).Error; err != nil {
			t.Fatalf("load inv: %v", err)
		}
		if inv.Status != router.InvocationStatusReserving || inv.ReconcileAttempts != 1 || inv.NextReconcileAt == nil {
			t.Fatalf("unexpected inv state for non-reconcilable provider: %+v", inv)
		}
	})
}

func TestReconciler_RaceTransitionDuringExternalCallDoesNotOverwrite(t *testing.T) {
	t.Parallel()
	for _, targetStatus := range []string{router.InvocationStatusInFlight, router.InvocationStatusSucceeded, router.InvocationStatusFailed} {
		t.Run("raced_to_"+targetStatus, func(t *testing.T) {
			t.Parallel()
			gdb, wsID, jobID := openRouterTestDB(t)
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()

			inReconcile := make(chan struct{})
			releaseReconcile := make(chan struct{})
			releaseOnce := sync.OnceFunc(func() { close(releaseReconcile) })
			defer releaseOnce()

			p := mock.New(mock.Options{
				Name:                 "mock-raced-" + targetStatus,
				SubmitAmbiguousFirst: 1,
				ReconcileFn: func(ctx context.Context, _ string) (router.ReconcileReport, error) {
					close(inReconcile)
					select {
					case <-releaseReconcile:
						// Return NOT_FOUND after another worker already transitioned the row out of RESERVING.
						return router.ReconcileReport{
							Outcome: router.ReconcileOutcomeNotFound,
							Detail:  "stale reconcile response",
						}, nil
					case <-ctx.Done():
						return router.ReconcileReport{}, ctx.Err()
					}
				},
			})
			orch := router.NewOrchestrator(gdb, []router.VideoProvider{p}, router.CircuitConfig{})

			if _, err := orch.Execute(ctx, invocationRequest(wsID, jobID), nil); !errors.Is(err, router.ErrSubmissionUnknown) {
				t.Fatalf("expected ErrSubmissionUnknown, got %v", err)
			}

			type recResult struct {
				stats router.ReconcileStats
				err   error
			}
			done := make(chan recResult, 1)
			go func() {
				st, err := orch.ReconcileStuckInvocations(ctx, router.ReconcileOptions{
					GraceAge:    -1,
					WorkspaceID: &wsID,
				})
				done <- recResult{stats: st, err: err}
			}()

			select {
			case <-inReconcile:
			case <-ctx.Done():
				t.Fatal("reconciler never reached external probe barrier")
			}

			// While external HTTP reconcile call is in flight (DB locks released!),
			// simulate another worker transitioning invocation out of RESERVING!
			wantTaskID := "concurrent-task-" + targetStatus
			if err := gdb.Model(&router.ProviderInvocation{}).
				Where("job_step_id = ?", jobID).
				Updates(map[string]any{
					"status":           targetStatus,
					"external_task_id": wantTaskID,
					"last_error":       "concurrent update",
				}).Error; err != nil {
				t.Fatalf("concurrent update: %v", err)
			}

			releaseOnce()
			var res recResult
			select {
			case res = <-done:
			case <-ctx.Done():
				t.Fatal("reconciler did not finish")
			}
			if res.err != nil {
				t.Fatalf("reconciler error: %v", res.err)
			}
			if res.stats.Skipped != 1 || res.stats.MarkedNotFound != 0 || res.stats.RecoveredInFlight != 0 {
				t.Fatalf("expected Skipped=1 without overwrite, got %+v", res.stats)
			}

			var inv router.ProviderInvocation
			if err := gdb.Where("job_step_id = ?", jobID).First(&inv).Error; err != nil {
				t.Fatalf("reload inv: %v", err)
			}
			if inv.Status != targetStatus || inv.ExternalTaskID != wantTaskID || inv.ReconciledAt != nil {
				t.Fatalf("SECURITY/CONSISTENCY VIOLATION: reconciler overwrote concurrent %s state: %+v", targetStatus, inv)
			}

			var auditCount int64
			if err := gdb.Model(&auth.AuditEvent{}).
				Where("workspace_id = ? AND action IN ?", wsID, []string{
					router.AuditActionReconcileRecoveredInFlight,
					router.AuditActionReconcileMarkedNotFound,
				}).
				Count(&auditCount).Error; err != nil || auditCount != 0 {
				t.Fatalf("expected 0 audit events on skipped race, got count=%d err=%v", auditCount, err)
			}
		})
	}
}

func TestReconciler_RespectsGraceAgeDefault(t *testing.T) {
	t.Parallel()
	gdb, wsID, jobID := openRouterTestDB(t)
	ctx := context.Background()
	t.Cleanup(func() {
		_ = gdb.Model(&router.ProviderInvocation{}).Where("workspace_id = ?", wsID).Update("status", router.InvocationStatusFailed).Error
	})

	p := mock.New(mock.Options{
		Name:                    "mock-grace-age",
		SubmitAmbiguousFirst:    1,
		SubmitAmbiguousAccepted: true,
	})
	orch := router.NewOrchestrator(gdb, []router.VideoProvider{p}, router.CircuitConfig{})
	if _, err := orch.Execute(ctx, invocationRequest(wsID, jobID), nil); !errors.Is(err, router.ErrSubmissionUnknown) {
		t.Fatalf("expected ErrSubmissionUnknown, got %v", err)
	}

	// Default GraceAge (0 -> 60s): newly created invocation must NOT be touched yet.
	st1, err := orch.ReconcileStuckInvocations(ctx, router.ReconcileOptions{
		WorkspaceID: &wsID,
	})
	if err != nil || st1.Scanned != 0 || p.ReconcileCalls() != 0 {
		t.Fatalf("expected 0 scanned within default 60s grace age, got stats=%+v calls=%d err=%v", st1, p.ReconcileCalls(), err)
	}

	// Backdate created_at beyond 60s -> default GraceAge now picks it up and recovers it.
	if err := gdb.Model(&router.ProviderInvocation{}).
		Where("job_step_id = ?", jobID).
		Update("created_at", time.Now().UTC().Add(-65*time.Second)).Error; err != nil {
		t.Fatalf("backdate created_at: %v", err)
	}
	st2, err := orch.ReconcileStuckInvocations(ctx, router.ReconcileOptions{
		WorkspaceID: &wsID,
	})
	if err != nil || st2.RecoveredInFlight != 1 {
		t.Fatalf("expected RecoveredInFlight=1 after 60s grace age, got stats=%+v err=%v", st2, err)
	}
}

func TestReconciler_SkipsActiveRunningLeaseEvenWithZeroGraceAge(t *testing.T) {
	t.Parallel()
	gdb, wsID, jobID := openRouterTestDB(t)
	ctx := context.Background()
	t.Cleanup(func() {
		_ = gdb.Model(&router.ProviderInvocation{}).Where("workspace_id = ?", wsID).Update("status", router.InvocationStatusFailed).Error
	})

	p := mock.New(mock.Options{
		Name:                    "mock-active-lease-guard",
		SubmitAmbiguousFirst:    1,
		SubmitAmbiguousAccepted: false, // Would mark FAILED if probed prematurely!
	})
	orch := router.NewOrchestrator(gdb, []router.VideoProvider{p}, router.CircuitConfig{})
	if _, err := orch.Execute(ctx, invocationRequest(wsID, jobID), nil); !errors.Is(err, router.ErrSubmissionUnknown) {
		t.Fatalf("expected ErrSubmissionUnknown, got %v", err)
	}

	// Simulate an active worker holding an unexpired RUNNING lease on job_steps.
	futureLease := time.Now().UTC().Add(90 * time.Second)
	if err := gdb.Table("job_steps").Where("id = ?", jobID).Updates(map[string]any{
		"status":           "RUNNING",
		"leased_by":        "live-worker-1",
		"lease_expires_at": futureLease,
	}).Error; err != nil {
		t.Fatalf("set active running lease: %v", err)
	}

	// Even with GraceAge=-1 (manual grace_age_seconds=0), reconciler MUST NOT probe or mutate!
	st1, err := orch.ReconcileStuckInvocations(ctx, router.ReconcileOptions{
		GraceAge:    -1,
		WorkspaceID: &wsID,
	})
	if err != nil {
		t.Fatalf("reconcile while RUNNING: %v", err)
	}
	if st1.Scanned != 0 || st1.MarkedNotFound != 0 || st1.RecoveredInFlight != 0 || p.ReconcileCalls() != 0 {
		t.Fatalf("SECURITY/BILLING VIOLATION: reconciler touched active RUNNING lease: stats=%+v calls=%d", st1, p.ReconcileCalls())
	}

	// Also verify Phase 2 & Phase 4 guard if job becomes RUNNING mid-sweep after Phase 1 scan.
	pastLease := time.Now().UTC().Add(-10 * time.Second)
	pastClaim := time.Now().UTC().Add(-10 * time.Second)
	if err := gdb.Table("job_steps").Where("id = ?", jobID).Update("lease_expires_at", pastLease).Error; err != nil {
		t.Fatalf("expire lease: %v", err)
	}
	if err := gdb.Model(&router.ProviderInvocation{}).Where("job_step_id = ?", jobID).Update("claim_expires_at", pastClaim).Error; err != nil {
		t.Fatalf("expire claim: %v", err)
	}

	// Once both lease_expires_at and claim_expires_at are expired, reconciler safely resolves NOT_FOUND.
	st2, err := orch.ReconcileStuckInvocations(ctx, router.ReconcileOptions{
		GraceAge:    -1,
		WorkspaceID: &wsID,
	})
	if err != nil || st2.MarkedNotFound != 1 || p.ReconcileCalls() != 1 {
		t.Fatalf("expected MarkedNotFound=1 once lease expired, got stats=%+v calls=%d err=%v", st2, p.ReconcileCalls(), err)
	}
}

func TestReconciler_FailJobHoldsUnresolvedReservingBeyondMaxAttemptsUntilReconciled(t *testing.T) {
	t.Parallel()
	const initialCredits = int64(500)

	t.Run("holds_until_FOUND_then_settles", func(t *testing.T) {
		t.Parallel()
		f := setupPaidOrderFixture(t, initialCredits)
		ctx := context.Background()

		// Use default 2s RetryBackoffBase and default 75s ReconcileHoldDelay to reproduce P1-2.
		catSvc := catalog.NewService(f.gdb)
		engSvc := engine.NewService(engine.Deps{
			DB:      f.gdb,
			Catalog: catSvc,
			Billing: f.billingSvc,
			NoSpend: true,
		})

		primary := mock.New(mock.Options{
			Name:                    "mock-p1-2-found",
			PollSteps:               1,
			StepDelay:               0,
			SubmitAmbiguousFirst:    1,
			SubmitAmbiguousAccepted: true,
		})
		orch := router.NewOrchestrator(f.gdb, []router.VideoProvider{primary}, router.CircuitConfig{
			PollInterval:  1 * time.Millisecond,
			MaxPollRounds: 10,
		})

		// Simulate 4 repeated worker attempts hitting ErrSubmissionUnknown (exceeding MaxAttempts=3!).
		for attempt := 1; attempt <= 4; attempt++ {
			if attempt > 1 {
				// Fast-forward available_at so we don't sleep 75s in unit test.
				if err := f.gdb.Table("job_steps").Where("id = ?", f.jobID).Update("available_at", time.Now().UTC().Add(-time.Second)).Error; err != nil {
					t.Fatalf("fast-forward available_at: %v", err)
				}
			}
			env, err := engSvc.ClaimJob(ctx, workercontract.ClaimRequest{
				WorkerID:       fmt.Sprintf("worker-hold-%d", attempt),
				SupportedTypes: []string{f.workerType},
				LeaseSeconds:   60,
			})
			if err != nil || env == nil {
				t.Fatalf("attempt %d claim: env=%v err=%v", attempt, env, err)
			}
			_, execErr := orch.Execute(ctx, router.GenerateRequest{
				JobStepID:   env.JobID,
				WorkspaceID: env.WorkspaceID,
				LineSlug:    env.LineSlug,
				Mode:        env.Mode,
				Aspect:      env.Aspect,
				NoSpend:     true,
				Inputs:      env.Inputs,
			}, nil)
			if !errors.Is(execErr, router.ErrSubmissionUnknown) {
				t.Fatalf("attempt %d expected ErrSubmissionUnknown, got %v", attempt, execErr)
			}
			jobAfter, err := engSvc.FailJob(ctx, env.JobID, workercontract.FailRequest{
				LeaseToken: env.LeaseToken,
				WorkerID:   fmt.Sprintf("worker-hold-%d", attempt),
				ErrorCode:  "provider_unknown",
				Message:    execErr.Error(),
				Retryable:  true,
			})
			if err != nil {
				t.Fatalf("attempt %d FailJob: %v", attempt, err)
			}
			if jobAfter.Status != engine.JobStatusQueued {
				t.Fatalf("P1-2 VIOLATION: attempt %d prematurely terminated job with unresolved RESERVING invocation: status=%s", attempt, jobAfter.Status)
			}
			// Verify hold delay pushed available_at past 60s GraceAge (default 75s).
			if time.Until(jobAfter.AvailableAt) < 60*time.Second {
				t.Fatalf("expected reconcile hold delay >= 60s, got available_at in %s", time.Until(jobAfter.AvailableAt))
			}
		}

		// Wallet credits MUST still be frozen (NOT prematurely refunded!).
		wHeld, err := f.billingSvc.GetWallet(ctx, f.wsID)
		if err != nil {
			t.Fatalf("get wallet while held: %v", err)
		}
		if wHeld.FrozenCredits != f.quoteCreds || wHeld.AvailableCredits != initialCredits-f.quoteCreds {
			t.Fatalf("P1-2 VIOLATION: credits were prematurely refunded while RESERVING: %+v", wHeld)
		}

		// Reconciler now resolves FOUND -> wakes job_steps.available_at=now -> worker completes and settles!
		st, err := orch.ReconcileStuckInvocations(ctx, router.ReconcileOptions{
			GraceAge:    -1,
			WorkspaceID: &f.wsID,
		})
		if err != nil || st.RecoveredInFlight != 1 {
			t.Fatalf("expected RecoveredInFlight=1, got stats=%+v err=%v", st, err)
		}

		env2, err := engSvc.ClaimJob(ctx, workercontract.ClaimRequest{
			WorkerID:       "worker-resume",
			SupportedTypes: []string{f.workerType},
			LeaseSeconds:   60,
		})
		if err != nil || env2 == nil {
			t.Fatalf("claim resumed job: env=%v err=%v", env2, err)
		}
		res, err := orch.Execute(ctx, router.GenerateRequest{
			JobStepID:   env2.JobID,
			WorkspaceID: env2.WorkspaceID,
			LineSlug:    env2.LineSlug,
			Mode:        env2.Mode,
			Aspect:      env2.Aspect,
			NoSpend:     true,
			Inputs:      env2.Inputs,
		}, nil)
		if err != nil || !res.ResumedInFlight {
			t.Fatalf("expected resumed execution success, got res=%+v err=%v", res, err)
		}
		if _, err := engSvc.CompleteJob(ctx, env2.JobID, workercontract.CompleteRequest{
			LeaseToken:         env2.LeaseToken,
			WorkerID:           "worker-resume",
			VideoStorageKey:    env2.OutputTargets.VideoStorageKey,
			ManifestStorageKey: env2.OutputTargets.ManifestStorageKey,
			ProviderName:       res.ProviderName,
		}); err != nil {
			t.Fatalf("complete resumed job: %v", err)
		}

		wFinal, err := f.billingSvc.GetWallet(ctx, f.wsID)
		if err != nil {
			t.Fatalf("get final wallet: %v", err)
		}
		if wFinal.FrozenCredits != 0 || wFinal.AvailableCredits != initialCredits-f.quoteCreds {
			t.Fatalf("expected settled credits (avail=%d frozen=0), got %+v", initialCredits-f.quoteCreds, wFinal)
		}
	})

	t.Run("refunds_cleanly_after_NOT_FOUND_removes_unresolved_invocation", func(t *testing.T) {
		t.Parallel()
		f := setupPaidOrderFixture(t, initialCredits)
		ctx := context.Background()

		catSvc := catalog.NewService(f.gdb)
		engSvc := engine.NewService(engine.Deps{
			DB:               f.gdb,
			Catalog:          catSvc,
			Billing:          f.billingSvc,
			NoSpend:          true,
			RetryBackoffBase: -1,
		})

		primary := mock.New(mock.Options{
			Name:                    "mock-p1-2-notfound",
			SubmitAmbiguousFirst:    1,
			SubmitAmbiguousAccepted: false,
		})
		orch := router.NewOrchestrator(f.gdb, []router.VideoProvider{primary}, router.CircuitConfig{})

		// Claim & fail once -> held because RESERVING exists.
		env1, err := engSvc.ClaimJob(ctx, workercontract.ClaimRequest{
			WorkerID:       "worker-nf-1",
			SupportedTypes: []string{f.workerType},
			LeaseSeconds:   60,
		})
		if err != nil || env1 == nil {
			t.Fatalf("claim 1: %v", err)
		}
		if _, err := orch.Execute(ctx, router.GenerateRequest{
			JobStepID: env1.JobID, WorkspaceID: env1.WorkspaceID, NoSpend: true, Inputs: env1.Inputs,
		}, nil); !errors.Is(err, router.ErrSubmissionUnknown) {
			t.Fatalf("expected ErrSubmissionUnknown, got %v", err)
		}
		if _, err := engSvc.FailJob(ctx, env1.JobID, workercontract.FailRequest{
			LeaseToken: env1.LeaseToken, WorkerID: "worker-nf-1", ErrorCode: "provider_unknown", Message: "timeout", Retryable: false,
		}); err != nil {
			t.Fatalf("FailJob 1: %v", err)
		}

		// Reconcile marks invocation FAILED (NOT_FOUND) and wakes job_step immediately.
		st, err := orch.ReconcileStuckInvocations(ctx, router.ReconcileOptions{
			GraceAge:    -1,
			WorkspaceID: &f.wsID,
		})
		if err != nil || st.MarkedNotFound != 1 {
			t.Fatalf("expected MarkedNotFound=1, got %+v err=%v", st, err)
		}

		// Now zero unresolved invocations exist -> terminal failure cleanly refunds credits!
		env2, err := engSvc.ClaimJob(ctx, workercontract.ClaimRequest{
			WorkerID:       "worker-nf-2",
			SupportedTypes: []string{f.workerType},
			LeaseSeconds:   60,
		})
		if err != nil || env2 == nil {
			t.Fatalf("claim 2: %v", err)
		}
		jobDone, err := engSvc.FailJob(ctx, env2.JobID, workercontract.FailRequest{
			LeaseToken: env2.LeaseToken, WorkerID: "worker-nf-2", ErrorCode: "no_healthy_provider", Message: "all providers failed", Retryable: false,
		})
		if err != nil {
			t.Fatalf("FailJob 2: %v", err)
		}
		if jobDone.Status != engine.JobStatusFailed {
			t.Fatalf("expected terminal FAILED after NOT_FOUND, got %s", jobDone.Status)
		}
		wFinal, err := f.billingSvc.GetWallet(ctx, f.wsID)
		if err != nil {
			t.Fatalf("get final wallet: %v", err)
		}
		if wFinal.AvailableCredits != initialCredits || wFinal.FrozenCredits != 0 {
			t.Fatalf("expected full refund (avail=%d frozen=0), got %+v", initialCredits, wFinal)
		}
	})
}
