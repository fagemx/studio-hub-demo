package httpapi_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
	"gorm.io/gorm"

	"github.com/studio-hub/studio-hub/internal/auth"
	"github.com/studio-hub/studio-hub/internal/billing"
	"github.com/studio-hub/studio-hub/internal/engine"
	"github.com/studio-hub/studio-hub/internal/realtime"
	"github.com/studio-hub/studio-hub/pkg/workercontract"
)

func TestApproveSpend_MixedRequestsAndReplay(t *testing.T) {
	t.Parallel()
	rdb := newTestRedisClient(t)
	handler, db, cfg := setupTestServerWithBroker(t, realtime.NewBroker(rdb))
	user := registerAndLogin(t, handler, uuid.NewString()+"@example.test", "Password123!")
	topup := doJSON(t, handler, http.MethodPost, "/api/v1/admin/topup", map[string]any{
		"workspace_id": user.workspaceID, "credits": 100, "idempotency_key": uuid.NewString(),
	}, map[string]string{"X-Admin-Token": cfg.AdminToken}, nil)
	if topup.Code != http.StatusOK {
		t.Fatalf("topup: %d %s", topup.Code, topup.Body.String())
	}

	order, revision, key := uuid.New(), uuid.New(), uuid.NewString()
	line := "replay-" + uuid.NewString()
	checkSignals := watchApprovalSignals(t, rdb, user.workspaceID, line, order)
	seed := func(query string, args ...any) {
		t.Helper()
		if err := db.Exec(query, args...).Error; err != nil {
			t.Fatal(err)
		}
	}
	seed(`INSERT INTO studio_lines (slug,name,category,worker_type,supported_aspects,input_schema_json,pricing_rule_json,pricing_version,active)
		VALUES (?, 'replay', 'ecom', ?, '["9:16"]', '{}', '{}', 1, true)`, line, line)
	seed(`INSERT INTO orders (id,workspace_id,created_by_user_id,line_slug,aspect,status)
		SELECT ?, id, owner_user_id, ?, '9:16', 'PREVIEW_READY' FROM workspaces WHERE id = ?`, order, line, user.workspaceID)
	seed(`INSERT INTO order_revisions (id,order_id,workspace_id,rev_no,kind,quote_hash,quote_credits,quote_expires_at)
		VALUES (?,?,?,1,'INITIAL','current',40,now() + interval '1 hour')`, revision, order, user.workspaceID)
	seed(`UPDATE orders SET current_revision_id = ? WHERE id = ?`, revision, order)

	approve := "/api/v1/orders/" + order.String() + "/approve-spend"
	const reserve = "/api/v1/billing/reservations"
	requests := []struct {
		path  string
		body  map[string]any
		valid bool
	}{
		{approve, map[string]any{"quote_hash": "current"}, true},
		{approve, map[string]any{"quote_hash": "stale"}, false},
		{reserve, map[string]any{"order_id": order, "revision_id": revision, "credits": 40}, true},
		{reserve, map[string]any{"order_id": order, "revision_id": revision, "credits": 41}, false},
	}

	// Hold the first four transactions just before the order lock. A start
	// signal alone would allow one handler to finish before the others enter.
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	var waiting atomic.Int32
	ready := make(chan struct{})
	if err := db.Callback().Query().Before("gorm:query").Register("test:quote-overlap", func(tx *gorm.DB) {
		if _, locked := tx.Statement.Clauses["FOR"]; !locked || tx.Statement.Table != "orders" {
			return
		}
		// Billing locks the order again inside the same transaction.
		select {
		case <-ready:
			return
		default:
		}
		if waiting.Add(1) == int32(len(requests)) {
			close(ready)
		}
		select {
		case <-ready:
		case <-ctx.Done():
			tx.AddError(ctx.Err())
		}
	}); err != nil {
		t.Fatal(err)
	}

	// Repeat after commit so even an invalid request that arrived first
	// must be checked again with a key that has already succeeded.
	var jobID, reservationID uuid.UUID
	for _, phase := range []string{"race", "replay"} {
		var wg sync.WaitGroup
		responses := make([]*httptest.ResponseRecorder, len(requests))
		for i, tc := range requests {
			tc.body["idempotency_key"] = key
			data, err := json.Marshal(tc.body)
			if err != nil {
				t.Fatal(err)
			}
			req := httptest.NewRequestWithContext(ctx, http.MethodPost, tc.path, bytes.NewReader(data))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set(auth.CSRFHeaderName, user.csrf)
			req.AddCookie(user.cookie)
			rec := httptest.NewRecorder()
			responses[i] = rec
			wg.Go(func() {
				handler.ServeHTTP(rec, req)
			})
		}
		wg.Wait()
		if phase == "race" {
			if waiting.Load() != int32(len(requests)) || ctx.Err() != nil {
				t.Fatalf("only %d requests reached the order lock before timeout", waiting.Load())
			}
			t.Logf("%d HTTP requests reached the order lock together", waiting.Load())
		}

		created := 0
		for i, tc := range requests {
			rec := responses[i]
			if !tc.valid {
				var problem struct{ Error string }
				mustDecode(t, rec.Body.Bytes(), &problem)
				if rec.Code != http.StatusConflict || problem.Error != "quote_or_state_conflict" {
					t.Errorf("%s: wrong quote at %s: got %d %s, want 409 quote_or_state_conflict", phase, tc.path, rec.Code, problem.Error)
				}
				continue
			}
			var result billing.ReserveResult
			newStatus := http.StatusCreated
			if tc.path == approve {
				var approval engine.ApproveSpendResult
				mustDecode(t, rec.Body.Bytes(), &approval)
				result, newStatus = approval.Reservation, http.StatusAccepted
				if phase == "race" {
					jobID = approval.Job.ID
				}
				if jobID == uuid.Nil || approval.Job.ID != jobID || approval.Job.RevisionID != revision {
					t.Fatalf("%s: unexpected job %s for revision %s", phase, approval.Job.ID, approval.Job.RevisionID)
				}
			} else {
				mustDecode(t, rec.Body.Bytes(), &result)
			}
			if reservationID == uuid.Nil {
				reservationID = result.Reservation.ID
			}
			if reservationID == uuid.Nil || result.Reservation.ID != reservationID || result.Reservation.ReservedCredits != 40 {
				t.Fatalf("%s: unexpected reservation at %s: %+v", phase, tc.path, result.Reservation)
			}
			if result.Replayed {
				newStatus = http.StatusOK
			} else {
				created++
			}
			if rec.Code != newStatus {
				t.Errorf("%s: %s: got %d, want %d", phase, tc.path, rec.Code, newStatus)
			}
		}
		if (phase == "race" && created != 1) || (phase == "replay" && created != 0) {
			t.Errorf("%s: %d fresh approvals", phase, created)
		}
		if phase == "race" {
			checkSignals(jobID, "order.paid_queued", "wakeup")
		} else {
			checkSignals(jobID)
		}
	}

	// A matching key must not make a request for another revision valid.
	wrongRevision := doJSON(t, handler, http.MethodPost, reserve, map[string]any{
		"order_id": order, "revision_id": uuid.New(), "credits": 40, "idempotency_key": key,
	}, map[string]string{auth.CSRFHeaderName: user.csrf}, []*http.Cookie{user.cookie})
	var problem struct{ Error string }
	mustDecode(t, wrongRevision.Body.Bytes(), &problem)
	if wrongRevision.Code != http.StatusNotFound || problem.Error != "order_or_revision_not_found" {
		t.Fatalf("wrong revision: got %d %s", wrongRevision.Code, problem.Error)
	}

	for _, model := range []any{&billing.CreditReservation{}, &billing.LedgerEntry{}, &engine.JobStep{}} {
		var count int64
		if err := db.Model(model).Where("order_id = ?", order).Count(&count).Error; err != nil || count != 1 {
			t.Fatalf("%T count=%d, want 1, err=%v", model, count, err)
		}
	}
	var entry billing.LedgerEntry
	if err := db.First(&entry, "order_id = ?", order).Error; err != nil {
		t.Fatal(err)
	}
	if entry.EntryType != billing.EntryTypeReserve || entry.ReservationID == nil || *entry.ReservationID != reservationID ||
		entry.CreditsDelta != -40 || entry.FrozenDelta != 40 {
		t.Fatalf("unexpected reserve entry: %+v", entry)
	}
	var wallet billing.Wallet
	if err := db.First(&wallet, "workspace_id = ?", user.workspaceID).Error; err != nil {
		t.Fatal(err)
	}
	if wallet.AvailableCredits != 60 || wallet.FrozenCredits != 40 {
		t.Fatalf("expected one freeze of 40: %+v", wallet)
	}
	// Fail the actual job and replay the same approval through both endpoints.
	worker := map[string]string{"X-Worker-Secret": cfg.WorkerSecret}
	claim := doJSON(t, handler, http.MethodPost, "/internal/v1/workers/claim", workercontract.ClaimRequest{
		WorkerID: line, SupportedTypes: []string{line},
	}, worker, nil)
	var env workercontract.JobEnvelope
	mustDecode(t, claim.Body.Bytes(), &env)
	if claim.Code != http.StatusOK || env.JobID != jobID {
		t.Fatalf("claim: %d %s", claim.Code, claim.Body.String())
	}
	fail := doJSON(t, handler, http.MethodPost, "/internal/v1/workers/jobs/"+jobID.String()+"/fail", workercontract.FailRequest{
		WorkerID: line, LeaseToken: env.LeaseToken, Retryable: false, ErrorCode: "render_failed",
	}, worker, nil)
	if fail.Code != http.StatusOK {
		t.Fatalf("fail: %d %s", fail.Code, fail.Body.String())
	}
	checkSignals(jobID, "job.claimed", "job.failed")
	for _, tc := range requests {
		if !tc.valid {
			continue
		}
		rec := doJSON(t, handler, http.MethodPost, tc.path, tc.body, map[string]string{auth.CSRFHeaderName: user.csrf}, []*http.Cookie{user.cookie})
		if rec.Code != http.StatusOK {
			t.Fatalf("replay after refund at %s: %d %s", tc.path, rec.Code, rec.Body.String())
		}
		var result billing.ReserveResult
		if tc.path == approve {
			var approval engine.ApproveSpendResult
			mustDecode(t, rec.Body.Bytes(), &approval)
			if approval.Order.Status != engine.OrderStatusFailedRefunded || approval.Job.ID != jobID || approval.Job.Status != engine.JobStatusFailed {
				t.Fatalf("expected the original failed job: %+v", approval)
			}
			result = approval.Reservation
		} else {
			mustDecode(t, rec.Body.Bytes(), &result)
		}
		if !result.Replayed || result.Reservation.ID != reservationID || result.Reservation.Status != billing.ReservationStatusRefunded ||
			result.Wallet.AvailableCredits != 100 || result.Wallet.FrozenCredits != 0 {
			t.Fatalf("expected a refunded reservation at %s: %+v", tc.path, result)
		}
		checkSignals(jobID)
	}
}

