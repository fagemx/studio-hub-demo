package httpapi_test

import (
	"bytes"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/studio-hub/studio-hub/internal/asset"
	"github.com/studio-hub/studio-hub/internal/auth"
)

func TestHardening_RateLimitLua_429AndRetryAfter(t *testing.T) {
	t.Parallel()
	handler, _, _ := setupWave1Server(t)

	// auth_register route limit is 10 requests / 60s per IP.
	// Send 12 rapid calls from the same IP; requests 11 & 12 MUST receive 429 + Retry-After.
	var got429 int
	for i := 0; i < 12; i++ {
		rec := doJSON(t, handler, http.MethodPost, "/api/v1/auth/register", map[string]any{
			"email":    "bad-email",
			"password": "short",
		}, nil, nil)
		if rec.Code == http.StatusTooManyRequests {
			got429++
			if rec.Header().Get("Retry-After") == "" {
				t.Fatalf("expected Retry-After header on 429 response")
			}
			if rec.Header().Get("X-RateLimit-Remaining") != "0" {
				t.Fatalf("expected X-RateLimit-Remaining=0 on 429, got %q", rec.Header().Get("X-RateLimit-Remaining"))
			}
		}
	}
	if got429 != 2 {
		t.Fatalf("expected exactly 2 rate-limited 429 responses out of 12 calls, got %d", got429)
	}
}

func TestHardening_BodySizeLimit_413OnOversizedJSON(t *testing.T) {
	t.Parallel()
	handler, _, _ := setupWave1Server(t)

	// Build 1.2 MiB payload (> 1 MiB BodySizeLimit).
	big := strings.Repeat("a", 1200*1024)
	body := []byte(`{"email":"` + big + `"}`)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected 413 Request Entity Too Large for 1.2MiB JSON, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestHardening_StrictCORSAndSecurityHeaders(t *testing.T) {
	t.Parallel()
	handler, _, _ := setupWave1Server(t)

	// 1. Allowlisted origin receives CORS headers + security headers + X-Request-Id
	okReq := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	okReq.Header.Set("Origin", "http://127.0.0.1:15173")
	okRec := httptest.NewRecorder()
	handler.ServeHTTP(okRec, okReq)

	if okRec.Header().Get("Access-Control-Allow-Origin") != "http://127.0.0.1:15173" {
		t.Fatalf("expected allowlisted ACAO header, got %q", okRec.Header().Get("Access-Control-Allow-Origin"))
	}
	if okRec.Header().Get("Access-Control-Allow-Credentials") != "true" {
		t.Fatalf("expected ACAC=true for allowlisted origin")
	}
	if okRec.Header().Get("X-Content-Type-Options") != "nosniff" || okRec.Header().Get("X-Frame-Options") != "DENY" {
		t.Fatalf("missing baseline security headers")
	}
	if okRec.Header().Get("X-Request-Id") == "" {
		t.Fatalf("expected non-empty X-Request-Id header")
	}

	// 2. Untrusted origin MUST NOT receive ACAO and OPTIONS preflight must return 403
	evilReq := httptest.NewRequest(http.MethodOptions, "/api/v1/orders", nil)
	evilReq.Header.Set("Origin", "https://evil.attacker")
	evilRec := httptest.NewRecorder()
	handler.ServeHTTP(evilRec, evilReq)
	if evilRec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for untrusted CORS preflight, got %d", evilRec.Code)
	}
	if evilRec.Header().Get("Access-Control-Allow-Origin") != "" {
		t.Fatalf("SECURITY VIOLATION: untrusted origin reflected in ACAO header")
	}
}

func TestHardening_RedisTokenCacheAndInstantRevoke(t *testing.T) {
	t.Parallel()
	handler, _, _ := setupWave1Server(t)

	sess := registerAndLogin(t, handler, fmt.Sprintf("cache-%s@example.test", uuid.NewString()), "cache-pass-1234")
	mintRec := doJSON(t, handler, http.MethodPost, "/api/v1/auth/bridge-tokens", map[string]any{
		"label": "cache-test",
	}, map[string]string{auth.CSRFHeaderName: sess.csrf}, []*http.Cookie{sess.cookie})
	var minted struct {
		TokenID     string `json:"token_id"`
		BearerToken string `json:"bearer_token"`
	}
	mustDecode(t, mintRec.Body.Bytes(), &minted)

	// Call twice -> 1st populates Redis cache, 2nd serves from Redis cache.
	for i := 0; i < 2; i++ {
		rec := doJSON(t, handler, http.MethodGet, "/api/v1/auth/me", nil, map[string]string{
			"Authorization": "Bearer " + minted.BearerToken,
		}, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("call %d expected 200, got %d", i+1, rec.Code)
		}
	}

	// Revoke token -> MUST immediately evict Redis cache!
	revRec := doJSON(t, handler, http.MethodDelete, "/api/v1/auth/tokens/"+minted.TokenID, nil, map[string]string{
		auth.CSRFHeaderName: sess.csrf,
	}, []*http.Cookie{sess.cookie})
	if revRec.Code != http.StatusOK {
		t.Fatalf("revoke failed: %d %s", revRec.Code, revRec.Body.String())
	}

	// Immediate follow-up with revoked token MUST return 401 (no 60s stale cache window!).
	afterRec := doJSON(t, handler, http.MethodGet, "/api/v1/auth/me", nil, map[string]string{
		"Authorization": "Bearer " + minted.BearerToken,
	}, nil)
	if afterRec.Code != http.StatusUnauthorized {
		t.Fatalf("SECURITY VIOLATION: revoked token still accepted from cache (status=%d)", afterRec.Code)
	}
}

