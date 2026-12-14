package realtime

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
)

func revocationTestRedis(t *testing.T) *redis.Client {
	t.Helper()
	addr := os.Getenv("STUDIO_REDIS_ADDR")
	if addr == "" {
		addr = "127.0.0.1:16379"
	}
	rdb := redis.NewClient(&redis.Options{Addr: addr, Password: os.Getenv("STUDIO_REDIS_PASSWORD"), ClientName: "revocation-test-" + uuid.NewString()})
	t.Cleanup(func() { _ = rdb.Close() })
	if err := rdb.Ping(context.Background()).Err(); err != nil {
		t.Fatal(err)
	}
	return rdb
}

func waitTokenCancellation(t *testing.T, ctx, watch context.Context, cause error) {
	t.Helper()
	select {
	case <-watch.Done():
		if !errors.Is(context.Cause(watch), cause) {
			t.Fatalf("wrong cancellation cause: %v", context.Cause(watch))
		}
	case <-ctx.Done():
		t.Fatalf("watch was not cancelled: %v", ctx.Err())
	}
}

func TestTokenRevocationLocalBusAcrossBrokersAndCleanup(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	token, otherToken := uuid.New(), uuid.New()
	a, closeA, err := NewBroker(nil).WatchToken(ctx, token)
	if err != nil {
		t.Fatal(err)
	}
	defer closeA()
	b, closeB, err := NewBroker(nil).WatchToken(ctx, token)
	if err != nil {
		t.Fatal(err)
	}
	defer closeB()
	other, closeOther, err := NewBroker(nil).WatchToken(ctx, otherToken)
	if err != nil {
		t.Fatal(err)
	}
	defer closeOther()
	if err := PublishTokenRevoked(ctx, nil, token); err != nil {
		t.Fatal(err)
	}
	waitTokenCancellation(t, ctx, a, ErrTokenRevoked)
	waitTokenCancellation(t, ctx, b, ErrTokenRevoked)
	select {
	case <-other.Done():
		t.Fatal("unrelated token cancelled")
	default:
	}
	closeA()
	closeB()
	localRevocations.Lock()
	remaining := len(localRevocations.watches[token])
	localRevocations.Unlock()
	if remaining != 0 {
		t.Fatalf("local token watchers leaked: %d", remaining)
	}
}

func TestTokenRevocationRedisReceivesRemotePublisher(t *testing.T) {
	t.Parallel()
	rdb := revocationTestRedis(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	token := uuid.New()
	watch, closeWatch, err := NewBroker(rdb).WatchToken(ctx, token)
	if err != nil {
		t.Fatal(err)
	}
	defer closeWatch()
	// Raw publish intentionally bypasses the process-local bus, simulating another API instance.
	publisher := revocationTestRedis(t)
	if err := publisher.Publish(ctx, tokenRevocationChannel, token.String()).Err(); err != nil {
		t.Fatal(err)
	}
	waitTokenCancellation(t, ctx, watch, ErrTokenRevoked)
}

func TestTokenRevocationRedisDisconnectFailsClosed(t *testing.T) {
	t.Parallel()
	rdb := revocationTestRedis(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	watch, closeWatch, err := NewBroker(rdb).WatchToken(ctx, uuid.New())
	if err != nil {
		t.Fatal(err)
	}
	defer closeWatch()
	list, err := rdb.ClientList(ctx).Result()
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
		if fields["name"] == rdb.Options().ClientName && strings.Contains(fields["flags"], "P") {
			if err := rdb.ClientKillByFilter(ctx, "ID", fields["id"]).Err(); err != nil {
				t.Fatal(err)
			}
			killed++
		}
	}
	if killed != 1 {
		t.Fatalf("expected exactly this test's subscription, got %d", killed)
	}
	waitTokenCancellation(t, ctx, watch, ErrRevocationUnavailable)
}

func TestTokenRevocationUnconfirmedSubscriptionDoesNotLeak(t *testing.T) {
	t.Parallel()
	rdb := redis.NewClient(&redis.Options{Addr: "127.0.0.1:16379"})
	_ = rdb.Close()
	token := uuid.New()
	if _, _, err := NewBroker(rdb).WatchToken(context.Background(), token); !errors.Is(err, ErrRevocationUnavailable) {
		t.Fatalf("unconfirmed watch accepted: %v", err)
	}
	localRevocations.Lock()
	remaining := len(localRevocations.watches[token])
	localRevocations.Unlock()
	if remaining != 0 {
		t.Fatal("failed setup leaked local watcher")
	}
}

func TestTokenRevocationPublishFailureStillCancelsLocalStreams(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	token := uuid.New()
	watch, closeWatch, err := NewBroker(nil).WatchToken(ctx, token)
	if err != nil {
		t.Fatal(err)
	}
	defer closeWatch()
	rdb := redis.NewClient(&redis.Options{Addr: "127.0.0.1:16379"})
	_ = rdb.Close()
	if err := PublishTokenRevoked(ctx, rdb, token); !errors.Is(err, ErrRevocationUnavailable) {
		t.Fatalf("failed publish reported success: %v", err)
	}
	waitTokenCancellation(t, ctx, watch, ErrTokenRevoked)
}
