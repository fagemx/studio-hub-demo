package router_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/studio-hub/studio-hub/internal/router"
	"github.com/studio-hub/studio-hub/internal/router/mock"
)

type controlledProvider struct {
	name        string
	submit      func(context.Context, router.GenerateRequest) (router.SubmitResponse, error)
	poll        func(context.Context, string) (router.PollResponse, error)
	submitCalls atomic.Int32
	pollCalls   atomic.Int32
}

func (p *controlledProvider) Name() string { return p.name }
func (p *controlledProvider) IsPaid() bool { return false }
func (p *controlledProvider) Submit(ctx context.Context, req router.GenerateRequest) (router.SubmitResponse, error) {
	p.submitCalls.Add(1)
	if p.submit != nil {
		return p.submit(ctx, req)
	}
	return router.SubmitResponse{ExternalTaskID: "task-" + req.IdempotencyKey}, nil
}
func (p *controlledProvider) Poll(ctx context.Context, taskID string) (router.PollResponse, error) {
	p.pollCalls.Add(1)
	if p.poll != nil {
		return p.poll(ctx, taskID)
	}
	return router.PollResponse{Status: router.PollStatusSucceeded, VideoBytes: []byte("video"), ContentType: "video/mp4"}, nil
}

func invocationRequest(wsID, jobID uuid.UUID) router.GenerateRequest {
	return router.GenerateRequest{JobStepID: jobID, WorkspaceID: wsID, NoSpend: true, Inputs: json.RawMessage(`{}`)}
}

func TestOrchestrator_ConcurrentSubmitHasOneOwnerEvenAfterExpiry(t *testing.T) {
	t.Parallel()
	gdb, wsID, jobID := openRouterTestDB(t)
	started, release := make(chan struct{}), make(chan struct{})
	releaseSubmit := sync.OnceFunc(func() { close(release) })
	defer releaseSubmit()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var gotKey string
	p := &controlledProvider{name: "blocked-submit", submit: func(ctx context.Context, req router.GenerateRequest) (router.SubmitResponse, error) {
		gotKey = req.IdempotencyKey
		close(started)
		select {
		case <-release:
			return router.SubmitResponse{ExternalTaskID: "accepted-once"}, nil
		case <-ctx.Done():
			return router.SubmitResponse{}, ctx.Err()
		}
	}}
	fallback := mock.New(mock.Options{Name: "fallback", PollSteps: 1})
	providers := []router.VideoProvider{p, fallback}
	first := router.NewOrchestrator(gdb, providers, router.CircuitConfig{})
	second := router.NewOrchestrator(gdb, providers, router.CircuitConfig{})
	done := make(chan error, 1)
	go func() { _, err := first.Execute(ctx, invocationRequest(wsID, jobID), nil); done <- err }()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("submit did not reach controlled barrier")
	}
	for _, expire := range []bool{false, true} {
		if expire {
			if err := gdb.Model(&router.ProviderInvocation{}).Where("job_step_id = ?", jobID).
				Update("claim_expires_at", time.Now().Add(-time.Minute)).Error; err != nil {
				t.Fatal(err)
			}
		}
		if _, err := second.Execute(ctx, invocationRequest(wsID, jobID), nil); !errors.Is(err, router.ErrSubmissionUnknown) {
			t.Fatalf("unresolved submit must never be taken over (expired=%v): %v", expire, err)
		}
	}
	if p.submitCalls.Load() != 1 || fallback.SubmitCalls() != 0 {
		t.Fatalf("duplicate/fallback submit: primary=%d fallback=%d", p.submitCalls.Load(), fallback.SubmitCalls())
	}
	releaseSubmit()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("original submit completion: %v", err)
		}
	case <-ctx.Done():
		t.Fatal("original submit did not complete")
	}
	expected := fmt.Sprintf("invoke:%s:%s", jobID, p.Name())
	if gotKey != expected {
		t.Fatalf("upstream did not receive stable key: got %q want %q", gotKey, expected)
	}
	var inv router.ProviderInvocation
	if err := gdb.Where("job_step_id = ?", jobID).First(&inv).Error; err != nil {
		t.Fatal(err)
	}
	var saved router.GenerateRequest
	if err := json.Unmarshal(inv.RequestJSON, &saved); err != nil || saved.IdempotencyKey != expected || inv.ClaimOwner == "" {
		t.Fatalf("ownership/idempotency was not persisted: %+v %v", inv, err)
	}
}

