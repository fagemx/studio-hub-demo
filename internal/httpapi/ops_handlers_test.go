package httpapi_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"golang.org/x/crypto/bcrypt"

	"github.com/studio-hub/studio-hub/internal/auth"
	"github.com/studio-hub/studio-hub/internal/billing"
	"github.com/studio-hub/studio-hub/internal/catalog"
	"github.com/studio-hub/studio-hub/internal/config"
	"github.com/studio-hub/studio-hub/internal/engine"
	"github.com/studio-hub/studio-hub/internal/httpapi"
	"github.com/studio-hub/studio-hub/internal/metrics"
	"github.com/studio-hub/studio-hub/internal/router"
	"github.com/studio-hub/studio-hub/internal/router/mock"
	"github.com/studio-hub/studio-hub/internal/security"
)

func TestOpsEndpoints_AuthIsolationAndCacheControl(t *testing.T) {
	t.Parallel()
	handler, gdb, cfg := setupTestServer(t)

	// Mint a real web_session AND a bridge_mcp token to prove neither can access admin ops endpoints.
	sess := registerAndLogin(t, handler, fmt.Sprintf("ops-auth-%s@example.test", uuid.NewString()), "ops-auth-pass-1234")
	mintRec := doJSON(t, handler, http.MethodPost, "/api/v1/auth/bridge-tokens", map[string]any{
		"label": "ops-bridge-test",
	}, map[string]string{auth.CSRFHeaderName: sess.csrf}, []*http.Cookie{sess.cookie})
	if mintRec.Code != http.StatusCreated {
		t.Fatalf("mint bridge token failed: %d %s", mintRec.Code, mintRec.Body.String())
	}
	var minted struct {
		BearerToken string `json:"bearer_token"`
	}
	mustDecode(t, mintRec.Body.Bytes(), &minted)

	endpoints := []struct {
		method string
		path   string
	}{
		{http.MethodGet, "/api/v1/admin/ops/health"},
		{http.MethodPost, "/api/v1/admin/ops/reconcile"},
	}

	for _, ep := range endpoints {
		// 1. Missing X-Admin-Token -> 401 admin_auth_required + Cache-Control: no-store
		rec := doJSON(t, handler, ep.method, ep.path, nil, nil, nil)
		if rec.Code != http.StatusUnauthorized || !strings.Contains(rec.Body.String(), `"admin_auth_required"`) {
			t.Fatalf("%s %s missing token: want 401 admin_auth_required, got %d %s", ep.method, ep.path, rec.Code, rec.Body.String())
		}
		if rec.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("%s %s missing Cache-Control: no-store on 401", ep.method, ep.path)
		}

		// 2. bridge_mcp Bearer token (without X-Admin-Token) -> 401 admin_auth_required
		recBridge := doJSON(t, handler, ep.method, ep.path, nil, map[string]string{
			"Authorization": "Bearer " + minted.BearerToken,
		}, nil)
		if recBridge.Code != http.StatusUnauthorized || !strings.Contains(recBridge.Body.String(), `"admin_auth_required"`) {
			t.Fatalf("%s %s bridge bearer must be ignored/rejected with 401, got %d %s", ep.method, ep.path, recBridge.Code, recBridge.Body.String())
		}

		// 3. web_session cookie + CSRF (without X-Admin-Token) -> 401 admin_auth_required
		recWeb := doJSON(t, handler, ep.method, ep.path, nil, map[string]string{
			auth.CSRFHeaderName: sess.csrf,
		}, []*http.Cookie{sess.cookie})
		if recWeb.Code != http.StatusUnauthorized || !strings.Contains(recWeb.Body.String(), `"admin_auth_required"`) {
			t.Fatalf("%s %s web session must not substitute for X-Admin-Token, got %d %s", ep.method, ep.path, recWeb.Code, recWeb.Body.String())
		}

		// 4. Wrong X-Admin-Token (including bridge token stuffed into X-Admin-Token) -> 403 invalid_admin_token
		for _, badTok := range []string{"wrong_token", strings.Repeat("x", len(cfg.AdminToken)), minted.BearerToken} {
			recBad := doJSON(t, handler, ep.method, ep.path, nil, map[string]string{
				"X-Admin-Token": badTok,
			}, nil)
			if recBad.Code != http.StatusForbidden || !strings.Contains(recBad.Body.String(), `"invalid_admin_token"`) {
				t.Fatalf("%s %s bad token %q: want 403 invalid_admin_token, got %d %s", ep.method, ep.path, badTok, recBad.Code, recBad.Body.String())
			}
			if recBad.Header().Get("Cache-Control") != "no-store" {
				t.Fatalf("%s %s missing Cache-Control: no-store on 403", ep.method, ep.path)
			}
		}

		// 5. Valid X-Admin-Token -> 200 OK + Cache-Control: no-store
		recOK := doJSON(t, handler, ep.method, ep.path, nil, map[string]string{
			"X-Admin-Token": cfg.AdminToken,
		}, nil)
		if recOK.Code != http.StatusOK {
			t.Fatalf("%s %s valid admin token: want 200, got %d %s", ep.method, ep.path, recOK.Code, recOK.Body.String())
		}
		if recOK.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("%s %s missing Cache-Control: no-store on 200", ep.method, ep.path)
		}
	}

	// 6. Empty server Config.AdminToken MUST fail closed (never allow empty token auth!).
	emptyCfg := cfg
	emptyCfg.AdminToken = ""
	emptyRouter := httpapi.NewRouter(httpapi.Dependencies{
		Config:  emptyCfg,
		DB:      gdb,
		Billing: billing.NewService(gdb),
	})
	for _, hdr := range []map[string]string{nil, {"X-Admin-Token": ""}, {"X-Admin-Token": "anything"}} {
		rec := doJSON(t, emptyRouter, http.MethodGet, "/api/v1/admin/ops/health", nil, hdr, nil)
		if rec.Code != http.StatusUnauthorized || !strings.Contains(rec.Body.String(), `"admin_auth_required"`) {
			t.Fatalf("empty server AdminToken must fail closed with 401 admin_auth_required, got %d %s", rec.Code, rec.Body.String())
		}
	}
}

