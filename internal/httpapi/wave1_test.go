package httpapi_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
	"golang.org/x/crypto/bcrypt"

	"github.com/studio-hub/studio-hub/internal/asset"
	"github.com/studio-hub/studio-hub/internal/auth"
	"github.com/studio-hub/studio-hub/internal/billing"
	"github.com/studio-hub/studio-hub/internal/catalog"
	"github.com/studio-hub/studio-hub/internal/config"
	"github.com/studio-hub/studio-hub/internal/db"
	"github.com/studio-hub/studio-hub/internal/engine"
	"github.com/studio-hub/studio-hub/internal/httpapi"
	"github.com/studio-hub/studio-hub/internal/realtime"
	"github.com/studio-hub/studio-hub/internal/security"
	"github.com/studio-hub/studio-hub/internal/storage"
	"github.com/studio-hub/studio-hub/pkg/workercontract"
)

// Minimal valid 1x1 PNG bytes for MIME magic-byte validation tests.
var samplePNGBytes = []byte{
	0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n',
	0x00, 0x00, 0x00, 0x0d, 'I', 'H', 'D', 'R',
	0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x01,
	0x08, 0x02, 0x00, 0x00, 0x00, 0x90, 0x77, 0x53, 0xde,
}

var sampleMP4Bytes = []byte{
	0x00, 0x00, 0x00, 0x18, 'f', 't', 'y', 'p', 'i', 's', 'o', 'm',
	0x00, 0x00, 0x02, 0x00, 'i', 's', 'o', 'm', 'm', 'p', '4', '1',
	0x00, 0x00, 0x00, 0x08, 'm', 'd', 'a', 't',
}

func uploadAssetPost(t *testing.T, post *storage.PresignedPost, data []byte) {
	t.Helper()
	if post == nil {
		t.Fatal("missing bounded upload policy")
	}
	if status := postMultipartToPresignedPost(t, post.URL, post.FormFields, data); status < 200 || status >= 300 {
		t.Fatalf("asset POST failed: %d", status)
	}
}

func setupWave1Server(t *testing.T, queue ...string) (http.Handler, *realtime.Broker, config.Config) {
	t.Helper()
	dsn := os.Getenv("STUDIO_DATABASE_URL")
	if dsn == "" {
		dsn = "postgres://studio:studio_dev_password@127.0.0.1:15432/studio_hub?sslmode=disable"
	}
	redisAddr := os.Getenv("STUDIO_REDIS_ADDR")
	if redisAddr == "" {
		redisAddr = "127.0.0.1:16379"
	}
	s3Endpoint := os.Getenv("STUDIO_S3_ENDPOINT")
	if s3Endpoint == "" {
		s3Endpoint = "http://127.0.0.1:19000"
	}

	ctx := context.Background()
	gdb, err := db.Open(ctx, dsn)
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	if _, err := db.Migrate(ctx, gdb); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	t.Cleanup(func() { _ = db.Close(gdb) })

	rdb := redis.NewClient(&redis.Options{Addr: redisAddr})
	t.Cleanup(func() { _ = rdb.Close() })

	store, err := storage.NewS3Store(storage.S3Config{
		Endpoint:  s3Endpoint,
		AccessKey: "studio_minio_admin",
		SecretKey: "studio_minio_secret_123456",
		Bucket:    "studio-hub-dev",
		UseSSL:    false,
	})
	if err != nil {
		t.Fatalf("init s3 store: %v", err)
	}
	if err := store.EnsureBucket(ctx); err != nil {
		t.Fatalf("ensure minio bucket (%s): %v", s3Endpoint, err)
	}

	catSvc := catalog.NewService(gdb)
	if err := catSvc.SeedDefaults(ctx); err != nil {
		t.Fatalf("seed catalog: %v", err)
	}
	if len(queue) > 0 {
		line, err := catSvc.GetLine(ctx, "ecom-short-v1")
		if err != nil {
			t.Fatal(err)
		}
		line.Slug = queue[0]
		line.WorkerType = queue[0]
		if err := gdb.Create(&line).Error; err != nil {
			t.Fatal(err)
		}
	}
	authSvc := auth.NewService(gdb).WithRedis(rdb).WithBcryptCost(bcrypt.MinCost)
	billSvc := billing.NewService(gdb)
	assetSvc := asset.NewService(gdb, store)
	broker := realtime.NewBroker(rdb)
	engSvc := engine.NewService(engine.Deps{
		DB:      gdb,
		Catalog: catSvc,
		Billing: billSvc,
		Assets:  assetSvc,
		Store:   store,
		Broker:  broker,
		NoSpend: true,
	})

	cfg := config.Config{
		Env:            config.EnvTest,
		HTTPAddr:       "127.0.0.1:18080",
		PublicWebURL:   "http://127.0.0.1:15173",
		NoSpend:        true,
		DatabaseURL:    dsn,
		RedisAddr:      redisAddr,
		WorkerSecret:   "wave1_worker_secret",
		AdminToken:     "wave1_admin_secret",
		AllowedOrigins: []string{"http://127.0.0.1:15173"},
		TrustedProxies: []string{"127.0.0.1", "::1"},
	}

	handler := httpapi.NewRouter(httpapi.Dependencies{
		Config:      cfg,
		DB:          gdb,
		Redis:       rdb,
		Auth:        authSvc,
		Billing:     billSvc,
		Catalog:     catSvc,
		Assets:      assetSvc,
		Engine:      engSvc,
		Broker:      broker,
		RateLimiter: security.NewRateLimiter(rdb, "test:w1:"+uuid.NewString()),
	})
	return handler, broker, cfg
}

