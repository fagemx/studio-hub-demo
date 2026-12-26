package httpapi_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
	"golang.org/x/crypto/bcrypt"
	"gorm.io/gorm"

	"github.com/studio-hub/studio-hub/internal/auth"
	"github.com/studio-hub/studio-hub/internal/billing"
	"github.com/studio-hub/studio-hub/internal/config"
	"github.com/studio-hub/studio-hub/internal/db"
	"github.com/studio-hub/studio-hub/internal/engine"
	"github.com/studio-hub/studio-hub/internal/httpapi"
	"github.com/studio-hub/studio-hub/internal/realtime"
	"github.com/studio-hub/studio-hub/internal/router"
	"github.com/studio-hub/studio-hub/internal/router/mock"
	"github.com/studio-hub/studio-hub/internal/security"
)

func setupTestServer(t *testing.T) (http.Handler, *gorm.DB, config.Config) {
	t.Helper()
	return setupTestServerWithBroker(t, nil)
}

func newTestRedisClient(t *testing.T) *redis.Client {
	t.Helper()
	addr := os.Getenv("STUDIO_REDIS_ADDR")
	if addr == "" {
		addr = "127.0.0.1:16379"
	}
	rdb := redis.NewClient(&redis.Options{Addr: addr})
	t.Cleanup(func() { _ = rdb.Close() })
	return rdb
}

