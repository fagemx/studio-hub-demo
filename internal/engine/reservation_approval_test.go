package engine_test

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/studio-hub/studio-hub/internal/billing"
	"github.com/studio-hub/studio-hub/internal/engine"
	"github.com/studio-hub/studio-hub/pkg/workercontract"
)

type approvalFaultKey struct{}

func quotedReservationOrder(t *testing.T, h *testHarness) engine.OrderDetail {
	t.Helper()
	ctx := context.Background()
	workerType := "reservation." + uuid.NewString()
	h.insertTestLine(t, workerType, "Reservation approval fixture", "meme", workerType,
		`{"required":["script_or_topic"]}`, `{"base_credits":10,"per_second_credits":0,"default_seconds":3,"margin_multiplier":1}`)
	user, ws := h.createUser(t, 100)
	order, err := h.engine.CreateOrder(ctx, engine.CreateOrderInput{
		WorkspaceID: ws, UserID: user, LineSlug: workerType, Aspect: "9:16", Inputs: map[string]any{"script_or_topic": "approval fixture"},
	})
	if err != nil {
		t.Fatal(err)
	}
	return finishReservationPreview(t, h, order)
}

func finishReservationPreview(t *testing.T, h *testHarness, order engine.OrderDetail) engine.OrderDetail {
	t.Helper()
	ctx := context.Background()
	if _, err := h.engine.RequestPreview(ctx, order.Order.WorkspaceID, order.Order.ID); err != nil {
		t.Fatal(err)
	}
	env, err := h.engine.ClaimJob(ctx, workercontract.ClaimRequest{WorkerID: "reservation-preview", SupportedTypes: []string{order.Order.LineSlug}})
	if err != nil || env == nil || env.OrderID != order.Order.ID {
		t.Fatalf("claim preview: %+v %v", env, err)
	}
	ready, err := h.engine.CompleteJob(ctx, env.JobID, workercontract.CompleteRequest{
		WorkerID: "reservation-preview", LeaseToken: env.LeaseToken,
		VideoStorageKey: env.OutputTargets.VideoStorageKey, ManifestStorageKey: env.OutputTargets.ManifestStorageKey,
	})
	if err != nil {
		t.Fatal(err)
	}
	return ready
}

func reservationApprovalInput(order engine.OrderDetail) engine.ApproveSpendInput {
	amount := order.CurrentRevision.QuoteCredits
	return engine.ApproveSpendInput{WorkspaceID: order.Order.WorkspaceID, OrderID: order.Order.ID,
		QuoteHash: order.CurrentRevision.QuoteHash, IdempotencyKey: uuid.NewString(),
		ExpectedRevisionID: order.CurrentRevision.ID, ExpectedCredits: &amount}
}

func assertApprovalLedgerState(t *testing.T, h *testHarness, workspace uuid.UUID, frozen, reservations, jobs, ledger int64) {
	t.Helper()
	wallet, err := h.billing.GetWallet(context.Background(), workspace)
	if err != nil || wallet.FrozenCredits != frozen || wallet.AvailableCredits != 100-frozen {
		t.Fatalf("unexpected wallet: %+v %v", wallet, err)
	}
	for _, check := range []struct {
		model any
		count int64
	}{
		{&billing.CreditReservation{}, reservations}, {&billing.LedgerEntry{}, ledger},
	} {
		var count int64
		if err := h.gdb.Model(check.model).Where("workspace_id = ?", workspace).Count(&count).Error; err != nil || count != check.count {
			t.Fatalf("unexpected %T count=%d want=%d err=%v", check.model, count, check.count, err)
		}
	}
	var count int64
	if err := h.gdb.Model(&engine.JobStep{}).Where("workspace_id = ? AND mode = ?", workspace, workercontract.ModeRenderFinal).Count(&count).Error; err != nil || count != jobs {
		t.Fatalf("unexpected render job count=%d want=%d err=%v", count, jobs, err)
	}
}

