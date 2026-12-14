package billing_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"golang.org/x/crypto/bcrypt"
	"gorm.io/gorm"

	"github.com/studio-hub/studio-hub/internal/auth"
	"github.com/studio-hub/studio-hub/internal/billing"
	"github.com/studio-hub/studio-hub/internal/db"
)

func openTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	dsn := os.Getenv("STUDIO_DATABASE_URL")
	if dsn == "" {
		dsn = "postgres://studio:studio_dev_password@127.0.0.1:15432/studio_hub?sslmode=disable"
	}
	ctx := context.Background()
	gdb, err := db.Open(ctx, dsn)
	if err != nil {
		t.Fatalf("connect test postgres (%s): %v", dsn, err)
	}
	if _, err := db.Migrate(ctx, gdb); err != nil {
		t.Fatalf("migrate test postgres: %v", err)
	}
	t.Cleanup(func() { _ = db.Close(gdb) })
	return gdb
}

func createWorkspace(t *testing.T, gdb *gorm.DB) uuid.UUID {
	t.Helper()
	authSvc := auth.NewService(gdb).WithBcryptCost(bcrypt.MinCost)
	res, err := authSvc.Register(context.Background(), auth.RegisterInput{
		Email:    fmt.Sprintf("billing-%s@example.test", uuid.NewString()),
		Password: "strong-password-123",
	})
	if err != nil {
		t.Fatalf("register test user: %v", err)
	}
	return res.Workspace.ID
}

func createOrderRevision(t *testing.T, gdb *gorm.DB, ws uuid.UUID) (uuid.UUID, uuid.UUID) {
	t.Helper()
	line := "billing-" + ws.String()
	if err := gdb.Exec(`INSERT INTO studio_lines (slug,name,category,worker_type,supported_aspects,input_schema_json,pricing_rule_json,pricing_version,active)
		VALUES (?, 'Billing fixture', 'ecom', ?, '["9:16"]', '{}', '{}', 1, true) ON CONFLICT (slug) DO NOTHING`, line, line).Error; err != nil {
		t.Fatal(err)
	}
	oid, rid := uuid.New(), uuid.New()
	if err := gdb.Exec(`INSERT INTO orders (id,workspace_id,created_by_user_id,line_slug,title,aspect,status)
		SELECT ?, id, owner_user_id, ?, 'fixture', '9:16', 'DRAFT' FROM workspaces WHERE id = ?`, oid, line, ws).Error; err != nil {
		t.Fatal(err)
	}
	if err := gdb.Exec(`INSERT INTO order_revisions (id,order_id,workspace_id,rev_no,kind) VALUES (?,?,?,1,'INITIAL')`, rid, oid, ws).Error; err != nil {
		t.Fatal(err)
	}
	return oid, rid
}

