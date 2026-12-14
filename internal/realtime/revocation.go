package realtime

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
)

const tokenRevocationChannel = "studio:auth:revoked"

var (
	ErrTokenRevoked          = errors.New("session token revoked")
	ErrRevocationUnavailable = errors.New("session revocation subscription unavailable")
)

type localTokenWatch struct{ cancel context.CancelCauseFunc }

// The bus is process-wide so independent Auth services and Brokers can revoke
// each other's streams even when Redis is disabled.
var localRevocations = struct {
	sync.Mutex
	watches map[uuid.UUID]map[*localTokenWatch]struct{}
}{watches: make(map[uuid.UUID]map[*localTokenWatch]struct{})}

func registerLocalTokenWatch(tokenID uuid.UUID, watch *localTokenWatch) func() {
	localRevocations.Lock()
	if localRevocations.watches[tokenID] == nil {
		localRevocations.watches[tokenID] = make(map[*localTokenWatch]struct{})
	}
	localRevocations.watches[tokenID][watch] = struct{}{}
	localRevocations.Unlock()
	return func() {
		localRevocations.Lock()
		delete(localRevocations.watches[tokenID], watch)
		if len(localRevocations.watches[tokenID]) == 0 {
			delete(localRevocations.watches, tokenID)
		}
		localRevocations.Unlock()
	}
}

// PublishTokenRevoked notifies local streams first, then other API instances.
// Database revocation has already committed, so request cancellation must not
// suppress this notification. Retrying the operation is safe.
func PublishTokenRevoked(ctx context.Context, rdb *redis.Client, tokenID uuid.UUID) error {
	localRevocations.Lock()
	watches := make([]*localTokenWatch, 0, len(localRevocations.watches[tokenID]))
	for watch := range localRevocations.watches[tokenID] {
		watches = append(watches, watch)
	}
	localRevocations.Unlock()
	for _, watch := range watches {
		watch.cancel(ErrTokenRevoked)
	}
	if rdb == nil {
		return nil
	}
	pubCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
	defer cancel()
	if err := rdb.Publish(pubCtx, tokenRevocationChannel, tokenID.String()).Err(); err != nil {
		return fmt.Errorf("%w: publish: %v", ErrRevocationUnavailable, err)
	}
	return nil
}

// WatchToken returns only after the Redis subscription is confirmed. Callers
// must then validate the token against the database before sending any data, to
// catch revocation between initial authentication and this registration.
func (b *Broker) WatchToken(parent context.Context, tokenID uuid.UUID) (context.Context, context.CancelFunc, error) {
	if tokenID == uuid.Nil {
		return nil, nil, ErrTokenRevoked
	}
	watchCtx, cancelCause := context.WithCancelCause(parent)
	var ps *redis.PubSub
	var setupCancel context.CancelFunc
	var setupCtx context.Context
	if b.redis != nil {
		setupCtx, setupCancel = context.WithTimeout(watchCtx, 2*time.Second)
		defer setupCancel()
		ps = b.redis.Subscribe(setupCtx, tokenRevocationChannel)
	}
	unregister := registerLocalTokenWatch(tokenID, &localTokenWatch{cancel: cancelCause})
	cleanup := sync.OnceFunc(func() {
		cancelCause(context.Canceled)
		unregister()
		if ps != nil {
			_ = ps.Close()
		}
	})
	context.AfterFunc(watchCtx, cleanup)
	if ps != nil {
		confirmation, err := ps.ReceiveTimeout(setupCtx, 2*time.Second)
		sub, ok := confirmation.(*redis.Subscription)
		if err != nil || !ok || sub.Kind != "subscribe" || sub.Channel != tokenRevocationChannel {
			cancelCause(ErrRevocationUnavailable)
			cleanup()
			return nil, nil, fmt.Errorf("%w: subscribe: %v", ErrRevocationUnavailable, err)
		}
		// Low-level Receive returns connection errors. Channel() would reconnect
		// silently and could lose a revocation during the disconnected interval.
		go func() {
			defer cleanup()
			for {
				msg, err := ps.ReceiveTimeout(watchCtx, 30*time.Second)
				if err != nil {
					cancelCause(ErrRevocationUnavailable)
					return
				}
				switch msg := msg.(type) {
				case *redis.Message:
					if msg.Channel == tokenRevocationChannel && msg.Payload == tokenID.String() {
						cancelCause(ErrTokenRevoked)
						return
					}
				case *redis.Subscription:
					// An unsolicited re-subscription means continuity was lost.
					cancelCause(ErrRevocationUnavailable)
					return
				}
			}
		}()
		go func() {
			ticker := time.NewTicker(10 * time.Second)
			defer ticker.Stop()
			for {
				select {
				case <-watchCtx.Done():
					return
				case <-ticker.C:
					pingCtx, cancel := context.WithTimeout(watchCtx, time.Second)
					err := ps.Ping(pingCtx)
					cancel()
					if err != nil {
						cancelCause(ErrRevocationUnavailable)
						cleanup()
						return
					}
				}
			}
		}()
	}
	if err := watchCtx.Err(); err != nil {
		cleanup()
		return nil, nil, err
	}
	return watchCtx, cleanup, nil
}
