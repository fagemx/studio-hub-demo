package engine_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/studio-hub/studio-hub/internal/engine"
	"github.com/studio-hub/studio-hub/pkg/workercontract"
)

func approveOriginalQuote(t *testing.T, h *testHarness, in engine.ApproveSpendInput) engine.ApproveSpendResult {
	t.Helper()
	got, err := h.engine.ApproveSpend(t.Context(), in)
	if err != nil || got.Reservation.Replayed || got.Job.ID == uuid.Nil || got.Reservation.Reservation.ID == uuid.Nil {
		t.Fatalf("expected a fresh approval: %+v %v", got, err)
	}
	return got
}

func checkQuoteReplay(t *testing.T, h *testHarness, in engine.ApproveSpendInput, original engine.ApproveSpendResult, status string) {
	t.Helper()
	got, err := h.engine.ApproveSpend(t.Context(), in)
	if err != nil || !got.Reservation.Replayed || got.Order.Status != status ||
		got.Job.ID != original.Job.ID || got.Reservation.Reservation.ID != original.Reservation.Reservation.ID {
		t.Fatalf("expected original approval in state %s: %+v %v", status, got, err)
	}
}

func rejectChangedQuote(t *testing.T, h *testHarness, in engine.ApproveSpendInput, hash string) {
	t.Helper()
	in.QuoteHash = hash
	if _, err := h.engine.ApproveSpend(t.Context(), in); !errors.Is(err, engine.ErrQuoteMismatch) {
		t.Fatalf("changed quote: got %v, want ErrQuoteMismatch", err)
	}
}

func TestApprovalQuoteChangedWithSameKey(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	in := reservationApprovalInput(quotedReservationOrder(t, h))
	original := approveOriginalQuote(t, h, in)
	rejectChangedQuote(t, h, in, "different-quote")
	checkQuoteReplay(t, h, in, original, engine.OrderStatusPaidQueued)
	assertApprovalLedgerState(t, h, in.WorkspaceID, 10, 1, 1, 2)
}

func TestApprovalQuoteExpiry(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	in := reservationApprovalInput(quotedReservationOrder(t, h))
	original := approveOriginalQuote(t, h, in)
	unused := reservationApprovalInput(quotedReservationOrder(t, h))
	for _, input := range []engine.ApproveSpendInput{in, unused} {
		update := h.gdb.Model(&engine.OrderRevision{}).Where("id = ?", input.ExpectedRevisionID).
			Update("quote_expires_at", time.Now().UTC().Add(-time.Hour))
		if update.Error != nil || update.RowsAffected != 1 {
			t.Fatalf("expire quote: rows=%d err=%v", update.RowsAffected, update.Error)
		}
	}
	if _, err := h.engine.ApproveSpend(t.Context(), unused); !errors.Is(err, engine.ErrQuoteExpired) {
		t.Fatalf("first approval: got %v, want ErrQuoteExpired", err)
	}
	assertApprovalLedgerState(t, h, unused.WorkspaceID, 0, 0, 0, 1)
	checkQuoteReplay(t, h, in, original, engine.OrderStatusPaidQueued)
	rejectChangedQuote(t, h, in, "different-quote")
	assertApprovalLedgerState(t, h, in.WorkspaceID, 10, 1, 1, 2)
}

func TestApprovalQuoteFromPreviousRevision(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	old := quotedReservationOrder(t, h)
	draft, err := h.engine.CreateRevision(t.Context(), engine.CreateRevisionInput{
		WorkspaceID: old.Order.WorkspaceID, OrderID: old.Order.ID, Inputs: map[string]any{"script_or_topic": "revised script"},
	})
	if err != nil {
		t.Fatal(err)
	}
	in := reservationApprovalInput(finishReservationPreview(t, h, draft))
	// Keep both the current revision ID and amount valid. Only the hash is stale.
	rejectChangedQuote(t, h, in, old.CurrentRevision.QuoteHash)
	assertApprovalLedgerState(t, h, in.WorkspaceID, 0, 0, 0, 1)
	original := approveOriginalQuote(t, h, in)
	rejectChangedQuote(t, h, in, old.CurrentRevision.QuoteHash)
	checkQuoteReplay(t, h, in, original, engine.OrderStatusPaidQueued)
	assertApprovalLedgerState(t, h, in.WorkspaceID, 10, 1, 1, 2)
}

