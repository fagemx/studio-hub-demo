package engine_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"golang.org/x/crypto/bcrypt"
	"gorm.io/gorm"

	"github.com/studio-hub/studio-hub/internal/auth"
	"github.com/studio-hub/studio-hub/internal/billing"
	"github.com/studio-hub/studio-hub/internal/catalog"
	"github.com/studio-hub/studio-hub/internal/db"
	"github.com/studio-hub/studio-hub/internal/engine"
	"github.com/studio-hub/studio-hub/internal/realtime"
	"github.com/studio-hub/studio-hub/pkg/workercontract"
)

type testHarness struct {
	gdb     *gorm.DB
	auth    *auth.Service
	billing *billing.Service
	catalog *catalog.Service
	engine  *engine.Service
	broker  *realtime.Broker
}

func newHarness(t *testing.T) *testHarness {
	t.Helper()
	dsn := os.Getenv("STUDIO_DATABASE_URL")
	if dsn == "" {
		dsn = "postgres://studio:studio_dev_password@127.0.0.1:15432/studio_hub?sslmode=disable"
	}
	ctx := context.Background()
	gdb, err := db.Open(ctx, dsn)
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	if _, err := db.Migrate(ctx, gdb); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	t.Cleanup(func() { _ = db.Close(gdb) })

	catSvc := catalog.NewService(gdb)
	if err := catSvc.SeedDefaults(ctx); err != nil {
		t.Fatalf("seed catalog: %v", err)
	}
	billSvc := billing.NewService(gdb)
	broker := realtime.NewBroker(nil)
	engSvc := engine.NewService(engine.Deps{
		DB:               gdb,
		Catalog:          catSvc,
		Billing:          billSvc,
		Broker:           broker,
		NoSpend:          true,
		RetryBackoffBase: -1, // Immediate retry for deterministic unit tests; backoff has its own test below.
	})
	return &testHarness{
		gdb:     gdb,
		auth:    auth.NewService(gdb).WithBcryptCost(bcrypt.MinCost),
		billing: billSvc,
		catalog: catSvc,
		engine:  engSvc,
		broker:  broker,
	}
}

func (h *testHarness) createUser(t *testing.T, credits int64) (uuid.UUID, uuid.UUID) {
	t.Helper()
	ctx := context.Background()
	reg, err := h.auth.Register(ctx, auth.RegisterInput{
		Email:    fmt.Sprintf("eng-%s@example.test", uuid.NewString()),
		Password: "engine-password-123",
	})
	if err != nil {
		t.Fatalf("register: %v", err)
	}
	if credits > 0 {
		if _, err := h.billing.TopUp(ctx, billing.TopUpInput{
			WorkspaceID:    reg.Workspace.ID,
			Credits:        credits,
			IdempotencyKey: "topup-" + uuid.NewString(),
		}); err != nil {
			t.Fatalf("topup: %v", err)
		}
	}
	return reg.User.ID, reg.Workspace.ID
}

func (h *testHarness) insertTestLine(t *testing.T, slug, name, category, workerType, inputSchema, pricingRule string) {
	t.Helper()
	if err := h.gdb.Exec(`
		INSERT INTO studio_lines (slug, name, category, worker_type, supported_aspects, input_schema_json, pricing_rule_json, pricing_version, active)
		VALUES (?, ?, ?, ?, '["9:16"]'::jsonb, ?::jsonb, ?::jsonb, 1, TRUE)
	`, slug, name, category, workerType, inputSchema, pricingRule).Error; err != nil {
		t.Fatalf("insert test line %s: %v", slug, err)
	}
	t.Cleanup(func() {
		_ = h.gdb.Exec("DELETE FROM orders WHERE line_slug = ?", slug).Error
		_ = h.gdb.Exec("DELETE FROM studio_lines WHERE slug = ?", slug).Error
	})
}

