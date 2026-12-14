package security

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
)

const statusClientClosedRequest = 499

// Atomic fixed-window Lua script modeled after QuantumNous/new-api:
// - Single round-trip INCR + EXPIRE
// - Self-heals missing TTL if Redis crashed between INCR and EXPIRE
// - Returns {allowed (1|0), count, ttlSeconds}
const redisFixedWindowLua = `
local count = redis.call('INCR', KEYS[1])
if count == 1 then
  redis.call('EXPIRE', KEYS[1], ARGV[2])
end
local ttl = redis.call('TTL', KEYS[1])
if ttl < 0 then
  redis.call('EXPIRE', KEYS[1], ARGV[2])
  ttl = redis.call('TTL', KEYS[1])
end
if count > tonumber(ARGV[1]) then
  return {0, count, ttl}
end
return {1, count, ttl}
`

type memBucket struct {
	count   int64
	resetAt time.Time
}

// RateLimiter enforces per-IP/per-route rate limits using Redis Lua when configured,
// with a thread-safe in-memory fallback when Redis is disabled.
type RateLimiter struct {
	redis     *redis.Client
	namespace string

	mu      sync.Mutex
	buckets map[string]*memBucket
}

func NewRateLimiter(rdb *redis.Client, namespace string) *RateLimiter {
	if namespace == "" {
		namespace = "studio:rl:v1"
	}
	return &RateLimiter{
		redis:     rdb,
		namespace: namespace,
		buckets:   make(map[string]*memBucket),
	}
}

type LimitDecision struct {
	Allowed    bool
	Count      int64
	Remaining  int64
	TTLSeconds int64
}

func (rl *RateLimiter) Take(ctx context.Context, key string, limit int, windowSec int64) (LimitDecision, error) {
	if limit <= 0 || windowSec <= 0 {
		return LimitDecision{Allowed: true}, nil
	}
	fullKey := fmt.Sprintf("%s:%s", rl.namespace, key)

	if rl.redis != nil {
		vals, err := rl.redis.Eval(ctx, redisFixedWindowLua, []string{fullKey}, limit, windowSec).Slice()
		if err != nil {
			return LimitDecision{}, err
		}
		if len(vals) != 3 {
			return LimitDecision{}, fmt.Errorf("unexpected redis rate-limit reply length %d", len(vals))
		}
		allowed, err := toInt64(vals[0])
		if err != nil {
			return LimitDecision{}, err
		}
		count, err := toInt64(vals[1])
		if err != nil {
			return LimitDecision{}, err
		}
		ttl, err := toInt64(vals[2])
		if err != nil {
			return LimitDecision{}, err
		}
		if ttl < 1 {
			ttl = windowSec
		}
		rem := int64(limit) - count
		if rem < 0 {
			rem = 0
		}
		return LimitDecision{
			Allowed:    allowed == 1,
			Count:      count,
			Remaining:  rem,
			TTLSeconds: ttl,
		}, nil
	}

	// Thread-safe in-memory fixed-window fallback
	now := time.Now().UTC()
	rl.mu.Lock()
	defer rl.mu.Unlock()

	if len(rl.buckets) > 10000 {
		for k, b := range rl.buckets {
			if now.After(b.resetAt) {
				delete(rl.buckets, k)
			}
		}
	}

	b, ok := rl.buckets[fullKey]
	if !ok || now.After(b.resetAt) {
		b = &memBucket{count: 0, resetAt: now.Add(time.Duration(windowSec) * time.Second)}
		rl.buckets[fullKey] = b
	}
	b.count++
	ttl := int64(time.Until(b.resetAt).Seconds())
	if ttl < 1 {
		ttl = 1
	}
	rem := int64(limit) - b.count
	if rem < 0 {
		rem = 0
	}
	return LimitDecision{
		Allowed:    b.count <= int64(limit),
		Count:      b.count,
		Remaining:  rem,
		TTLSeconds: ttl,
	}, nil
}

// Middleware returns a Gin rate-limiting middleware keyed by (bucketName, ClientIP).
// On Redis failure it fails closed (503) unless the client disconnected (499).
func (rl *RateLimiter) Middleware(bucketName string, limit int, windowSec int64) gin.HandlerFunc {
	return func(c *gin.Context) {
		key := fmt.Sprintf("%s:ip:%s", bucketName, c.ClientIP())
		dec, err := rl.Take(c.Request.Context(), key, limit, windowSec)
		if err != nil {
			if errors.Is(err, context.Canceled) && errors.Is(c.Request.Context().Err(), context.Canceled) {
				c.AbortWithStatus(statusClientClosedRequest)
				return
			}
			c.AbortWithStatusJSON(http.StatusServiceUnavailable, gin.H{
				"error":      "rate_limiter_unavailable",
				"request_id": GetRequestID(c),
			})
			return
		}

		c.Header("X-RateLimit-Limit", strconv.Itoa(limit))
		c.Header("X-RateLimit-Remaining", strconv.FormatInt(dec.Remaining, 10))
		if !dec.Allowed {
			c.Header("Retry-After", strconv.FormatInt(dec.TTLSeconds, 10))
			c.AbortWithStatusJSON(http.StatusTooManyRequests, gin.H{
				"error":               "rate_limit_exceeded",
				"message":             "too many requests; please retry shortly",
				"retry_after_seconds": dec.TTLSeconds,
				"request_id":          GetRequestID(c),
			})
			return
		}
		c.Next()
	}
}

func toInt64(v any) (int64, error) {
	switch t := v.(type) {
	case int64:
		return t, nil
	case string:
		return strconv.ParseInt(t, 10, 64)
	case []byte:
		return strconv.ParseInt(string(t), 10, 64)
	default:
		return 0, fmt.Errorf("unexpected integer reply type %T", v)
	}
}
