package metrics

import (
	"context"
	"fmt"
	"net/http"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

type httpKey struct {
	method string
	path   string
	status int
}

const defaultBillingHealthyTTL = 15 * time.Second

// Registry provides lightweight, zero-dependency Prometheus text-format observability
// covering HTTP latency/counts, active SSE streams, runtime goroutines/memory,
// PostgreSQL connection pool stats, and transactional queue depths.
type Registry struct {
	db *gorm.DB

	sseActive         atomic.Int64
	billingHealthy    atomic.Int64 // -1 = unset, 0 = unhealthy, 1 = healthy
	billingHealthyAt  atomic.Int64 // UnixNano of last billingHealthy update
	billingHealthyTTL atomic.Int64 // nanoseconds; defaults to 15s
	reconcileFound    atomic.Int64
	reconcileNotFound atomic.Int64
	reconcileUnknown  atomic.Int64

	mu           sync.RWMutex
	httpCounts   map[httpKey]int64
	httpLatMsSum map[string]int64
	httpLatCount map[string]int64
}

func NewRegistry(gdb *gorm.DB) *Registry {
	reg := &Registry{
		db:           gdb,
		httpCounts:   make(map[httpKey]int64),
		httpLatMsSum: make(map[string]int64),
		httpLatCount: make(map[string]int64),
	}
	reg.billingHealthy.Store(-1)
	reg.billingHealthyTTL.Store(int64(defaultBillingHealthyTTL))
	return reg
}

// WithBillingHealthyTTL overrides how long a cached studio_billing_invariant_healthy
// value is reused before /metrics refreshes it from PostgreSQL (default 15s).
func (r *Registry) WithBillingHealthyTTL(ttl time.Duration) *Registry {
	if ttl <= 0 {
		r.billingHealthyTTL.Store(0)
	} else {
		r.billingHealthyTTL.Store(int64(ttl))
	}
	return r
}

func (r *Registry) IncSSE() { r.sseActive.Add(1) }
func (r *Registry) DecSSE() { r.sseActive.Add(-1) }

// SetBillingInvariantHealthy updates the studio_billing_invariant_healthy gauge (1=healthy, 0=unhealthy).
func (r *Registry) SetBillingInvariantHealthy(healthy bool) {
	if healthy {
		r.billingHealthy.Store(1)
	} else {
		r.billingHealthy.Store(0)
	}
	r.billingHealthyAt.Store(time.Now().UnixNano())
}

// RecordReconcileOutcome increments the studio_hub_reconcile_invocations_total counter by 1.
func (r *Registry) RecordReconcileOutcome(outcome string) {
	r.AddReconcileOutcome(outcome, 1)
}

// AddReconcileOutcome increments the studio_hub_reconcile_invocations_total counter by delta.
func (r *Registry) AddReconcileOutcome(outcome string, delta int64) {
	if delta <= 0 {
		return
	}
	switch strings.ToLower(strings.TrimSpace(outcome)) {
	case "found", "recovered_inflight":
		r.reconcileFound.Add(delta)
	case "not_found", "marked_not_found":
		r.reconcileNotFound.Add(delta)
	default:
		r.reconcileUnknown.Add(delta)
	}
}

// Middleware records request counts and cumulative latency per route template.
func (r *Registry) Middleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		start := time.Now()
		c.Next()
		ms := time.Since(start).Milliseconds()

		path := c.FullPath()
		if path == "" {
			path = "unmatched"
		}
		k := httpKey{
			method: c.Request.Method,
			path:   path,
			status: c.Writer.Status(),
		}

		r.mu.Lock()
		r.httpCounts[k]++
		r.httpLatMsSum[path] += ms
		r.httpLatCount[path]++
		r.mu.Unlock()
	}
}