func TestPriorityIsolation_PaidRenderJumpsAheadOfFreePreview(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	ctx := context.Background()

	// Use unique worker_type to isolate from other tests' queued jobs.
	customLineSlug := "priority-test-" + uuid.NewString()[:8]
	customWorkerType := "wt_" + uuid.NewString()[:8]
	h.insertTestLine(
		t,
		customLineSlug,
		"Priority Test Line",
		"meme",
		customWorkerType,
		`{"required":["script_or_topic"]}`,
		`{"base_credits":10,"per_second_credits":0,"default_seconds":15,"margin_multiplier":1}`,
	)

	userA, wsA := h.createUser(t, 0)
	userB, wsB := h.createUser(t, 100)

	// 1. Order B finishes preview and gets ready to approve spend.
	ordB, err := h.engine.CreateOrder(ctx, engine.CreateOrderInput{
		WorkspaceID: wsB, UserID: userB, LineSlug: customLineSlug, Aspect: "9:16",
		Inputs: map[string]any{"script_or_topic": "paid urgent order"},
	})
	if err != nil {
		t.Fatalf("create ordB: %v", err)
	}
	if _, err := h.engine.RequestPreview(ctx, wsB, ordB.Order.ID); err != nil {
		t.Fatalf("preview ordB: %v", err)
	}
	envPrevB, err := h.engine.ClaimJob(ctx, workercontract.ClaimRequest{WorkerID: "w-prep", SupportedTypes: []string{customWorkerType}})
	if err != nil || envPrevB == nil {
		t.Fatalf("claim preview B: %v", err)
	}
	donePrevB, err := h.engine.CompleteJob(ctx, envPrevB.JobID, workercontract.CompleteRequest{ManifestStorageKey: envPrevB.OutputTargets.ManifestStorageKey, LeaseToken: envPrevB.LeaseToken,
		WorkerID: "w-prep", VideoStorageKey: envPrevB.OutputTargets.VideoStorageKey,
	})
	if err != nil {
		t.Fatalf("complete preview B: %v", err)
	}

	// 2. Free user A queues a free preview FIRST (priority=10).
	ordA, err := h.engine.CreateOrder(ctx, engine.CreateOrderInput{
		WorkspaceID: wsA, UserID: userA, LineSlug: customLineSlug, Aspect: "9:16",
		Inputs: map[string]any{"script_or_topic": "free preview first"},
	})
	if err != nil {
		t.Fatalf("create ordA: %v", err)
	}
	if _, err := h.engine.RequestPreview(ctx, wsA, ordA.Order.ID); err != nil {
		t.Fatalf("preview ordA: %v", err)
	}

	// 3. Paid user B confirms spend AFTER user A (priority=100).
	if _, err := h.engine.ApproveSpend(ctx, engine.ApproveSpendInput{
		WorkspaceID:    wsB,
		OrderID:        ordB.Order.ID,
		QuoteHash:      donePrevB.CurrentRevision.QuoteHash,
		IdempotencyKey: "approve-b-" + uuid.NewString(),
	}); err != nil {
		t.Fatalf("approve ordB: %v", err)
	}

	// 4. Next ClaimJob MUST pick Paid Order B (priority=100) ahead of Free Order A (priority=10)!
	firstClaim, err := h.engine.ClaimJob(ctx, workercontract.ClaimRequest{WorkerID: "w-main", SupportedTypes: []string{customWorkerType}})
	if err != nil || firstClaim == nil {
		t.Fatalf("first claim failed: %v", err)
	}
	if firstClaim.OrderID != ordB.Order.ID || firstClaim.Priority != workercontract.PriorityPaidCritical {
		t.Fatalf("expected paid order B (priority 100) first, got order=%s priority=%d", firstClaim.OrderID, firstClaim.Priority)
	}

	secondClaim, err := h.engine.ClaimJob(ctx, workercontract.ClaimRequest{WorkerID: "w-main", SupportedTypes: []string{customWorkerType}})
	if err != nil || secondClaim == nil {
		t.Fatalf("second claim failed: %v", err)
	}
	if secondClaim.OrderID != ordA.Order.ID || secondClaim.Priority != workercontract.PriorityFreePreview {
		t.Fatalf("expected free order A (priority 10) second, got order=%s priority=%d", secondClaim.OrderID, secondClaim.Priority)
	}
}

