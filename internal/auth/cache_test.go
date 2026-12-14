package auth

import (
	"context"
	"errors"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
	"golang.org/x/crypto/bcrypt"
	"gorm.io/gorm"

	"github.com/studio-hub/studio-hub/internal/db"
)

type revocationFixture struct {
	svc    *Service
	db     *gorm.DB
	redis  *redis.Client
	caller Principal
	token  IssuedBridgeToken
	rec    AuthToken
}

func newRevocationFixture(t *testing.T) revocationFixture {
	t.Helper()
	ctx := context.Background()
	dsn := os.Getenv("STUDIO_DATABASE_URL")
	if dsn == "" {
		dsn = "postgres://studio:studio_dev_password@127.0.0.1:15432/studio_hub_test?sslmode=disable"
	}
	gdb, err := db.Open(ctx, dsn)
	if err != nil {
		t.Fatalf("open auth test database: %v", err)
	}
	t.Cleanup(func() { _ = db.Close(gdb) })
	if _, err := db.Migrate(ctx, gdb); err != nil {
		t.Fatalf("migrate auth test database: %v", err)
	}
	addr := os.Getenv("STUDIO_REDIS_ADDR")
	if addr == "" {
		addr = "127.0.0.1:16379"
	}
	rdb := redis.NewClient(&redis.Options{Addr: addr, Password: os.Getenv("STUDIO_REDIS_PASSWORD")})
	t.Cleanup(func() { _ = rdb.Close() })
	if err := rdb.Ping(ctx).Err(); err != nil {
		t.Fatalf("connect auth test Redis: %v", err)
	}
	svc := NewService(gdb).WithRedis(rdb).WithBcryptCost(bcrypt.MinCost)
	reg, err := svc.Register(ctx, RegisterInput{
		Email: "auth-fence-" + uuid.NewString() + "@example.test", Password: "auth-fence-test-password",
	})
	if err != nil {
		t.Fatalf("register isolated auth workspace: %v", err)
	}
	caller := Principal{WorkspaceID: reg.Workspace.ID, UserID: reg.User.ID, TokenKind: TokenKindWebSession}
	token, err := svc.IssueBridgeMCPToken(ctx, caller, "revocation-test")
	if err != nil {
		t.Fatalf("mint isolated auth token: %v", err)
	}
	var rec AuthToken
	if err := gdb.Where("id = ?", token.TokenID).First(&rec).Error; err != nil {
		t.Fatalf("read token fixture: %v", err)
	}
	t.Cleanup(func() {
		_ = rdb.Del(context.Background(), tokenCacheKey(rec.TokenHash), revokedTokenCacheKey(rec.TokenHash)).Err()
	})
	return revocationFixture{svc: svc, db: gdb, redis: rdb, caller: caller, token: token, rec: rec}
}

type pauseAuthReadKey struct{}