func TestReservationApprovalRejectsStaleRevisionWithoutLedgerChanges(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	old := quotedReservationOrder(t, h)
	newRevision, err := h.engine.CreateRevision(context.Background(), engine.CreateRevisionInput{
		WorkspaceID: old.Order.WorkspaceID, OrderID: old.Order.ID, Inputs: map[string]any{"script_or_topic": "new revision"},
	})
	if err != nil {
		t.Fatal(err)
	}
	current := finishReservationPreview(t, h, newRevision)
	in := reservationApprovalInput(current)
	in.ExpectedRevisionID = old.CurrentRevision.ID
	if _, err := h.engine.ApproveSpend(context.Background(), in); !errors.Is(err, billing.ErrOrderOrRevisionNotFound) {
		t.Fatalf("stale revision was not rejected: %v", err)
	}
	assertApprovalLedgerState(t, h, in.WorkspaceID, 0, 0, 0, 1)
}

func TestReservationApprovalRechecksAmountBeforeNewApprovalAndReplay(t *testing.T) {
	t.Parallel()
	for _, replay := range []bool{false, true} {
		name := "new"
		if replay {
			name = "replay"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h := newHarness(t)
			order := quotedReservationOrder(t, h)
			in := reservationApprovalInput(order)
			frozen, records, ledger := int64(0), int64(0), int64(1)
			if replay {
				if _, err := h.engine.ApproveSpend(context.Background(), in); err != nil {
					t.Fatal(err)
				}
				frozen, records, ledger = order.CurrentRevision.QuoteCredits, 1, 2
			}
			for _, amount := range []int64{-1, 0, order.CurrentRevision.QuoteCredits - 1, order.CurrentRevision.QuoteCredits + 1} {
				in.ExpectedCredits = &amount
				want := engine.ErrQuoteMismatch
				if amount <= 0 {
					want = billing.ErrInvalidAmount
				}
				if _, err := h.engine.ApproveSpend(context.Background(), in); !errors.Is(err, want) {
					t.Fatalf("amount %d returned %v, want %v", amount, err, want)
				}
				assertApprovalLedgerState(t, h, in.WorkspaceID, frozen, records, records, ledger)
			}
			in.ExpectedCredits = &order.CurrentRevision.QuoteCredits
			in.ExpectedRevisionID = uuid.New()
			if _, err := h.engine.ApproveSpend(context.Background(), in); !errors.Is(err, billing.ErrOrderOrRevisionNotFound) {
				t.Fatalf("revision mismatch bypassed replay validation: %v", err)
			}
			assertApprovalLedgerState(t, h, in.WorkspaceID, frozen, records, records, ledger)
		})
	}
}

func TestReservationApprovalRollsBackJobFailureThenCreatesOneLinkedJob(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	order := quotedReservationOrder(t, h)
	in := reservationApprovalInput(order)
	events := h.broker.Subscribe(t.Context(), in.WorkspaceID)
	failure := errors.New("injected queued-job insert failure")
	if err := h.gdb.Callback().Create().Before("gorm:create").Register("test:approval-job-failure:"+uuid.NewString(), func(tx *gorm.DB) {
		if tx.Statement.Context.Value(approvalFaultKey{}) == true && tx.Statement.Table == "job_steps" {
			tx.AddError(failure)
		}
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.engine.ApproveSpend(context.WithValue(context.Background(), approvalFaultKey{}, true), in); !errors.Is(err, failure) {
		t.Fatalf("job failure was swallowed: %v", err)
	}
	assertNoApprovalEvents(t, events)
	assertApprovalLedgerState(t, h, in.WorkspaceID, 0, 0, 0, 1)
	var revision engine.OrderRevision
	if err := h.gdb.First(&revision, "id = ?", order.CurrentRevision.ID).Error; err != nil || revision.ReservationID != nil {
		t.Fatalf("failed transaction left reservation_id: %+v %v", revision, err)
	}
	approved, err := h.engine.ApproveSpend(context.Background(), in)
	if err != nil || approved.Revision.ReservationID == nil || *approved.Revision.ReservationID != approved.Reservation.Reservation.ID ||
		approved.Job.ID == uuid.Nil || approved.Job.RevisionID != approved.Revision.ID || approved.Order.Status != engine.OrderStatusPaidQueued {
		t.Fatalf("approval was not linked atomically: %+v %v", approved, err)
	}
	var wg sync.WaitGroup
	results := make(chan engine.ApproveSpendResult, 5)
	errorsCh := make(chan error, 5)
	for range 5 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			result, err := h.engine.ApproveSpend(context.Background(), in)
			results <- result
			errorsCh <- err
		}()
	}
	wg.Wait()
	close(results)
	close(errorsCh)
	for err := range errorsCh {
		if err != nil {
			t.Fatal(err)
		}
	}
	for result := range results {
		if !result.Reservation.Replayed || result.Job.ID != approved.Job.ID || result.Reservation.Reservation.ID != approved.Reservation.Reservation.ID {
			t.Fatalf("replay created a different approval: %+v", result)
		}
	}
	assertApprovalLedgerState(t, h, in.WorkspaceID, order.CurrentRevision.QuoteCredits, 1, 1, 2)
}

