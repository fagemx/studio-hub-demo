# Studio Hub Wave 4 — 3-Tier Self-Healing, Reconciliation & Ops Governance Contracts

> **Status**: Locked for Implementation (Wave 4)
> **Repository**: the repository root (`github.com/studio-hub/studio-hub`)
> **Design Principle**: Add Stripe/Uber-grade **runtime state reconciliation**, **deterministic media self-repair**, **lightweight operator diagnostics**, and **fenced worktree AI autofix** using **ONLY existing Go + PostgreSQL 16 + Redis 7 + Standalone Compose** (zero ClickHouse, zero Vector DB, zero over-engineering).

---

## 1. Global Red Lines & Compatibility Invariants

All Wave 0–3 red lines in [`AGENTS.md`](../AGENTS.md) and [`CONTRACTS_V2_STUDIO_OS.md`](./CONTRACTS_V2_STUDIO_OS.md) remain strictly enforced:
1. **Zero External Repo Coupling & Offline Default**: Every test, reconciliation loop, media self-repair, and `cmd/autofix` test MUST pass offline under `STUDIO_NO_SPEND=1` without touching any external repository.
2. **Spend Gate & Conservation Unchanged**: `bridge_mcp` never confirms spend (`403 spend_confirmation_web_only`). Reconciliation may ONLY settle an existing `ACTIVE` reservation when upstream definitively confirms task completion, or refund when upstream definitively confirms `NOT_FOUND` (and no fallback succeeds).
3. **Strict Transaction & Lock Discipline (`internal/archcheck/arch_test.go`)**:
   - **NEVER** reference outer `s.db` / `svc.db` or non-`Tx` helpers inside `Transaction(func(tx *gorm.DB) error)`.
   - Legacy Order lock order: `job_steps -> orders -> redeem_codes -> wallets -> credit_reservations` (`provider_invocations` is always locked *under* its parent `job_steps` lock, matching `orchestrator.go:276`).
   - Project OS lock order: `project_jobs -> shot_takes -> project_shots -> projects -> project_docs / library_items`.
4. **No Live-Prod Code Mutation**: `cmd/autofix` NEVER edits the main checkout, NEVER hot-patches running containers, NEVER touches forbidden security/billing/migration paths, and NEVER runs `git push` automatically.

---

## 2. Database Migration Contract (`0006_wave4_reconcile_and_ops.sql`)

Hub Coordinator applies a single additive, idempotent migration:

```sql
-- Track bounded reconciliation attempts and timestamps on ambiguous provider_invocations
ALTER TABLE provider_invocations
    ADD COLUMN IF NOT EXISTS reconcile_attempts INT NOT NULL DEFAULT 0,
    ADD COLUMN IF NOT EXISTS next_reconcile_at TIMESTAMPTZ,
    ADD COLUMN IF NOT EXISTS reconciled_at TIMESTAMPTZ;

CREATE INDEX IF NOT EXISTS idx_provider_invocations_reconcile
    ON provider_invocations (status, next_reconcile_at, created_at)
    WHERE status = 'RESERVING';
```

---

## 3. Tier 1 Self-Healing: Ambiguous Submission Reconciler & Ledger Watchdog

### 3.1 Resolving `RESERVING` Ambiguity (`internal/router/`)
Closes the exact operational gap documented in `SECURITY_HARDENING_VERIFICATION.md` ("Ambiguous upstream submissions require reconciliation") and `internal/router/orchestrator.go:270` (`RESERVING is only recoverable by reconciliation`).

Add an **optional, backward-compatible** interface in `internal/router/provider.go`:

```go
type ReconcileOutcome string

const (
    // Upstream confirms the IdempotencyKey was accepted and returns its ExternalTaskID.
    ReconcileOutcomeFound ReconcileOutcome = "FOUND"
    // Upstream definitively confirms no task exists for IdempotencyKey (safe to fail invocation & fallback/refund).
    ReconcileOutcomeNotFound ReconcileOutcome = "NOT_FOUND"
    // Transport timeout / 5xx / provider lacks lookup API -> keep RESERVING, back off safely.
    ReconcileOutcomeUnknown ReconcileOutcome = "UNKNOWN"
)

type ReconcileReport struct {
    Outcome                ReconcileOutcome `json:"outcome"`
    ExternalTaskID         string           `json:"external_task_id,omitempty"`
    EstimatedCostUSDMicros int64            `json:"estimated_cost_usd_micros,omitempty"`
    Detail                 string           `json:"detail,omitempty"`
}

type ReconcilableProvider interface {
    VideoProvider
    ReconcileByIdempotencyKey(ctx context.Context, idempotencyKey string) (ReconcileReport, error)
}
```

### 3.2 `ReconcileHealer` State Transitions (`internal/router/reconciler.go`)
`ReconcileStuckInvocations(ctx context.Context, opts ReconcileOptions) (ReconcileStats, error)`:
1. Scans candidate `provider_invocations` where `status = 'RESERVING'`, `created_at <= now - opts.GraceAge` (default `60s` in prod; configurable e.g. `20ms` in parallel unit tests—**zero `time.Sleep` hacks**), and `(next_reconcile_at IS NULL OR next_reconcile_at <= now)` ordered by `created_at ASC LIMIT opts.BatchSize`.
2. For each candidate, opens a short transaction locking **`job_steps` first (`FOR UPDATE SKIP LOCKED`)**, then re-reads the `provider_invocations` row `FOR UPDATE` verifying it is still `RESERVING`, snapshots `IdempotencyKey` and `Provider`, and releases the DB lock **before** making network calls to `ReconcileByIdempotencyKey` (never hold DB row locks across external HTTP!).
3. Applies outcome in a second fenced transaction (locking `job_steps FOR UPDATE` → `provider_invocations FOR UPDATE` where `status = 'RESERVING'`):
   - **`FOUND` (with non-empty `ExternalTaskID`)**: Updates invocation `status = 'IN_FLIGHT'`, `external_task_id = report.ExternalTaskID`, `reconciled_at = now`, `last_error = ""`, and sets `job_steps.available_at = now` (if `job_steps.status == 'QUEUED'`) so a worker immediately resumes normal `Poll()` and `SETTLE`s upon completion! Emits `audit_events` action `reconcile.recovered_inflight`.
   - **`NOT_FOUND`**: Updates invocation `status = 'FAILED'`, `reconciled_at = now`, `last_error = "reconciled not_found: " + report.Detail`, and sets `job_steps.available_at = now` so the next worker attempt cleanly routes to the fallback provider (or fails terminally and triggers atomic `REFUND` of the `CreditReservation`!). Emits `audit_events` action `reconcile.marked_not_found`.
   - **`UNKNOWN` or error (or provider does not implement `ReconcilableProvider`)**: Increments `reconcile_attempts`, sets polynomial backoff `next_reconcile_at = now + min(15m, 10s * attempts^2)`, updates `last_error`, and **leaves `status = 'RESERVING'`** (never risks double-billing; surfaces in Admin Ops Health when `reconcile_attempts >= 3`).

### 3.3 Wallet & Reservation Conservation Watchdog (`internal/billing/watchdog.go`)
`VerifyConservation(ctx context.Context) (ConservationReport, error)` performs read-only SQL checks (bounded `2s` timeout):
1. `NegativeBalanceCount`: `SELECT COUNT(*) FROM wallets WHERE available_credits < 0 OR frozen_credits < 0`.
2. `FrozenMismatchWorkspaces`: Workspaces where `wallets.frozen_credits <> COALESCE(SUM(credit_reservations.reserved_credits) FILTER (WHERE status = 'ACTIVE'), 0)`.
3. `OrphanActiveReservations`: `credit_reservations` with `status = 'ACTIVE'` joined to `orders` whose `status IN ('COMPLETED', 'FAILED_REFUNDED')`.
- Returns `Healthy: bool` (`true` iff all three counts are `0`), exposed both to Prometheus metrics (`studio_billing_invariant_healthy`) and the Admin Ops Health endpoint.

