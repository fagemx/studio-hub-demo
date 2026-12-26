package httpapi_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/studio-hub/studio-hub/internal/auth"
	"github.com/studio-hub/studio-hub/internal/billing"
	"github.com/studio-hub/studio-hub/internal/engine"
)

func TestApproveSpend_MixedRequestsAndReplay(t *testing.T) {
	t.Parallel()
	handler, db, cfg := setupTestServer(t)
	user := registerAndLogin(t, handler, uuid.NewString()+"@example.test", "Password123!")
	topup := doJSON(t, handler, http.MethodPost, "/api/v1/admin/topup", map[string]any{
		"workspace_id": user.workspaceID, "credits": 100, "idempotency_key": uuid.NewString(),
	}, map[string]string{"X-Admin-Token": cfg.AdminToken}, nil)
	if topup.Code != http.StatusOK {
		t.Fatalf("topup: %d %s", topup.Code, topup.Body.String())
	}

	order, revision, key := uuid.New(), uuid.New(), uuid.NewString()
	line := "replay-" + uuid.NewString()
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
}