func TestWave1_FullE2E_AssetDedup_MIMECheck_SpendGate_WorkerLease_RedisSSE(t *testing.T) {
	t.Parallel()
	queue := "http.e2e." + uuid.NewString()
	handler, broker, cfg := setupWave1Server(t, queue)

	// 1. Public catalog lists seeded Studio Lines and Templates
	linesRec := doJSON(t, handler, http.MethodGet, "/api/v1/catalog/lines", nil, nil, nil)
	if linesRec.Code != http.StatusOK {
		t.Fatalf("catalog lines failed: %d %s", linesRec.Code, linesRec.Body.String())
	}
	var linesResp struct {
		Lines []catalog.StudioLine `json:"lines"`
	}
	mustDecode(t, linesRec.Body.Bytes(), &linesResp)
	if len(linesResp.Lines) < 4 {
		t.Fatalf("expected >=4 seeded lines, got %d", len(linesResp.Lines))
	}

	// Register Workspace A (main user) and Workspace B (tenant isolation peer)
	wsAEmail := fmt.Sprintf("w1a-%s@example.test", uuid.NewString())
	wsBEmail := fmt.Sprintf("w1b-%s@example.test", uuid.NewString())
	pass := "wave1-strong-pass-123"

	regA := registerAndLogin(t, handler, wsAEmail, pass)
	regB := registerAndLogin(t, handler, wsBEmail, pass)

	// Fund Workspace A with 100 credits
	topRec := doJSON(t, handler, http.MethodPost, "/api/v1/admin/topup", map[string]any{
		"workspace_id":    regA.workspaceID,
		"credits":         100,
		"idempotency_key": "w1-topup-" + uuid.NewString(),
	}, map[string]string{"X-Admin-Token": cfg.AdminToken}, nil)
	if topRec.Code != http.StatusOK {
		t.Fatalf("topup failed: %d %s", topRec.Code, topRec.Body.String())
	}

	// Mint bridge_mcp token for Workspace A (simulating studio-bridge / Codex Desktop)
	mintRec := doJSON(t, handler, http.MethodPost, "/api/v1/auth/bridge-tokens", map[string]any{
		"label": "codex-w1",
	}, map[string]string{auth.CSRFHeaderName: regA.csrf}, []*http.Cookie{regA.cookie})
	if mintRec.Code != http.StatusCreated {
		t.Fatalf("mint bridge token: %d %s", mintRec.Code, mintRec.Body.String())
	}
	var bridge struct {
		BearerToken string `json:"bearer_token"`
	}
	mustDecode(t, mintRec.Body.Bytes(), &bridge)

	// 2. Tenant-isolated SHA-256 Asset Upload to live MinIO + dedup + MIME magic-byte rejection
	pngSum := sha256Hex(samplePNGBytes)
	initARec := doJSON(t, handler, http.MethodPost, "/api/v1/assets/init", map[string]any{
		"kind":       "product",
		"name":       "serum.png",
		"sha256":     pngSum,
		"size_bytes": len(samplePNGBytes),
	}, map[string]string{"Authorization": "Bearer " + bridge.BearerToken}, nil)
	if initARec.Code != http.StatusOK {
		t.Fatalf("asset init A: %d %s", initARec.Code, initARec.Body.String())
	}
	var initA asset.InitUploadResult
	mustDecode(t, initARec.Body.Bytes(), &initA)
	if initA.Deduplicated || initA.UploadPost == nil || initA.UploadURL != "" {
		t.Fatalf("expected fresh upload URL, got %+v", initA)
	}
	if !strings.HasPrefix(initA.Asset.StorageKey, "workspaces/"+regA.workspaceID+"/blobs/") {
		t.Fatalf("asset key not tenant-scoped: %s", initA.Asset.StorageKey)
	}

	// Upload real PNG bytes to MinIO presigned PUT URL
	uploadAssetPost(t, initA.UploadPost, samplePNGBytes)

	commitARec := doJSON(t, handler, http.MethodPost, "/api/v1/assets/"+initA.Asset.ID.String()+"/commit", nil, map[string]string{
		"Authorization": "Bearer " + bridge.BearerToken,
	}, nil)
	if commitARec.Code != http.StatusOK {
		t.Fatalf("commit valid PNG failed: %d %s", commitARec.Code, commitARec.Body.String())
	}
	var committedA asset.SubjectAsset
	mustDecode(t, commitARec.Body.Bytes(), &committedA)
	if committedA.Status != asset.StatusReady || committedA.MIMEType != "image/png" {
		t.Fatalf("unexpected committed asset: %+v", committedA)
	}

	// Same SHA-256 in Workspace A -> instant deduplicated=true!
	dedupARec := doJSON(t, handler, http.MethodPost, "/api/v1/assets/init", map[string]any{
		"kind":       "product",
		"name":       "serum-copy.png",
		"sha256":     pngSum,
		"size_bytes": len(samplePNGBytes),
	}, map[string]string{"Authorization": "Bearer " + bridge.BearerToken}, nil)
	var dedupA asset.InitUploadResult
	mustDecode(t, dedupARec.Body.Bytes(), &dedupA)
	if !dedupA.Deduplicated || dedupA.UploadURL != "" {
		t.Fatalf("expected deduplicated=true in same workspace, got %+v", dedupA)
	}

	// Same SHA-256 in Workspace B -> MUST NOT deduplicate across tenants!
	initBRec := doJSON(t, handler, http.MethodPost, "/api/v1/assets/init", map[string]any{
		"kind":       "product",
		"name":       "probe.png",
		"sha256":     pngSum,
		"size_bytes": len(samplePNGBytes),
	}, map[string]string{auth.CSRFHeaderName: regB.csrf}, []*http.Cookie{regB.cookie})
	var initB asset.InitUploadResult
	mustDecode(t, initBRec.Body.Bytes(), &initB)
	if initB.Deduplicated {
		t.Fatalf("SECURITY VIOLATION: cross-tenant SHA-256 dedup leaked Workspace A's blob to Workspace B!")
	}

	// Malicious HTML disguised as image MUST be rejected (415 Unsupported Media Type)
	evilHTML := []byte("<html><script>alert('xss')</script></html>")
	evilInitRec := doJSON(t, handler, http.MethodPost, "/api/v1/assets/init", map[string]any{
		"kind":       "product",
		"name":       "fake.png",
		"sha256":     sha256Hex(evilHTML),
		"size_bytes": len(evilHTML),
	}, map[string]string{"Authorization": "Bearer " + bridge.BearerToken}, nil)
	var evilInit asset.InitUploadResult
	mustDecode(t, evilInitRec.Body.Bytes(), &evilInit)
	uploadAssetPost(t, evilInit.UploadPost, evilHTML)
	evilCommitRec := doJSON(t, handler, http.MethodPost, "/api/v1/assets/"+evilInit.Asset.ID.String()+"/commit", nil, map[string]string{
		"Authorization": "Bearer " + bridge.BearerToken,
	}, nil)
	if evilCommitRec.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("expected 415 for HTML disguised as PNG, got %d: %s", evilCommitRec.Code, evilCommitRec.Body.String())
	}

	// 3. Subscribe to live Redis Pub/Sub realtime stream for Workspace A
	sseCtx, sseCancel := context.WithCancel(context.Background())
	defer sseCancel()
	evCh := broker.Subscribe(sseCtx, uuid.MustParse(regA.workspaceID))

	// 4. Codex / bridge_mcp creates an order referencing the uploaded asset & starts a 0-credit preview!
	ordRec := doJSON(t, handler, http.MethodPost, "/api/v1/orders", map[string]any{
		"template_slug": "ecom-3sec-hook-showcase",
		"line_slug":     queue,
		"inputs": map[string]any{
			"asset_ids": []string{committedA.ID.String()},
		},
	}, map[string]string{"Authorization": "Bearer " + bridge.BearerToken}, nil)
	if ordRec.Code != http.StatusCreated {
		t.Fatalf("create order via bridge_mcp failed: %d %s", ordRec.Code, ordRec.Body.String())
	}
	var ordDetail engine.OrderDetail
	mustDecode(t, ordRec.Body.Bytes(), &ordDetail)

	prevReqRec := doJSON(t, handler, http.MethodPost, "/api/v1/orders/"+ordDetail.Order.ID.String()+"/preview", nil, map[string]string{
		"Authorization": "Bearer " + bridge.BearerToken,
	}, nil)
	if prevReqRec.Code != http.StatusAccepted {
		t.Fatalf("request preview via bridge_mcp failed: %d %s", prevReqRec.Code, prevReqRec.Body.String())
	}

	// 5. External Worker claims preview job via Worker Lease HTTP API, uploads MP4, completes preview!
	workerHeaders := map[string]string{"X-Worker-Secret": cfg.WorkerSecret}
	var prevEnv workercontract.JobEnvelope
	for i := 0; i < 10; i++ {
		claimRec := doJSON(t, handler, http.MethodPost, "/internal/v1/workers/claim", workercontract.ClaimRequest{
			WorkerID:       "e2e-worker",
			SupportedTypes: []string{queue},
		}, workerHeaders, nil)
		if claimRec.Code == http.StatusNoContent {
			t.Fatalf("expected queued preview job, got 204")
		}
		if claimRec.Code != http.StatusOK {
			t.Fatalf("worker claim failed: %d %s", claimRec.Code, claimRec.Body.String())
		}
		mustDecode(t, claimRec.Body.Bytes(), &prevEnv)
		if prevEnv.OrderID == ordDetail.Order.ID {
			break
		}
		t.Fatal("isolated queue returned an unrelated job")
	}
	if prevEnv.OrderID != ordDetail.Order.ID {
		t.Fatalf("did not claim target preview order %s", ordDetail.Order.ID)
	}
	if prevEnv.AssetURLs[committedA.ID.String()] == "" {
		t.Fatalf("expected worker JobEnvelope to include presigned GET URL for committed asset")
	}

	// Heartbeat + upload preview video to MinIO + Complete
	hbRec := doJSON(t, handler, http.MethodPost, "/internal/v1/workers/jobs/"+prevEnv.JobID.String()+"/heartbeat", workercontract.HeartbeatRequest{LeaseToken: prevEnv.LeaseToken,
		WorkerID: "e2e-worker", ProgressPct: 50, ProgressMessage: "rendering animatic",
	}, workerHeaders, nil)
	if hbRec.Code != http.StatusOK {
		t.Fatalf("heartbeat failed: %d %s", hbRec.Code, hbRec.Body.String())
	}
	for _, key := range []string{"workspaces/foreign/secret.mp4", prevEnv.OutputTargets.VideoStorageKey} {
		rejected := doJSON(t, handler, http.MethodPost, "/internal/v1/workers/jobs/"+prevEnv.JobID.String()+"/complete", workercontract.CompleteRequest{ManifestStorageKey: prevEnv.OutputTargets.ManifestStorageKey, LeaseToken: prevEnv.LeaseToken,
			WorkerID: "e2e-worker", VideoStorageKey: key,
		}, workerHeaders, nil)
		if rejected.Code != http.StatusBadRequest {
			t.Fatalf("foreign/missing output accepted: %d %s", rejected.Code, rejected.Body.String())
		}
	}
	putBytesToPresignedURL(t, prevEnv.OutputTargets.VideoPutURL, sampleMP4Bytes)
	putBytesToPresignedURL(t, prevEnv.OutputTargets.ManifestPutURL, []byte(`{"test":true}`))

	compPrevRec := doJSON(t, handler, http.MethodPost, "/internal/v1/workers/jobs/"+prevEnv.JobID.String()+"/complete", workercontract.CompleteRequest{ManifestStorageKey: prevEnv.OutputTargets.ManifestStorageKey, LeaseToken: prevEnv.LeaseToken,
		WorkerID:        "e2e-worker",
		VideoStorageKey: prevEnv.OutputTargets.VideoStorageKey,
	}, workerHeaders, nil)
	if compPrevRec.Code != http.StatusOK {
		t.Fatalf("complete preview failed: %d %s", compPrevRec.Code, compPrevRec.Body.String())
	}
	var readyDetail engine.OrderDetail
	mustDecode(t, compPrevRec.Body.Bytes(), &readyDetail)
	if readyDetail.Order.Status != engine.OrderStatusPreviewReady || readyDetail.CurrentRevision.QuoteCredits != 27 {
		t.Fatalf("expected PREVIEW_READY with 27 credits quote, got status=%s quote=%d",
			readyDetail.Order.Status, readyDetail.CurrentRevision.QuoteCredits)
	}

	// 6. bridge_mcp MUST BE BLOCKED (403) from calling approve-spend!
	mcpApproveRec := doJSON(t, handler, http.MethodPost, "/api/v1/orders/"+ordDetail.Order.ID.String()+"/approve-spend", map[string]any{
		"quote_hash":      readyDetail.CurrentRevision.QuoteHash,
		"idempotency_key": "mcp-approve-" + uuid.NewString(),
	}, map[string]string{"Authorization": "Bearer " + bridge.BearerToken}, nil)
	if mcpApproveRec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for bridge_mcp approve-spend, got %d: %s", mcpApproveRec.Code, mcpApproveRec.Body.String())
	}

	// 7. web_session with wrong quote_hash rejected (409)
	badQuoteRec := doJSON(t, handler, http.MethodPost, "/api/v1/orders/"+ordDetail.Order.ID.String()+"/approve-spend", map[string]any{
		"quote_hash":      "wrong_hash",
		"idempotency_key": "web-bad-" + uuid.NewString(),
	}, map[string]string{auth.CSRFHeaderName: regA.csrf}, []*http.Cookie{regA.cookie})
	if badQuoteRec.Code != http.StatusConflict {
		t.Fatalf("expected 409 for stale quote_hash, got %d: %s", badQuoteRec.Code, badQuoteRec.Body.String())
	}

	// 8. web_session with valid Cookie + CSRF + quote_hash approves spend (202 Accepted)
	approveRec := doJSON(t, handler, http.MethodPost, "/api/v1/orders/"+ordDetail.Order.ID.String()+"/approve-spend", map[string]any{
		"quote_hash":      readyDetail.CurrentRevision.QuoteHash,
		"idempotency_key": "web-approve-" + uuid.NewString(),
	}, map[string]string{auth.CSRFHeaderName: regA.csrf}, []*http.Cookie{regA.cookie})
	if approveRec.Code != http.StatusAccepted {
		t.Fatalf("web approve-spend failed: %d %s", approveRec.Code, approveRec.Body.String())
	}

	// 9. Worker claims paid render job, uploads final MP4, settles with actual_credits=20 (< 27 quote -> 7 refunded!)
	paidClaimRec := doJSON(t, handler, http.MethodPost, "/internal/v1/workers/claim", workercontract.ClaimRequest{
		WorkerID:       "e2e-worker-paid",
		SupportedTypes: []string{queue},
	}, workerHeaders, nil)
	if paidClaimRec.Code != http.StatusOK {
		t.Fatalf("paid claim failed: %d", paidClaimRec.Code)
	}
	var paidEnv workercontract.JobEnvelope
	mustDecode(t, paidClaimRec.Body.Bytes(), &paidEnv)
	if paidEnv.OrderID != ordDetail.Order.ID || paidEnv.Priority != workercontract.PriorityPaidCritical {
		t.Fatalf("unexpected paid envelope: order=%s priority=%d", paidEnv.OrderID, paidEnv.Priority)
	}
	putBytesToPresignedURL(t, paidEnv.OutputTargets.VideoPutURL, sampleMP4Bytes)
	putBytesToPresignedURL(t, paidEnv.OutputTargets.ManifestPutURL, []byte(`{"test":true}`))

	compPaidRec := doJSON(t, handler, http.MethodPost, "/internal/v1/workers/jobs/"+paidEnv.JobID.String()+"/complete", workercontract.CompleteRequest{ManifestStorageKey: paidEnv.OutputTargets.ManifestStorageKey, LeaseToken: paidEnv.LeaseToken,
		WorkerID:              "e2e-worker-paid",
		VideoStorageKey:       paidEnv.OutputTargets.VideoStorageKey,
		ActualCredits:         20,
		ProviderCostUSDMicros: 180_000,
		ProviderName:          "mock-primary",
	}, workerHeaders, nil)
	if compPaidRec.Code != http.StatusOK {
		t.Fatalf("complete paid render failed: %d %s", compPaidRec.Code, compPaidRec.Body.String())
	}

	// 10. Verify final order playback URL + exact surplus refund (100 - 20 = 80 available, 0 frozen)
	getOrdRec := doJSON(t, handler, http.MethodGet, "/api/v1/orders/"+ordDetail.Order.ID.String(), nil, map[string]string{
		"Authorization": "Bearer " + bridge.BearerToken,
	}, nil)
	var finalOrd engine.OrderDetail
	mustDecode(t, getOrdRec.Body.Bytes(), &finalOrd)
	if finalOrd.Order.Status != engine.OrderStatusCompleted || finalOrd.OutputURL == "" || finalOrd.PreviewURL == "" {
		t.Fatalf("expected COMPLETED with preview & output URLs, got status=%s preview=%q output=%q",
			finalOrd.Order.Status, finalOrd.PreviewURL, finalOrd.OutputURL)
	}

	walletRec := doJSON(t, handler, http.MethodGet, "/api/v1/billing/wallet", nil, map[string]string{
		"Authorization": "Bearer " + bridge.BearerToken,
	}, nil)
	var walletResp struct {
		Wallet billing.Wallet `json:"wallet"`
	}
	mustDecode(t, walletRec.Body.Bytes(), &walletResp)
	if walletResp.Wallet.AvailableCredits != 80 || walletResp.Wallet.FrozenCredits != 0 {
		t.Fatalf("expected surplus refund wallet available=80 frozen=0, got %+v", walletResp.Wallet)
	}

	// 11. Verify Redis Pub/Sub delivered realtime events including order.completed!
	seenCompleted := false
	deadline := time.After(3 * time.Second)
	for !seenCompleted {
		select {
		case ev := <-evCh:
			if ev.OrderID == ordDetail.Order.ID && ev.Type == "order.completed" {
				seenCompleted = true
			}
		case <-deadline:
			t.Fatalf("timed out waiting for Redis Pub/Sub order.completed SSE event")
		}
	}
}