func TestOrchestrator_AcceptedSubmitPersistenceFailureNeedsReconciliation(t *testing.T) {
	t.Parallel()
	gdb, wsID, jobID := openRouterTestDB(t)
	if err := gdb.Callback().Update().Before("gorm:update").Register("test:reject-inflight-save", func(tx *gorm.DB) {
		updates, ok := tx.Statement.Dest.(map[string]any)
		if tx.Statement.Table == "provider_invocations" && ok && updates["status"] == router.InvocationStatusInFlight {
			tx.AddError(errors.New("injected DB persistence failure"))
		}
	}); err != nil {
		t.Fatal(err)
	}
	p := &controlledProvider{name: "accepted-but-unsaved"}
	fallback := mock.New(mock.Options{Name: "fallback", PollSteps: 1})
	orch := router.NewOrchestrator(gdb, []router.VideoProvider{p, fallback}, router.CircuitConfig{})
	for range 2 {
		if _, err := orch.Execute(context.Background(), invocationRequest(wsID, jobID), nil); !errors.Is(err, router.ErrSubmissionUnknown) {
			t.Fatalf("ambiguous accepted task must stop chain and retries: %v", err)
		}
	}
	if p.submitCalls.Load() != 1 || p.pollCalls.Load() != 0 || fallback.SubmitCalls() != 0 {
		t.Fatalf("accepted task was resubmitted or fell back: submit=%d poll=%d fallback=%d", p.submitCalls.Load(), p.pollCalls.Load(), fallback.SubmitCalls())
	}
	var inv router.ProviderInvocation
	if err := gdb.Where("job_step_id = ?", jobID).First(&inv).Error; err != nil || inv.Status != router.InvocationStatusReserving {
		t.Fatalf("ambiguous task must remain RESERVING: %+v %v", inv, err)
	}
}

func TestOrchestrator_AmbiguousSubmitNeverFallsBack(t *testing.T) {
	t.Parallel()
	for _, emptyID := range []bool{false, true} {
		t.Run(fmt.Sprintf("empty_task_id_%v", emptyID), func(t *testing.T) {
			t.Parallel()
			gdb, wsID, jobID := openRouterTestDB(t)
			p := &controlledProvider{name: "ambiguous", submit: func(context.Context, router.GenerateRequest) (router.SubmitResponse, error) {
				if emptyID {
					return router.SubmitResponse{}, nil
				}
				return router.SubmitResponse{}, errors.New("connection lost after upstream accepted request")
			}}
			fallback := mock.New(mock.Options{Name: "fallback", PollSteps: 1})
			orch := router.NewOrchestrator(gdb, []router.VideoProvider{p, fallback}, router.CircuitConfig{})
			for range 2 {
				if _, err := orch.Execute(context.Background(), invocationRequest(wsID, jobID), nil); !errors.Is(err, router.ErrSubmissionUnknown) {
					t.Fatalf("ambiguous result must stop the full chain: %v", err)
				}
			}
			if p.submitCalls.Load() != 1 || fallback.SubmitCalls() != 0 {
				t.Fatal("ambiguous task was submitted again")
			}
		})
	}
}