func TestFreePreviewQuota_ConcurrencyAndDailyCap(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	ctx := context.Background()
	userID, wsID := h.createUser(t, 0)

	// Set workspace daily_free_quota = 2
	if err := h.gdb.Exec("UPDATE workspaces SET daily_free_quota = 2 WHERE id = ?", wsID).Error; err != nil {
		t.Fatalf("set quota: %v", err)
	}

	customSlug := "quota-line-" + uuid.NewString()[:8]
	customWT := "wt_q_" + uuid.NewString()[:8]
	h.insertTestLine(
		t,
		customSlug,
		"Quota Line",
		"meme",
		customWT,
		`{"required":["script_or_topic"]}`,
		`{"base_credits":5,"per_second_credits":0,"default_seconds":10,"margin_multiplier":1}`,
	)

	mkOrder := func(topic string) uuid.UUID {
		d, err := h.engine.CreateOrder(ctx, engine.CreateOrderInput{
			WorkspaceID: wsID, UserID: userID, LineSlug: customSlug, Aspect: "9:16",
			Inputs: map[string]any{"script_or_topic": topic},
		})
		if err != nil {
			t.Fatalf("create order: %v", err)
		}
		return d.Order.ID
	}

	o1, o2, o3 := mkOrder("p1"), mkOrder("p2"), mkOrder("p3")
	if _, err := h.engine.RequestPreview(ctx, wsID, o1); err != nil {
		t.Fatalf("preview 1: %v", err)
	}
	// Concurrent 2nd preview while 1st is active MUST be blocked.
	if _, err := h.engine.RequestPreview(ctx, wsID, o2); !errors.Is(err, engine.ErrFreePreviewInProgress) {
		t.Fatalf("expected ErrFreePreviewInProgress, got %v", err)
	}

	// Finish preview 1 and preview 2.
	for _, wantOrder := range []uuid.UUID{o1, o2} {
		if wantOrder == o2 {
			if _, err := h.engine.RequestPreview(ctx, wsID, o2); err != nil {
				t.Fatalf("preview 2 after 1 finished: %v", err)
			}
		}
		env, err := h.engine.ClaimJob(ctx, workercontract.ClaimRequest{WorkerID: "w-q", SupportedTypes: []string{customWT}})
		if err != nil || env == nil {
			t.Fatalf("claim: %v", err)
		}
		if _, err := h.engine.CompleteJob(ctx, env.JobID, workercontract.CompleteRequest{ManifestStorageKey: env.OutputTargets.ManifestStorageKey, LeaseToken: env.LeaseToken,
			WorkerID: "w-q", VideoStorageKey: env.OutputTargets.VideoStorageKey,
		}); err != nil {
			t.Fatalf("complete: %v", err)
		}
	}

	// 3rd preview same day MUST hit daily cap.
	if _, err := h.engine.RequestPreview(ctx, wsID, o3); !errors.Is(err, engine.ErrDailyFreeQuotaReached) {
		t.Fatalf("expected ErrDailyFreeQuotaReached, got %v", err)
	}
}

