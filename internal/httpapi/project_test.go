package httpapi_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"

	"github.com/google/uuid"
	"golang.org/x/crypto/bcrypt"

	"github.com/studio-hub/studio-hub/internal/asset"
	"github.com/studio-hub/studio-hub/internal/auth"
	"github.com/studio-hub/studio-hub/internal/billing"
	"github.com/studio-hub/studio-hub/internal/catalog"
	"github.com/studio-hub/studio-hub/internal/config"
	"github.com/studio-hub/studio-hub/internal/db"
	"github.com/studio-hub/studio-hub/internal/engine"
	"github.com/studio-hub/studio-hub/internal/httpapi"
	"github.com/studio-hub/studio-hub/internal/pack"
	"github.com/studio-hub/studio-hub/internal/project"
	"github.com/studio-hub/studio-hub/internal/realtime"
	"github.com/studio-hub/studio-hub/internal/security"
	"github.com/studio-hub/studio-hub/internal/storage"
)

func mustDecodeJSON(t *testing.T, data []byte, dst any) {
	t.Helper()
	if err := json.Unmarshal(data, dst); err != nil {
		t.Fatalf("decode json: %v; body=%s", err, string(data))
	}
}

func setupProjectHTTPServer(t *testing.T, spendingEnabled ...bool) (http.Handler, config.Config) {
	t.Helper()
	dsn := os.Getenv("STUDIO_DATABASE_URL")
	if dsn == "" {
		dsn = "postgres://studio:studio_dev_password@127.0.0.1:15432/studio_hub_test?sslmode=disable"
	}
	ctx := context.Background()
	noSpend := len(spendingEnabled) == 0 || !spendingEnabled[0]
	gdb, err := db.Open(ctx, dsn)
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close(gdb) })
	if _, err := db.Migrate(ctx, gdb); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	s3Endpoint := os.Getenv("STUDIO_S3_ENDPOINT")
	if s3Endpoint == "" {
		s3Endpoint = "http://127.0.0.1:19000"
	}
	store, err := storage.NewS3Store(storage.S3Config{
		Endpoint:  s3Endpoint,
		AccessKey: "studio_minio_admin",
		SecretKey: "studio_minio_secret_123456",
		Bucket:    "studio-hub-dev",
		UseSSL:    false,
	})
	if err != nil {
		t.Fatalf("init s3: %v", err)
	}
	_ = store.EnsureBucket(ctx)

	packsReg, err := pack.Load("")
	if err != nil {
		t.Fatalf("load packs: %v", err)
	}
	cfg := config.Config{
		Env:            config.EnvTest,
		HTTPAddr:       "127.0.0.1:0",
		PublicWebURL:   "http://127.0.0.1:15173",
		NoSpend:        noSpend,
		WorkerSecret:   "test_worker_secret_project_os",
		AdminToken:     "test_admin_token_project_os",
		AllowedOrigins: []string{"http://127.0.0.1:15173"},
	}
	authSvc := auth.NewService(gdb).WithBcryptCost(bcrypt.MinCost)
	billingSvc := billing.NewService(gdb)
	catalogSvc := catalog.NewService(gdb)
	_ = catalogSvc.SeedDefaults(ctx)
	assetSvc := asset.NewService(gdb, store)
	broker := realtime.NewBroker(nil)
	engineSvc := engine.NewService(engine.Deps{
		DB: gdb, Catalog: catalogSvc, Billing: billingSvc, Assets: assetSvc, Store: store, Broker: broker, NoSpend: true,
	})
	projectSvc := project.NewService(project.Deps{
		DB: gdb, Packs: packsReg, Assets: assetSvc, Store: store, Broker: broker, NoSpend: noSpend, RetryBackoffBase: -1,
	})
	r := httpapi.NewRouter(httpapi.Dependencies{
		Config:      cfg,
		DB:          gdb,
		Auth:        authSvc,
		Billing:     billingSvc,
		Catalog:     catalogSvc,
		Assets:      assetSvc,
		Engine:      engineSvc,
		Packs:       packsReg,
		Projects:    projectSvc,
		Broker:      broker,
		RateLimiter: security.NewRateLimiter(nil, "test:"+uuid.NewString()),
	})
	return r, cfg
}

