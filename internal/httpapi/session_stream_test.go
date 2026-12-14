package httpapi

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
	"golang.org/x/crypto/bcrypt"
	"gorm.io/gorm"

	"github.com/studio-hub/studio-hub/internal/auth"
	"github.com/studio-hub/studio-hub/internal/billing"
	"github.com/studio-hub/studio-hub/internal/config"
	"github.com/studio-hub/studio-hub/internal/db"
	"github.com/studio-hub/studio-hub/internal/metrics"
	"github.com/studio-hub/studio-hub/internal/realtime"
	"github.com/studio-hub/studio-hub/internal/security"
)

type streamTestFixture struct {
	db        *gorm.DB
	auth      *auth.Service
	broker    *realtime.Broker
	redis     *redis.Client
	metrics   *metrics.Registry
	handler   http.Handler
	login     auth.WebLoginResult
	token     auth.AuthToken
	principal auth.Principal
}

func newStreamTestFixture(t *testing.T, withRedis bool) streamTestFixture {
	t.Helper()
	ctx := context.Background()
	dsn := os.Getenv("STUDIO_DATABASE_URL")
	if dsn == "" {
		dsn = "postgres://studio:studio_dev_password@127.0.0.1:15432/studio_hub_test?sslmode=disable"
	}
	gdb, err := db.Open(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close(gdb) })
	if _, err := db.Migrate(ctx, gdb); err != nil {
		t.Fatal(err)
	}
	var rdb *redis.Client
	if withRedis {
		addr := os.Getenv("STUDIO_REDIS_ADDR")
		if addr == "" {
			addr = "127.0.0.1:16379"
		}
		rdb = redis.NewClient(&redis.Options{Addr: addr, Password: os.Getenv("STUDIO_REDIS_PASSWORD"), ClientName: "session-stream-" + uuid.NewString()})
		t.Cleanup(func() { _ = rdb.Close() })
	}
	svc := auth.NewService(gdb).WithBcryptCost(bcrypt.MinCost).WithRedis(rdb)
	reg, err := svc.Register(ctx, auth.RegisterInput{Email: "session-stream-" + uuid.NewString() + "@example.test", Password: "stream-password-123"})
	if err != nil {
		t.Fatal(err)
	}
	login, err := svc.LoginWeb(ctx, reg.User.Email, "stream-password-123")
	if err != nil {
		t.Fatal(err)
	}
	var token auth.AuthToken
	if err := gdb.Where("user_id = ? AND token_kind = ?", reg.User.ID, auth.TokenKindWebSession).First(&token).Error; err != nil {
		t.Fatal(err)
	}
	broker := realtime.NewBroker(rdb)
	metric := metrics.NewRegistry(gdb)
	handler := NewRouter(Dependencies{DB: gdb, Auth: svc, Broker: broker, Metrics: metric,
		Billing: billing.NewService(gdb), Redis: rdb,
		Config:      config.Config{Env: config.EnvTest, NoSpend: true, AdminToken: "stream-test-admin"},
		RateLimiter: security.NewRateLimiter(nil, "stream-test:"+uuid.NewString()),
	})
	return streamTestFixture{db: gdb, auth: svc, broker: broker, redis: rdb, metrics: metric, handler: handler,
		login: login, token: token, principal: auth.Principal{TokenID: token.ID, WorkspaceID: token.WorkspaceID,
			UserID: token.UserID, TokenKind: token.TokenKind, ExpiresAt: token.ExpiresAt}}
}

func streamTestServer(t *testing.T, handler http.Handler) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(func() { server.CloseClientConnections(); server.Close() })
	return server
}

func streamRequest(t *testing.T, ctx context.Context, method, target, session, csrf string) *http.Request {
	t.Helper()
	req, err := http.NewRequestWithContext(ctx, method, target, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: session})
	if csrf != "" {
		req.Header.Set(auth.CSRFHeaderName, csrf)
	}
	return req
}