func TestOpsHealth_PayloadsHealthyDegradedCritical(t *testing.T) {
	t.Parallel()
	_, gdb, cfg := setupTestServer(t)
	ctx := context.Background()

	t.Run("healthy_payload_and_non_null_attention_array", func(t *testing.T) {
		t.Parallel()
		// Use a clean rolled-back transaction with temp shadow tables so parallel runs
		// or pre-existing dev DB rows can never perturb this exact healthy-state assertion.
		tx := gdb.Begin()
		if tx.Error != nil {
			t.Fatalf("begin tx: %v", tx.Error)
		}
		t.Cleanup(func() { _ = tx.Rollback().Error })

		for _, ddl := range []string{
			`CREATE TEMP TABLE wallets (workspace_id UUID PRIMARY KEY, available_credits BIGINT NOT NULL, frozen_credits BIGINT NOT NULL) ON COMMIT DROP`,
			`CREATE TEMP TABLE credit_reservations (id UUID PRIMARY KEY, workspace_id UUID NOT NULL, order_id UUID NOT NULL, reserved_credits BIGINT NOT NULL, status TEXT NOT NULL) ON COMMIT DROP`,
			`CREATE TEMP TABLE orders (id UUID PRIMARY KEY, status TEXT NOT NULL) ON COMMIT DROP`,
			`CREATE TEMP TABLE job_steps (id UUID PRIMARY KEY, status TEXT NOT NULL, mode TEXT NOT NULL DEFAULT 'render_final') ON COMMIT DROP`,
			`CREATE TEMP TABLE project_jobs (id UUID PRIMARY KEY, status TEXT NOT NULL) ON COMMIT DROP`,
			`CREATE TEMP TABLE provider_invocations (id UUID PRIMARY KEY, status TEXT NOT NULL, reconcile_attempts INT NOT NULL) ON COMMIT DROP`,
			`CREATE TEMP TABLE audit_events (id UUID PRIMARY KEY, action TEXT NOT NULL, outcome TEXT NOT NULL, created_at TIMESTAMPTZ NOT NULL) ON COMMIT DROP`,
		} {
			if err := tx.Exec(ddl).Error; err != nil {
				t.Fatalf("create temp table: %v", err)
			}
		}

		reg := metrics.NewRegistry(tx)
		h := httpapi.NewRouter(httpapi.Dependencies{
			Config:  cfg,
			DB:      tx,
			Billing: billing.NewService(tx).WithMetrics(reg),
			Metrics: reg,
		})

		rec := doJSON(t, h, http.MethodGet, "/api/v1/admin/ops/health", nil, map[string]string{
			"X-Admin-Token": cfg.AdminToken,
		}, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
		}
		raw := rec.Body.String()
		if !strings.Contains(raw, `"attention_items":[]`) {
			t.Fatalf("expected non-null empty attention_items array [], got: %s", raw)
		}
		var body httpapi.OpsHealthResponse
		mustDecode(t, rec.Body.Bytes(), &body)
		if body.Status != "healthy" || !body.LedgerConservation.Healthy || len(body.AttentionItems) != 0 {
			t.Fatalf("expected healthy ops health payload, got %+v", body)
		}
		if _, err := time.Parse(time.RFC3339, body.CheckedAt); err != nil {
			t.Fatalf("checked_at is not valid RFC3339: %q (%v)", body.CheckedAt, err)
		}

		mRec := doJSON(t, h, http.MethodGet, "/metrics", nil, map[string]string{
			"X-Admin-Token": cfg.AdminToken,
		}, nil)
		if mRec.Code != http.StatusOK || !strings.Contains(mRec.Body.String(), "studio_billing_invariant_healthy 1") {
			t.Fatalf("expected studio_billing_invariant_healthy 1 in /metrics, got %d:\n%s", mRec.Code, mRec.Body.String())
		}
	})

	t.Run("degraded_stuck_invocation_and_self_healing_24h", func(t *testing.T) {
		t.Parallel()
		// Create a real job_step inside a rolled-back tx and inject stuck RESERVING + audit rows.
		tx := gdb.Begin()
		if tx.Error != nil {
			t.Fatalf("begin tx: %v", tx.Error)
		}
		t.Cleanup(func() { _ = tx.Rollback().Error })

		// Seed isolated workspace/order/job inside tx via temp shadow tables for complete isolation.
		for _, ddl := range []string{
			`CREATE TEMP TABLE wallets (workspace_id UUID PRIMARY KEY, available_credits BIGINT NOT NULL, frozen_credits BIGINT NOT NULL) ON COMMIT DROP`,
			`CREATE TEMP TABLE credit_reservations (id UUID PRIMARY KEY, workspace_id UUID NOT NULL, order_id UUID NOT NULL, reserved_credits BIGINT NOT NULL, status TEXT NOT NULL) ON COMMIT DROP`,
			`CREATE TEMP TABLE orders (id UUID PRIMARY KEY, status TEXT NOT NULL) ON COMMIT DROP`,
			`CREATE TEMP TABLE job_steps (id UUID PRIMARY KEY, status TEXT NOT NULL, mode TEXT NOT NULL DEFAULT 'render_final') ON COMMIT DROP`,
			`CREATE TEMP TABLE project_jobs (id UUID PRIMARY KEY, status TEXT NOT NULL) ON COMMIT DROP`,
			`CREATE TEMP TABLE provider_invocations (id UUID PRIMARY KEY, status TEXT NOT NULL, reconcile_attempts INT NOT NULL) ON COMMIT DROP`,
			`CREATE TEMP TABLE audit_events (id UUID PRIMARY KEY, action TEXT NOT NULL, outcome TEXT NOT NULL, created_at TIMESTAMPTZ NOT NULL) ON COMMIT DROP`,
		} {
			if err := tx.Exec(ddl).Error; err != nil {
				t.Fatalf("create temp table: %v", err)
			}
		}

		now := time.Now().UTC()
		_ = tx.Exec(`INSERT INTO job_steps (id, status) VALUES (?, 'QUEUED'), (?, 'RUNNING')`, uuid.New(), uuid.New()).Error
		_ = tx.Exec(`INSERT INTO project_jobs (id, status) VALUES (?, 'QUEUED')`, uuid.New()).Error
		_ = tx.Exec(`INSERT INTO provider_invocations (id, status, reconcile_attempts) VALUES (?, 'RESERVING', 1), (?, 'RESERVING', 3)`, uuid.New(), uuid.New()).Error
		_ = tx.Exec(`INSERT INTO audit_events (id, action, outcome, created_at) VALUES
			(?, 'reconcile.recovered_inflight', 'RECOVERED', ?),
			(?, 'reconcile.recovered_inflight', 'RECOVERED', ?),
			(?, 'reconcile.marked_not_found', 'MARKED_NOT_FOUND', ?),
			(?, 'reaper.lease_recovered', 'OK', ?),
			(?, 'approve_spend', 'DENIED_403', ?),
			(?, 'dispatch_paid_shot_take', 'DENIED_403', ?),
			(?, 'reconcile.recovered_inflight', 'RECOVERED', ?)
		`, uuid.New(), now, uuid.New(), now, uuid.New(), now, uuid.New(), now, uuid.New(), now, uuid.New(), now, uuid.New(), now.Add(-48*time.Hour)).Error

		h := httpapi.NewRouter(httpapi.Dependencies{
			Config:  cfg,
			DB:      tx,
			Billing: billing.NewService(tx),
		})
		rec := doJSON(t, h, http.MethodGet, "/api/v1/admin/ops/health", nil, map[string]string{
			"X-Admin-Token": cfg.AdminToken,
		}, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
		}
		var body httpapi.OpsHealthResponse
		mustDecode(t, rec.Body.Bytes(), &body)

		if body.Status != "degraded" {
			t.Fatalf("expected status=degraded, got %q (%+v)", body.Status, body)
		}
		if body.Queues.OrderJobsQueued != 1 || body.Queues.OrderJobsRunning != 1 ||
			body.Queues.ProjectJobsQueued != 1 || body.Queues.ProjectJobsRunning != 0 ||
			body.Queues.AmbiguousInvocationsReserving != 2 || body.Queues.StuckInvocationsAttention != 1 {
			t.Fatalf("unexpected queues snapshot: %+v", body.Queues)
		}
		if body.SelfHealing24h.ReconciledInFlight != 2 || body.SelfHealing24h.ReconciledNotFound != 1 ||
			body.SelfHealing24h.ReaperLeaseRecoveries != 1 || body.SelfHealing24h.SpendGateDenials != 2 {
			t.Fatalf("unexpected self_healing_24h: %+v", body.SelfHealing24h)
		}
		if len(body.AttentionItems) != 1 || body.AttentionItems[0].Severity != "warn" || body.AttentionItems[0].Code != "INVOCATION_RECONCILE_PENDING" {
			t.Fatalf("unexpected attention_items: %+v", body.AttentionItems)
		}
	})

	t.Run("critical_ledger_conservation_violation", func(t *testing.T) {
		t.Parallel()
		// Create a real user/workspace first, then inject conservation corruption inside a rolled-back tx.
		authSvc := auth.NewService(gdb).WithBcryptCost(bcrypt.MinCost)
		regRes, err := authSvc.Register(ctx, auth.RegisterInput{
			Email:    fmt.Sprintf("ops-crit-%s@example.test", uuid.NewString()),
			Password: "ops-crit-password-123",
		})
		if err != nil {
			t.Fatalf("register: %v", err)
		}
		wsID := regRes.Workspace.ID

		tx := gdb.Begin()
		if tx.Error != nil {
			t.Fatalf("begin tx: %v", tx.Error)
		}
		t.Cleanup(func() { _ = tx.Rollback().Error })

		if err := tx.Exec(`UPDATE wallets SET frozen_credits = 88 WHERE workspace_id = ?`, wsID).Error; err != nil {
			t.Fatalf("inject frozen mismatch: %v", err)
		}

		reg := metrics.NewRegistry(tx)
		h := httpapi.NewRouter(httpapi.Dependencies{
			Config:  cfg,
			DB:      tx,
			Billing: billing.NewService(tx).WithMetrics(reg),
			Metrics: reg,
		})
		rec := doJSON(t, h, http.MethodGet, "/api/v1/admin/ops/health", nil, map[string]string{
			"X-Admin-Token": cfg.AdminToken,
		}, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
		}
		var body httpapi.OpsHealthResponse
		mustDecode(t, rec.Body.Bytes(), &body)

		if body.Status != "critical" || body.LedgerConservation.Healthy || body.LedgerConservation.FrozenMismatchWorkspaces < 1 {
			t.Fatalf("expected critical ledger violation, got %+v", body)
		}
		foundCrit := false
		for _, item := range body.AttentionItems {
			if item.Severity == "critical" && item.Code == "LEDGER_CONSERVATION_VIOLATION" {
				foundCrit = true
			}
		}
		if !foundCrit {
			t.Fatalf("expected critical LEDGER_CONSERVATION_VIOLATION attention item, got %+v", body.AttentionItems)
		}

		mRec := doJSON(t, h, http.MethodGet, "/metrics", nil, map[string]string{
			"X-Admin-Token": cfg.AdminToken,
		}, nil)
		if mRec.Code != http.StatusOK || !strings.Contains(mRec.Body.String(), "studio_billing_invariant_healthy 0") {
			t.Fatalf("expected studio_billing_invariant_healthy 0 in /metrics, got %d:\n%s", mRec.Code, mRec.Body.String())
		}
	})
}