func TestReserveCredits_50GoroutinesZeroOverspend(t *testing.T) {
	t.Parallel()
	gdb := openTestDB(t)
	svc := billing.NewService(gdb)
	ctx := context.Background()
	wsID := createWorkspace(t, gdb)

	if _, err := svc.TopUp(ctx, billing.TopUpInput{
		WorkspaceID:    wsID,
		Credits:        100,
		IdempotencyKey: "topup-" + uuid.NewString(),
		Note:           "initial funding",
	}); err != nil {
		t.Fatalf("topup: %v", err)
	}

	const (
		goroutines = 50
		perReserve = int64(7)
	)
	var (
		succeeded    atomic.Int32
		insufficient atomic.Int32
		otherErrs    atomic.Int32
		wg           sync.WaitGroup
		start        = make(chan struct{})
	)

	for i := 0; i < goroutines; i++ {
		oid, rid := createOrderRevision(t, gdb, wsID)
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			_, err := svc.ReserveCredits(ctx, billing.ReserveInput{
				WorkspaceID:    wsID,
				OrderID:        oid,
				RevisionID:     rid,
				Credits:        perReserve,
				IdempotencyKey: fmt.Sprintf("race-res-%s-%d", wsID.String(), idx),
				Note:           "race reserve",
			})
			switch {
			case err == nil:
				succeeded.Add(1)
			case errors.Is(err, billing.ErrInsufficientCredits):
				insufficient.Add(1)
			default:
				t.Errorf("unexpected error in goroutine %d: %v", idx, err)
				otherErrs.Add(1)
			}
		}(i)
	}

	close(start)
	wg.Wait()

	// floor(100 / 7) == 14 successes, 36 insufficient, 2 credits remaining.
	if got := succeeded.Load(); got != 14 {
		t.Fatalf("expected exactly 14 succeeded reserves, got %d", got)
	}
	if got := insufficient.Load(); got != 36 {
		t.Fatalf("expected exactly 36 ErrInsufficientCredits, got %d", got)
	}
	if got := otherErrs.Load(); got != 0 {
		t.Fatalf("expected 0 unexpected errors, got %d", got)
	}

	w, err := svc.GetWallet(ctx, wsID)
	if err != nil {
		t.Fatalf("get wallet: %v", err)
	}
	if w.AvailableCredits != 2 || w.FrozenCredits != 98 {
		t.Fatalf("expected wallet available=2 frozen=98, got available=%d frozen=%d", w.AvailableCredits, w.FrozenCredits)
	}

	// Verify append-only ledger conservation law: sum(deltas) == wallet state.
	entries, err := svc.ListLedger(ctx, wsID, 200)
	if err != nil {
		t.Fatalf("list ledger: %v", err)
	}
	var sumAvail, sumFrozen int64
	for _, e := range entries {
		sumAvail += e.CreditsDelta
		sumFrozen += e.FrozenDelta
	}
	if sumAvail != w.AvailableCredits || sumFrozen != w.FrozenCredits {
		t.Fatalf("ledger mismatch: sumAvail=%d (want %d), sumFrozen=%d (want %d)", sumAvail, w.AvailableCredits, sumFrozen, w.FrozenCredits)
	}
}

func TestReserveCredits_ConcurrentSameIdempotencyKeyDeduped(t *testing.T) {
	t.Parallel()
	gdb := openTestDB(t)
	svc := billing.NewService(gdb)
	ctx := context.Background()
	wsID := createWorkspace(t, gdb)

	if _, err := svc.TopUp(ctx, billing.TopUpInput{
		WorkspaceID:    wsID,
		Credits:        100,
		IdempotencyKey: "topup-" + uuid.NewString(),
	}); err != nil {
		t.Fatalf("topup: %v", err)
	}

	orderID, revID := createOrderRevision(t, gdb, wsID)
	idemKey := "dup-reserve-" + uuid.NewString()

	const goroutines = 20
	var (
		freshCount  atomic.Int32
		replayCount atomic.Int32
		wg          sync.WaitGroup
		start       = make(chan struct{})
	)
	for i := 0; i < goroutines; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			res, err := svc.ReserveCredits(ctx, billing.ReserveInput{
				WorkspaceID:    wsID,
				OrderID:        orderID,
				RevisionID:     revID,
				Credits:        30,
				IdempotencyKey: idemKey,
			})
			if err != nil {
				t.Errorf("concurrent duplicate reserve failed: %v", err)
				return
			}
			if res.Replayed {
				replayCount.Add(1)
			} else {
				freshCount.Add(1)
			}
		}()
	}
	close(start)
	wg.Wait()

	if freshCount.Load() != 1 || replayCount.Load() != goroutines-1 {
		t.Fatalf("expected 1 fresh + %d replays, got fresh=%d replay=%d", goroutines-1, freshCount.Load(), replayCount.Load())
	}

	w, err := svc.GetWallet(ctx, wsID)
	if err != nil {
		t.Fatalf("get wallet: %v", err)
	}
	if w.AvailableCredits != 70 || w.FrozenCredits != 30 {
		t.Fatalf("expected available=70 frozen=30, got available=%d frozen=%d", w.AvailableCredits, w.FrozenCredits)
	}

	// Reusing the same idempotency key with a different amount must fail with ErrIdempotencyConflict.
	_, err = svc.ReserveCredits(ctx, billing.ReserveInput{
		WorkspaceID:    wsID,
		OrderID:        orderID,
		RevisionID:     revID,
		Credits:        40,
		IdempotencyKey: idemKey,
	})
	if !errors.Is(err, billing.ErrIdempotencyConflict) {
		t.Fatalf("expected ErrIdempotencyConflict, got %v", err)
	}
}