func TestRevocationFencesConcurrentDBReadAndCacheFill(t *testing.T) {
	t.Parallel()
	f := newRevocationFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	read := make(chan struct{})
	release := make(chan struct{})
	releaseRead := sync.OnceFunc(func() { close(release) })
	defer releaseRead()
	var pause sync.Once
	if err := f.db.Callback().Query().After("gorm:query").Register("test:pause-auth-read", func(tx *gorm.DB) {
		if tx.Statement.Context.Value(pauseAuthReadKey{}) != true {
			return
		}
		rec, ok := tx.Statement.Dest.(*AuthToken)
		if !ok || rec.ID != f.rec.ID {
			return
		}
		pause.Do(func() {
			close(read)
			select {
			case <-release:
			case <-ctx.Done():
			}
		})
	}); err != nil {
		t.Fatalf("install authentication read barrier: %v", err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := f.svc.AuthenticateBearer(context.WithValue(ctx, pauseAuthReadKey{}, true), f.token.BearerToken)
		done <- err
	}()
	select {
	case <-read:
	case <-ctx.Done():
		t.Fatal("authentication did not reach DB-read barrier")
	}
	if err := f.svc.RevokeToken(ctx, f.caller, f.token.TokenID); err != nil {
		t.Fatalf("revoke while old DB result is held: %v", err)
	}
	releaseRead()
	select {
	case err := <-done:
		if !errors.Is(err, ErrUnauthorized) {
			t.Fatalf("stale DB reader must be denied, got %v", err)
		}
	case <-ctx.Done():
		t.Fatal("authentication did not finish after barrier release")
	}
	if got := f.redis.Exists(ctx, tokenCacheKey(f.rec.TokenHash)).Val(); got != 0 {
		t.Fatal("revoked DB reader resurrected the token cache")
	}
	if ttl := f.redis.PTTL(ctx, revokedTokenCacheKey(f.rec.TokenHash)).Val(); ttl < 29*24*time.Hour {
		t.Fatalf("tombstone must cover token lifetime rather than only cache TTL; got %v", ttl)
	}
}

func TestRevocationAtomicallyInvalidatesCacheAndRepeatedRevocation(t *testing.T) {
	t.Parallel()
	f := newRevocationFixture(t)
	ctx := context.Background()
	if _, err := f.svc.AuthenticateBearer(ctx, f.token.BearerToken); err != nil {
		t.Fatalf("populate cache: %v", err)
	}
	if got := f.redis.Exists(ctx, tokenCacheKey(f.rec.TokenHash)).Val(); got != 1 {
		t.Fatal("expected populated token cache")
	}
	for range 2 {
		if err := f.svc.RevokeToken(ctx, f.caller, f.token.TokenID); err != nil {
			t.Fatalf("owned revocation must be retryable: %v", err)
		}
	}
	if _, err := f.svc.AuthenticateBearer(ctx, f.token.BearerToken); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("revoked token accepted: %v", err)
	}
	if err := f.svc.fillTokenCache(ctx, f.rec); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("direct delayed stale fill accepted: %v", err)
	}
	foreign := f.caller
	foreign.WorkspaceID = uuid.New()
	if err := f.svc.RevokeToken(ctx, foreign, f.token.TokenID); !errors.Is(err, ErrTokenNotFound) {
		t.Fatalf("foreign workspace revocation must not disclose token: %v", err)
	}
}

func TestRevocationRedisFailureCanBeRetriedWithoutRestoringDBToken(t *testing.T) {
	t.Parallel()
	f := newRevocationFixture(t)
	ctx := context.Background()
	if _, err := f.svc.AuthenticateBearer(ctx, f.token.BearerToken); err != nil {
		t.Fatalf("populate cache: %v", err)
	}
	closed := redis.NewClient(&redis.Options{Addr: "127.0.0.1:16379"})
	_ = closed.Close()
	unavailable := NewService(f.db).WithRedis(closed)
	if err := unavailable.RevokeToken(ctx, f.caller, f.token.TokenID); !errors.Is(err, ErrAuthUnavailable) {
		t.Fatalf("Redis fence failure must not report success: %v", err)
	}
	var revoked AuthToken
	if err := f.db.Where("id = ?", f.token.TokenID).First(&revoked).Error; err != nil || revoked.RevokedAt == nil {
		t.Fatalf("DB revocation must remain durable after cache failure: %v", err)
	}
	if err := f.svc.RevokeToken(ctx, f.caller, f.token.TokenID); err != nil {
		t.Fatalf("retry must install missing fence on already-revoked token: %v", err)
	}
	if _, err := f.svc.AuthenticateBearer(ctx, f.token.BearerToken); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("retry left stale cached token usable: %v", err)
	}
}

func TestAuthenticationCacheFailureFailsClosed(t *testing.T) {
	t.Parallel()
	closed := redis.NewClient(&redis.Options{Addr: "127.0.0.1:16379"})
	_ = closed.Close()
	svc := NewService(nil).WithRedis(closed)
	if _, err := svc.AuthenticateBearer(context.Background(), "opaque-test-token"); !errors.Is(err, ErrAuthUnavailable) {
		t.Fatalf("cache failure must deny authentication before DB fallback: %v", err)
	}
}

func TestExpiredStaleCacheFillIsRejected(t *testing.T) {
	t.Parallel()
	svc := NewService(nil)
	if err := svc.fillTokenCache(context.Background(), AuthToken{ExpiresAt: time.Now().Add(-time.Second)}); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("expired DB result must not authenticate or fill cache: %v", err)
	}
}
