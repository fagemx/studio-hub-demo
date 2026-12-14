package main

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/studio-hub/studio-hub/internal/engine"
	"github.com/studio-hub/studio-hub/internal/router"
	"github.com/studio-hub/studio-hub/pkg/workercontract"
)

type fakeJobLease struct {
	mu         sync.Mutex
	heartbeats []workercontract.HeartbeatRequest
	failures   []workercontract.FailRequest
	completes  []workercontract.CompleteRequest
	rejectPct  int
}

func (f *fakeJobLease) HeartbeatJob(_ context.Context, _ uuid.UUID, req workercontract.HeartbeatRequest) (engine.JobStep, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.heartbeats = append(f.heartbeats, req)
	if f.rejectPct != 0 && req.ProgressPct == f.rejectPct {
		return engine.JobStep{}, engine.ErrLeaseMismatch
	}
	return engine.JobStep{}, nil
}

func (f *fakeJobLease) FailJob(_ context.Context, _ uuid.UUID, req workercontract.FailRequest) (engine.JobStep, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.failures = append(f.failures, req)
	return engine.JobStep{}, nil
}

func (f *fakeJobLease) CompleteJob(_ context.Context, _ uuid.UUID, req workercontract.CompleteRequest) (engine.OrderDetail, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.completes = append(f.completes, req)
	return engine.OrderDetail{}, nil
}

type fakeOrchestrator struct {
	run func(context.Context, router.GenerateRequest, router.ProgressFunc) (router.ExecuteResult, error)
}

func (f fakeOrchestrator) Execute(ctx context.Context, req router.GenerateRequest, progress router.ProgressFunc) (router.ExecuteResult, error) {
	return f.run(ctx, req, progress)
}

type fakeOutputStore struct {
	keys []string
}

func (f *fakeOutputStore) PutBytes(_ context.Context, key, _ string, _ []byte) error {
	f.keys = append(f.keys, key)
	return nil
}

func leaseEnvelope() *workercontract.JobEnvelope {
	return &workercontract.JobEnvelope{
		JobID: uuid.New(), WorkspaceID: uuid.New(), LeaseToken: "original-claim-token", NoSpend: true,
		OutputTargets: workercontract.OutputTargets{VideoStorageKey: "attempt/video.mp4", ManifestStorageKey: "attempt/manifest.json"},
	}
}

func TestProcessJob_PropagatesLeaseToEveryCallback(t *testing.T) {
	t.Parallel()
	lease, store, env := &fakeJobLease{}, &fakeOutputStore{}, leaseEnvelope()
	orch := fakeOrchestrator{run: func(_ context.Context, req router.GenerateRequest, progress router.ProgressFunc) (router.ExecuteResult, error) {
		if !req.NoSpend || req.JobStepID != env.JobID {
			t.Fatal("worker changed the claim generation request")
		}
		progress(42, "fake provider progress")
		return router.ExecuteResult{ProviderName: "fake", VideoBytes: []byte("tiny media"), ContentType: "video/mp4"}, nil
	}}
	processJob("worker-test", lease, orch, store, env)
	if len(lease.completes) != 1 || len(lease.failures) != 0 {
		t.Fatalf("unexpected completion/failure counts: %d/%d", len(lease.completes), len(lease.failures))
	}
	for _, req := range lease.heartbeats {
		if req.LeaseToken != env.LeaseToken || req.WorkerID != "worker-test" {
			t.Fatalf("unfenced heartbeat: %+v", req)
		}
	}
	completed := lease.completes[0]
	if completed.LeaseToken != env.LeaseToken || completed.ManifestStorageKey != env.OutputTargets.ManifestStorageKey {
		t.Fatalf("unfenced/wrong-target completion: %+v", completed)
	}
	if len(store.keys) != 2 || store.keys[0] != env.OutputTargets.VideoStorageKey || store.keys[1] != env.OutputTargets.ManifestStorageKey {
		t.Fatalf("outputs do not use exact claimed keys: %v", store.keys)
	}
}

func TestProcessJob_MissingTokenDoesNotExecute(t *testing.T) {
	t.Parallel()
	for _, token := range []string{"", "   "} {
		lease, store, env := &fakeJobLease{}, &fakeOutputStore{}, leaseEnvelope()
		env.LeaseToken = token
		processJob("worker-test", lease, fakeOrchestrator{run: func(context.Context, router.GenerateRequest, router.ProgressFunc) (router.ExecuteResult, error) {
			t.Fatal("provider invoked without a valid lease token")
			return router.ExecuteResult{}, nil
		}}, store, env)
		if len(lease.heartbeats)+len(lease.completes)+len(lease.failures)+len(store.keys) != 0 {
			t.Fatal("missing token caused side effects")
		}
	}
}

func TestProcessJob_FailureEchoesClaimToken(t *testing.T) {
	t.Parallel()
	lease, store, env := &fakeJobLease{}, &fakeOutputStore{}, leaseEnvelope()
	orch := fakeOrchestrator{run: func(context.Context, router.GenerateRequest, router.ProgressFunc) (router.ExecuteResult, error) {
		return router.ExecuteResult{}, errors.New("fake provider failed")
	}}
	processJob("worker-test", lease, orch, store, env)
	if len(lease.failures) != 1 || lease.failures[0].LeaseToken != env.LeaseToken || len(store.keys) != 0 {
		t.Fatalf("failure did not preserve claim: %+v", lease.failures)
	}
}

func TestProcessJob_LostLeaseNeverPublishesOrFailsNewAttempt(t *testing.T) {
	t.Parallel()
	for _, rejectedPct := range []int{42, 85} {
		lease, store, env := &fakeJobLease{rejectPct: rejectedPct}, &fakeOutputStore{}, leaseEnvelope()
		orch := fakeOrchestrator{run: func(_ context.Context, _ router.GenerateRequest, progress router.ProgressFunc) (router.ExecuteResult, error) {
			progress(42, "fake progress")
			return router.ExecuteResult{VideoBytes: []byte("tiny")}, nil
		}}
		processJob("worker-test", lease, orch, store, env)
		if len(store.keys)+len(lease.failures)+len(lease.completes) != 0 {
			t.Fatalf("stale attempt published/reported after rejection at %d", rejectedPct)
		}
	}
}

type fakeReconciler struct {
	calls  atomic.Int32
	called chan router.ReconcileOptions
}

func (f *fakeReconciler) ReconcileStuckInvocations(_ context.Context, opts router.ReconcileOptions) (router.ReconcileStats, error) {
	f.calls.Add(1)
	select {
	case f.called <- opts:
	default:
	}
	return router.ReconcileStats{Scanned: 1, RecoveredInFlight: 1}, nil
}

func TestRunReconcileLoop_SweepsAndStopsCleanlyOnCancel(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	rec := &fakeReconciler{called: make(chan router.ReconcileOptions, 4)}
	wantOpts := router.ReconcileOptions{GraceAge: 60 * time.Second, BatchSize: 20}

	done := make(chan struct{})
	go func() {
		defer close(done)
		runReconcileLoop(ctx, 5*time.Millisecond, rec, wantOpts)
	}()

	select {
	case got := <-rec.called:
		if got.GraceAge != wantOpts.GraceAge || got.BatchSize != wantOpts.BatchSize {
			t.Fatalf("unexpected reconcile options: %+v", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("reconcile loop did not invoke ReconcileStuckInvocations")
	}

	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("reconcile loop did not exit promptly after context cancel")
	}
	if rec.calls.Load() < 1 {
		t.Fatalf("expected >= 1 reconcile sweep, got %d", rec.calls.Load())
	}
}