// Use one raw subscription so the worker's single-slot channel cannot coalesce
// duplicate wakeups. A marker after each batch bounds the read without sleeps.
func watchApprovalSignals(t *testing.T, rdb *redis.Client, workspace, worker string, order uuid.UUID) func(uuid.UUID, ...string) {
	t.Helper()
	ctx := t.Context()
	events, wakeup, marker := "studio:events:"+workspace, "studio:jobs:wakeup:"+worker, "test:end:"+uuid.NewString()
	sub := rdb.Subscribe(ctx, events, wakeup, marker)
	t.Cleanup(func() { _ = sub.Close() })
	for range 3 {
		if _, err := sub.ReceiveTimeout(ctx, 5*time.Second); err != nil {
			t.Fatal(err)
		}
	}
	return func(jobID uuid.UUID, want ...string) {
		t.Helper()
		if n, err := rdb.Publish(ctx, marker, "end").Result(); err != nil || n != 1 {
			t.Fatalf("marker subscribers=%d err=%v", n, err)
		}
		var got []string
		for {
			raw, err := sub.ReceiveTimeout(ctx, 5*time.Second)
			if err != nil {
				t.Fatal(err)
			}
			msg, ok := raw.(*redis.Message)
			if !ok {
				t.Fatalf("unexpected subscription message: %T", raw)
			}
			switch msg.Channel {
			case events:
				var ev realtime.Event
				mustDecode(t, []byte(msg.Payload), &ev)
				if ev.OrderID != order || ev.JobID == nil || *ev.JobID != jobID {
					t.Fatalf("unexpected event: %+v", ev)
				}
				got = append(got, ev.Type)
			case wakeup:
				got = append(got, "wakeup")
			case marker:
				t.Logf("Redis notifications: %v", got)
				if !slices.Equal(got, want) {
					t.Errorf("notifications: got %v, want %v", got, want)
				}
				return
			}
		}
	}
}