func TestProjectHTTP_Packs_ProjectFlow_AndBridgeSpendGate(t *testing.T) {
	t.Parallel()
	router, cfg := setupProjectHTTPServer(t)

	// 1. Public GET /api/v1/packs returns 4 starter packs.
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/packs", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/packs = %d, body=%s", rec.Code, rec.Body.String())
	}
	var packsResp struct {
		Packs []struct {
			Slug string `json:"slug"`
		} `json:"packs"`
	}
	mustDecodeJSON(t, rec.Body.Bytes(), &packsResp)
	if len(packsResp.Packs) < 4 {
		t.Fatalf("expected >=4 packs, got %d", len(packsResp.Packs))
	}

	// 2. Register, login web, mint bridge_mcp token.
	email := "proj-http-" + uuid.NewString()[:8] + "@example.com"
	rec = doJSON(t, router, http.MethodPost, "/api/v1/auth/register", map[string]any{
		"email": email, "password": "Password123!", "display_name": "Creator",
	}, nil, nil)
	if rec.Code != http.StatusCreated {
		t.Fatalf("register = %d %s", rec.Code, rec.Body.String())
	}
	rec = doJSON(t, router, http.MethodPost, "/api/v1/auth/login", map[string]any{
		"email": email, "password": "Password123!",
	}, nil, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("login = %d %s", rec.Code, rec.Body.String())
	}
	cookies := rec.Result().Cookies()
	var loginResp struct {
		CSRFToken string `json:"csrf_token"`
	}
	mustDecodeJSON(t, rec.Body.Bytes(), &loginResp)
	webHeaders := map[string]string{"X-CSRF-Token": loginResp.CSRFToken}

	rec = doJSON(t, router, http.MethodPost, "/api/v1/auth/bridge-tokens", map[string]any{"label": "codex"}, webHeaders, cookies)
	if rec.Code != http.StatusCreated {
		t.Fatalf("mint bridge token = %d %s", rec.Code, rec.Body.String())
	}
	var tokResp struct {
		BearerToken string `json:"bearer_token"`
	}
	mustDecodeJSON(t, rec.Body.Bytes(), &tokResp)
	mcpHeaders := map[string]string{"Authorization": "Bearer " + tokResp.BearerToken}

	// 3. Codex (bridge_mcp) creates an explainer-short project and writes a research doc.
	rec = doJSON(t, router, http.MethodPost, "/api/v1/projects", map[string]any{
		"pack_slug": "explainer-short",
		"title":     "獨立講解研究短片",
		"aspect":    "16:9",
	}, mcpHeaders, nil)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create project via MCP = %d %s", rec.Code, rec.Body.String())
	}
	var projDetail struct {
		Project struct {
			ID string `json:"id"`
		} `json:"project"`
		Shots []struct {
			ID string `json:"id"`
		} `json:"shots"`
	}
	mustDecodeJSON(t, rec.Body.Bytes(), &projDetail)
	if len(projDetail.Shots) != 4 {
		t.Fatalf("expected 4 shots, got %d", len(projDetail.Shots))
	}

	rec = doJSON(t, router, http.MethodPut, "/api/v1/projects/"+projDetail.Project.ID+"/docs/research", map[string]any{
		"title":      "研究數據 v2",
		"content_md": "最新研究數據：0 點重剪節省 65% 時間",
	}, mcpHeaders, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("put research doc = %d %s", rec.Code, rec.Body.String())
	}

	// 4. Hard Spend-Gate: bridge_mcp CANNOT dispatch paid external provider runninghub (403).
	shotURL := "/api/v1/projects/" + projDetail.Project.ID + "/shots/" + projDetail.Shots[0].ID + "/takes"
	rec = doJSON(t, router, http.MethodPost, shotURL, map[string]any{
		"provider": "runninghub",
	}, mcpHeaders, nil)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for bridge_mcp paid shot dispatch, got %d %s", rec.Code, rec.Body.String())
	}

	// 5. Web session CAN dispatch a free builtin_studio take, and worker claims via /internal/v1/project-jobs/claim.
	uniqueCap := "http.cap." + uuid.NewString()[:8]
	rec = doJSON(t, router, http.MethodPost, shotURL, map[string]any{
		"provider":   "builtin_studio",
		"capability": uniqueCap,
	}, mcpHeaders, nil)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("dispatch free take via MCP = %d %s", rec.Code, rec.Body.String())
	}

	workerHeaders := map[string]string{"X-Worker-Secret": cfg.WorkerSecret}
	rec = doJSON(t, router, http.MethodPost, "/internal/v1/project-jobs/claim", map[string]any{
		"worker_id":    "http-test-worker",
		"capabilities": []string{uniqueCap},
	}, workerHeaders, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("claim project job = %d %s", rec.Code, rec.Body.String())
	}
	var env struct {
		LeaseToken    string `json:"lease_token"`
		JobID         string `json:"job_id"`
		OutputTargets struct {
			MediaStorageKey    string `json:"media_storage_key"`
			ManifestStorageKey string `json:"manifest_storage_key"`
		} `json:"output_targets"`
	}
	mustDecodeJSON(t, rec.Body.Bytes(), &env)

	rec = doJSON(t, router, http.MethodPost, "/internal/v1/project-jobs/"+env.JobID+"/complete", map[string]any{
		"worker_id":            "http-test-worker",
		"media_storage_key":    env.OutputTargets.MediaStorageKey,
		"lease_token":          env.LeaseToken,
		"manifest_storage_key": env.OutputTargets.ManifestStorageKey,
		"duration_ms":          3500,
	}, workerHeaders, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("complete project job = %d %s", rec.Code, rec.Body.String())
	}

	// 6. Export Handoff Pack works over HTTP.
	rec = doJSON(t, router, http.MethodGet, "/api/v1/projects/"+projDetail.Project.ID+"/shots/"+projDetail.Shots[0].ID+"/handoff-pack?provider=jimeng_pack", nil, webHeaders, cookies)
	if rec.Code != http.StatusOK {
		t.Fatalf("handoff pack = %d %s", rec.Code, rec.Body.String())
	}
}