---

## 4. Tier 2 Self-Healing: Deterministic Media Self-Repair (`workers/studio_renderer/`)

Before failing a `shot_render`, `project_compose`, or legacy template job due to user-supplied asset quirks, `studio_renderer` applies deterministic, zero-cost normalizations:

| Repair Code | Trigger Condition | Deterministic Self-Repair Action |
| :--- | :--- | :--- |
| `PAD_EVEN_DIMENSIONS` | Input image/clip width or height is odd (`% 2 != 0`), which breaks `libx264` `yuv420p` | Apply `pad=ceil(iw/2)*2:ceil(ih/2)*2` filter preserving aspect ratio |
| `NORMALIZE_AUDIO_48K_STEREO` | Input audio sample rate `!= 48000` or mono/multi-channel mismatch during `compose` | Apply `aresample=48000,aformat=sample_fmts=fltp:channel_layouts=stereo` |
| `INJECT_BOUNDED_SILENCE` | Clip lacks an audio stream when four-track audio concat expects an audio pad | Synthesize exact-duration silent track matching clip target duration |
| `CLAMP_OVERLONG_CAPTION` | Card title/caption exceeds safe line length | Deterministic word/CJK line-wrap + bounded font scale down to `min_font_px` |

- **No Silent Lies Invariant**: Every repair applied MUST be recorded in the output JSON manifest and `qc_report_json` under `"auto_healed": [{"code": "...", "target": "...", "detail": "..."}]`. Truly corrupt files (truncated headers, 0-byte media, disallowed codecs/protocols) still fail fast without masking.

---

## 5. Tier 3 Self-Healing: Deployment Bounds, Rollback & Fenced `cmd/autofix`

### 5.1 Standalone Compose Hardening & Graceful Rollback (`deploy/` & `scripts/deploy-standalone.ps1`)
1. `deploy/docker-compose.standalone.yml`:
   - Pin `minio/minio` to an explicit release tag (no `:latest`).
   - Add explicit memory caps (`mem_limit` / `deploy.resources.limits.memory`) on all containers (`postgres: 512m`, `redis: 256m`, `minio: 512m`, `api: 512m`, `router-worker: 512m`, `studio-renderer: 1536m`, `web: 128m`) so a runaway FFmpeg process cannot OOM-kill PostgreSQL or Go API.
   - Set `stop_grace_period: 20s` on `router-worker` and `studio-renderer` so `SIGTERM` cleanly drains in-flight heartbeats/steps.
2. `scripts/deploy-standalone.ps1`:
   - Supports `-Action Preview | Apply | Rollback`.
   - Before `Apply`, records previous image digests into `.cache/deploy-receipt.json` and optionally runs `pg_dump` schema/ledger metadata check.
   - After switch, polls `/healthz` and `/api/v1/admin/ops/health` (`X-Admin-Token`); if 3 consecutive checks fail, **automatically rolls back** to the previous image digest and writes an incident JSON to `.cache/incidents/` for `cmd/autofix`.

### 5.2 Controlled Worktree Autofix Runner (`internal/autofix/` & `cmd/autofix/`)
`cmd/autofix` takes `--incident <path.json>` (or reads structured `request_panic` log entry containing `incident_id`, `request_id`, `panic_type`, `stack`, `base_sha`) and executes a strictly fenced state machine:

