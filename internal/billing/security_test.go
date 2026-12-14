package billing_test

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/studio-hub/studio-hub/internal/billing"
)

func TestReserveRejectsForeignMissingAndMismatchedReferences(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	a, b := createWorkspace(t, db), createWorkspace(t, db)
	oa, ra := createOrderRevision(t, db, a)
	ob, rb := createOrderRevision(t, db, b)
	oa2, ra2 := createOrderRevision(t, db, a)
	_ = oa2
	svc := billing.NewService(db)
	ctx := context.Background()
	if _, err := svc.TopUp(ctx, billing.TopUpInput{WorkspaceID: a, Credits: 100, IdempotencyKey: uuid.NewString()}); err != nil {
		t.Fatal(err)
	}
	for _, pair := range [][2]uuid.UUID{{ob, rb}, {uuid.New(), uuid.New()}, {oa, ra2}} {
		_, err := svc.ReserveCredits(ctx, billing.ReserveInput{WorkspaceID: a, OrderID: pair[0], RevisionID: pair[1], Credits: 10, IdempotencyKey: uuid.NewString()})
		if !errors.Is(err, billing.ErrOrderOrRevisionNotFound) {
			t.Fatalf("expected isolated not-found, got %v", err)
		}
	}
	w, err := svc.GetWallet(ctx, a)
	if err != nil || w.AvailableCredits != 100 || w.FrozenCredits != 0 {
		t.Fatalf("wallet changed: %+v %v", w, err)
	}
	if _, err := svc.ReserveCredits(ctx, billing.ReserveInput{WorkspaceID: a, OrderID: oa, RevisionID: ra, Credits: 10, IdempotencyKey: uuid.NewString()}); err != nil {
		t.Fatal(err)
	}
}

func TestTopupConcurrentKeyAcrossTenantsReturnsConflictWithoutPartialCredit(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	svc := billing.NewService(db)
	ctx := context.Background()
	workspaces := []uuid.UUID{createWorkspace(t, db), createWorkspace(t, db)}
	key := uuid.NewString()
	start := make(chan struct{})
	results := make(chan error, 2)
	var wg sync.WaitGroup
	for _, ws := range workspaces {
		wg.Add(1)
		go func(ws uuid.UUID) {
			defer wg.Done()
			<-start
			_, err := svc.TopUp(ctx, billing.TopUpInput{WorkspaceID: ws, Credits: 10, IdempotencyKey: key})
			results <- err
		}(ws)
	}
	close(start)
	wg.Wait()
	close(results)
	winners, conflicts := 0, 0
	for err := range results {
		if err == nil {
			winners++
		} else if errors.Is(err, billing.ErrIdempotencyConflict) {
			conflicts++
		} else {
			t.Fatal(err)
		}
	}
	var total int64
	for _, ws := range workspaces {
		w, err := svc.GetWallet(ctx, ws)
		if err != nil {
			t.Fatal(err)
		}
		total += w.AvailableCredits
	}
	if winners != 1 || conflicts != 1 || total != 10 {
		t.Fatalf("winners=%d conflicts=%d total=%d", winners, conflicts, total)
	}
}