func readStreamEvent(t *testing.T, scanner *bufio.Scanner) (string, string) {
	t.Helper()
	var name, data string
	for scanner.Scan() {
		line := scanner.Text()
		if line == "" && name != "" {
			return name, data
		}
		if strings.HasPrefix(line, "event: ") {
			name = strings.TrimPrefix(line, "event: ")
		}
		if strings.HasPrefix(line, "data: ") {
			data = strings.TrimPrefix(line, "data: ")
		}
	}
	t.Fatalf("event stream ended before an event: %v", scanner.Err())
	return "", ""
}

func openTestStream(t *testing.T, ctx context.Context, server *httptest.Server, session string) (*http.Response, *bufio.Scanner) {
	t.Helper()
	response, err := server.Client().Do(streamRequest(t, ctx, http.MethodGet, server.URL+"/api/v1/events/stream", session, ""))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = response.Body.Close() })
	if response.StatusCode != http.StatusOK || !strings.HasPrefix(response.Header.Get("Content-Type"), "text/event-stream") {
		raw, _ := io.ReadAll(response.Body)
		t.Fatalf("open event stream: %d %s", response.StatusCode, raw)
	}
	if response.Header.Get("Cache-Control") != "no-store" || response.Header.Get("X-Accel-Buffering") != "no" {
		t.Fatal("stream cache/buffering protections missing")
	}
	return response, bufio.NewScanner(response.Body)
}

func assertStreamEnd(t *testing.T, scanner *bufio.Scanner) {
	t.Helper()
	if scanner.Scan() {
		t.Fatalf("unexpected data after terminal event: %q", scanner.Text())
	}
	if scanner.Err() != nil {
		t.Fatalf("stream did not close cleanly: %v", scanner.Err())
	}
}

func TestSessionStream_LogoutCancelsLocalInstancesAndReleasesLimit(t *testing.T) {
	t.Parallel()
	f := newStreamTestFixture(t, false)
	server := streamTestServer(t, f.handler)
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	scanners := make([]*bufio.Scanner, 10)
	for i := range scanners {
		_, scanners[i] = openTestStream(t, ctx, server, f.login.SessionToken)
		if name, _ := readStreamEvent(t, scanners[i]); name != "connected" {
			t.Fatalf("first event %q", name)
		}
	}
	limited, err := server.Client().Do(streamRequest(t, ctx, http.MethodGet, server.URL+"/api/v1/events/stream", f.login.SessionToken, ""))
	if err != nil {
		t.Fatal(err)
	}
	_ = limited.Body.Close()
	if limited.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("eleventh stream accepted: %d", limited.StatusCode)
	}
	logout, err := server.Client().Do(streamRequest(t, ctx, http.MethodPost, server.URL+"/api/v1/auth/logout", f.login.SessionToken, f.login.CSRFToken))
	if err != nil {
		t.Fatal(err)
	}
	_ = logout.Body.Close()
	if logout.StatusCode != http.StatusNoContent {
		t.Fatalf("logout status %d", logout.StatusCode)
	}
	for _, scanner := range scanners {
		if name, _ := readStreamEvent(t, scanner); name != "session_revoked" {
			t.Fatalf("logout did not signal revocation: %q", name)
		}
		assertStreamEnd(t, scanner)
	}
	metricReq := streamRequest(t, ctx, http.MethodGet, server.URL+"/metrics", f.login.SessionToken, "")
	metricReq.Header.Set("X-Admin-Token", "stream-test-admin")
	metricResp, err := server.Client().Do(metricReq)
	if err != nil {
		t.Fatal(err)
	}
	metricBody, err := io.ReadAll(metricResp.Body)
	_ = metricResp.Body.Close()
	if err != nil || !strings.Contains(string(metricBody), "studio_hub_sse_connections_active 0\n") {
		t.Fatalf("SSE metric did not release: %s %v", metricBody, err)
	}
	newLogin, err := f.auth.LoginWeb(ctx, f.login.User.Email, "stream-password-123")
	if err != nil {
		t.Fatal(err)
	}
	response, scanner := openTestStream(t, ctx, server, newLogin.SessionToken)
	if name, _ := readStreamEvent(t, scanner); name != "connected" {
		t.Fatalf("released workspace slots not reusable: %q", name)
	}
	_ = response.Body.Close()
}

