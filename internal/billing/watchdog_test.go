package billing_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/studio-hub/studio-hub/internal/billing"
	"github.com/studio-hub/studio-hub/internal/metrics"
)

func TestVerifyConservation_HealthyAndMetricsGauge(t *testing.T) {
	t.Parallel()
	gdb := openTestDB(t)
	ctx := context.Background()

	// Isolate healthy conservation check inside a rolled-back transaction with clean pg_temp
	// shadow tables so pre-existing dirty dev DB state can never cause flakes.
	tx := gdb.Begin()
	if tx.Error != nil {
		t.Fatalf("begin tx: %v", tx.Error)
	}
	t.Cleanup(func() { _ = tx.Rollback().Error })

	for _, ddl := range []string{
		`CREATE TEMP TABLE wallets (
			workspace_id UUID PRIMARY KEY,
			available_credits BIGINT NOT NULL,
			frozen_credits BIGINT NOT NULL
		) ON COMMIT DROP`,
		`CREATE TEMP TABLE credit_reservations (
			id UUID PRIMARY KEY,
			workspace_id UUID NOT NULL,
			order_id UUID NOT NULL,
			reserved_credits BIGINT NOT NULL,
			status TEXT NOT NULL
		) ON COMMIT DROP`,
		`CREATE TEMP TABLE orders (
			id UUID PRIMARY KEY,
			status TEXT NOT NULL
		) ON COMMIT DROP`,
	} {
		if err := tx.Exec(ddl).Error; err != nil {
			t.Fatalf("create temp shadow table: %v", err)
		}
	}

	wsID := uuid.New()
	oid := uuid.New()
	if err := tx.Exec(`INSERT INTO wallets (workspace_id, available_credits, frozen_credits) VALUES (?, 75, 25)`, wsID).Error; err != nil {
		t.Fatalf("seed balanced wallet: %v", err)
	}
	if err := tx.Exec(`INSERT INTO orders (id, status) VALUES (?, 'PAID_QUEUED')`, oid).Error; err != nil {
		t.Fatalf("seed active order: %v", err)
	}
	if err := tx.Exec(`INSERT INTO credit_reservations (id, workspace_id, order_id, reserved_credits, status) VALUES (?, ?, ?, 25, 'ACTIVE')`, uuid.New(), wsID, oid).Error; err != nil {
		t.Fatalf("seed matching active reservation: %v", err)
	}

	reg := metrics.NewRegistry(nil)
	rep, err := billing.NewService(tx).WithMetrics(reg).VerifyConservation(ctx)
	if err != nil {
		t.Fatalf("verify conservation: %v", err)
	}
	if !rep.Healthy || rep.NegativeWallets != 0 || rep.FrozenMismatchWorkspaces != 0 || rep.OrphanActiveReservations != 0 {
		t.Fatalf("expected healthy conservation report, got %+v", rep)
	}

	// Verify Prometheus gauge reports 1.
	gin.SetMode(gin.ReleaseMode)
	r := gin.New()
	r.GET("/metrics", reg.Handler())
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if !strings.Contains(rec.Body.String(), "studio_billing_invariant_healthy 1") {
		t.Fatalf("expected studio_billing_invariant_healthy 1, got:\n%s", rec.Body.String())
	}
}

func TestVerifyConservation_DetectsFrozenMismatch(t *testing.T) {
	t.Parallel()
	gdb := openTestDB(t)
	ctx := context.Background()

	wsID := createWorkspace(t, gdb)

	// Isolate corruption inside a rolled-back transaction so parallel tests never observe it.
	tx := gdb.Begin()
	if tx.Error != nil {
		t.Fatalf("begin tx: %v", tx.Error)
	}
	t.Cleanup(func() { _ = tx.Rollback().Error })

	if err := tx.Exec(`UPDATE wallets SET frozen_credits = 42 WHERE workspace_id = ?`, wsID).Error; err != nil {
		t.Fatalf("inject frozen mismatch: %v", err)
	}

	reg := metrics.NewRegistry(nil)
	rep, err := billing.NewService(tx).WithMetrics(reg).VerifyConservation(ctx)
	if err != nil {
		t.Fatalf("verify conservation: %v", err)
	}
	if rep.Healthy {
		t.Fatalf("expected unhealthy report for frozen mismatch, got %+v", rep)
	}
	if rep.FrozenMismatchWorkspaces < 1 {
		t.Fatalf("expected frozen_mismatch_workspaces >= 1, got %+v", rep)
	}

	gin.SetMode(gin.ReleaseMode)
	r := gin.New()
	r.GET("/metrics", reg.Handler())
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if !strings.Contains(rec.Body.String(), "studio_billing_invariant_healthy 0") {
		t.Fatalf("expected studio_billing_invariant_healthy 0, got:\n%s", rec.Body.String())
	}
}