func TestReaper_RequeuesCrashedWorkerThenAutoRefundsOnExhaustion(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	ctx := context.Background()
	userID, wsID := h.createUser(t, 100)

	customSlug := "reaper-line-" + uuid.NewString()[:8]
	customWT := "wt_r_" + uuid.NewString()[:8]
	h.insertTestLine(
		t,
		customSlug,
		"Reaper Line",
		"ecom",
		customWT,
		`{"required":["product_name"]}`,
		`{"base_credits":30,"per_second_credits":0,"default_seconds":15,"margin_multiplier":1}`,
	)

	ord, err := h.engine.CreateOrder(ctx, engine.CreateOrderInput{
		WorkspaceID: wsID, UserID: userID, LineSlug: customSlug, Aspect: "9:16",
		Inputs: map[string]any{"product_name": "Serum"},
	})
	if err != nil {
		t.Fatalf("create order: %v", err)
	}
	if _, err := h.engine.RequestPreview(ctx, wsID, ord.Order.ID); err != nil {
		t.Fatalf("preview: %v", err)
	}
	prevEnv, _ := h.engine.ClaimJob(ctx, workercontract.ClaimRequest{WorkerID: "w-p", SupportedTypes: []string{customWT}})
	prevDone, err := h.engine.CompleteJob(ctx, prevEnv.JobID, workercontract.CompleteRequest{ManifestStorageKey: prevEnv.OutputTargets.ManifestStorageKey, LeaseToken: prevEnv.LeaseToken,
		WorkerID: "w-p", VideoStorageKey: prevEnv.OutputTargets.VideoStorageKey,
	})
	if err != nil {
		t.Fatalf("complete preview: %v", err)
	}

	approved, err := h.engine.ApproveSpend(ctx, engine.ApproveSpendInput{
		WorkspaceID:    wsID,
		OrderID:        ord.Order.ID,
		QuoteHash:      prevDone.CurrentRevision.QuoteHash,
		IdempotencyKey: "approve-reaper-" + uuid.NewString(),
	})
	if err != nil {
		t.Fatalf("approve spend: %v", err)
	}
	wAfterApprove, _ := h.billing.GetWallet(ctx, wsID)
	if wAfterApprove.AvailableCredits != 70 || wAfterApprove.FrozenCredits != 30 {
		t.Fatalf("expected available=70 frozen=30, got %+v", wAfterApprove)
	}

	// Crash worker across all 3 attempts (max_attempts=3): attempts 1 & 2 requeue, attempt 3 auto-refunds!
	for attempt := 1; attempt <= 3; attempt++ {
		env, err := h.engine.ClaimJob(ctx, workercontract.ClaimRequest{
			WorkerID:       fmt.Sprintf("crashing-worker-%d", attempt),
			SupportedTypes: []string{customWT},
		})
		if err != nil || env == nil {
			t.Fatalf("attempt %d claim failed: %v", attempt, err)
		}
		// Force lease expiration in PostgreSQL to simulate dead worker.
		expiredAt := time.Now().UTC().Add(-10 * time.Second)
		if err := h.gdb.Exec("UPDATE job_steps SET lease_expires_at = ? WHERE id = ?", expiredAt, approved.Job.ID).Error; err != nil {
			t.Fatalf("backdate lease: %v", err)
		}
		rep, err := h.engine.ReapExpiredLeases(ctx, 10, customWT)
		if err != nil {
			t.Fatalf("reap attempt %d: %v", attempt, err)
		}
		if attempt < 3 && rep.Requeued < 1 {
			t.Fatalf("attempt %d expected requeue, got %+v", attempt, rep)
		}
		if attempt == 3 && rep.Refunded < 1 {
			t.Fatalf("attempt 3 expected auto-refund, got %+v", rep)
		}
	}

	// Verify order is FAILED_REFUNDED and ALL 30 credits returned to available!
	finalOrd, err := h.engine.GetOrder(ctx, wsID, ord.Order.ID)
	if err != nil {
		t.Fatalf("get final order: %v", err)
	}
	if finalOrd.Order.Status != engine.OrderStatusFailedRefunded {
		t.Fatalf("expected FAILED_REFUNDED, got %s", finalOrd.Order.Status)
	}
	wFinal, _ := h.billing.GetWallet(ctx, wsID)
	if wFinal.AvailableCredits != 100 || wFinal.FrozenCredits != 0 {
		t.Fatalf("expected full auto-refund (available=100, frozen=0), got %+v", wFinal)
	}

	// CreateRevision on FAILED_REFUNDED order allows clean reshoot/retry preserving rev 1 history!
	rev2, err := h.engine.CreateRevision(ctx, engine.CreateRevisionInput{
		WorkspaceID: wsID,
		OrderID:     ord.Order.ID,
		Kind:        engine.RevisionKindReshoot,
		Inputs:      map[string]any{"product_name": "Serum v2"},
	})
	if err != nil {
		t.Fatalf("create revision 2: %v", err)
	}
	if rev2.CurrentRevision.RevNo != 2 || rev2.Order.Status != engine.OrderStatusDraft {
		t.Fatalf("unexpected rev 2: %+v", rev2)
	}
}

