package mock

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"

	"github.com/studio-hub/studio-hub/internal/router"
)

// Minimal valid ISO-BMFF MP4 ftyp header bytes (recognized as video/mp4 by DetectMediaMIME).
var sampleMP4Bytes = []byte{
	0x00, 0x00, 0x00, 0x18, 'f', 't', 'y', 'p', 'i', 's', 'o', 'm',
	0x00, 0x00, 0x02, 0x00, 'i', 's', 'o', 'm', 'm', 'p', '4', '1',
	0x00, 0x00, 0x00, 0x08, 'm', 'd', 'a', 't',
}

type Options struct {
	Name            string
	IsPaid          bool
	AlwaysFail      bool
	SubmitFailFirst int32
	PollSteps       int
	StepDelay       time.Duration
	CostUSDMicros   int64

	// Deterministic ambiguous-submit and reconciliation injection hooks (optional).
	// SubmitAmbiguousFirst causes the first N Submit calls to return a transport error
	// (NOT wrapping ErrSubmissionRejected), leaving provider_invocations in RESERVING.
	SubmitAmbiguousFirst int32
	// SubmitAmbiguousAccepted controls whether ambiguous Submit calls actually created
	// an upstream task (so ReconcileByIdempotencyKey naturally returns FOUND instead of NOT_FOUND).
	SubmitAmbiguousAccepted bool
	// ReconcileOutcome, when non-empty, forces ReconcileByIdempotencyKey to return this outcome.
	ReconcileOutcome router.ReconcileOutcome
	// ReconcileErr, when non-nil, forces ReconcileByIdempotencyKey to return an error (UNKNOWN).
	ReconcileErr error
	// ReconcileDetail sets optional detail text returned in ReconcileReport.
	ReconcileDetail string
	// ReconcileFn, when non-nil, overrides ReconcileByIdempotencyKey completely (e.g. for barriers).
	ReconcileFn func(ctx context.Context, idempotencyKey string) (router.ReconcileReport, error)
}

// Provider is a zero-spend deterministic video generation simulator for dev, CI, and load testing.
type Provider struct {
	opts           Options
	submitCalls    atomic.Int32
	pollCalls      atomic.Int32
	reconcileCalls atomic.Int32

	mu         sync.Mutex
	taskPolls  map[string]int
	idemToTask map[string]string
}

var _ router.ReconcilableProvider = (*Provider)(nil)

func New(opts Options) *Provider {
	if opts.Name == "" {
		opts.Name = "mock"
	}
	if opts.PollSteps <= 0 {
		opts.PollSteps = 2
	}
	return &Provider{
		opts:       opts,
		taskPolls:  make(map[string]int),
		idemToTask: make(map[string]string),
	}
}

func (p *Provider) Name() string { return p.opts.Name }
func (p *Provider) IsPaid() bool { return p.opts.IsPaid }

func (p *Provider) SubmitCalls() int32    { return p.submitCalls.Load() }
func (p *Provider) PollCalls() int32      { return p.pollCalls.Load() }
func (p *Provider) ReconcileCalls() int32 { return p.reconcileCalls.Load() }

func (p *Provider) Submit(ctx context.Context, req router.GenerateRequest) (router.SubmitResponse, error) {
	n := p.submitCalls.Add(1)
	if p.opts.StepDelay > 0 {
		timer := time.NewTimer(p.opts.StepDelay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return router.SubmitResponse{}, ctx.Err()
		case <-timer.C:
		}
	}
	if p.opts.AlwaysFail || n <= p.opts.SubmitFailFirst {
		return router.SubmitResponse{}, fmt.Errorf("%w: mock injected submit failure", router.ErrSubmissionRejected)
	}
	if n <= p.opts.SubmitAmbiguousFirst {
		if p.opts.SubmitAmbiguousAccepted {
			taskID := p.registerTask(req.IdempotencyKey)
			_ = taskID
		}
		return router.SubmitResponse{}, fmt.Errorf("mock injected ambiguous submit transport timeout")
	}

	taskID := p.registerTask(req.IdempotencyKey)
	return router.SubmitResponse{
		ExternalTaskID:         taskID,
		EstimatedCostUSDMicros: p.opts.CostUSDMicros,
	}, nil
}

