package realtime

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
)

type Event struct {
	Type        string     `json:"type"`
	WorkspaceID uuid.UUID  `json:"workspace_id"`
	OrderID     uuid.UUID  `json:"order_id,omitempty"`
	RevisionID  *uuid.UUID `json:"revision_id,omitempty"`
	ProjectID   *uuid.UUID `json:"project_id,omitempty"`
	ShotID      *uuid.UUID `json:"shot_id,omitempty"`
	TakeID      *uuid.UUID `json:"take_id,omitempty"`
	JobID       *uuid.UUID `json:"job_id,omitempty"`
	Status      string     `json:"status"`
	ProgressPct int        `json:"progress_pct"`
	Message     string     `json:"message,omitempty"`
	Timestamp   time.Time  `json:"timestamp"`
}

// Broker fans out workspace order/job events over Redis Pub/Sub when configured,
// or falls back to an in-process fan-out hub for lightweight unit tests.
type Broker struct {
	redis *redis.Client

	mu   sync.RWMutex
	subs map[uuid.UUID]map[chan Event]struct{}
}

func NewBroker(rdb *redis.Client) *Broker {
	return &Broker{
		redis: rdb,
		subs:  make(map[uuid.UUID]map[chan Event]struct{}),
	}
}

func channelName(wsID uuid.UUID) string {
	return fmt.Sprintf("studio:events:%s", wsID.String())
}

func wakeupChannelName(workerType string) string {
	return fmt.Sprintf("studio:jobs:wakeup:%s", workerType)
}

// PublishJobWakeup signals idle workers of workerType via Redis Pub/Sub so they claim
// immediately (<5ms) instead of hammering PostgreSQL with tight polling loops.
func (b *Broker) PublishJobWakeup(ctx context.Context, workerType string) {
	if b.redis == nil || workerType == "" {
		return
	}
	pubCtx, cancel := context.WithTimeout(ctx, time.Second)
	_ = b.redis.Publish(pubCtx, wakeupChannelName(workerType), "1").Err()
	cancel()
}

// SubscribeJobWakeup returns a signal channel woken whenever a job is queued for any of workerTypes.
func (b *Broker) SubscribeJobWakeup(ctx context.Context, workerTypes ...string) <-chan struct{} {
	out := make(chan struct{}, 1)
	if b.redis == nil || len(workerTypes) == 0 {
		return out
	}

	channels := make([]string, 0, len(workerTypes))
	for _, wt := range workerTypes {
		if wt != "" {
			channels = append(channels, wakeupChannelName(wt))
		}
	}
	if len(channels) == 0 {
		return out
	}

	ps := b.redis.Subscribe(ctx, channels...)
	_, _ = ps.ReceiveTimeout(ctx, 2*time.Second)

	go func() {
		defer close(out)
		defer func() { _ = ps.Close() }()
		msgCh := ps.Channel()
		for {
			select {
			case <-ctx.Done():
				return
			case _, ok := <-msgCh:
				if !ok {
					return
				}
				select {
				case out <- struct{}{}:
				default:
				}
			}
		}
	}()
	return out
}

// Publish emits an event to all subscribers of the workspace without blocking callers.
func (b *Broker) Publish(ctx context.Context, ev Event) {
	if ev.Timestamp.IsZero() {
		ev.Timestamp = time.Now().UTC()
	}
	if b.redis != nil {
		if raw, err := json.Marshal(ev); err == nil {
			pubCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
			_ = b.redis.Publish(pubCtx, channelName(ev.WorkspaceID), raw).Err()
			cancel()
		}
		return
	}

	b.mu.RLock()
	defer b.mu.RUnlock()
	for ch := range b.subs[ev.WorkspaceID] {
		select {
		case ch <- ev:
		default:
			// Slow consumer: drop rather than stalling the publisher.
		}
	}
}

// Subscribe returns a channel of workspace events that closes automatically when ctx is cancelled.
func (b *Broker) Subscribe(ctx context.Context, wsID uuid.UUID) <-chan Event {
	out := make(chan Event, 32)

	if b.redis != nil {
		ps := b.redis.Subscribe(ctx, channelName(wsID))
		// Wait briefly for subscription confirmation so immediate publishes are received.
		_, _ = ps.ReceiveTimeout(ctx, 2*time.Second)

		go func() {
			defer close(out)
			defer func() { _ = ps.Close() }()
			msgCh := ps.Channel()
			for {
				select {
				case <-ctx.Done():
					return
				case msg, ok := <-msgCh:
					if !ok {
						return
					}
					var ev Event
					if err := json.Unmarshal([]byte(msg.Payload), &ev); err != nil {
						continue
					}
					select {
					case out <- ev:
					case <-ctx.Done():
						return
					default:
					}
				}
			}
		}()
		return out
	}

	b.mu.Lock()
	if b.subs[wsID] == nil {
		b.subs[wsID] = make(map[chan Event]struct{})
	}
	b.subs[wsID][out] = struct{}{}
	b.mu.Unlock()

	go func() {
		<-ctx.Done()
		b.mu.Lock()
		if set, ok := b.subs[wsID]; ok {
			delete(set, out)
			if len(set) == 0 {
				delete(b.subs, wsID)
			}
		}
		b.mu.Unlock()
		close(out)
	}()

	return out
}