func TestOrchestrator_PollUncertaintyRemainsInFlightAndResumes(t *testing.T) {
	t.Parallel()
	for _, transportError := range []bool{false, true} {
		t.Run(fmt.Sprintf("transport_error_%v", transportError), func(t *testing.T) {
			t.Parallel()
			gdb, wsID, jobID := openRouterTestDB(t)
			var polls atomic.Int32
			p := &controlledProvider{name: "poll-uncertain", poll: func(context.Context, string) (router.PollResponse, error) {
				if polls.Add(1) == 1 {
					if transportError {
						return router.PollResponse{}, errors.New("poll connection lost")
					}
					return router.PollResponse{Status: router.PollStatusRunning}, nil
				}
				return router.PollResponse{Status: router.PollStatusSucceeded, VideoBytes: []byte("video")}, nil
			}}
			fallback := mock.New(mock.Options{Name: "fallback", PollSteps: 1})
			cfg := router.CircuitConfig{MaxPollRounds: 1, PollInterval: time.Millisecond}
			orch := router.NewOrchestrator(gdb, []router.VideoProvider{p, fallback}, cfg)
			if _, err := orch.Execute(context.Background(), invocationRequest(wsID, jobID), nil); !errors.Is(err, router.ErrSubmissionUnknown) {
				t.Fatalf("poll uncertainty must stop fallback: %v", err)
			}
			var inv router.ProviderInvocation
			if err := gdb.Where("job_step_id = ?", jobID).First(&inv).Error; err != nil || inv.Status != router.InvocationStatusInFlight {
				t.Fatalf("poll uncertainty finalized invocation: %+v %v", inv, err)
			}
			// Restart with a reordered chain; the already accepted provider must resume first.
			restarted := router.NewOrchestrator(gdb, []router.VideoProvider{fallback, p}, cfg)
			res, err := restarted.Execute(context.Background(), invocationRequest(wsID, jobID), nil)
			if err != nil || !res.ResumedInFlight || p.submitCalls.Load() != 1 || fallback.SubmitCalls() != 0 {
				t.Fatalf("did not resume original task: %+v err=%v submit=%d fallback=%d", res, err, p.submitCalls.Load(), fallback.SubmitCalls())
			}
		})
	}
}

func TestOrchestrator_ConfirmedTaskFailureAllowsFallback(t *testing.T) {
	t.Parallel()
	gdb, wsID, jobID := openRouterTestDB(t)
	p := &controlledProvider{name: "terminal-failure", poll: func(context.Context, string) (router.PollResponse, error) {
		return router.PollResponse{Status: router.PollStatusFailed, ErrorMessage: "provider confirmed failure"}, nil
	}}
	fallback := mock.New(mock.Options{Name: "fallback", PollSteps: 1})
	orch := router.NewOrchestrator(gdb, []router.VideoProvider{p, fallback}, router.CircuitConfig{})
	res, err := orch.Execute(context.Background(), invocationRequest(wsID, jobID), nil)
	if err != nil || res.ProviderName != fallback.Name() || p.submitCalls.Load() != 1 || fallback.SubmitCalls() != 1 {
		t.Fatalf("definitive failure must permit fallback: %+v %v", res, err)
	}
}

func TestOrchestrator_ChangedOwnerRejectsLateSubmitAndPollResults(t *testing.T) {
	t.Parallel()
	for _, stage := range []string{"submit", "poll_success", "poll_failure"} {
		t.Run(stage, func(t *testing.T) {
			t.Parallel()
			gdb, wsID, jobID := openRouterTestDB(t)
			newOwner := uuid.NewString()
			changeOwner := func() error {
				return gdb.Model(&router.ProviderInvocation{}).Where("job_step_id = ?", jobID).Update("claim_owner", newOwner).Error
			}
			p := &controlledProvider{name: "late-owner"}
			if stage == "submit" {
				p.submit = func(context.Context, router.GenerateRequest) (router.SubmitResponse, error) {
					if err := changeOwner(); err != nil {
						return router.SubmitResponse{}, err
					}
					return router.SubmitResponse{ExternalTaskID: "late-accepted-task"}, nil
				}
			} else {
				p.poll = func(context.Context, string) (router.PollResponse, error) {
					if err := changeOwner(); err != nil {
						return router.PollResponse{}, err
					}
					if stage == "poll_failure" {
						return router.PollResponse{Status: router.PollStatusFailed}, nil
					}
					return router.PollResponse{Status: router.PollStatusSucceeded}, nil
				}
			}
			fallback := mock.New(mock.Options{Name: "fallback", PollSteps: 1})
			orch := router.NewOrchestrator(gdb, []router.VideoProvider{p, fallback}, router.CircuitConfig{})
			if _, err := orch.Execute(context.Background(), invocationRequest(wsID, jobID), nil); !errors.Is(err, router.ErrSubmissionUnknown) {
				t.Fatalf("late owner result must be rejected: %v", err)
			}
			var inv router.ProviderInvocation
			if err := gdb.Where("job_step_id = ?", jobID).First(&inv).Error; err != nil || inv.ClaimOwner != newOwner || inv.Status == router.InvocationStatusSucceeded || inv.Status == router.InvocationStatusFailed {
				t.Fatalf("late owner overwrote newer state: %+v %v", inv, err)
			}
			if fallback.SubmitCalls() != 0 {
				t.Fatal("late result started fallback")
			}
		})
	}
}