func TestBackoff_ExponentialScheduleAndJobPrune(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	ctx := context.Background()
	userID, wsID := h.createUser(t, 0)

	// Dedicated engine instance with real 150ms polynomial backoff (attempt 1 -> ~150ms +-10%).
	backoffEng := engine.NewService(engine.Deps{
		DB:               h.gdb,
		Catalog:          h.catalog,
		Billing:          h.billing,
		NoSpend:          true,
		RetryBackoffBase: 150 * time.Millisecond,
	})

	customSlug := "backoff-line-" + uuid.NewString()[:8]
	customWT := "wt_b_" + uuid.NewString()[:8]
	h.insertTestLine(
		t,
		customSlug,
		"Backoff Line",
		"meme",
		customWT,
		`{"required":["script_or_topic"]}`,
		`{"base_credits":5,"per_second_credits":0,"default_seconds":10,"margin_multiplier":1}`,
	)

	ord, err := backoffEng.CreateOrder(ctx, engine.CreateOrderInput{
		WorkspaceID: wsID, UserID: userID, LineSlug: customSlug, Aspect: "9:16",
		Inputs: map[string]any{"script_or_topic": "retry backoff test"},
	})
	if err != nil {
		t.Fatalf("create order: %v", err)
	}
	if _, err := backoffEng.RequestPreview(ctx, wsID, ord.Order.ID); err != nil {
		t.Fatalf("request preview: %v", err)
	}

	env1, err := backoffEng.ClaimJob(ctx, workercontract.ClaimRequest{WorkerID: "w-b", SupportedTypes: []string{customWT}})
	if err != nil || env1 == nil {
		t.Fatalf("claim 1 failed: %v", err)
	}
	// Fail retryably -> job must be scheduled in the future (available_at > NOW()).
	if _, err := backoffEng.FailJob(ctx, env1.JobID, workercontract.FailRequest{LeaseToken: env1.LeaseToken,
		WorkerID: "w-b", ErrorCode: "upstream_503", Message: "transient outage", Retryable: true,
	}); err != nil {
		t.Fatalf("fail job: %v", err)
	}

	// Immediate claim MUST return nil because backoff window has not elapsed yet!
	earlyEnv, err := backoffEng.ClaimJob(ctx, workercontract.ClaimRequest{WorkerID: "w-b", SupportedTypes: []string{customWT}})
	if err != nil {
		t.Fatalf("early claim err: %v", err)
	}
	if earlyEnv != nil {
		t.Fatalf("expected nil claim during backoff window, got job %s", earlyEnv.JobID)
	}

	// After 250ms (> 150ms * 1.1), claim MUST succeed!
	time.Sleep(250 * time.Millisecond)
	env2, err := backoffEng.ClaimJob(ctx, workercontract.ClaimRequest{WorkerID: "w-b", SupportedTypes: []string{customWT}})
	if err != nil || env2 == nil || env2.JobID != env1.JobID {
		t.Fatalf("expected job to be claimable after backoff, got env=%+v err=%v", env2, err)
	}
	if _, err := backoffEng.CompleteJob(ctx, env2.JobID, workercontract.CompleteRequest{ManifestStorageKey: env2.OutputTargets.ManifestStorageKey, LeaseToken: env2.LeaseToken,
		WorkerID: "w-b", VideoStorageKey: env2.OutputTargets.VideoStorageKey,
	}); err != nil {
		t.Fatalf("complete job: %v", err)
	}

	// Backdate completed_at to verify River-style PruneCompletedJobs cleans old terminal rows.
	oldTime := time.Now().UTC().Add(-10 * 24 * time.Hour)
	if err := h.gdb.Exec("UPDATE job_steps SET completed_at = ? WHERE id = ?", oldTime, env2.JobID).Error; err != nil {
		t.Fatalf("backdate completed_at: %v", err)
	}
	pruned, err := backoffEng.PruneCompletedJobs(ctx, 7*24*time.Hour, 50)
	if err != nil || pruned < 1 {
		t.Fatalf("expected >=1 pruned terminal job, got pruned=%d err=%v", pruned, err)
	}
}
