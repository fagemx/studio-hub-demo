package metrics_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/studio-hub/studio-hub/internal/db"
	"github.com/studio-hub/studio-hub/internal/metrics"
)

func TestRegistry_BillingInvariantAndReconcileMetrics(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.ReleaseMode)

	reg := metrics.NewRegistry(nil)
	reg.SetBillingInvariantHealthy(true)
	reg.RecordReconcileOutcome("found")
	reg.RecordReconcileOutcome("found")
	reg.RecordReconcileOutcome("not_found")
	reg.AddReconcileOutcome("unknown", 3)

	r := gin.New()
	r.GET("/metrics", reg.Handler())

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	r.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}
	body := rec.Body.String()
	for _, want := range []string{
		"studio_billing_invariant_healthy 1",
		`studio_hub_reconcile_invocations_total{outcome="found"} 2`,
		`studio_hub_reconcile_invocations_total{outcome="not_found"} 1`,
		`studio_hub_reconcile_invocations_total{outcome="unknown"} 3`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("missing metric line %q in:\n%s", want, body)
		}
	}

	reg.SetBillingInvariantHealthy(false)
	rec2 := httptest.NewRecorder()
	r.ServeHTTP(rec2, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if !strings.Contains(rec2.Body.String(), "studio_billing_invariant_healthy 0") {
		t.Fatalf("expected studio_billing_invariant_healthy 0, got:\n%s", rec2.Body.String())
	}
}

func TestRegistry_BillingInvariantRefreshesWhenStale(t *testing.T) {
	t.Parallel()
	dsn := os.Getenv("STUDIO_DATABASE_URL")
	if dsn == "" {
		dsn = "postgres://studio:studio_dev_password@127.0.0.1:15432/studio_hub?sslmode=disable"
	}
	ctx := context.Background()
	gdb, err := db.Open(ctx, dsn)
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close(gdb) })

	tx := gdb.Begin()
	if tx.Error != nil {
		t.Fatalf("begin tx: %v", tx.Error)
	}
	t.Cleanup(func() { _ = tx.Rollback().Error })

	for _, ddl := range []string{
		`CREATE TEMP TABLE job_steps (id UUID PRIMARY KEY, status TEXT NOT NULL, mode TEXT NOT NULL) ON COMMIT DROP`,
		`CREATE TEMP TABLE wallets (workspace_id UUID PRIMARY KEY, available_credits BIGINT NOT NULL, frozen_credits BIGINT NOT NULL) ON COMMIT DROP`,
		`CREATE TEMP TABLE credit_reservations (id UUID PRIMARY KEY, workspace_id UUID NOT NULL, order_id UUID NOT NULL, reserved_credits BIGINT NOT NULL, status TEXT NOT NULL) ON COMMIT DROP`,
		`CREATE TEMP TABLE orders (id UUID PRIMARY KEY, status TEXT NOT NULL) ON COMMIT DROP`,
	} {
		if err := tx.Exec(ddl).Error; err != nil {
			t.Fatalf("create temp table: %v", err)
		}
	}

	// TTL=0 forces every /metrics scrape to refresh from PostgreSQL (zero time.Sleep needed).
	reg := metrics.NewRegistry(tx).WithBillingHealthyTTL(0)
	reg.SetBillingInvariantHealthy(true)

	// Inject conservation violation after SetBillingInvariantHealthy(true) was cached.
	if err := tx.Exec(`INSERT INTO wallets (workspace_id, available_credits, frozen_credits) VALUES (?, 100, 25)`, uuid.New()).Error; err != nil {
		t.Fatalf("insert mismatched wallet: %v", err)
	}

	gin.SetMode(gin.ReleaseMode)
	r := gin.New()
	r.GET("/metrics", reg.Handler())

	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "studio_billing_invariant_healthy 0") {
		t.Fatalf("expected stale gauge to refresh to 0 from DB, got:\n%s", rec.Body.String())
	}

	// With long TTL, cached 0 stays 0 without immediate re-query, and flips back to 1 when TTL=0 and DB is clean.
	reg.WithBillingHealthyTTL(time.Hour)
	if err := tx.Exec(`DELETE FROM wallets`).Error; err != nil {
		t.Fatalf("clear wallets: %v", err)
	}
	recCached := httptest.NewRecorder()
	r.ServeHTTP(recCached, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if !strings.Contains(recCached.Body.String(), "studio_billing_invariant_healthy 0") {
		t.Fatalf("expected cached value within TTL to remain 0, got:\n%s", recCached.Body.String())
	}

	reg.WithBillingHealthyTTL(0)
	recFresh := httptest.NewRecorder()
	r.ServeHTTP(recFresh, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if !strings.Contains(recFresh.Body.String(), "studio_billing_invariant_healthy 1") {
		t.Fatalf("expected refreshed gauge to flip back to 1, got:\n%s", recFresh.Body.String())
	}
}
