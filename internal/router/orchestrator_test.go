package router_test

import (
	"context"
	"encoding/json"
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
	"github.com/studio-hub/studio-hub/internal/router"
	"github.com/studio-hub/studio-hub/internal/router/mock"
)

func openRouterTestDB(t *testing.T) (*gorm.DB, uuid.UUID, uuid.UUID) {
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

	cat := catalog.NewService(gdb)
	if err := cat.SeedDefaults(ctx); err != nil {
		t.Fatalf("seed catalog: %v", err)
	}
	reg, err := auth.NewService(gdb).WithBcryptCost(bcrypt.MinCost).Register(ctx, auth.RegisterInput{
		Email:    fmt.Sprintf("router-%s@example.test", uuid.NewString()),
		Password: "router-password-123",
	})
	if err != nil {
		t.Fatalf("register: %v", err)
	}

	eng := engine.NewService(engine.Deps{
		DB:      gdb,
		Catalog: cat,
		Billing: billing.NewService(gdb),
		NoSpend: true,
	})
	ord, err := eng.CreateOrder(ctx, engine.CreateOrderInput{
		WorkspaceID:  reg.Workspace.ID,
		UserID:       reg.User.ID,
		TemplateSlug: "ecom-3sec-hook-showcase",
	})
	if err != nil {
		t.Fatalf("create order: %v", err)
	}
	job, err := eng.RequestPreview(ctx, reg.Workspace.ID, ord.Order.ID)
	if err != nil {
		t.Fatalf("request preview: %v", err)
	}
	if err := gdb.Model(&engine.JobStep{}).Where("id = ?", job.ID).
		Update("worker_type", "router-test:"+uuid.NewString()).Error; err != nil {
		t.Fatalf("isolate router test queue: %v", err)
	}
	return gdb, reg.Workspace.ID, job.ID
}

func TestOrchestrator_CrashResumeNeverCallsSubmitTwice(t *testing.T) {
	t.Parallel()
	gdb, wsID, jobID := openRouterTestDB(t)

	primary := mock.New(mock.Options{
		Name:          "mock-resumable",
		IsPaid:        false,
		PollSteps:     3,
		StepDelay:     25 * time.Millisecond,
		CostUSDMicros: 250_000,
	})
	orch := router.NewOrchestrator(gdb, []router.VideoProvider{primary}, router.CircuitConfig{
		FailureThreshold: 3,
		Cooldown:         time.Minute,
		PollInterval:     30 * time.Millisecond,
		MaxPollRounds:    10,
	})

	req := router.GenerateRequest{
		JobStepID:   jobID,
		WorkspaceID: wsID,
		LineSlug:    "ecom-short-v1",
		Mode:        "render_final",
		Aspect:      "9:16",
		NoSpend:     true,
		Inputs:      json.RawMessage(`{"product_name":"Test"}`),
	}

	// Attempt 1: deterministically cancel context inside onProgress right after Submit() + 1st poll
	// (simulating worker crash mid-poll with zero timing flakiness under parallel load).
	ctx1, cancel1 := context.WithCancel(context.Background())
	defer cancel1()
	_, err := orch.Execute(ctx1, req, func(pct int, msg string) {
		cancel1()
	})
	if err == nil {
		t.Fatalf("expected context canceled on first attempt")
	}
	if primary.SubmitCalls() != 1 {
		t.Fatalf("expected exactly 1 Submit() call on attempt 1, got %d", primary.SubmitCalls())
	}

	// Verify DB holds IN_FLIGHT external_task_id
	var inv router.ProviderInvocation
	if err := gdb.Where("job_step_id = ? AND provider = ?", jobID, "mock-resumable").First(&inv).Error; err != nil {
		t.Fatalf("load provider_invocation: %v", err)
	}
	if inv.Status != router.InvocationStatusInFlight || inv.ExternalTaskID == "" {
		t.Fatalf("expected IN_FLIGHT invocation with external_task_id, got status=%s task=%q", inv.Status, inv.ExternalTaskID)
	}

	// Attempt 2: fresh worker retries same job_step_id -> MUST resume Poll() without calling Submit() again!
	res, err := orch.Execute(context.Background(), req, nil)
	if err != nil {
		t.Fatalf("attempt 2 execute failed: %v", err)
	}
	if !res.ResumedInFlight {
		t.Fatalf("expected ResumedInFlight=true on attempt 2")
	}
	if primary.SubmitCalls() != 1 {
		t.Fatalf("CRITICAL VIOLATION: Submit() was called %d times instead of 1!", primary.SubmitCalls())
	}
	if len(res.VideoBytes) == 0 || res.ContentType != "video/mp4" {
		t.Fatalf("expected valid video bytes, got len=%d type=%s", len(res.VideoBytes), res.ContentType)
	}
}