type authSession struct {
	workspaceID string
	cookie      *http.Cookie
	csrf        string
}

func registerAndLogin(t *testing.T, h http.Handler, email, pass string) authSession {
	t.Helper()
	regRec := doJSON(t, h, http.MethodPost, "/api/v1/auth/register", map[string]any{
		"email": email, "password": pass,
	}, nil, nil)
	if regRec.Code != http.StatusCreated {
		t.Fatalf("register %s: %d %s", email, regRec.Code, regRec.Body.String())
	}
	var regResp struct {
		Workspace struct {
			ID string `json:"id"`
		} `json:"workspace"`
	}
	mustDecode(t, regRec.Body.Bytes(), &regResp)

	logRec := doJSON(t, h, http.MethodPost, "/api/v1/auth/login", map[string]any{
		"email": email, "password": pass,
	}, nil, nil)
	if logRec.Code != http.StatusOK {
		t.Fatalf("login %s: %d %s", email, logRec.Code, logRec.Body.String())
	}
	var ck *http.Cookie
	for _, c := range logRec.Result().Cookies() {
		if c.Name == auth.SessionCookieName {
			ck = c
			break
		}
	}
	var logResp struct {
		CSRFToken string `json:"csrf_token"`
	}
	mustDecode(t, logRec.Body.Bytes(), &logResp)
	return authSession{workspaceID: regResp.Workspace.ID, cookie: ck, csrf: logResp.CSRFToken}
}

func sha256Hex(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

func putBytesToPresignedURL(t *testing.T, targetURL string, data []byte) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPut, targetURL, bytes.NewReader(data))
	if err != nil {
		t.Fatalf("new put req: %v", err)
	}
	req.ContentLength = int64(len(data))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("presigned PUT failed: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		t.Fatalf("presigned PUT status=%d", resp.StatusCode)
	}
}