func TestSessionStream_RemoteRedisRevocationCancelsStream(t *testing.T) {
	t.Parallel()
	f := newStreamTestFixture(t, true)
	server := streamTestServer(t, f.handler)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, scanner := openTestStream(t, ctx, server, f.login.SessionToken)
	if name, _ := readStreamEvent(t, scanner); name != "connected" {
		t.Fatalf("first event %q", name)
	}
	if err := f.db.Model(&auth.AuthToken{}).Where("id = ?", f.token.ID).Update("revoked_at", time.Now()).Error; err != nil {
		t.Fatal(err)
	}
	// Bypass auth/local notification to exercise the Redis path from another instance.
	if err := f.redis.Publish(ctx, "studio:auth:revoked", f.token.ID.String()).Err(); err != nil {
		t.Fatal(err)
	}
	if name, _ := readStreamEvent(t, scanner); name != "session_revoked" {
		t.Fatalf("remote revoke event %q", name)
	}
	assertStreamEnd(t, scanner)
}

func TestSessionStream_RevalidationCatchesRevokeBeforeRegistration(t *testing.T) {
	t.Parallel()
	f := newStreamTestFixture(t, false)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	passed, release := make(chan struct{}), make(chan struct{})
	releaseAuth := sync.OnceFunc(func() { close(release) })
	defer releaseAuth()
	router := gin.New()
	authed := router.Group("/api/v1")
	authed.Use(auth.RequireAuth(f.auth), func(c *gin.Context) {
		close(passed)
		select {
		case <-release:
		case <-ctx.Done():
		}
		c.Next()
	})
	registerEventStream(authed, Dependencies{Auth: f.auth, Broker: f.broker, Metrics: f.metrics})
	server := streamTestServer(t, router)
	type result struct {
		response *http.Response
		err      error
	}
	done := make(chan result, 1)
	req := streamRequest(t, ctx, http.MethodGet, server.URL+"/api/v1/events/stream", f.login.SessionToken, "")
	go func() { response, err := server.Client().Do(req); done <- result{response, err} }()
	select {
	case <-passed:
	case <-ctx.Done():
		t.Fatal("request did not reach post-auth barrier")
	}
	// No watcher exists yet, so the broadcast is intentionally missed.
	if err := auth.NewService(f.db).RevokeToken(ctx, f.principal, f.token.ID); err != nil {
		t.Fatal(err)
	}
	releaseAuth()
	var response *http.Response
	select {
	case got := <-done:
		if got.err != nil {
			t.Fatal(got.err)
		}
		response = got.response
	case <-ctx.Done():
		t.Fatal("stream revalidation did not finish")
	}
	defer response.Body.Close()
	scanner := bufio.NewScanner(response.Body)
	if name, _ := readStreamEvent(t, scanner); name != "session_revoked" {
		t.Fatalf("missed broadcast let stale principal open stream: %q", name)
	}
	assertStreamEnd(t, scanner)
}

func TestSessionStream_TokenExpiryTerminatesBeforeNormalLifetime(t *testing.T) {
	t.Parallel()
	f := newStreamTestFixture(t, false)
	server := streamTestServer(t, f.handler)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := f.db.Model(&auth.AuthToken{}).Where("id = ?", f.token.ID).Update("expires_at", time.Now().Add(500*time.Millisecond)).Error; err != nil {
		t.Fatal(err)
	}
	_, scanner := openTestStream(t, ctx, server, f.login.SessionToken)
	if name, _ := readStreamEvent(t, scanner); name != "connected" {
		t.Fatalf("first event %q", name)
	}
	if name, _ := readStreamEvent(t, scanner); name != "session_expired" {
		t.Fatalf("expiry event %q", name)
	}
	assertStreamEnd(t, scanner)
	expired, err := server.Client().Do(streamRequest(t, ctx, http.MethodGet, server.URL+"/api/v1/events/stream", f.login.SessionToken, ""))
	if err != nil {
		t.Fatal(err)
	}
	_ = expired.Body.Close()
	if expired.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expired token reopened stream: %d", expired.StatusCode)
	}
}