func TestOrchestrator_NoSpendBlocksPaidAndFallbackCircuitBreaker(t *testing.T) {
	t.Parallel()
	gdb, wsID, job1 := openRouterTestDB(t)
	_, ws2, job2 := openRouterTestDB(t)
	_, ws3, job3 := openRouterTestDB(t)

	paidProvider := mock.New(mock.Options{
		Name:   "paid-kling-sim",
		IsPaid: true,
	})
	flakyPrimary := mock.New(mock.Options{
		Name:       "mock-broken",
		IsPaid:     false,
		AlwaysFail: true,
	})
	healthyFallback := mock.New(mock.Options{
		Name:          "mock-healthy",
		IsPaid:        false,
		PollSteps:     1,
		CostUSDMicros: 90_000,
	})

	orch := router.NewOrchestrator(gdb, []router.VideoProvider{paidProvider, flakyPrimary, healthyFallback}, router.CircuitConfig{
		FailureThreshold: 2,
		Cooldown:         5 * time.Minute,
		PollInterval:     5 * time.Millisecond,
		MaxPollRounds:    5,
	})

	workspaces := []uuid.UUID{wsID, ws2, ws3}
	for idx, jid := range []uuid.UUID{job1, job2, job3} {
		res, err := orch.Execute(context.Background(), router.GenerateRequest{
			JobStepID:   jid,
			WorkspaceID: workspaces[idx],
			LineSlug:    "ecom-short-v1",
			Mode:        "render_final",
			Aspect:      "9:16",
			NoSpend:     true,
			Inputs:      json.RawMessage(`{}`),
		}, nil)
		if err != nil {
			t.Fatalf("run %d failed: %v", idx+1, err)
		}
		if res.ProviderName != "mock-healthy" {
			t.Fatalf("run %d expected fallback mock-healthy, got %s", idx+1, res.ProviderName)
		}
	}

	// Paid provider must NEVER be called when NoSpend=true.
	if paidProvider.SubmitCalls() != 0 {
		t.Fatalf("paid provider was called %d times while NoSpend=true", paidProvider.SubmitCalls())
	}
	// Circuit breaker threshold=2 -> flakyPrimary called on run 1 & 2, SKIPPED on run 3!
	if flakyPrimary.SubmitCalls() != 2 {
		t.Fatalf("expected circuit breaker to skip flakyPrimary on run 3 (2 calls total), got %d", flakyPrimary.SubmitCalls())
	}
	if healthyFallback.SubmitCalls() != 3 {
		t.Fatalf("expected healthyFallback to serve all 3 runs, got %d", healthyFallback.SubmitCalls())
	}

	// Verify paid-only chain returns ErrNoHealthyProvider wrapping ErrPaidProviderBlockedNoSpend
	paidOnlyOrch := router.NewOrchestrator(gdb, []router.VideoProvider{paidProvider}, router.CircuitConfig{})
	_, err := paidOnlyOrch.Execute(context.Background(), router.GenerateRequest{
		JobStepID:   uuid.New(),
		WorkspaceID: wsID,
		NoSpend:     true,
	}, nil)
	if !errors.Is(err, router.ErrNoHealthyProvider) {
		t.Fatalf("expected ErrNoHealthyProvider for paid-only chain in no_spend, got %v", err)
	}
}