func TestHardening_S3PresignedPostSizeLockAndPendingUploadCap(t *testing.T) {
	t.Parallel()
	handler, _, _ := setupWave1Server(t)

	sess := registerAndLogin(t, handler, fmt.Sprintf("s3cap-%s@example.test", uuid.NewString()), "s3cap-pass-1234")

	// 1. Init upload declaring exact size = len(samplePNGBytes) (33 bytes)
	initRec := doJSON(t, handler, http.MethodPost, "/api/v1/assets/init", map[string]any{
		"kind":       "product",
		"name":       "exact.png",
		"sha256":     sha256Hex(samplePNGBytes),
		"size_bytes": len(samplePNGBytes),
	}, map[string]string{auth.CSRFHeaderName: sess.csrf}, []*http.Cookie{sess.cookie})
	if initRec.Code != http.StatusOK {
		t.Fatalf("init failed: %d %s", initRec.Code, initRec.Body.String())
	}
	var initRes asset.InitUploadResult
	mustDecode(t, initRec.Body.Bytes(), &initRes)
	if initRes.UploadPost == nil || initRes.UploadPost.MaxBytes != int64(len(samplePNGBytes)) {
		t.Fatalf("expected UploadPost with MaxBytes=%d, got %+v", len(samplePNGBytes), initRes.UploadPost)
	}

	// 2. Try posting an oversized 200-byte payload -> MinIO MUST reject at S3 policy signature layer (400)!
	oversized := bytes.Repeat([]byte("X"), 200)
	overStatus := postMultipartToPresignedPost(t, initRes.UploadPost.URL, initRes.UploadPost.FormFields, oversized)
	if overStatus < 400 || overStatus >= 500 {
		t.Fatalf("expected MinIO 4xx rejection on oversized Presigned POST (>%d bytes), got HTTP %d", len(samplePNGBytes), overStatus)
	}

	// 3. Posting the exact 33-byte PNG succeeds (204) and commits cleanly!
	okStatus := postMultipartToPresignedPost(t, initRes.UploadPost.URL, initRes.UploadPost.FormFields, samplePNGBytes)
	if okStatus < 200 || okStatus >= 300 {
		t.Fatalf("expected 2xx for valid Presigned POST, got HTTP %d", okStatus)
	}
	commitRec := doJSON(t, handler, http.MethodPost, "/api/v1/assets/"+initRes.Asset.ID.String()+"/commit", nil, map[string]string{
		auth.CSRFHeaderName: sess.csrf,
	}, []*http.Cookie{sess.cookie})
	if commitRec.Code != http.StatusOK {
		t.Fatalf("commit after presigned POST failed: %d %s", commitRec.Code, commitRec.Body.String())
	}

	// 4. Open 5 uncommitted PENDING uploads -> 6th MUST be rejected with 429 too_many_pending_uploads!
	for i := 0; i < 6; i++ {
		dummy := []byte(fmt.Sprintf("pending-blob-%d-%s", i, uuid.NewString()))
		rec := doJSON(t, handler, http.MethodPost, "/api/v1/assets/init", map[string]any{
			"kind":       "product",
			"name":       fmt.Sprintf("p%d.png", i),
			"sha256":     sha256Hex(dummy),
			"size_bytes": len(dummy),
		}, map[string]string{auth.CSRFHeaderName: sess.csrf}, []*http.Cookie{sess.cookie})
		if i < 5 && rec.Code != http.StatusOK {
			t.Fatalf("pending upload %d expected 200, got %d: %s", i+1, rec.Code, rec.Body.String())
		}
		if i == 5 && rec.Code != http.StatusTooManyRequests {
			t.Fatalf("6th uncommitted pending upload expected 429, got %d: %s", rec.Code, rec.Body.String())
		}
	}
}

func TestHardening_PrometheusMetricsAdminProtected(t *testing.T) {
	t.Parallel()
	handler, _, cfg := setupWave1Server(t)

	// Unauthenticated scrape rejected (401)
	unauthRec := doJSON(t, handler, http.MethodGet, "/metrics", nil, nil, nil)
	if unauthRec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 on unauthenticated /metrics, got %d", unauthRec.Code)
	}

	// Admin scrape returns Prometheus metrics text
	adminRec := doJSON(t, handler, http.MethodGet, "/metrics", nil, map[string]string{
		"X-Admin-Token": cfg.AdminToken,
	}, nil)
	if adminRec.Code != http.StatusOK {
		t.Fatalf("expected 200 on admin /metrics, got %d", adminRec.Code)
	}
	body := adminRec.Body.String()
	for _, metricName := range []string{"studio_hub_goroutines", "studio_hub_db_open_connections", "studio_hub_http_requests_total"} {
		if !strings.Contains(body, metricName) {
			t.Fatalf("expected metric %q in /metrics output", metricName)
		}
	}
}

func postMultipartToPresignedPost(t *testing.T, postURL string, fields map[string]string, fileBytes []byte) int {
	t.Helper()
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	for k, v := range fields {
		if err := mw.WriteField(k, v); err != nil {
			t.Fatalf("write field %s: %v", k, err)
		}
	}
	part, err := mw.CreateFormFile("file", "upload.bin")
	if err != nil {
		t.Fatalf("create form file: %v", err)
	}
	if _, err := part.Write(fileBytes); err != nil {
		t.Fatalf("write file bytes: %v", err)
	}
	if err := mw.Close(); err != nil {
		t.Fatalf("close multipart: %v", err)
	}

	req, err := http.NewRequest(http.MethodPost, postURL, &body)
	if err != nil {
		t.Fatalf("new multipart post: %v", err)
	}
	req.Header.Set("Content-Type", mw.FormDataContentType())
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("presigned POST failed: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	return resp.StatusCode
}
