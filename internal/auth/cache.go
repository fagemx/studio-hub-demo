package auth

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/redis/go-redis/v9"
)

// A tombstone survives until the original token expires. A fixed cache-TTL-sized
// tombstone is insufficient: a DB reader can be delayed arbitrarily before filling.
const revocationGrace = 15 * time.Second

var readTokenCacheScript = redis.NewScript(`
if redis.call('EXISTS', KEYS[2]) == 1 then
  return {0, ''}
end
return {1, redis.call('GET', KEYS[1]) or ''}
`)

var fillTokenCacheScript = redis.NewScript(`
if redis.call('EXISTS', KEYS[2]) == 1 then
  return 0
end
redis.call('SET', KEYS[1], ARGV[1], 'PX', ARGV[2])
return 1
`)

var revokeTokenCacheScript = redis.NewScript(`
redis.call('SET', KEYS[2], '1', 'PX', ARGV[1])
redis.call('DEL', KEYS[1])
return 1
`)

func revokedTokenCacheKey(tokenHash string) string {
	return "studio:auth:revoked:" + tokenHash
}

func (s *Service) readTokenCache(ctx context.Context, tokenHash string) ([]byte, error) {
	cacheCtx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
	defer cancel()
	result, err := readTokenCacheScript.Run(cacheCtx, s.redis,
		[]string{tokenCacheKey(tokenHash), revokedTokenCacheKey(tokenHash)}).Slice()
	if err != nil {
		return nil, fmt.Errorf("%w: read token fence: %v", ErrAuthUnavailable, err)
	}
	if len(result) != 2 {
		return nil, ErrAuthUnavailable
	}
	allowed, ok := result[0].(int64)
	if !ok {
		return nil, ErrAuthUnavailable
	}
	if allowed != 1 {
		return nil, ErrUnauthorized
	}
	payload, ok := result[1].(string)
	if !ok {
		return nil, ErrAuthUnavailable
	}
	return []byte(payload), nil
}

func (s *Service) fillTokenCache(ctx context.Context, rec AuthToken) error {
	if !time.Now().Before(rec.ExpiresAt) {
		return ErrUnauthorized
	}
	if s.redis == nil {
		return nil
	}
	payload, err := json.Marshal(cachedAuthToken{
		UserID: rec.UserID, WorkspaceID: rec.WorkspaceID, TokenID: rec.ID,
		TokenKind: rec.TokenKind, CSRFToken: rec.CSRFToken,
		SpendAllowed:  rec.SpendAllowed && rec.TokenKind != TokenKindBridgeMCP,
		DailySpendCap: rec.DailySpendCap, ExpiresAt: rec.ExpiresAt,
	})
	if err != nil {
		return err
	}
	ttl := min(tokenCacheTTL, time.Until(rec.ExpiresAt))
	if ttl < time.Millisecond {
		return ErrUnauthorized
	}
	cacheCtx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
	defer cancel()
	allowed, err := fillTokenCacheScript.Run(cacheCtx, s.redis,
		[]string{tokenCacheKey(rec.TokenHash), revokedTokenCacheKey(rec.TokenHash)},
		payload, ttl.Milliseconds()).Int64()
	if err != nil {
		return fmt.Errorf("%w: fill token fence: %v", ErrAuthUnavailable, err)
	}
	if allowed != 1 || !time.Now().Before(rec.ExpiresAt) {
		return ErrUnauthorized
	}
	return nil
}

func (s *Service) fenceRevokedToken(ctx context.Context, rec AuthToken) error {
	if s.redis == nil {
		return nil
	}
	// Once DB revocation commits, client disconnect must not cancel its Redis fence.
	cacheCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
	defer cancel()
	ttl := max(time.Until(rec.ExpiresAt)+revocationGrace, tokenCacheTTL+revocationGrace)
	if _, err := revokeTokenCacheScript.Run(cacheCtx, s.redis,
		[]string{tokenCacheKey(rec.TokenHash), revokedTokenCacheKey(rec.TokenHash)},
		ttl.Milliseconds()).Int64(); err != nil {
		return fmt.Errorf("%w: revoke token fence: %v", ErrAuthUnavailable, err)
	}
	return nil
}
