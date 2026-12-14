package auth

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/studio-hub/studio-hub/internal/realtime"
)

func TestSessionPrincipalExpiryAndUncachedValidation(t *testing.T) {
	t.Parallel()
	f := newRevocationFixture(t)
	ctx := context.Background()
	var principal Principal
	for range 2 {
		var err error
		principal, err = f.svc.AuthenticateBearer(ctx, f.token.BearerToken)
		if err != nil || principal.ExpiresAt.IsZero() || !principal.ExpiresAt.Equal(f.rec.ExpiresAt) {
			t.Fatalf("DB/cache principal expiry mismatch: %+v %v", principal, err)
		}
	}
	if err := f.svc.ValidatePrincipal(ctx, principal); err != nil {
		t.Fatalf("valid principal rejected: %v", err)
	}
	foreign := principal
	foreign.WorkspaceID = uuid.New()
	if err := f.svc.ValidatePrincipal(ctx, foreign); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("principal workspace identity not checked: %v", err)
	}
	if err := f.db.Model(&AuthToken{}).Where("id = ?", f.rec.ID).Update("revoked_at", time.Now()).Error; err != nil {
		t.Fatal(err)
	}
	// The auth cache still contains the prior token; stream validation must query DB.
	if err := f.svc.ValidatePrincipal(ctx, principal); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("stream validation trusted stale cached principal: %v", err)
	}
}

func TestSessionRevokeNotifiesOtherInstancesAfterRequestCancellation(t *testing.T) {
	t.Parallel()
	f := newRevocationFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	watchCtx, stopWatch, err := realtime.NewBroker(nil).WatchToken(context.Background(), f.rec.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer stopWatch()
	// Cancel only after the database commit, when side effects must still finish.
	if err := f.db.Callback().Update().After("gorm:commit_or_rollback_transaction").Register("test:cancel-after-session-revoke", func(tx *gorm.DB) {
		if tx.Statement.Table == "auth_tokens" {
			cancel()
		}
	}); err != nil {
		t.Fatal(err)
	}
	if err := f.svc.RevokeToken(ctx, f.caller, f.rec.ID); err != nil {
		t.Fatalf("committed revoke was cancelled before notification/fence: %v", err)
	}
	if ctx.Err() == nil {
		t.Fatal("test did not cancel request after DB commit")
	}
	select {
	case <-watchCtx.Done():
		if !errors.Is(context.Cause(watchCtx), realtime.ErrTokenRevoked) {
			t.Fatalf("wrong local revocation cause: %v", context.Cause(watchCtx))
		}
	default:
		t.Fatal("different Broker instance missed revocation")
	}
}