func TestApprovalQuoteChangedAfterRefund(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	order := quotedReservationOrder(t, h)
	in := reservationApprovalInput(order)
	original := approveOriginalQuote(t, h, in)
	const worker = "quote-refund"
	env, err := h.engine.ClaimJob(t.Context(), workercontract.ClaimRequest{WorkerID: worker, SupportedTypes: []string{order.Order.LineSlug}})
	if err != nil || env == nil || env.JobID != original.Job.ID {
		t.Fatalf("claim render: %+v %v", env, err)
	}
	if _, err := h.engine.FailJob(t.Context(), env.JobID, workercontract.FailRequest{
		WorkerID: worker, LeaseToken: env.LeaseToken, ErrorCode: "render_failed", Retryable: false,
	}); err != nil {
		t.Fatal(err)
	}
	rejectChangedQuote(t, h, in, "different-quote")
	checkQuoteReplay(t, h, in, original, engine.OrderStatusFailedRefunded)
	assertApprovalLedgerState(t, h, in.WorkspaceID, 0, 1, 1, 3)
}

func TestApprovalQuoteMixedConcurrentRequests(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	in := reservationApprovalInput(quotedReservationOrder(t, h))
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	// Hold only this order until two callers occupy the remaining connections
	// and all others are queued in this harness's isolated pool.
	const callers, active = 20, 2
	pool, err := h.gdb.DB()
	if err != nil {
		t.Fatal(err)
	}
	pool.SetMaxOpenConns(active + 1)
	lock := h.gdb.WithContext(ctx).Begin()
	if lock.Error != nil {
		t.Fatal(lock.Error)
	}
	defer lock.Rollback()
	if err := lock.Exec("SELECT id FROM orders WHERE id = ? FOR UPDATE", in.OrderID).Error; err != nil {
		t.Fatal(err)
	}
	base := pool.Stats().WaitCount
	type outcome struct {
		changed bool
		got     engine.ApproveSpendResult
		err     error
	}
	results := make(chan outcome, callers)
	for i := range callers {
		go func() {
			input := in
			changed := i%2 == 1
			if changed {
				input.QuoteHash = "different-quote"
			}
			got, err := h.engine.ApproveSpend(ctx, input)
			results <- outcome{changed, got, err}
		}()
	}
	tick := time.NewTicker(time.Millisecond)
	defer tick.Stop()
	for pool.Stats().WaitCount-base < callers-active {
		select {
		case <-ctx.Done():
			t.Fatalf("approvals did not overlap: %+v", pool.Stats())
		case <-tick.C:
		}
	}
	t.Logf("before releasing order lock: %d connections in use, %d pool waits", pool.Stats().InUse, pool.Stats().WaitCount-base)
	if err := lock.Rollback().Error; err != nil {
		t.Fatal(err)
	}

	var job, reservation uuid.UUID
	var fresh, replayed, rejected int
	for range callers {
		result := <-results
		if result.changed {
			if !errors.Is(result.err, engine.ErrQuoteMismatch) {
				t.Errorf("changed quote: got %v, want ErrQuoteMismatch", result.err)
			} else {
				rejected++
			}
			continue
		}
		if result.err != nil {
			t.Errorf("original quote: %v", result.err)
			continue
		}
		got := result.got
		if fresh+replayed == 0 {
			job, reservation = got.Job.ID, got.Reservation.Reservation.ID
		}
		if job == uuid.Nil || reservation == uuid.Nil || got.Job.ID != job || got.Reservation.Reservation.ID != reservation || got.Order.Status != engine.OrderStatusPaidQueued {
			t.Errorf("inconsistent approval: %+v", got)
		}
		if got.Reservation.Replayed {
			replayed++
		} else {
			fresh++
		}
	}
	t.Logf("original quote: %d fresh, %d replays. Changed quote: %d rejected", fresh, replayed, rejected)
	if fresh != 1 || replayed != 9 || rejected != 10 {
		t.Errorf("fresh=%d replayed=%d rejected=%d, want 1/9/10", fresh, replayed, rejected)
	}
	assertApprovalLedgerState(t, h, in.WorkspaceID, 10, 1, 1, 2)
}