func TestTwoPhase_SettleSurplusQuoteCapAndConcurrentRefund(t *testing.T) {
	t.Parallel()
	gdb := openTestDB(t)
	svc := billing.NewService(gdb)
	ctx := context.Background()
	wsID := createWorkspace(t, gdb)

	if _, err := svc.TopUp(ctx, billing.TopUpInput{
		WorkspaceID:    wsID,
		Credits:        100,
		IdempotencyKey: "topup-" + uuid.NewString(),
	}); err != nil {
		t.Fatalf("topup: %v", err)
	}

	// 1. Reserve 50 -> Settle actual 35 (15 surplus refunded back to available).
	o1, v1 := createOrderRevision(t, gdb, wsID)
	r1, err := svc.ReserveCredits(ctx, billing.ReserveInput{
		WorkspaceID:    wsID,
		OrderID:        o1,
		RevisionID:     v1,
		Credits:        50,
		IdempotencyKey: "res-1-" + uuid.NewString(),
	})
	if err != nil {
		t.Fatalf("reserve 1: %v", err)
	}

	settleKey1 := "settle-1-" + uuid.NewString()
	s1, err := svc.SettleCredits(ctx, billing.SettleInput{
		WorkspaceID:           wsID,
		ReservationID:         r1.Reservation.ID,
		ActualCredits:         35,
		ProviderCostUSDMicros: 420_000,
		IdempotencyKey:        settleKey1,
		Note:                  "render complete",
	})
	if err != nil {
		t.Fatalf("settle 1: %v", err)
	}
	if s1.ChargedCredits != 35 || s1.ReleasedCredits != 15 || s1.Wallet.AvailableCredits != 65 || s1.Wallet.FrozenCredits != 0 {
		t.Fatalf("unexpected settle 1 result: %+v", s1)
	}

	// Replay settle with same key succeeds idempotently.
	s1Replay, err := svc.SettleCredits(ctx, billing.SettleInput{
		WorkspaceID:           wsID,
		ReservationID:         r1.Reservation.ID,
		ActualCredits:         35,
		ProviderCostUSDMicros: 420_000,
		IdempotencyKey:        settleKey1,
	})
	if err != nil || !s1Replay.Replayed {
		t.Fatalf("expected idempotent settle replay, got err=%v replayed=%v", err, s1Replay.Replayed)
	}

	// Refund after settle must be rejected.
	if _, err := svc.RefundCredits(ctx, billing.RefundInput{
		WorkspaceID:    wsID,
		ReservationID:  r1.Reservation.ID,
		IdempotencyKey: "refund-after-settle-" + uuid.NewString(),
	}); !errors.Is(err, billing.ErrReservationAlreadyFinalized) {
		t.Fatalf("expected ErrReservationAlreadyFinalized, got %v", err)
	}

	// 2. Quote-lock cap ("多退少不補"): Reserve 20, actual cost reports 35 -> user only charged 20.
	o2, v2 := createOrderRevision(t, gdb, wsID)
	r2, err := svc.ReserveCredits(ctx, billing.ReserveInput{
		WorkspaceID:    wsID,
		OrderID:        o2,
		RevisionID:     v2,
		Credits:        20,
		IdempotencyKey: "res-2-" + uuid.NewString(),
	})
	if err != nil {
		t.Fatalf("reserve 2: %v", err)
	}
	s2, err := svc.SettleCredits(ctx, billing.SettleInput{
		WorkspaceID:           wsID,
		ReservationID:         r2.Reservation.ID,
		ActualCredits:         35,
		ProviderCostUSDMicros: 900_000,
		IdempotencyKey:        "settle-2-" + uuid.NewString(),
	})
	if err != nil {
		t.Fatalf("settle 2: %v", err)
	}
	if s2.ChargedCredits != 20 || s2.ReleasedCredits != 0 || s2.Wallet.AvailableCredits != 45 || s2.Wallet.FrozenCredits != 0 {
		t.Fatalf("expected quote-capped charge=20 available=45, got %+v", s2)
	}

	// 3. Reserve 25 -> 10 goroutines race Refund with same key -> refunded exactly once.
	o3, v3 := createOrderRevision(t, gdb, wsID)
	r3, err := svc.ReserveCredits(ctx, billing.ReserveInput{
		WorkspaceID:    wsID,
		OrderID:        o3,
		RevisionID:     v3,
		Credits:        25,
		IdempotencyKey: "res-3-" + uuid.NewString(),
	})
	if err != nil {
		t.Fatalf("reserve 3: %v", err)
	}

	refundKey := "refund-3-" + uuid.NewString()
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			if _, err := svc.RefundCredits(ctx, billing.RefundInput{
				WorkspaceID:    wsID,
				ReservationID:  r3.Reservation.ID,
				IdempotencyKey: refundKey,
				Note:           "worker failed",
			}); err != nil {
				t.Errorf("concurrent refund error: %v", err)
			}
		}()
	}
	close(start)
	wg.Wait()

	w, err := svc.GetWallet(ctx, wsID)
	if err != nil {
		t.Fatalf("get wallet: %v", err)
	}
	if w.AvailableCredits != 45 || w.FrozenCredits != 0 {
		t.Fatalf("expected wallet available=45 frozen=0 after refund, got available=%d frozen=%d", w.AvailableCredits, w.FrozenCredits)
	}
}

