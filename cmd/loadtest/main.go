package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"runtime"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
	"golang.org/x/crypto/bcrypt"

	"github.com/studio-hub/studio-hub/internal/auth"
	"github.com/studio-hub/studio-hub/internal/billing"
	"github.com/studio-hub/studio-hub/internal/catalog"
	"github.com/studio-hub/studio-hub/internal/config"
	"github.com/studio-hub/studio-hub/internal/db"
	"github.com/studio-hub/studio-hub/internal/engine"
	"github.com/studio-hub/studio-hub/internal/httpapi"
	"github.com/studio-hub/studio-hub/internal/metrics"
	"github.com/studio-hub/studio-hub/internal/realtime"
	"github.com/studio-hub/studio-hub/internal/router"
	"github.com/studio-hub/studio-hub/internal/router/mock"
	"github.com/studio-hub/studio-hub/internal/security"
	"github.com/studio-hub/studio-hub/pkg/workercontract"
)

func main() {
	ordersCount := flag.Int("orders", 40, "number of concurrent orders competing for a capped wallet")
	budget := flag.Int64("budget", 270, "workspace credit budget (ecom-short-v1 quote = 27 credits -> exactly 10 paid orders win)")
	workers := flag.Int("workers", 8, "concurrent mock worker goroutines claiming via SKIP LOCKED")
	flag.Parse()

	cfg, err := config.Load()
	if err != nil {
		log.Fatalf("load config: %v", err)
	}
	ctx := context.Background()

	gdb, err := db.Open(ctx, cfg.DatabaseURL)
	if err != nil {
		log.Fatalf("open db: %v", err)
	}
	defer func() { _ = db.Close(gdb) }()

	if _, err := db.Migrate(ctx, gdb); err != nil {
		log.Fatalf("migrate: %v", err)
	}

	authSvc := auth.NewService(gdb).WithBcryptCost(bcrypt.MinCost)
	billingSvc := billing.NewService(gdb)
	catalogSvc := catalog.NewService(gdb)
	if err := catalogSvc.SeedDefaults(ctx); err != nil {
		log.Fatalf("seed catalog: %v", err)
	}
	queue := "loadtest." + uuid.NewString()
	line, err := catalogSvc.GetLine(ctx, "ecom-short-v1")
	if err != nil {
		log.Fatal(err)
	}
	line.Slug = queue
	line.WorkerType = queue
	if err := gdb.Create(&line).Error; err != nil {
		log.Fatal(err)
	}
	engineSvc := engine.NewService(engine.Deps{
		DB:      gdb,
		Catalog: catalogSvc,
		Billing: billingSvc,
		NoSpend: true,
	})

	// Create dedicated loadtest user + workspace with relaxed daily preview quota for benchmark.
	reg, err := authSvc.Register(ctx, auth.RegisterInput{
		Email:    fmt.Sprintf("loadtest-%s@example.test", uuid.NewString()),
		Password: "loadtest-password-123",
	})
	if err != nil {
		log.Fatalf("register: %v", err)
	}
	wsID := reg.Workspace.ID
	if err := gdb.Exec("UPDATE workspaces SET daily_free_quota = 10000 WHERE id = ?", wsID).Error; err != nil {
		log.Fatalf("bump daily quota: %v", err)
	}
	if _, err := billingSvc.TopUp(ctx, billing.TopUpInput{
		WorkspaceID:    wsID,
		Credits:        *budget,
		IdempotencyKey: "loadtest-topup-" + uuid.NewString(),
		Note:           "loadtest budget",
	}); err != nil {
		log.Fatalf("topup: %v", err)
	}

	// Stage 1: Prepare N orders in PREVIEW_READY state (each has locked 27-credit quote).
	type readyOrder struct {
		orderID   uuid.UUID
		quoteHash string
		quoteCost int64
	}
	ready := make([]readyOrder, 0, *ordersCount)
	for i := 0; i < *ordersCount; i++ {
		detail, err := engineSvc.CreateOrder(ctx, engine.CreateOrderInput{
			WorkspaceID:  wsID,
			UserID:       reg.User.ID,
			TemplateSlug: "ecom-3sec-hook-showcase",
			LineSlug:     queue,
			Title:        fmt.Sprintf("LoadTest Order #%d", i+1),
		})
		if err != nil {
			log.Fatalf("create order %d: %v", i, err)
		}
		if _, err := engineSvc.RequestPreview(ctx, wsID, detail.Order.ID); err != nil {
			log.Fatalf("request preview %d: %v", i, err)
		}
		env, err := engineSvc.ClaimJob(ctx, workercontract.ClaimRequest{
			WorkerID:       "loadtest-prep",
			SupportedTypes: []string{queue},
		})
		if err != nil || env == nil {
			log.Fatalf("claim preview %d: err=%v env=%v", i, err, env)
		}
		done, err := engineSvc.CompleteJob(ctx, env.JobID, workercontract.CompleteRequest{ManifestStorageKey: env.OutputTargets.ManifestStorageKey, LeaseToken: env.LeaseToken,
			WorkerID:        "loadtest-prep",
			VideoStorageKey: env.OutputTargets.VideoStorageKey,
		})
		if err != nil {
			log.Fatalf("complete preview %d: %v", i, err)
		}
		ready = append(ready, readyOrder{
			orderID:   detail.Order.ID,
			quoteHash: done.CurrentRevision.QuoteHash,
			quoteCost: done.CurrentRevision.QuoteCredits,
		})
	}

	// Stage 2: Hammer ApproveSpend concurrently across all N orders competing for capped budget!
	t0 := time.Now()
	var (
		approved     atomic.Int32
		insufficient atomic.Int32
		latMu        sync.Mutex
		latencies    = make([]time.Duration, 0, len(ready))
		approveWG    sync.WaitGroup
		startGate    = make(chan struct{})
	)
	for _, ro := range ready {
		approveWG.Add(1)
		go func(item readyOrder) {
			defer approveWG.Done()
			<-startGate
			s := time.Now()
			_, err := engineSvc.ApproveSpend(ctx, engine.ApproveSpendInput{
				WorkspaceID:    wsID,
				OrderID:        item.orderID,
				QuoteHash:      item.quoteHash,
				IdempotencyKey: "loadtest-approve-" + item.orderID.String(),
			})
			d := time.Since(s)
			latMu.Lock()
			latencies = append(latencies, d)
			latMu.Unlock()
			switch {
			case err == nil:
				approved.Add(1)
			case errors.Is(err, billing.ErrInsufficientCredits):
				insufficient.Add(1)
			default:
				log.Fatalf("unexpected approve error: %v", err)
			}
		}(ro)
	}
	close(startGate)
	approveWG.Wait()
	approveDur := time.Since(t0)

	// Stage 3: Concurrent SKIP LOCKED worker pool drains all approved paid render jobs via MockProvider!
	orch := router.NewOrchestrator(gdb, []router.VideoProvider{
		mock.New(mock.Options{
			Name:          "loadtest-mock",
			IsPaid:        false,
			PollSteps:     1,
			CostUSDMicros: 120_000,
		}),
	}, router.CircuitConfig{PollInterval: 5 * time.Millisecond})

	var (
		completed atomic.Int32
		workerWG  sync.WaitGroup
	)
	t1 := time.Now()
	for w := 0; w < *workers; w++ {
		workerWG.Add(1)
		wid := fmt.Sprintf("loadtest-worker-%d", w)
		go func(id string) {
			defer workerWG.Done()
			for {
				env, err := engineSvc.ClaimJob(ctx, workercontract.ClaimRequest{
					WorkerID:       id,
					SupportedTypes: []string{queue},
				})
				if err != nil {
					log.Fatalf("claim error: %v", err)
				}
				if env == nil {
					return
				}
				res, err := orch.Execute(ctx, router.GenerateRequest{
					JobStepID:   env.JobID,
					WorkspaceID: env.WorkspaceID,
					LineSlug:    env.LineSlug,
					Mode:        env.Mode,
					Aspect:      env.Aspect,
					NoSpend:     true,
					Inputs:      env.Inputs,
				}, nil)
				if err != nil {
					log.Fatalf("mock execute error: %v", err)
				}
				if _, err := engineSvc.CompleteJob(ctx, env.JobID, workercontract.CompleteRequest{ManifestStorageKey: env.OutputTargets.ManifestStorageKey, LeaseToken: env.LeaseToken,
					WorkerID:              id,
					VideoStorageKey:       env.OutputTargets.VideoStorageKey,
					ActualCredits:         0,
					ProviderCostUSDMicros: res.CostUSDMicros,
					ProviderName:          res.ProviderName,
				}); err != nil {
					log.Fatalf("complete error: %v", err)
				}
				completed.Add(1)
			}
		}(wid)
	}
	workerWG.Wait()
	renderDur := time.Since(t1)

	// Stage 4: Hard financial & ledger conservation assertions!
	wallet, err := billingSvc.GetWallet(ctx, wsID)
	if err != nil {
		log.Fatalf("get wallet: %v", err)
	}
	entries, err := billingSvc.ListLedger(ctx, wsID, 200)
	if err != nil {
		log.Fatalf("list ledger: %v", err)
	}
	var sumAvail, sumFrozen int64
	for _, e := range entries {
		sumAvail += e.CreditsDelta
		sumFrozen += e.FrozenDelta
	}

	sort.Slice(latencies, func(i, j int) bool { return latencies[i] < latencies[j] })
	p50 := latencies[len(latencies)/2]
	p95 := latencies[(len(latencies)*95)/100]
	p99 := latencies[(len(latencies)*99)/100]

	quoteCost := ready[0].quoteCost
	expectedWins := *budget / quoteCost
	expectedRemain := *budget % quoteCost

	fmt.Printf("=== Studio Hub Wave 1 LoadTest Report ===\n")
	fmt.Printf("Contenders: %d orders | Budget: %d credits | Quote/order: %d credits | Workers: %d\n",
		*ordersCount, *budget, quoteCost, *workers)
	fmt.Printf("ApproveSpend: approved=%d (want %d), insufficient=%d | elapsed=%v | p50=%v p95=%v p99=%v\n",
		approved.Load(), expectedWins, insufficient.Load(), approveDur.Round(time.Millisecond),
		p50.Round(time.Microsecond), p95.Round(time.Microsecond), p99.Round(time.Microsecond))
	fmt.Printf("Workers SKIP LOCKED drain: completed=%d | elapsed=%v\n", completed.Load(), renderDur.Round(time.Millisecond))
	fmt.Printf("Final Wallet: available=%d (want %d), frozen=%d (want 0) | Ledger Conservation: avail=%d frozen=%d\n",
		wallet.AvailableCredits, expectedRemain, wallet.FrozenCredits, sumAvail, sumFrozen)

	if int64(approved.Load()) != expectedWins || completed.Load() != approved.Load() ||
		wallet.AvailableCredits != expectedRemain || wallet.FrozenCredits != 0 ||
		sumAvail != wallet.AvailableCredits || sumFrozen != wallet.FrozenCredits {
		log.Fatalf("LOADTEST INVARIANT VIOLATION!")
	}

	// Stage 5: HTTP-layer cached-auth throughput + goroutine leak verification!
	var rdb *redis.Client
	if cfg.RedisAddr != "" {
		rdb = redis.NewClient(&redis.Options{Addr: cfg.RedisAddr, Password: cfg.RedisPass})
		defer func() { _ = rdb.Close() }()
	}
	cachedAuth := auth.NewService(gdb).WithRedis(rdb)
	loginRes, err := cachedAuth.LoginWeb(ctx, reg.User.Email, "loadtest-password-123")
	if err != nil {
		log.Fatalf("loadtest web login: %v", err)
	}
	webPrincipal, err := cachedAuth.AuthenticateWebCookie(ctx, loginRes.SessionToken)
	if err != nil {
		log.Fatalf("loadtest web auth: %v", err)
	}
	bridgeTok, err := cachedAuth.IssueBridgeMCPToken(ctx, webPrincipal, "loadtest-http")
	if err != nil {
		log.Fatalf("issue bridge token: %v", err)
	}

	httpHandler := httpapi.NewRouter(httpapi.Dependencies{
		Config:      cfg,
		DB:          gdb,
		Redis:       rdb,
		Auth:        cachedAuth,
		Billing:     billingSvc,
		Catalog:     catalogSvc,
		Engine:      engineSvc,
		Broker:      realtime.NewBroker(rdb),
		RateLimiter: security.NewRateLimiter(rdb, "loadtest:rl:"+uuid.NewString()),
		Metrics:     metrics.NewRegistry(gdb),
	})
	ts := httptest.NewServer(httpHandler)
	defer ts.Close()

	goroutinesBefore := runtime.NumGoroutine()
	const httpCalls = 200
	var (
		httpOK  atomic.Int32
		httpWG  sync.WaitGroup
		httpT0  = time.Now()
		httpCli = &http.Client{Timeout: 5 * time.Second}
	)
	for i := 0; i < httpCalls; i++ {
		httpWG.Add(1)
		go func() {
			defer httpWG.Done()
			req, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/v1/billing/wallet", nil)
			req.Header.Set("Authorization", "Bearer "+bridgeTok.BearerToken)
			resp, err := httpCli.Do(req)
			if err != nil {
				log.Fatalf("http load call failed: %v", err)
			}
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				httpOK.Add(1)
			}
		}()
	}
	httpWG.Wait()
	httpDur := time.Since(httpT0)
	httpCli.CloseIdleConnections()
	time.Sleep(50 * time.Millisecond)
	goroutinesAfter := runtime.NumGoroutine()

	fmt.Printf("HTTP Cached-Auth Burst: %d/%d 200 OK | elapsed=%v (%.0f req/s) | goroutines before=%d after=%d\n",
		httpOK.Load(), httpCalls, httpDur.Round(time.Millisecond),
		float64(httpCalls)/httpDur.Seconds(), goroutinesBefore, goroutinesAfter)
	if httpOK.Load() != httpCalls {
		log.Fatalf("HTTP BURST FAILED: %d/%d OK", httpOK.Load(), httpCalls)
	}
	if goroutinesAfter > goroutinesBefore+15 {
		log.Fatalf("GOROUTINE LEAK DETECTED: before=%d after=%d", goroutinesBefore, goroutinesAfter)
	}
	fmt.Println("RESULT: PASS (0 overspend, 0 stuck frozen credits, 0 lost jobs, 0 goroutine leaks, 100% ledger conservation)")
}