// Handler renders Prometheus text exposition format (0.0.4).
func (r *Registry) Handler() gin.HandlerFunc {
	return func(c *gin.Context) {
		var sb strings.Builder

		var mem runtime.MemStats
		runtime.ReadMemStats(&mem)
		fmt.Fprintf(&sb, "# TYPE studio_hub_goroutines gauge\nstudio_hub_goroutines %d\n", runtime.NumGoroutine())
		fmt.Fprintf(&sb, "# TYPE studio_hub_memory_alloc_bytes gauge\nstudio_hub_memory_alloc_bytes %d\n", mem.Alloc)
		fmt.Fprintf(&sb, "# TYPE studio_hub_sse_connections_active gauge\nstudio_hub_sse_connections_active %d\n", r.sseActive.Load())

		if r.db != nil {
			if sqlDB, err := r.db.DB(); err == nil {
				st := sqlDB.Stats()
				fmt.Fprintf(&sb, "# TYPE studio_hub_db_open_connections gauge\nstudio_hub_db_open_connections %d\n", st.OpenConnections)
				fmt.Fprintf(&sb, "# TYPE studio_hub_db_in_use_connections gauge\nstudio_hub_db_in_use_connections %d\n", st.InUse)
				fmt.Fprintf(&sb, "# TYPE studio_hub_db_wait_count_total counter\nstudio_hub_db_wait_count_total %d\n", st.WaitCount)
			}

			type qRow struct {
				Status string
				Mode   string
				Count  int64
			}
			var qRows []qRow
			qCtx, cancel := context.WithTimeout(c.Request.Context(), 2*time.Second)
			_ = r.db.WithContext(qCtx).Raw(`
				SELECT status, mode, COUNT(*) AS count
				FROM job_steps
				WHERE status IN ('QUEUED', 'RUNNING')
				GROUP BY status, mode
				ORDER BY status, mode
			`).Scan(&qRows).Error
			cancel()

			sb.WriteString("# TYPE studio_hub_queue_jobs gauge\n")
			for _, qr := range qRows {
				fmt.Fprintf(&sb, "studio_hub_queue_jobs{status=%q,mode=%q} %d\n", qr.Status, qr.Mode, qr.Count)
			}
		}

		healthyVal := r.billingHealthy.Load()
		stale := healthyVal < 0
		if !stale && r.db != nil {
			ttl := time.Duration(r.billingHealthyTTL.Load())
			lastAt := r.billingHealthyAt.Load()
			if ttl == 0 || lastAt == 0 || time.Since(time.Unix(0, lastAt)) >= ttl {
				stale = true
			}
		}
		if stale && r.db != nil {
			var violations int64
			bCtx, cancel := context.WithTimeout(c.Request.Context(), 2*time.Second)
			err := r.db.WithContext(bCtx).Raw(`
				SELECT
					(SELECT COUNT(*) FROM wallets WHERE available_credits < 0 OR frozen_credits < 0) +
					(SELECT COUNT(*) FROM (
						SELECT COALESCE(w.workspace_id, r.workspace_id) AS workspace_id
						FROM wallets w
						FULL OUTER JOIN (
							SELECT workspace_id, COALESCE(SUM(reserved_credits), 0) AS active_reserved
							FROM credit_reservations
							WHERE status = 'ACTIVE'
							GROUP BY workspace_id
						) r ON r.workspace_id = w.workspace_id
						WHERE COALESCE(w.frozen_credits, 0) <> COALESCE(r.active_reserved, 0)
					) mismatch) +
					(SELECT COUNT(*)
					 FROM credit_reservations cr
					 JOIN orders o ON o.id = cr.order_id
					 WHERE cr.status = 'ACTIVE'
					   AND o.status IN ('COMPLETED', 'FAILED_REFUNDED'))
			`).Scan(&violations).Error
			cancel()
			if err == nil {
				if violations == 0 {
					healthyVal = 1
				} else {
					healthyVal = 0
				}
				r.billingHealthy.Store(healthyVal)
				r.billingHealthyAt.Store(time.Now().UnixNano())
			}
		}
		if healthyVal >= 0 {
			fmt.Fprintf(&sb, "# TYPE studio_billing_invariant_healthy gauge\nstudio_billing_invariant_healthy %d\n", healthyVal)
		}

		sb.WriteString("# TYPE studio_hub_reconcile_invocations_total counter\n")
		fmt.Fprintf(&sb, "studio_hub_reconcile_invocations_total{outcome=\"found\"} %d\n", r.reconcileFound.Load())
		fmt.Fprintf(&sb, "studio_hub_reconcile_invocations_total{outcome=\"not_found\"} %d\n", r.reconcileNotFound.Load())
		fmt.Fprintf(&sb, "studio_hub_reconcile_invocations_total{outcome=\"unknown\"} %d\n", r.reconcileUnknown.Load())

		r.mu.RLock()
		keys := make([]httpKey, 0, len(r.httpCounts))
		for k := range r.httpCounts {
			keys = append(keys, k)
		}
		sort.Slice(keys, func(i, j int) bool {
			if keys[i].path != keys[j].path {
				return keys[i].path < keys[j].path
			}
			if keys[i].method != keys[j].method {
				return keys[i].method < keys[j].method
			}
			return keys[i].status < keys[j].status
		})
		sb.WriteString("# TYPE studio_hub_http_requests_total counter\n")
		for _, k := range keys {
			fmt.Fprintf(&sb, "studio_hub_http_requests_total{method=%q,path=%q,status=\"%d\"} %d\n",
				k.method, k.path, k.status, r.httpCounts[k])
		}

		paths := make([]string, 0, len(r.httpLatCount))
		for p := range r.httpLatCount {
			paths = append(paths, p)
		}
		sort.Strings(paths)
		sb.WriteString("# TYPE studio_hub_http_latency_ms_sum counter\n")
		for _, p := range paths {
			fmt.Fprintf(&sb, "studio_hub_http_latency_ms_sum{path=%q} %d\n", p, r.httpLatMsSum[p])
		}
		sb.WriteString("# TYPE studio_hub_http_latency_ms_count counter\n")
		for _, p := range paths {
			fmt.Fprintf(&sb, "studio_hub_http_latency_ms_count{path=%q} %d\n", p, r.httpLatCount[p])
		}
		r.mu.RUnlock()

		c.Data(http.StatusOK, "text/plain; version=0.0.4; charset=utf-8", []byte(sb.String()))
	}
}