func TestSessionStream_RedisDisconnectRequestsReconnectWithoutRevokingSession(t *testing.T) {
	t.Parallel()
	f := newStreamTestFixture(t, true)
	server := streamTestServer(t, f.handler)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, scanner := openTestStream(t, ctx, server, f.login.SessionToken)
	if name, _ := readStreamEvent(t, scanner); name != "connected" {
		t.Fatalf("first event %q", name)
	}
	list, err := f.redis.ClientList(ctx).Result()
	if err != nil {
		t.Fatal(err)
	}
	killed := 0
	for _, line := range strings.Split(list, "\n") {
		fields := map[string]string{}
		for _, field := range strings.Fields(line) {
			key, value, _ := strings.Cut(field, "=")
			fields[key] = value
		}
		if fields["name"] == f.redis.Options().ClientName && strings.Contains(fields["flags"], "P") {
			if err := f.redis.ClientKillByFilter(ctx, "ID", fields["id"]).Err(); err != nil {
				t.Fatal(err)
			}
			killed++
		}
	}
	if killed == 0 {
		t.Fatal("did not find this test's subscriptions")
	}
	name, raw := readStreamEvent(t, scanner)
	var event struct {
		Reason string `json:"reason"`
	}
	if err := json.Unmarshal([]byte(raw), &event); err != nil || name != "reconnect" || event.Reason != "auth_unavailable" {
		t.Fatalf("watch failure falsely logged user out: %q %s %v", name, raw, err)
	}
	assertStreamEnd(t, scanner)
	if _, err := f.auth.AuthenticateWebCookie(ctx, f.login.SessionToken); err != nil {
		t.Fatalf("watch failure revoked a valid session: %v", err)
	}
}

func interceptStreamValidation(t *testing.T, f streamTestFixture, fn func(*gorm.DB)) {
	t.Helper()
	if err := f.db.Callback().Query().Before("gorm:query").Register("test:stream-validation", func(tx *gorm.DB) {
		if tx.Statement.Table == "auth_tokens" && len(tx.Statement.Selects) == 2 &&
			tx.Statement.Selects[0] == "id" && tx.Statement.Selects[1] == "expires_at" {
			fn(tx)
		}
	}); err != nil {
		t.Fatal(err)
	}
}

func TestSessionStream_LostPublicationIsDetectedByDatabaseMonitor(t *testing.T) {
	t.Parallel()
	f := newStreamTestFixture(t, true)
	server := streamTestServer(t, f.handler)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, scanner := openTestStream(t, ctx, server, f.login.SessionToken)
	if name, _ := readStreamEvent(t, scanner); name != "connected" {
		t.Fatalf("first event %q", name)
	}
	// Simulate another instance committing revocation but losing its PUBLISH.
	// Neither the process-local bus nor Redis receives a notification.
	if err := f.db.Model(&auth.AuthToken{}).Where("id = ?", f.token.ID).Update("revoked_at", time.Now()).Error; err != nil {
		t.Fatal(err)
	}
	started := time.Now()
	limit := time.AfterFunc(2*time.Second, cancel)
	defer limit.Stop()
	if name, _ := readStreamEvent(t, scanner); name != "session_revoked" {
		t.Fatalf("lost publication left a revoked stream open: %q", name)
	}
	if elapsed := time.Since(started); elapsed > 2*time.Second {
		t.Fatalf("database fallback took %s", elapsed)
	}
	f.broker.Publish(ctx, realtime.Event{Type: "project.job_progress", WorkspaceID: f.token.WorkspaceID, Status: "RUNNING"})
	assertStreamEnd(t, scanner)
}