// ReconcileByIdempotencyKey implements router.ReconcilableProvider for deterministic
// FOUND / NOT_FOUND / UNKNOWN reconciliation testing.
func (p *Provider) ReconcileByIdempotencyKey(ctx context.Context, idempotencyKey string) (router.ReconcileReport, error) {
	p.reconcileCalls.Add(1)
	if err := ctx.Err(); err != nil {
		return router.ReconcileReport{
			Outcome: router.ReconcileOutcomeUnknown,
			Detail:  err.Error(),
		}, err
	}
	if p.opts.ReconcileFn != nil {
		return p.opts.ReconcileFn(ctx, idempotencyKey)
	}
	if p.opts.ReconcileErr != nil {
		detail := p.opts.ReconcileDetail
		if detail == "" {
			detail = p.opts.ReconcileErr.Error()
		}
		return router.ReconcileReport{
			Outcome: router.ReconcileOutcomeUnknown,
			Detail:  detail,
		}, p.opts.ReconcileErr
	}
	if p.opts.ReconcileOutcome != "" {
		switch p.opts.ReconcileOutcome {
		case router.ReconcileOutcomeFound:
			taskID := p.registerTask(idempotencyKey)
			detail := p.opts.ReconcileDetail
			if detail == "" {
				detail = "mock reconcile found"
			}
			return router.ReconcileReport{
				Outcome:                router.ReconcileOutcomeFound,
				ExternalTaskID:         taskID,
				EstimatedCostUSDMicros: p.opts.CostUSDMicros,
				Detail:                 detail,
			}, nil
		case router.ReconcileOutcomeNotFound:
			detail := p.opts.ReconcileDetail
			if detail == "" {
				detail = "mock reconcile not_found"
			}
			return router.ReconcileReport{
				Outcome: router.ReconcileOutcomeNotFound,
				Detail:  detail,
			}, nil
		default:
			detail := p.opts.ReconcileDetail
			if detail == "" {
				detail = "mock reconcile unknown"
			}
			return router.ReconcileReport{
				Outcome: router.ReconcileOutcomeUnknown,
				Detail:  detail,
			}, nil
		}
	}

	p.mu.Lock()
	taskID, ok := p.idemToTask[idempotencyKey]
	p.mu.Unlock()
	if ok && taskID != "" {
		return router.ReconcileReport{
			Outcome:                router.ReconcileOutcomeFound,
			ExternalTaskID:         taskID,
			EstimatedCostUSDMicros: p.opts.CostUSDMicros,
			Detail:                 "upstream task found by idempotency_key",
		}, nil
	}
	return router.ReconcileReport{
		Outcome: router.ReconcileOutcomeNotFound,
		Detail:  "no upstream task exists for idempotency_key",
	}, nil
}

func (p *Provider) registerTask(idempotencyKey string) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	if idempotencyKey != "" {
		if existing, ok := p.idemToTask[idempotencyKey]; ok && existing != "" {
			return existing
		}
	}
	taskID := fmt.Sprintf("mock_%s_%s", p.opts.Name, uuid.NewString()[:8])
	p.taskPolls[taskID] = 0
	if idempotencyKey != "" {
		p.idemToTask[idempotencyKey] = taskID
	}
	return taskID
}

func (p *Provider) Poll(ctx context.Context, externalTaskID string) (router.PollResponse, error) {
	p.pollCalls.Add(1)
	if p.opts.StepDelay > 0 {
		timer := time.NewTimer(p.opts.StepDelay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return router.PollResponse{}, ctx.Err()
		case <-timer.C:
		}
	}
	if p.opts.AlwaysFail {
		return router.PollResponse{
			Status:       router.PollStatusFailed,
			ErrorMessage: "mock injected poll failure",
		}, nil
	}

	p.mu.Lock()
	seen := p.taskPolls[externalTaskID] + 1
	p.taskPolls[externalTaskID] = seen
	p.mu.Unlock()

	if seen < p.opts.PollSteps {
		pct := (seen * 90) / p.opts.PollSteps
		return router.PollResponse{
			Status:      router.PollStatusRunning,
			ProgressPct: pct,
		}, nil
	}

	out := make([]byte, len(sampleMP4Bytes))
	copy(out, sampleMP4Bytes)
	return router.PollResponse{
		Status:        router.PollStatusSucceeded,
		ProgressPct:   100,
		VideoBytes:    out,
		ContentType:   "video/mp4",
		CostUSDMicros: p.opts.CostUSDMicros,
	}, nil
}