```text
LOAD_INCIDENT ──▶ CREATE_ISOLATED_WORKTREE (branch: autofix/<incident_id> under .cache/autofix-wt/)
                       │
                       ▼
             INVOKE_FIXER_ATTEMPT (1..MaxAttempts=3; STUDIO_NO_SPEND=1 uses deterministic mock/script fixer)
                       │
                       ▼
             MECHANICAL_DIFF_FENCE (Go git diff parser — hard Denylist & mandatory *_test addition check!)
                ├── Violation ──▶ ABORT_AND_PURGE_WORKTREE (Fail-Closed: ERR_FORBIDDEN_PATH_TOUCHED)
                └── Clean ──────▶ RUN_VERIFICATION_GATE (scripts/check.ps1 -Fast, then -All)
                                    ├── Green ──▶ COMMIT_ON_AUTOFIX_BRANCH + WRITE_RECEIPT (Ready for human PR review; NEVER auto-merge or push)
                                    └── Red (<3) ▶ Feed sanitized test failure back to next attempt (3-strike circuit breaker)
```

#### Hardcoded Denylist in `internal/autofix/fence.go` (Non-Overridable by Agent Prompts!)
Any `git diff --name-status` entry touching ANY of the following paths immediately aborts and destroys the worktree:
- `internal/auth/**`
- `internal/billing/**`
- `internal/security/**`
- `internal/autofix/**`
- `internal/archcheck/**`
- `internal/db/migrations/**`
- `deploy/**`, `scripts/check.ps1`, `AGENTS.md`, `docs/CONTRACTS_*.md`, `go.mod`, `go.sum`
- Any modification or deletion (`M`, `D`, `R`) of existing `*_security_test.go` or `hardening_test.go` files!
- **Mandatory Regression Test Rule**: Diff MUST contain at least one added or modified test file (`*_test.go`, `test_*.py`, or `*.test.ts*`) alongside the production fix, preventing untested blind patches.

---

## 6. Lightweight Admin Diagnostics API & Drawer (`/api/v1/admin/ops/health`)

### 6.1 Backend Endpoint (`internal/httpapi/`)
- **Route**: `GET /api/v1/admin/ops/health`
- **Auth**: Requires `X-Admin-Token` header matched via `crypto/subtle.ConstantTimeCompare` against `cfg.AdminToken` (returns `401 admin_auth_required` / `403 invalid_admin_token`; never accepts `bridge_mcp`; sets `Cache-Control: no-store`).
- **Response (`200 OK`)**:
  ```json
  {
    "status": "healthy | degraded | critical",
    "checked_at": "2026-12-09T03:00:00Z",
    "ledger_conservation": {
      "healthy": true,
      "negative_wallets": 0,
      "frozen_mismatch_workspaces": 0,
      "orphan_active_reservations": 0
    },
    "queues": {
      "order_jobs_queued": 0,
      "order_jobs_running": 1,
      "project_jobs_queued": 0,
      "project_jobs_running": 0,
      "ambiguous_invocations_reserving": 0,
      "stuck_invocations_attention": 0
    },
    "self_healing_24h": {
      "reconciled_inflight": 2,
      "reconciled_not_found": 1,
      "reaper_lease_recoveries": 0,
      "spend_gate_denials": 0
    },
    "attention_items": [
      {
        "severity": "warn",
        "code": "INVOCATION_RECONCILE_PENDING",
        "summary": "1 upstream provider submission awaiting reconciliation (attempts=3)",
        "action_hint": "Verify upstream provider status or inspect provider_invocations"
      }
    ]
  }
  ```

### 6.2 Frontend Ops Health Drawer (`web/src/components/OpsHealthDrawer.tsx`)
- Accessible via a discreet **"Ops Health"** trigger in `Sidebar.tsx` (prompts for Admin Token kept only in `sessionStorage` / memory—never persisted in `localStorage` or cookies; cleared on sign-out).
- Displays Zeabur-style **"Needs Attention"** grouped cards, Ledger Conservation badge, Queue & Self-Healing 24h counters, and manual **"Trigger Reconcile Sweep"** (`POST /api/v1/admin/ops/reconcile`, `X-Admin-Token`, rate-limited, `STUDIO_NO_SPEND=1` safe).