func TestSessionStream_InitialDatabaseValidationFailureReturns503(t *testing.T) {
	t.Parallel()
	f := newStreamTestFixture(t, false)
	interceptStreamValidation(t, f, func(tx *gorm.DB) { tx.AddError(errors.New("private session database failure")) })
	server := streamTestServer(t, f.handler)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	response, err := server.Client().Do(streamRequest(t, ctx, http.MethodGet, server.URL+"/api/v1/events/stream", f.login.SessionToken, ""))
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	raw, err := io.ReadAll(response.Body)
	if err != nil || response.StatusCode != http.StatusServiceUnavailable ||
		!strings.Contains(string(raw), "auth_stream_unavailable") || strings.Contains(string(raw), "private session") {
		t.Fatalf("validation failure response: %d %s %v", response.StatusCode, raw, err)
	}
}

func TestSessionStream_DatabaseValidationTimeoutFailsClosed(t *testing.T) {
	t.Parallel()
	f := newStreamTestFixture(t, false)
	var unavailable atomic.Bool
	queried := make(chan context.Context, 1)
	interceptStreamValidation(t, f, func(tx *gorm.DB) {
		if unavailable.Load() {
			queried <- tx.Statement.Context
			<-tx.Statement.Context.Done()
			tx.AddError(tx.Statement.Context.Err())
		}
	})
	server := streamTestServer(t, f.handler)
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	_, scanner := openTestStream(t, ctx, server, f.login.SessionToken)
	if name, _ := readStreamEvent(t, scanner); name != "connected" {
		t.Fatalf("first event %q", name)
	}
	unavailable.Store(true)
	select {
	case queryCtx := <-queried:
		deadline, ok := queryCtx.Deadline()
		if !ok || time.Until(deadline) > time.Second {
			t.Fatalf("database validation is not bounded to one second: %v %t", deadline, ok)
		}
	case <-ctx.Done():
		t.Fatal("database validation monitor did not run")
	}
	name, raw := readStreamEvent(t, scanner)
	var event struct {
		Reason string `json:"reason"`
	}
	if err := json.Unmarshal([]byte(raw), &event); err != nil || name != "reconnect" || event.Reason != "auth_unavailable" {
		t.Fatalf("database timeout did not fail closed: %q %s %v", name, raw, err)
	}
	f.broker.Publish(ctx, realtime.Event{Type: "project.job_progress", WorkspaceID: f.token.WorkspaceID, Status: "RUNNING"})
	assertStreamEnd(t, scanner)
	unavailable.Store(false)
	if _, err := f.auth.AuthenticateWebCookie(ctx, f.login.SessionToken); err != nil {
		t.Fatalf("database timeout revoked a valid session: %v", err)
	}
}

func TestSessionStream_RevocationCancelsInFlightDatabaseValidation(t *testing.T) {
	t.Parallel()
	f := newStreamTestFixture(t, false)
	var block atomic.Bool
	entered, exited := make(chan struct{}), make(chan struct{})
	interceptStreamValidation(t, f, func(tx *gorm.DB) {
		if block.Load() {
			close(entered)
			<-tx.Statement.Context.Done()
			tx.AddError(tx.Statement.Context.Err())
			close(exited)
		}
	})
	server := streamTestServer(t, f.handler)
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	_, scanner := openTestStream(t, ctx, server, f.login.SessionToken)
	if name, _ := readStreamEvent(t, scanner); name != "connected" {
		t.Fatalf("first event %q", name)
	}
	block.Store(true)
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal("database validation did not reach barrier")
	}
	if err := f.auth.RevokeToken(ctx, f.principal, f.token.ID); err != nil {
		t.Fatal(err)
	}
	if name, _ := readStreamEvent(t, scanner); name != "session_revoked" {
		t.Fatalf("cancelled validation replaced revocation cause: %q", name)
	}
	f.broker.Publish(ctx, realtime.Event{Type: "project.job_progress", WorkspaceID: f.token.WorkspaceID, Status: "RUNNING"})
	assertStreamEnd(t, scanner)
	select {
	case <-exited:
	case <-ctx.Done():
		t.Fatal("revocation leaked an in-flight validation")
	}
}