func TestVerifyConservation_DetectsOrphanActiveReservation(t *testing.T) {
	t.Parallel()
	gdb := openTestDB(t)
	ctx := context.Background()

	wsID := createWorkspace(t, gdb)
	oid, rid := createOrderRevision(t, gdb, wsID)

	tx := gdb.Begin()
	if tx.Error != nil {
		t.Fatalf("begin tx: %v", tx.Error)
	}
	t.Cleanup(func() { _ = tx.Rollback().Error })

	if err := tx.Exec(`UPDATE wallets SET available_credits = 100 WHERE workspace_id = ?`, wsID).Error; err != nil {
		t.Fatalf("fund wallet in tx: %v", err)
	}
	svc := billing.NewService(tx)
	if _, err := svc.ReserveCreditsTx(tx, billing.ReserveInput{
		WorkspaceID:    wsID,
		OrderID:        oid,
		RevisionID:     rid,
		Credits:        30,
		IdempotencyKey: "wd-orphan-res-" + uuid.NewString(),
	}); err != nil {
		t.Fatalf("reserve in tx: %v", err)
	}
	// Corrupt order to COMPLETED while credit_reservation remains ACTIVE!
	if err := tx.Exec(`UPDATE orders SET status = 'COMPLETED' WHERE id = ?`, oid).Error; err != nil {
		t.Fatalf("corrupt order status: %v", err)
	}

	rep, err := svc.VerifyConservation(ctx)
	if err != nil {
		t.Fatalf("verify conservation: %v", err)
	}
	if rep.Healthy || rep.OrphanActiveReservations < 1 {
		t.Fatalf("expected unhealthy report with orphan_active_reservations >= 1, got %+v", rep)
	}
}

func TestVerifyConservation_DetectsNegativeWalletBalance(t *testing.T) {
	t.Parallel()
	gdb := openTestDB(t)
	ctx := context.Background()

	// PostgreSQL CHECK constraints forbid negative balances in public.wallets;
	// use session-local pg_temp shadow tables inside a rolled-back transaction to
	// test the exact VerifyConservation SQL without modifying public schema.
	tx := gdb.Begin()
	if tx.Error != nil {
		t.Fatalf("begin tx: %v", tx.Error)
	}
	t.Cleanup(func() { _ = tx.Rollback().Error })

	for _, ddl := range []string{
		`CREATE TEMP TABLE wallets (
			workspace_id UUID PRIMARY KEY,
			available_credits BIGINT NOT NULL,
			frozen_credits BIGINT NOT NULL
		) ON COMMIT DROP`,
		`CREATE TEMP TABLE credit_reservations (
			id UUID PRIMARY KEY,
			workspace_id UUID NOT NULL,
			order_id UUID NOT NULL,
			reserved_credits BIGINT NOT NULL,
			status TEXT NOT NULL
		) ON COMMIT DROP`,
		`CREATE TEMP TABLE orders (
			id UUID PRIMARY KEY,
			status TEXT NOT NULL
		) ON COMMIT DROP`,
	} {
		if err := tx.Exec(ddl).Error; err != nil {
			t.Fatalf("create temp shadow table: %v", err)
		}
	}

	wsID := uuid.New()
	if err := tx.Exec(`INSERT INTO wallets (workspace_id, available_credits, frozen_credits) VALUES (?, -15, 0)`, wsID).Error; err != nil {
		t.Fatalf("insert negative wallet: %v", err)
	}

	rep, err := billing.NewService(tx).VerifyConservation(ctx)
	if err != nil {
		t.Fatalf("verify conservation on temp tables: %v", err)
	}
	if rep.Healthy || rep.NegativeWallets != 1 || rep.FrozenMismatchWorkspaces != 0 || rep.OrphanActiveReservations != 0 {
		t.Fatalf("expected negative_wallets=1 unhealthy report, got %+v", rep)
	}
}
