package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
	"gorm.io/gorm"

	"github.com/studio-hub/studio-hub/internal/asset"
	"github.com/studio-hub/studio-hub/internal/billing"
	"github.com/studio-hub/studio-hub/internal/catalog"
	"github.com/studio-hub/studio-hub/internal/config"
	"github.com/studio-hub/studio-hub/internal/db"
	"github.com/studio-hub/studio-hub/internal/engine"
	"github.com/studio-hub/studio-hub/internal/pack"
	"github.com/studio-hub/studio-hub/internal/project"
	"github.com/studio-hub/studio-hub/internal/realtime"
	"github.com/studio-hub/studio-hub/internal/router"
	"github.com/studio-hub/studio-hub/internal/router/mock"
	"github.com/studio-hub/studio-hub/internal/storage"
	"github.com/studio-hub/studio-hub/pkg/workercontract"
)

func main() {
	cfg, err := config.Load()
	if err != nil {
		log.Fatalf("load config: %v", err)
	}

	concurrency := 4
	if raw := os.Getenv("STUDIO_WORKER_CONCURRENCY"); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 && n <= 64 {
			concurrency = n
		}
	}
	reconcileInterval := 15 * time.Second
	if raw := os.Getenv("STUDIO_RECONCILE_INTERVAL_SEC"); raw != "" {
		if sec, err := strconv.Atoi(raw); err == nil && sec > 0 && sec <= 3600 {
			reconcileInterval = time.Duration(sec) * time.Second
		}
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	gdb, err := db.Open(ctx, cfg.DatabaseURL)
	if err != nil {
		log.Fatalf("connect database: %v", err)
	}
	defer func() { _ = db.Close(gdb) }()

	if _, err := db.Migrate(ctx, gdb); err != nil {
		log.Fatalf("migrate: %v", err)
	}

	var rdb *redis.Client
	if cfg.RedisAddr != "" {
		rdb = redis.NewClient(&redis.Options{Addr: cfg.RedisAddr, Password: cfg.RedisPass})
		defer func() { _ = rdb.Close() }()
	}

	store, err := storage.NewS3Store(storage.S3Config{
		Endpoint:       cfg.S3Endpoint,
		PublicEndpoint: cfg.S3PublicEndpoint,
		Region:         cfg.S3Region,
		AccessKey:      cfg.S3AccessKey,
		SecretKey:      cfg.S3SecretKey,
		Bucket:         cfg.S3Bucket,
		UseSSL:         cfg.S3UseSSL,
	})
	if err != nil {
		log.Fatalf("init s3 store: %v", err)
	}
	if err := store.EnsureBucket(ctx); err != nil {
		log.Fatalf("ensure s3 bucket: %v", err)
	}

	broker := realtime.NewBroker(rdb)
	catalogSvc := catalog.NewService(gdb)
	_ = catalogSvc.SeedDefaults(ctx)
	assetSvc := asset.NewService(gdb, store)
	engineSvc := engine.NewService(engine.Deps{
		DB:      gdb,
		Catalog: catalogSvc,
		Billing: billing.NewService(gdb),
		Assets:  assetSvc,
		Store:   store,
		Broker:  broker,
		NoSpend: cfg.NoSpend,
	})
	packReg, _ := pack.Load(cfg.PacksDir)
	projectSvc := project.NewService(project.Deps{
		DB:      gdb,
		Packs:   packReg,
		Assets:  assetSvc,
		Store:   store,
		Broker:  broker,
		NoSpend: cfg.NoSpend,
	})

	providers := []router.VideoProvider{
		mock.New(mock.Options{
			Name:          "mock-primary",
			IsPaid:        false,
			PollSteps:     2,
			StepDelay:     100 * time.Millisecond,
			CostUSDMicros: 150_000,
		}),
		mock.New(mock.Options{
			Name:          "mock-fallback",
			IsPaid:        false,
			PollSteps:     1,
			StepDelay:     50 * time.Millisecond,
			CostUSDMicros: 200_000,
		}),
	}
	orch := router.NewOrchestrator(gdb, providers, router.CircuitConfig{
		FailureThreshold: 3,
		Cooldown:         30 * time.Second,
		PollInterval:     100 * time.Millisecond,
		MaxPollRounds:    30,
	})

	workerPrefix := fmt.Sprintf("go-worker-%s", uuid.NewString()[:8])
	log.Printf("studio-hub worker starting (prefix=%s, concurrency=%d, no_spend=%v)", workerPrefix, concurrency, cfg.NoSpend)

	var wg sync.WaitGroup

	// Background Reaper loop: reclaims expired worker leases and auto-refunds exhausted paid jobs.
	wg.Add(1)
	go func() {
		defer wg.Done()
		ticker := time.NewTicker(10 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				reapCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				rep, err := engineSvc.ReapExpiredLeases(reapCtx, 20)
				if err != nil {
					log.Printf("reaper error: %v", err)
				} else if rep.Requeued > 0 || rep.Failed > 0 {
					log.Printf("reaper: requeued=%d failed=%d refunded=%d", rep.Requeued, rep.Failed, rep.Refunded)
					recordReaperAudit(reapCtx, gdb, "order_jobs", rep.Requeued+rep.Failed)
				}
				if pruned, pErr := engineSvc.PruneCompletedJobs(reapCtx, 7*24*time.Hour, 200); pErr == nil && pruned > 0 {
					log.Printf("job cleaner: pruned %d old terminal jobs", pruned)
				}
				if pReq, pFail, pErr := projectSvc.ReapExpiredProjectJobs(reapCtx, 20); pErr == nil && (pReq > 0 || pFail > 0) {
					log.Printf("project reaper: requeued=%d failed=%d", pReq, pFail)
					recordReaperAudit(reapCtx, gdb, "project_jobs", pReq+pFail)
				}
				cancel()
			}
		}
	}()

	// Background Ambiguous Submission Reconciler loop: resolves stuck RESERVING invocations safely.
	wg.Add(1)
	go func() {
		defer wg.Done()
		runReconcileLoop(ctx, reconcileInterval, orch, router.ReconcileOptions{
			GraceAge:  60 * time.Second,
			BatchSize: 20,
		})
	}()

	// Worker goroutine pool: woken immediately via Redis Pub/Sub on new jobs (5s safety poll fallback).
	for i := 0; i < concurrency; i++ {
		wg.Add(1)
		workerID := fmt.Sprintf("%s-%d", workerPrefix, i)
		wakeupCh := broker.SubscribeJobWakeup(ctx, "mock_router")
		go func(id string, wake <-chan struct{}) {
			defer wg.Done()
			for {
				if ctx.Err() != nil {
					return
				}
				claimCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
				env, err := engineSvc.ClaimJob(claimCtx, workercontract.ClaimRequest{
					WorkerID:       id,
					SupportedTypes: []string{"mock_router"},
					LeaseSeconds:   90,
				})
				cancel()
				if err != nil {
					if ctx.Err() != nil {
						return
					}
					log.Printf("[%s] claim error: %v", id, err)
					sleepOrCancel(ctx, time.Second)
					continue
				}
				if env == nil {
					waitOrWakeup(ctx, wake, 5*time.Second)
					continue
				}

				processJob(id, engineSvc, orch, store, env)
			}
		}(workerID, wakeupCh)
	}

	<-ctx.Done()
	log.Println("worker shutdown signal received; draining in-flight jobs...")
	wg.Wait()
	log.Println("studio-hub worker stopped cleanly")
}