func TestReservationApprovalReplayRejectsMissingJob(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	order := quotedReservationOrder(t, h)
	in := reservationApprovalInput(order)
	approved, err := h.engine.ApproveSpend(context.Background(), in)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.gdb.Where("id = ?", approved.Job.ID).Delete(&engine.JobStep{}).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := h.engine.ApproveSpend(context.Background(), in); !errors.Is(err, engine.ErrInvalidState) {
		t.Fatalf("missing render job returned successful replay: %v", err)
	}
	assertApprovalLedgerState(t, h, in.WorkspaceID, order.CurrentRevision.QuoteCredits, 1, 0, 2)
}

func TestReservationApprovalReplayPropagatesReadFailures(t *testing.T) {
	t.Parallel()
	for _, table := range []string{"job_steps", "wallets", "credit_reservations"} {
		t.Run(table, func(t *testing.T) {
			t.Parallel()
			h := newHarness(t)
			order := quotedReservationOrder(t, h)
			in := reservationApprovalInput(order)
			if _, err := h.engine.ApproveSpend(context.Background(), in); err != nil {
				t.Fatal(err)
			}
			failure := errors.New("injected replay read failure")
			if err := h.gdb.Callback().Query().Before("gorm:query").Register("test:approval-read-failure:"+uuid.NewString(), func(tx *gorm.DB) {
				if tx.Statement.Context.Value(approvalFaultKey{}) == true && tx.Statement.Table == table {
					tx.AddError(failure)
				}
			}); err != nil {
				t.Fatal(err)
			}
			if _, err := h.engine.ApproveSpend(context.WithValue(context.Background(), approvalFaultKey{}, true), in); !errors.Is(err, failure) {
				t.Fatalf("%s replay error was swallowed: %v", table, err)
			}
			assertApprovalLedgerState(t, h, in.WorkspaceID, order.CurrentRevision.QuoteCredits, 1, 1, 2)
		})
	}
}

func TestReservationApprovalScopesCurrentRevisionToOrderAndWorkspace(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	order := quotedReservationOrder(t, h)
	peer := quotedReservationOrder(t, h)
	// A malformed pointer must never turn into a reservation on another tenant's
	// revision, even when the caller supplies that revision's valid quote fields.
	if err := h.gdb.Model(&engine.Order{}).Where("id = ?", order.Order.ID).Update("current_revision_id", peer.CurrentRevision.ID).Error; err != nil {
		t.Fatal(err)
	}
	in := reservationApprovalInput(peer)
	in.WorkspaceID, in.OrderID = order.Order.WorkspaceID, order.Order.ID
	if _, err := h.engine.ApproveSpend(context.Background(), in); !errors.Is(err, billing.ErrOrderOrRevisionNotFound) {
		t.Fatalf("foreign current-revision pointer was not rejected: %v", err)
	}
	assertApprovalLedgerState(t, h, order.Order.WorkspaceID, 0, 0, 0, 1)
	assertApprovalLedgerState(t, h, peer.Order.WorkspaceID, 0, 0, 0, 1)
	if err := h.gdb.Model(&engine.Order{}).Where("id = ?", order.Order.ID).Update("current_revision_id", order.CurrentRevision.ID).Error; err != nil {
		t.Fatal(err)
	}
}