func setupTestServerWithBroker(t *testing.T, broker *realtime.Broker) (http.Handler, *gorm.DB, config.Config) {
	t.Helper()
	dsn := os.Getenv("STUDIO_DATABASE_URL")
	if dsn == "" {
		dsn = "postgres://studio:studio_dev_password@127.0.0.1:15432/studio_hub?sslmode=disable"
	}
	ctx := context.Background()
	gdb, err := db.Open(ctx, dsn)
	if err != nil {
		t.Fatalf("open test db: %v", err)
	}
	if _, err := db.Migrate(ctx, gdb); err != nil {
		t.Fatalf("migrate test db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close(gdb) })

	cfg := config.Config{
		Env:          config.EnvTest,
		HTTPAddr:     "127.0.0.1:18080",
		PublicWebURL: "http://127.0.0.1:15173",
		NoSpend:      true,
		DatabaseURL:  dsn,
		CookieSecure: false,
		WorkerSecret: "test_worker_secret",
		AdminToken:   "test_admin_secret",
	}

	rdb := newTestRedisClient(t)

	billSvc := billing.NewService(gdb)
	orch := router.NewOrchestrator(gdb, []router.VideoProvider{
		mock.New(mock.Options{Name: "mock-primary", IsPaid: false}),
		mock.New(mock.Options{Name: "mock-fallback", IsPaid: false}),
	}, router.CircuitConfig{})
	httpRouter := httpapi.NewRouter(httpapi.Dependencies{
		Config:       cfg,
		DB:           gdb,
		Redis:        rdb,
		Auth:         auth.NewService(gdb).WithRedis(rdb).WithBcryptCost(bcrypt.MinCost),
		Billing:      billSvc,
		Engine:       engine.NewService(engine.Deps{DB: gdb, Billing: billSvc, Broker: broker, NoSpend: true}),
		Orchestrator: orch,
		RateLimiter:  security.NewRateLimiter(rdb, "test:rl:"+uuid.NewString()),
	})
	return httpRouter, gdb, cfg
}

func TestHealthz_PostgresAndRedisOK(t *testing.T) {
	t.Parallel()
	handler, _, _ := setupTestServer(t)
	rec := doJSON(t, handler, http.MethodGet, "/healthz", nil, nil, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected /healthz 200, got %d: %s", rec.Code, rec.Body.String())
	}
	var body struct {
		Status  string            `json:"status"`
		NoSpend bool              `json:"no_spend"`
		Checks  map[string]string `json:"checks"`
	}
	mustDecode(t, rec.Body.Bytes(), &body)
	if body.Status != "ok" || !body.NoSpend || body.Checks["postgres"] != "ok" || body.Checks["redis"] != "ok" {
		t.Fatalf("unexpected /healthz body: %+v", body)
	}
}

func TestSpendGate_DualScopeIsolationAndAuditTrail(t *testing.T) {
	t.Parallel()
	handler, gdb, cfg := setupTestServer(t)

	email := fmt.Sprintf("security-%s@example.test", uuid.NewString())
	password := "super-secret-pass-99"

	// 1. Register user + workspace + wallet
	regRec := doJSON(t, handler, http.MethodPost, "/api/v1/auth/register", map[string]any{
		"email":    email,
		"password": password,
	}, nil, nil)
	if regRec.Code != http.StatusCreated {
		t.Fatalf("register failed: %d %s", regRec.Code, regRec.Body.String())
	}
	var regResp struct {
		Workspace struct {
			ID string `json:"id"`
		} `json:"workspace"`
	}
	mustDecode(t, regRec.Body.Bytes(), &regResp)

	// 2. Admin topup 100 credits
	topupRec := doJSON(t, handler, http.MethodPost, "/api/v1/admin/topup", map[string]any{
		"workspace_id":    regResp.Workspace.ID,
		"credits":         100,
		"idempotency_key": "admin-topup-" + uuid.NewString(),
		"note":            "test funding",
	}, map[string]string{"X-Admin-Token": cfg.AdminToken}, nil)
	if topupRec.Code != http.StatusOK {
		t.Fatalf("admin topup failed: %d %s", topupRec.Code, topupRec.Body.String())
	}

	// 3. Login via web -> obtains HttpOnly studio_session cookie + CSRF token
	loginRec := doJSON(t, handler, http.MethodPost, "/api/v1/auth/login", map[string]any{
		"email":    email,
		"password": password,
	}, nil, nil)
	if loginRec.Code != http.StatusOK {
		t.Fatalf("login failed: %d %s", loginRec.Code, loginRec.Body.String())
	}
	var sessionCookie *http.Cookie
	for _, ck := range loginRec.Result().Cookies() {
		if ck.Name == auth.SessionCookieName {
			sessionCookie = ck
			break
		}
	}
	if sessionCookie == nil || !sessionCookie.HttpOnly {
		t.Fatalf("expected HttpOnly %s cookie", auth.SessionCookieName)
	}
	var loginResp struct {
		CSRFToken string `json:"csrf_token"`
	}
	mustDecode(t, loginRec.Body.Bytes(), &loginResp)
	if loginResp.CSRFToken == "" {
		t.Fatalf("expected non-empty csrf_token")
	}

	// 4. Mint a bridge_mcp token via web_session + CSRF
	mintRec := doJSON(t, handler, http.MethodPost, "/api/v1/auth/bridge-tokens", map[string]any{
		"label": "codex-desktop",
	}, map[string]string{auth.CSRFHeaderName: loginResp.CSRFToken}, []*http.Cookie{sessionCookie})
	if mintRec.Code != http.StatusCreated {
		t.Fatalf("mint bridge token failed: %d %s", mintRec.Code, mintRec.Body.String())
	}
	var bridgeResp struct {
		TokenID      string `json:"token_id"`
		BearerToken  string `json:"bearer_token"`
		TokenKind    string `json:"token_kind"`
		SpendAllowed bool   `json:"spend_allowed"`
	}
	mustDecode(t, mintRec.Body.Bytes(), &bridgeResp)
	if bridgeResp.TokenKind != auth.TokenKindBridgeMCP || bridgeResp.SpendAllowed {
		t.Fatalf("unexpected bridge token metadata: %+v", bridgeResp)
	}

	// 5. bridge_mcp token CAN read /auth/me and /billing/wallet
	meRec := doJSON(t, handler, http.MethodGet, "/api/v1/auth/me", nil, map[string]string{
		"Authorization": "Bearer " + bridgeResp.BearerToken,
	}, nil)
	if meRec.Code != http.StatusOK {
		t.Fatalf("bridge_mcp /auth/me failed: %d %s", meRec.Code, meRec.Body.String())
	}

	// 6. CRITICAL SECURITY CHECK: bridge_mcp attempting to confirm spend MUST return 403 + workbench_url + audit row!
	reserveBody := map[string]any{
		"order_id":        uuid.NewString(),
		"revision_id":     uuid.NewString(),
		"credits":         40,
		"idempotency_key": "mcp-attempt-" + uuid.NewString(),
	}
	mcpSpendRec := doJSON(t, handler, http.MethodPost, "/api/v1/billing/reservations", reserveBody, map[string]string{
		"Authorization": "Bearer " + bridgeResp.BearerToken,
	}, nil)
	if mcpSpendRec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for bridge_mcp spend attempt, got %d: %s", mcpSpendRec.Code, mcpSpendRec.Body.String())
	}
	var denyResp map[string]any
	mustDecode(t, mcpSpendRec.Body.Bytes(), &denyResp)
	if denyResp["error"] != "spend_confirmation_web_only" || denyResp["workbench_url"] == "" {
		t.Fatalf("unexpected 403 spend-gate payload: %+v", denyResp)
	}

	// Verify DENIED_403 audit event recorded in PostgreSQL
	var auditCount int64
	if err := gdb.Model(&auth.AuditEvent{}).
		Where("workspace_id = ? AND action = ? AND outcome = ? AND token_kind = ?",
			regResp.Workspace.ID, "approve_spend", "DENIED_403", auth.TokenKindBridgeMCP).
		Count(&auditCount).Error; err != nil {
		t.Fatalf("query audit_events: %v", err)
	}
	if auditCount != 1 {
		t.Fatalf("expected 1 DENIED_403 audit event, got %d", auditCount)
	}

	// 7. Cross-channel token smuggling must fail (401):
	//    (a) bridge_mcp stuffed into studio_session cookie
	smuggleCookieRec := doJSON(t, handler, http.MethodGet, "/api/v1/auth/me", nil, nil, []*http.Cookie{
		{Name: auth.SessionCookieName, Value: bridgeResp.BearerToken},
	})
	if smuggleCookieRec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 when bridge_mcp token sent as cookie, got %d", smuggleCookieRec.Code)
	}
	//    (b) web_session sent as Authorization Bearer
	smuggleBearerRec := doJSON(t, handler, http.MethodGet, "/api/v1/auth/me", nil, map[string]string{
		"Authorization": "Bearer " + sessionCookie.Value,
	}, nil)
	if smuggleBearerRec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 when web_session token sent as Bearer, got %d", smuggleBearerRec.Code)
	}

	// 8. web_session WITHOUT CSRF header must be blocked (403 csrf_invalid)
	noCSRFRec := doJSON(t, handler, http.MethodPost, "/api/v1/billing/reservations", reserveBody, nil, []*http.Cookie{sessionCookie})
	if noCSRFRec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 when web_session lacks CSRF header, got %d: %s", noCSRFRec.Code, noCSRFRec.Body.String())
	}

	// 9. web_session WITH valid Cookie + CSRF header succeeds (201 Created) and freezes 40 credits
	orderID, revisionID := uuid.New(), uuid.New()
	line := "reserve-http-" + uuid.NewString()
	if err := gdb.Exec(`INSERT INTO studio_lines (slug,name,category,worker_type,supported_aspects,input_schema_json,pricing_rule_json,pricing_version,active)
		VALUES (?, 'reserve fixture', 'ecom', ?, '["9:16"]', '{}', '{}', 1, true)`, line, line).Error; err != nil {
		t.Fatal(err)
	}
	if err := gdb.Exec(`INSERT INTO orders (id,workspace_id,created_by_user_id,line_slug,aspect,status)
		SELECT ?, id, owner_user_id, ?, '9:16', 'PREVIEW_READY' FROM workspaces WHERE id = ?`, orderID, line, regResp.Workspace.ID).Error; err != nil {
		t.Fatal(err)
	}
	if err := gdb.Exec(`INSERT INTO order_revisions (id,order_id,workspace_id,rev_no,kind,quote_hash,quote_credits,quote_expires_at)
		VALUES (?,?,?,1,'INITIAL','fixture-quote-40',40,?)`, revisionID, orderID, regResp.Workspace.ID, time.Now().Add(time.Hour)).Error; err != nil {
		t.Fatal(err)
	}
	if err := gdb.Exec(`UPDATE orders SET current_revision_id = ? WHERE id = ?`, revisionID, orderID).Error; err != nil {
		t.Fatal(err)
	}
	reserveBody["order_id"], reserveBody["revision_id"] = orderID.String(), revisionID.String()
	for _, invalid := range []struct {
		orderID, revisionID string
		credits             int64
		status              int
	}{
		{uuid.NewString(), revisionID.String(), 40, http.StatusNotFound},
		{orderID.String(), uuid.NewString(), 40, http.StatusNotFound},
		{orderID.String(), revisionID.String(), 41, http.StatusConflict},
		{orderID.String(), revisionID.String(), 0, http.StatusBadRequest},
	} {
		bad := doJSON(t, handler, http.MethodPost, "/api/v1/billing/reservations", map[string]any{
			"order_id": invalid.orderID, "revision_id": invalid.revisionID, "credits": invalid.credits,
			"idempotency_key": "invalid-" + uuid.NewString(),
		}, map[string]string{auth.CSRFHeaderName: loginResp.CSRFToken}, []*http.Cookie{sessionCookie})
		if bad.Code != invalid.status {
			t.Fatalf("invalid reservation: expected %d, got %d %s", invalid.status, bad.Code, bad.Body.String())
		}
	}
	foreign := registerAndLogin(t, handler, uuid.NewString()+"@example.test", "Password123!")
	foreignRec := doJSON(t, handler, http.MethodPost, "/api/v1/billing/reservations", reserveBody,
		map[string]string{auth.CSRFHeaderName: foreign.csrf}, []*http.Cookie{foreign.cookie})
	if foreignRec.Code != http.StatusNotFound || !bytes.Contains(foreignRec.Body.Bytes(), []byte("order_or_revision_not_found")) {
		t.Fatalf("foreign reservation did not hide ownership: %d %s", foreignRec.Code, foreignRec.Body.String())
	}
	assertState := func(wantAvailable, wantFrozen, wantCount int64) {
		t.Helper()
		var wallet billing.Wallet
		if err := gdb.Where("workspace_id = ?", regResp.Workspace.ID).First(&wallet).Error; err != nil {
			t.Fatal(err)
		}
		if wallet.AvailableCredits != wantAvailable || wallet.FrozenCredits != wantFrozen {
			t.Fatalf("wallet changed unexpectedly: %+v", wallet)
		}
		for _, model := range []any{&billing.CreditReservation{}, &engine.JobStep{}} {
			var count int64
			if err := gdb.Model(model).Where("order_id = ?", orderID).Count(&count).Error; err != nil || count != wantCount {
				t.Fatalf("reservation/job not atomic: %T count=%d want=%d err=%v", model, count, wantCount, err)
			}
		}
	}
	assertState(100, 0, 0)
	webSpendRec := doJSON(t, handler, http.MethodPost, "/api/v1/billing/reservations", reserveBody, map[string]string{
		auth.CSRFHeaderName: loginResp.CSRFToken,
	}, []*http.Cookie{sessionCookie})
	if webSpendRec.Code != http.StatusCreated {
		t.Fatalf("expected 201 for valid web_session spend, got %d: %s", webSpendRec.Code, webSpendRec.Body.String())
	}
	assertState(60, 40, 1)
	var reserved billing.ReserveResult
	mustDecode(t, webSpendRec.Body.Bytes(), &reserved)
	var revision engine.OrderRevision
	if err := gdb.First(&revision, "id = ?", revisionID).Error; err != nil || revision.ReservationID == nil || *revision.ReservationID != reserved.Reservation.ID {
		t.Fatalf("reservation was not linked to revision: %+v %v", revision, err)
	}
	replay := doJSON(t, handler, http.MethodPost, "/api/v1/billing/reservations", reserveBody,
		map[string]string{auth.CSRFHeaderName: loginResp.CSRFToken}, []*http.Cookie{sessionCookie})
	if replay.Code != http.StatusOK {
		t.Fatalf("reservation replay: %d %s", replay.Code, replay.Body.String())
	}
	mustDecode(t, replay.Body.Bytes(), &reserved)
	if !reserved.Replayed {
		t.Fatal("duplicate reservation was not replayed")
	}
	assertState(60, 40, 1)

	// 10. DB-level defense-in-depth: PostgreSQL CHECK constraint rejects setting spend_allowed=TRUE on bridge_mcp!
	dbErr := gdb.Exec("UPDATE auth_tokens SET spend_allowed = TRUE WHERE id = ?", bridgeResp.TokenID).Error
	if dbErr == nil {
		t.Fatalf("expected PostgreSQL CHECK constraint chk_bridge_mcp_never_spends to reject spend_allowed=TRUE")
	}
}

func doJSON(t *testing.T, h http.Handler, method, path string, body any, headers map[string]string, cookies []*http.Cookie) *httptest.ResponseRecorder {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		if err := json.NewEncoder(&buf).Encode(body); err != nil {
			t.Fatalf("encode json: %v", err)
		}
	}
	req := httptest.NewRequest(method, path, &buf)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	for _, ck := range cookies {
		req.AddCookie(ck)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func mustDecode(t *testing.T, raw []byte, dst any) {
	t.Helper()
	if err := json.Unmarshal(raw, dst); err != nil {
		t.Fatalf("decode json (%s): %v", string(raw), err)
	}
}