type jobLeaseService interface {
	HeartbeatJob(context.Context, uuid.UUID, workercontract.HeartbeatRequest) (engine.JobStep, error)
	FailJob(context.Context, uuid.UUID, workercontract.FailRequest) (engine.JobStep, error)
	CompleteJob(context.Context, uuid.UUID, workercontract.CompleteRequest) (engine.OrderDetail, error)
}

type jobOrchestrator interface {
	Execute(context.Context, router.GenerateRequest, router.ProgressFunc) (router.ExecuteResult, error)
}

type invocationReconciler interface {
	ReconcileStuckInvocations(context.Context, router.ReconcileOptions) (router.ReconcileStats, error)
}

func runReconcileLoop(ctx context.Context, interval time.Duration, reconciler invocationReconciler, opts router.ReconcileOptions) {
	if reconciler == nil {
		return
	}
	if interval <= 0 {
		interval = 15 * time.Second
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			recCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
			stats, err := reconciler.ReconcileStuckInvocations(recCtx, opts)
			cancel()
			if err != nil {
				if ctx.Err() == nil {
					log.Printf("reconciler error: %v", err)
				}
				continue
			}
			if stats.Scanned > 0 {
				log.Printf("reconciler: scanned=%d inflight=%d not_found=%d unknown=%d skipped=%d",
					stats.Scanned, stats.RecoveredInFlight, stats.MarkedNotFound, stats.UnknownBackoff, stats.Skipped)
			}
		}
	}
}

func recordReaperAudit(ctx context.Context, gdb *gorm.DB, queue string, count int) {
	if gdb == nil || count <= 0 {
		return
	}
	now := time.Now().UTC()
	detailBytes, _ := json.Marshal(map[string]any{"queue": queue})
	for i := 0; i < count; i++ {
		_ = gdb.WithContext(ctx).Exec(`
			INSERT INTO audit_events (id, token_kind, action, outcome, http_status, remote_ip, detail_json, created_at)
			VALUES (?, 'system', 'reaper.lease_recovered', 'RECOVERED', 200, '', ?::jsonb, ?)
		`, uuid.New(), string(detailBytes), now).Error
	}
}

type outputStore interface {
	PutBytes(context.Context, string, string, []byte) error
}