func TestOpsReconcile_ManualSweepAndRateLimit(t *testing.T) {
	t.Parallel()
	_, gdb, baseCfg := setupTestServer(t)
	ctx := context.Background()

	catSvc := catalog.NewService(gdb)
	if err := catSvc.SeedDefaults(ctx); err != nil {
		t.Fatalf("seed catalog: %v", err)
	}
	authSvc := auth.NewService(gdb).WithBcryptCost(bcrypt.MinCost)
	regRes, err := authSvc.Register(ctx, auth.RegisterInput{
		Email:    fmt.Sprintf("ops-rec-%s@example.test", uuid.NewString()),
		Password: "ops-rec-password-123",
	})
	if err != nil {
		t.Fatalf("register: %v", err)
	}
	engSvc := engine.NewService(engine.Deps{
		DB:      gdb,
		Catalog: catSvc,
		Billing: billing.NewService(gdb),
		NoSpend: true,
	})
	ord, err := engSvc.CreateOrder(ctx, engine.CreateOrderInput{
		WorkspaceID:  regRes.Workspace.ID,
		UserID:       regRes.User.ID,
		TemplateSlug: "ecom-3sec-hook-showcase",
	})
	if err != nil {
		t.Fatalf("create order: %v", err)
	}
	job, err := engSvc.RequestPreview(ctx, regRes.Workspace.ID, ord.Order.ID)
	if err != nil {
		t.Fatalf("request preview: %v", err)
	}
	if err := gdb.Model(&engine.JobStep{}).Where("id = ?", job.ID).
		Update("worker_type", "ops-rec-test:"+uuid.NewString()).Error; err != nil {
		t.Fatalf("isolate worker_type: %v", err)
	}

	primary := mock.New(mock.Options{
		Name:                    "mock-ops-reconcile",
		IsPaid:                  false,
		SubmitAmbiguousFirst:    1,
		SubmitAmbiguousAccepted: true,
	})
	reg := metrics.NewRegistry(gdb)
	orch := router.NewOrchestrator(gdb, []router.VideoProvider{primary}, router.CircuitConfig{}).WithMetrics(reg)

	// Trigger ambiguous submission leaving provider_invocations in RESERVING.
	_, execErr := orch.Execute(ctx, router.GenerateRequest{
		JobStepID:   job.ID,
		WorkspaceID: regRes.Workspace.ID,
		NoSpend:     true,
		Inputs:      json.RawMessage(`{}`),
	}, nil)
	if !errors.Is(execErr, router.ErrSubmissionUnknown) {
		t.Fatalf("expected ErrSubmissionUnknown, got %v", execErr)
	}

	// Build router with isolated RateLimiter namespace (using memory fallback nil redis -> still enforces limit cleanly).
	cfg := baseCfg
	cfg.Env = config.EnvTest
	h := httpapi.NewRouter(httpapi.Dependencies{
		Config:       cfg,
		DB:           gdb,
		Billing:      billing.NewService(gdb).WithMetrics(reg),
		Orchestrator: orch,
		RateLimiter:  security.NewRateLimiter(nil, "test:ops-rl:"+uuid.NewString()),
		Metrics:      reg,
	})

	// 1. Trigger manual reconcile sweep for this workspace with grace_age_seconds=0.
	rec := doJSON(t, h, http.MethodPost, "/api/v1/admin/ops/reconcile", map[string]any{
		"workspace_id":      regRes.Workspace.ID.String(),
		"grace_age_seconds": 0,
		"batch_size":        10,
	}, map[string]string{
		"X-Admin-Token": cfg.AdminToken,
	}, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("manual reconcile failed: %d %s", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("missing Cache-Control: no-store on reconcile response")
	}
	var resp httpapi.OpsReconcileResponse
	mustDecode(t, rec.Body.Bytes(), &resp)
	if !resp.OK || resp.Reconcile.Scanned != 1 || resp.Reconcile.RecoveredInFlight != 1 {
		t.Fatalf("unexpected manual reconcile response: %+v", resp)
	}
	if resp.Health.SelfHealing24h.ReconciledInFlight < 1 {
		t.Fatalf("expected updated health.self_healing_24h.reconciled_inflight >= 1, got %+v", resp.Health.SelfHealing24h)
	}

	// Verify Prometheus counter reflects the recovered invocation.
	mRec := httptest.NewRecorder()
	mReq := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	mReq.Header.Set("X-Admin-Token", cfg.AdminToken)
	h.ServeHTTP(mRec, mReq)
	if mRec.Code != http.StatusOK || !strings.Contains(mRec.Body.String(), `studio_hub_reconcile_invocations_total{outcome="found"} 1`) {
		t.Fatalf("expected found reconcile metric=1 in /metrics, got %d:\n%s", mRec.Code, mRec.Body.String())
	}

	// 2. Verify rate limiting on POST /api/v1/admin/ops/reconcile (limit=10/60s -> 11th call gets 429).
	got429 := 0
	for i := 0; i < 11; i++ {
		r := doJSON(t, h, http.MethodPost, "/api/v1/admin/ops/reconcile", map[string]any{
			"workspace_id": regRes.Workspace.ID.String(),
		}, map[string]string{
			"X-Admin-Token": cfg.AdminToken,
		}, nil)
		if r.Code == http.StatusTooManyRequests {
			got429++
		}
	}
	if got429 < 1 {
		t.Fatalf("expected 429 rate-limit on burst POST /api/v1/admin/ops/reconcile, got %d", got429)
	}
}

func TestOpsReconcile_FailsClosedWhenOrchestratorNilAndCORSAllowsAdminToken(t *testing.T) {
	t.Parallel()
	_, gdb, baseCfg := setupTestServer(t)
	ctx := context.Background()

	catSvc := catalog.NewService(gdb)
	if err := catSvc.SeedDefaults(ctx); err != nil {
		t.Fatalf("seed catalog: %v", err)
	}
	authSvc := auth.NewService(gdb).WithBcryptCost(bcrypt.MinCost)
	regRes, err := authSvc.Register(ctx, auth.RegisterInput{
		Email:    fmt.Sprintf("ops-nil-orch-%s@example.test", uuid.NewString()),
		Password: "ops-nil-orch-password-123",
	})
	if err != nil {
		t.Fatalf("register: %v", err)
	}
	engSvc := engine.NewService(engine.Deps{
		DB:      gdb,
		Catalog: catSvc,
		Billing: billing.NewService(gdb),
		NoSpend: true,
	})
	ord, err := engSvc.CreateOrder(ctx, engine.CreateOrderInput{
		WorkspaceID:  regRes.Workspace.ID,
		UserID:       regRes.User.ID,
		TemplateSlug: "ecom-3sec-hook-showcase",
	})
	if err != nil {
		t.Fatalf("create order: %v", err)
	}
	job, err := engSvc.RequestPreview(ctx, regRes.Workspace.ID, ord.Order.ID)
	if err != nil {
		t.Fatalf("request preview: %v", err)
	}
	if err := gdb.Model(&engine.JobStep{}).Where("id = ?", job.ID).
		Update("worker_type", "ops-nil-orch:"+uuid.NewString()).Error; err != nil {
		t.Fatalf("isolate worker_type: %v", err)
	}

	// Create an ambiguous RESERVING invocation using a temporary orchestrator.
	primary := mock.New(mock.Options{
		Name:                    "mock-nil-orch-check",
		SubmitAmbiguousFirst:    1,
		SubmitAmbiguousAccepted: true,
	})
	seedOrch := router.NewOrchestrator(gdb, []router.VideoProvider{primary}, router.CircuitConfig{})
	if _, execErr := seedOrch.Execute(ctx, router.GenerateRequest{
		JobStepID:   job.ID,
		WorkspaceID: regRes.Workspace.ID,
		NoSpend:     true,
		Inputs:      json.RawMessage(`{}`),
	}, nil); !errors.Is(execErr, router.ErrSubmissionUnknown) {
		t.Fatalf("expected ErrSubmissionUnknown, got %v", execErr)
	}
	t.Cleanup(func() {
		_ = gdb.Model(&router.ProviderInvocation{}).Where("workspace_id = ?", regRes.Workspace.ID).Update("status", router.InvocationStatusFailed).Error
	})

	// Router WITHOUT Orchestrator MUST fail closed with 503 and NOT poison reconcile_attempts!
	cfg := baseCfg
	cfg.AllowedOrigins = []string{"http://127.0.0.1:15173"}
	h := httpapi.NewRouter(httpapi.Dependencies{
		Config:       cfg,
		DB:           gdb,
		Billing:      billing.NewService(gdb),
		Orchestrator: nil,
	})

	rec := doJSON(t, h, http.MethodPost, "/api/v1/admin/ops/reconcile", map[string]any{
		"workspace_id":      regRes.Workspace.ID.String(),
		"grace_age_seconds": 0,
	}, map[string]string{
		"X-Admin-Token": cfg.AdminToken,
	}, nil)
	if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), `"reconciler_unavailable"`) {
		t.Fatalf("expected 503 reconciler_unavailable when Orchestrator is nil, got %d %s", rec.Code, rec.Body.String())
	}

	var inv router.ProviderInvocation
	if err := gdb.Where("job_step_id = ?", job.ID).First(&inv).Error; err != nil {
		t.Fatalf("load inv: %v", err)
	}
	if inv.ReconcileAttempts != 0 || inv.NextReconcileAt != nil || inv.Status != router.InvocationStatusReserving {
		t.Fatalf("nil-orchestrator 503 must not mutate invocation backoff state, got %+v", inv)
	}

	// Verify CORS preflight from allowed origin includes X-Admin-Token.
	preflight := httptest.NewRecorder()
	optReq := httptest.NewRequest(http.MethodOptions, "/api/v1/admin/ops/health", nil)
	optReq.Header.Set("Origin", "http://127.0.0.1:15173")
	optReq.Header.Set("Access-Control-Request-Method", "GET")
	optReq.Header.Set("Access-Control-Request-Headers", "X-Admin-Token")
	h.ServeHTTP(preflight, optReq)
	if preflight.Code != http.StatusNoContent {
		t.Fatalf("expected 204 CORS preflight, got %d", preflight.Code)
	}
	if !strings.Contains(preflight.Header().Get("Access-Control-Allow-Headers"), "X-Admin-Token") {
		t.Fatalf("expected X-Admin-Token in Access-Control-Allow-Headers, got %q", preflight.Header().Get("Access-Control-Allow-Headers"))
	}
}
