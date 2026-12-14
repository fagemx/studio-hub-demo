package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/studio-hub/studio-hub/internal/auth"
	"github.com/studio-hub/studio-hub/internal/realtime"
	"github.com/studio-hub/studio-hub/internal/security"
)

func registerEventStream(authed *gin.RouterGroup, deps Dependencies) {
	if deps.Broker == nil {
		return
	}
	const maxPerWorkspace = 10
	var countsMu sync.Mutex
	counts := make(map[uuid.UUID]int)
	authed.GET("/events/stream", func(c *gin.Context) {
		p, ok := auth.CurrentPrincipal(c)
		if !ok || p.ExpiresAt.IsZero() || !time.Now().Before(p.ExpiresAt) {
			c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
			return
		}
		countsMu.Lock()
		if counts[p.WorkspaceID] >= maxPerWorkspace {
			countsMu.Unlock()
			c.JSON(http.StatusTooManyRequests, gin.H{"error": "sse_connection_limit_reached"})
			return
		}
		counts[p.WorkspaceID]++
		countsMu.Unlock()
		if deps.Metrics != nil {
			deps.Metrics.IncSSE()
		}
		defer func() {
			countsMu.Lock()
			counts[p.WorkspaceID]--
			if counts[p.WorkspaceID] == 0 {
				delete(counts, p.WorkspaceID)
			}
			countsMu.Unlock()
			if deps.Metrics != nil {
				deps.Metrics.DecSSE()
			}
		}()
		deadline := minTime(p.ExpiresAt, time.Now().Add(30*time.Minute))
		lifetimeCtx, stopLifetime := context.WithDeadline(c.Request.Context(), deadline)
		defer stopLifetime()
		watchCtx, stopWatch, err := deps.Broker.WatchToken(lifetimeCtx, p.TokenID)
		if err != nil {
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "auth_stream_unavailable", "request_id": security.GetRequestID(c)})
			return
		}
		defer stopWatch()
		streamCtx, stopStream := context.WithCancelCause(watchCtx)
		defer stopStream(context.Canceled)
		// Listener registration/Redis confirmation precedes this uncached DB check.
		validationCtx, stopValidation := context.WithTimeout(streamCtx, time.Second)
		err = deps.Auth.ValidatePrincipal(validationCtx, p)
		stopValidation()
		if err != nil && !errors.Is(err, auth.ErrUnauthorized) && !errors.Is(context.Cause(watchCtx), realtime.ErrTokenRevoked) {
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "auth_stream_unavailable", "request_id": security.GetRequestID(c)})
			return
		}
		rc := http.NewResponseController(c.Writer)
		_ = rc.SetWriteDeadline(time.Time{})
		c.Header("Content-Type", "text/event-stream")
		c.Header("Cache-Control", "no-store")
		c.Header("Connection", "keep-alive")
		c.Header("X-Accel-Buffering", "no")
		write := func(ctx context.Context, name string, data any) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			raw, err := json.Marshal(data)
			if err != nil {
				return err
			}
			_ = rc.SetWriteDeadline(time.Now().Add(5 * time.Second))
			interrupted := make(chan struct{})
			stopInterrupt := context.AfterFunc(ctx, func() {
				_ = rc.SetWriteDeadline(time.Now())
				close(interrupted)
			})
			defer func() {
				if !stopInterrupt() {
					<-interrupted
				}
				_ = rc.SetWriteDeadline(time.Time{})
			}()
			if err := ctx.Err(); err != nil {
				return err
			}
			if _, err := fmt.Fprintf(c.Writer, "event: %s\ndata: %s\n\n", name, raw); err != nil {
				return err
			}
			return rc.Flush()
		}
		writeTerminal := func(name string, data any) error {
			return write(context.Background(), name, data)
		}
		terminal := func() {
			cause := context.Cause(streamCtx)
			if errors.Is(cause, realtime.ErrTokenRevoked) {
				_ = writeTerminal("session_revoked", gin.H{"reason": "token_revoked"})
			} else if !time.Now().Before(p.ExpiresAt) {
				_ = writeTerminal("session_expired", gin.H{"reason": "token_expired"})
			} else if errors.Is(cause, auth.ErrUnauthorized) {
				_ = writeTerminal("session_revoked", gin.H{"reason": "token_revoked"})
			} else if errors.Is(cause, realtime.ErrRevocationUnavailable) || errors.Is(cause, auth.ErrAuthUnavailable) {
				_ = writeTerminal("reconnect", gin.H{"reason": "auth_unavailable"})
			} else if c.Request.Context().Err() == nil {
				_ = writeTerminal("reconnect", gin.H{"reason": "max_lifetime"})
			}
		}
		if errors.Is(err, auth.ErrUnauthorized) {
			if !time.Now().Before(p.ExpiresAt) {
				_ = writeTerminal("session_expired", gin.H{"reason": "token_expired"})
			} else {
				_ = writeTerminal("session_revoked", gin.H{"reason": "token_revoked"})
			}
			return
		}
		if streamCtx.Err() != nil {
			terminal()
			return
		}
		// Pub/Sub is the immediate path; this independent monitor also detects a
		// committed revoke whose publication was lost. A busy/slow event writer
		// cannot postpone checks, and each DB query is bounded and cancellable.
		validationDone := make(chan struct{})
		go func() {
			defer close(validationDone)
			tick := time.NewTicker(time.Second)
			defer tick.Stop()
			for {
				select {
				case <-streamCtx.Done():
					return
				case <-tick.C:
					ctx, cancel := context.WithTimeout(streamCtx, time.Second)
					err := deps.Auth.ValidatePrincipal(ctx, p)
					cancel()
					if streamCtx.Err() != nil {
						return
					}
					if err != nil {
						stopStream(err)
						return
					}
				}
			}
		}()
		defer func() {
			stopStream(context.Canceled)
			<-validationDone
		}()
		evCh := deps.Broker.Subscribe(streamCtx, p.WorkspaceID)
		if streamCtx.Err() != nil {
			terminal()
			return
		}
		if err := write(streamCtx, "connected", gin.H{"workspace_id": p.WorkspaceID.String()}); err != nil {
			return
		}
		ping := time.NewTicker(20 * time.Second)
		defer ping.Stop()
		idle := time.NewTimer(5 * time.Minute)
		defer idle.Stop()
		for {
			select {
			case <-streamCtx.Done():
				terminal()
				return
			case <-idle.C:
				if streamCtx.Err() != nil {
					terminal()
					return
				}
				_ = writeTerminal("reconnect", gin.H{"reason": "idle_timeout"})
				return
			case <-ping.C:
				if streamCtx.Err() != nil {
					terminal()
					return
				}
				if err := write(streamCtx, "ping", gin.H{"ts": time.Now().UTC().Unix()}); err != nil {
					return
				}
			case ev, ok := <-evCh:
				if streamCtx.Err() != nil {
					terminal()
					return
				}
				if !ok {
					return
				}
				if !idle.Stop() {
					select {
					case <-idle.C:
					default:
					}
				}
				idle.Reset(5 * time.Minute)
				if err := write(streamCtx, ev.Type, ev); err != nil {
					return
				}
			}
		}
	})
}

func minTime(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}