func processJob(workerID string, engineSvc jobLeaseService, orch jobOrchestrator, store outputStore, env *workercontract.JobEnvelope) {
	if env == nil || strings.TrimSpace(env.LeaseToken) == "" {
		log.Printf("[%s] refusing work without a lease token", workerID)
		return
	}
	// Detach from shutdown signal with bounded grace deadline so in-flight steps finish cleanly.
	jobCtx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	var leaseLost atomic.Bool
	var heartbeatMu sync.Mutex
	heartbeat := func(pct int, msg string) bool {
		heartbeatMu.Lock()
		defer heartbeatMu.Unlock()
		if leaseLost.Load() {
			return false
		}
		_, err := engineSvc.HeartbeatJob(jobCtx, env.JobID, workercontract.HeartbeatRequest{
			LeaseToken: env.LeaseToken, WorkerID: workerID, ProgressPct: pct,
			ProgressMessage: msg, ExtendSeconds: 90,
		})
		if err != nil {
			leaseLost.Store(true)
			cancel()
			log.Printf("[%s] stopping job %s after losing its lease: %v", workerID, env.JobID, err)
			return false
		}
		return true
	}
	if !heartbeat(10, "starting provider work") {
		return
	}
	stopHB, hbDone := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(hbDone)
		ticker := time.NewTicker(25 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-stopHB:
				return
			case <-jobCtx.Done():
				return
			case <-ticker.C:
				if !heartbeat(50, "provider work in progress") {
					return
				}
			}
		}
	}()
	var stopOnce sync.Once
	stopHeartbeats := func() {
		stopOnce.Do(func() { close(stopHB) })
		<-hbDone
	}
	defer stopHeartbeats()

	res, err := orch.Execute(jobCtx, router.GenerateRequest{
		JobStepID:   env.JobID,
		WorkspaceID: env.WorkspaceID,
		LineSlug:    env.LineSlug,
		Mode:        env.Mode,
		Aspect:      env.Aspect,
		NoSpend:     env.NoSpend,
		Inputs:      env.Inputs,
	}, func(pct int, msg string) {
		heartbeat(pct, msg)
	})
	if leaseLost.Load() {
		return
	}
	if err != nil {
		stopHeartbeats()
		if leaseLost.Load() {
			return
		}
		log.Printf("[%s] job %s failed: %v", workerID, env.JobID, err)
		_, _ = engineSvc.FailJob(jobCtx, env.JobID, workercontract.FailRequest{
			LeaseToken: env.LeaseToken,
			WorkerID:   workerID,
			ErrorCode:  "provider_failed",
			Message:    err.Error(),
			Retryable:  true,
		})
		return
	}
	if !heartbeat(85, "uploading provider output") {
		return
	}

	if err := store.PutBytes(jobCtx, env.OutputTargets.VideoStorageKey, res.ContentType, res.VideoBytes); err != nil {
		stopHeartbeats()
		if leaseLost.Load() {
			return
		}
		log.Printf("[%s] upload video failed: %v", workerID, err)
		_, _ = engineSvc.FailJob(jobCtx, env.JobID, workercontract.FailRequest{
			LeaseToken: env.LeaseToken,
			WorkerID:   workerID,
			ErrorCode:  "upload_failed",
			Message:    err.Error(),
			Retryable:  true,
		})
		return
	}

	qcBytes, _ := json.Marshal(map[string]any{
		"job_id":           env.JobID,
		"provider":         res.ProviderName,
		"external_task_id": res.ExternalTaskID,
		"bytes":            len(res.VideoBytes),
		"resumed":          res.ResumedInFlight,
	})
	if env.OutputTargets.ManifestStorageKey != "" {
		if !heartbeat(95, "uploading provider manifest") {
			return
		}
		if err := store.PutBytes(jobCtx, env.OutputTargets.ManifestStorageKey, "application/json", qcBytes); err != nil {
			stopHeartbeats()
			if !leaseLost.Load() {
				_, _ = engineSvc.FailJob(jobCtx, env.JobID, workercontract.FailRequest{
					LeaseToken: env.LeaseToken, WorkerID: workerID, ErrorCode: "manifest_upload_failed", Message: err.Error(), Retryable: true,
				})
			}
			return
		}
	}
	stopHeartbeats()
	if !heartbeat(99, "completing provider output") {
		return
	}

	if _, err := engineSvc.CompleteJob(jobCtx, env.JobID, workercontract.CompleteRequest{
		LeaseToken:            env.LeaseToken,
		WorkerID:              workerID,
		VideoStorageKey:       env.OutputTargets.VideoStorageKey,
		ManifestStorageKey:    env.OutputTargets.ManifestStorageKey,
		ActualCredits:         0, // Use locked quote credits
		ProviderCostUSDMicros: res.CostUSDMicros,
		ProviderName:          res.ProviderName,
		QCReport:              qcBytes,
	}); err != nil {
		log.Printf("[%s] complete job %s error: %v", workerID, env.JobID, err)
	}
}

func sleepOrCancel(ctx context.Context, d time.Duration) {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
	case <-t.C:
	}
}

func waitOrWakeup(ctx context.Context, wake <-chan struct{}, fallback time.Duration) {
	t := time.NewTimer(fallback)
	defer t.Stop()
	select {
	case <-ctx.Done():
	case <-wake:
	case <-t.C:
	}
}