func TestRedeemCode_ConcurrentUsageCapAndSingleClaimPerWorkspace(t *testing.T) {
	t.Parallel()
	gdb := openTestDB(t)
	svc := billing.NewService(gdb)
	ctx := context.Background()

	code := "BETA-" + uuid.NewString()[:8]
	if _, err := svc.CreateRedeemCode(ctx, billing.CreateRedeemCodeInput{
		Code:    code,
		Credits: 50,
		MaxUses: 3,
	}); err != nil {
		t.Fatalf("create redeem code: %v", err)
	}

	const contenders = 10
	workspaces := make([]uuid.UUID, contenders)
	for i := 0; i < contenders; i++ {
		workspaces[i] = createWorkspace(t, gdb)
	}

	var (
		won       atomic.Int32
		exhausted atomic.Int32
		winnerWS  uuid.UUID
		winnerMu  sync.Mutex
		wg        sync.WaitGroup
		start     = make(chan struct{})
	)
	for i := 0; i < contenders; i++ {
		wg.Add(1)
		go func(ws uuid.UUID) {
			defer wg.Done()
			<-start
			_, err := svc.RedeemCode(ctx, ws, code)
			switch {
			case err == nil:
				won.Add(1)
				winnerMu.Lock()
				winnerWS = ws
				winnerMu.Unlock()
			case errors.Is(err, billing.ErrRedeemCodeExhausted):
				exhausted.Add(1)
			default:
				t.Errorf("unexpected redeem error: %v", err)
			}
		}(workspaces[i])
	}
	close(start)
	wg.Wait()

	if won.Load() != 3 || exhausted.Load() != 7 {
		t.Fatalf("expected 3 winners and 7 exhausted, got won=%d exhausted=%d", won.Load(), exhausted.Load())
	}

	// Winner trying to claim the same code a second time must be rejected.
	if _, err := svc.RedeemCode(ctx, winnerWS, code); !errors.Is(err, billing.ErrRedeemCodeAlreadyClaimed) {
		t.Fatalf("expected ErrRedeemCodeAlreadyClaimed, got %v", err)
	}
}
