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

func queuedPreview(t *testing.T, h *testHarness) *workercontract.JobEnvelope {
	t.Helper()
	ctx := context.Background()
	workerType := "security." + uuid.NewString()
	h.insertTestLine(t, workerType, "Security fixture", "meme", workerType, `{"required":["script_or_topic"]}`, `{"base_credits":10,"per_second_credits":0,"default_seconds":3,"margin_multiplier":1}`)
	user, ws := h.createUser(t, 0)
	ord, err := h.engine.CreateOrder(ctx, engine.CreateOrderInput{WorkspaceID: ws, UserID: user, LineSlug: workerType, Aspect: "9:16", Inputs: map[string]any{"script_or_topic": "fixture"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = h.engine.RequestPreview(ctx, ws, ord.Order.ID); err != nil {
		t.Fatal(err)
	}
	env, err := h.engine.ClaimJob(ctx, workercontract.ClaimRequest{WorkerID: "reused-worker", SupportedTypes: []string{workerType}})
	if err != nil || env == nil {
		t.Fatalf("claim: %+v %v", env, err)
	}
	return env
}

func TestPreviewCompletionWithSingleConnection(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	env := queuedPreview(t, h)
	sqlDB, err := h.gdb.DB()
	if err != nil {
		t.Fatal(err)
	}
	sqlDB.SetMaxOpenConns(1)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	done, err := h.engine.CompleteJob(ctx, env.JobID, workercontract.CompleteRequest{ManifestStorageKey: env.OutputTargets.ManifestStorageKey, WorkerID: "reused-worker", LeaseToken: env.LeaseToken, VideoStorageKey: env.OutputTargets.VideoStorageKey})
	if err != nil || done.Order.Status != engine.OrderStatusPreviewReady {
		t.Fatalf("single connection completion: %v", err)
	}
}

func TestLeaseEpochRejectsOldCallbacksAndChangesOutputKey(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	ctx := context.Background()
	old := queuedPreview(t, h)
	if _, err := h.engine.FailJob(ctx, old.JobID, workercontract.FailRequest{WorkerID: "reused-worker", LeaseToken: old.LeaseToken, Retryable: true}); err != nil {
		t.Fatal(err)
	}
	fresh, err := h.engine.ClaimJob(ctx, workercontract.ClaimRequest{WorkerID: "reused-worker", SupportedTypes: []string{old.WorkerType}})
	if err != nil || fresh == nil {
		t.Fatal(err)
	}
	if old.LeaseToken == fresh.LeaseToken || old.OutputTargets.VideoStorageKey == fresh.OutputTargets.VideoStorageKey {
		t.Fatal("lease reused authority/output")
	}
	if _, err := h.engine.HeartbeatJob(ctx, old.JobID, workercontract.HeartbeatRequest{WorkerID: "reused-worker", LeaseToken: old.LeaseToken}); !errors.Is(err, engine.ErrLeaseMismatch) {
		t.Fatalf("old heartbeat: %v", err)
	}
	if _, err := h.engine.CompleteJob(ctx, old.JobID, workercontract.CompleteRequest{ManifestStorageKey: old.OutputTargets.ManifestStorageKey, WorkerID: "reused-worker", LeaseToken: old.LeaseToken, VideoStorageKey: old.OutputTargets.VideoStorageKey}); !errors.Is(err, engine.ErrLeaseMismatch) {
		t.Fatalf("old complete: %v", err)
	}
	if _, err := h.engine.FailJob(ctx, old.JobID, workercontract.FailRequest{WorkerID: "reused-worker", LeaseToken: old.LeaseToken}); !errors.Is(err, engine.ErrLeaseMismatch) {
		t.Fatalf("old fail: %v", err)
	}
	if _, err := h.engine.CompleteJob(ctx, fresh.JobID, workercontract.CompleteRequest{ManifestStorageKey: fresh.OutputTargets.ManifestStorageKey, WorkerID: "reused-worker", LeaseToken: fresh.LeaseToken, VideoStorageKey: old.OutputTargets.VideoStorageKey}); !errors.Is(err, engine.ErrInvalidInput) {
		t.Fatalf("old output accepted by fresh lease: %v", err)
	}
	if err := h.gdb.Model(&engine.JobStep{}).Where("id = ?", fresh.JobID).Update("lease_expires_at", time.Now().Add(-time.Second)).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := h.engine.HeartbeatJob(ctx, fresh.JobID, workercontract.HeartbeatRequest{WorkerID: "reused-worker", LeaseToken: fresh.LeaseToken}); !errors.Is(err, engine.ErrLeaseMismatch) {
		t.Fatalf("expired heartbeat: %v", err)
	}
}
