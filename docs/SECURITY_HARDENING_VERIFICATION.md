# Security hardening verification (review baseline adc2221)

All verification uses `STUDIO_NO_SPEND=1` through `scripts/check.ps1`. No paid provider or external repository is used. Commits are local only.

## Batch checkpoints

| Batch | Commit | Verification |
|---|---|---|
| Shared contract | 4de3a42 | Contract agreed before delegation |
| 1 — P0 | 8cf757a | RAN `-All`: Go, Web 11 tests/typecheck/build, Python 12 tests passed; RAN `-Race`: passed (22.65s). |
| 2 — P1 | 3cf7bf9 | RAN `-All`, `-Race`, `-Load`: passed. Load: 40 competing orders, 8 workers, 200/200 cached-auth HTTP requests; zero overspend, stuck frozen credits, lost jobs or goroutine leaks; ledger conserved. Real renderer smoke passed. |
| 3 — renderer/storage | c19088a | RAN `-All` (27.01s), offline `-Race`, `-Load` (Go 2.37s + renderer 6.41s), `-Component deployment` (0.57s): passed. Renderer 25/25 including real four-track pixels/audio RMS and 2200ms/7500ms multi-segment AAC duration checks. |
| 4 — session/editor/performance | fce27cc | RAN final `-All`, `-Race`, `-Load`, `-Component deployment`: passed; details below. Includes second-review follow-up; contract checkpoint 92bbede. |

## Final RAN verification (2026-12-06, Asia/Taipei)

Every command below ran through `scripts/check.ps1` with `STUDIO_NO_SPEND=1`; module access was offline. No paid cloud calls were made.

| Command | Result | Elapsed |
|---|---|---|
| `.\scripts\check.ps1 -All` | PASS: Go vet/build/tests, Web typecheck + 40/40 tests + production build, Python bridge 11/11. Renderer daily suite: 21 pass + 4 real-media cases deferred to Load. | 35.11s |
| `.\scripts\check.ps1 -Race` | PASS: 131 Go top-level tests, zero skips and no race reports; Linux container used current source mounted read-only. | 86.77s |
| `.\scripts\check.ps1 -Load` | PASS: 40 orders contend for 270 credits, exactly 10 approvals at 27 credits; 8 workers drain 10 jobs; wallet ends available=0/frozen=0; 200/200 auth HTTP requests; no lost jobs or goroutine growth. Renderer real-media suite 25/25 passes. | Go 6.73s + renderer 6.43s |
| `.\scripts\check.ps1 -Component deployment` | PASS: standalone Docker Compose configuration. | 0.45s |

Local ignored evidence: `.cache/final-all.log`, `.cache/final-race-load.log`. The combined Race + Load invocation took 100.54s. The final frontend-only corrections were included in the last All run; they do not change the Go/Python source exercised by Race/Load. No further code changes followed those successful gates.

## Review disposition

| Finding | Implementation / acceptance |
|---|---|
| 1 | Web paid v2 dispatch fails closed while billing is unavailable; non-Web denial/audit takes precedence. No rows on denial. |
| 2 | Production rejects placeholder/weak admin, worker, S3 and parsed PostgreSQL passwords. Host ports bind loopback. |
| 3 | Reservations lock and validate owned order/revision before wallet. Foreign, missing and mismatched references have identical errors. The public compatibility route uses atomic order approval, pins the current revision and exact quote amount under the order lock, and creates one linked reservation/job. Failed job inserts roll back the ledger; concurrent replay cannot create orphans. |
| 4 | Worker completion accepts only persisted lease-specific media/manifest keys. Legacy stored-object existence is checked. |
| 5 | Bridge actual read/create/rename uses os.Root; deterministic junction/symlink swap tests and path negatives pass. |
| 6 | Atomic Redis read/fill/revoke scripts and expiry-length tombstones fence stale DB reads. Revocation is retryable after Redis failure. |
| 7 | Preview completion uses catalog.GetLineTx; a single-connection regression passes. |
| 8 | Upstream docs lock shots in ID order before project; deterministic PutDoc/dispatch interleaving passes. |
| 9 | Per-claim tokens, exact targets and unexpired callbacks; old same-worker attempts cannot publish to fresh output keys. All Go/Python callers propagate tokens. |
| 10 | Project reaper selects expired jobs FOR UPDATE SKIP LOCKED and transitions under that lock. Tests can scope reapers to their own queue. |
| 11 | Provider submit ownership and upstream idempotency key; ambiguous submission/polling stops fallback and never blindly resubmits. |
| 12 | Full streamed SHA-256, exact declared byte count and MIME are verified. |
| 13 | Only bounded staging POST is exposed. Private immutable snapshots bind verified bytes to publication. READY replay, concurrent commit and DB/cleanup failures are covered. |
| 14 | Project/shot patches update requested columns; concurrent completion cannot be reverted by stale structs. |
| 15 | Completion preserves selected take; stale compares upstream revisions. |
| 16 | Shot keys are validated; renderer paths use sequence numbers. |
| 17 | HTTP(S) downloads/redirects, streamed PUT, pixel/clip/byte/duration limits, subprocess/job deadlines and shutdown/lease-loss cancellation are covered. |
| 18 | Browser/bridge public signatures and worker internal signatures/I/O use separate fixed-region clients; offline host/region tests forbid network lookup. Compose configuration passed. |
| 19 | True video/voice/sfx/overlay composition with bounded timing/placement and measured manifests. Real smoke verifies frame pixels, delayed audio RMS and duration. AAC concat uses trim/resample/PTS reset plus filter concatenation, not packet copying. |
| 20 | Cookie `/auth/me` restores CSRF to frontend memory after refresh. Bearer never receives CSRF; late responses cannot restore a logged-out or superseded session. |
| 21 | Logout revokes the current server token, installs the Redis tombstone, cancels SSE and expires the HttpOnly Cookie. Frontend clears state on confirmed success and prevents duplicate logout entry. |
| 22 | Per-project/doc/shot draft baselines preserve dirty edits through SSE and other saves. Saving while typing keeps later edits dirty. Old project responses are aborted/fenced. Mutation locks are synchronous; event reloads have one in-flight request and one pending refresh. |
| 23 | Streams are token-scoped with bounded expiry/lifetime, Redis and process-local revocation, registration-before-DB validation, and a one-second uncached DB monitor for lost notifications. DB checks have one-second deadlines; unavailable validation closes with reconnect rather than sending more events. Frontend terminates revoked/expired sessions, distinguishes 401 from service/network failure, and recreates CLOSED EventSources with one timer while retaining native CONNECTING retries. |
| 24 | All HTTP 500 handlers use safe codes/messages and request IDs with server-side causes. SQLSTATE 23505 maps to safe 409. Panic recovery suppresses Gin request dumps and never logs recovered values or credential headers/body. |
| 25 | Library UUIDs are deduplicated and capped (50); primary and asset IDs are verified in one READY/workspace query. Foreign, pending and missing IDs fail. |
| 26 | GetProject uses DISTINCT ON for latest bodies and one grouped revision count query. An 81-revision fixture keeps doc-query count at two and returns only latest bodies. |

## Second review and priority coverage

The second review found and fixed additional reachable edge cases: library deletion's FK lock cycle, a new reference committed between its scan and lock, first-upstream-document stale handling, creative shot edits being hidden by a late take, lost Redis revocation publications, the public orphan-reservation path, the four-track UI duration mismatch, and CLOSED EventSources that otherwise could remain permanently disconnected. Frontend duration now follows the video target/offset cursor and displays take source length separately. Library deletion locks existing shots in ID order, takes the library lock NOWAIT, verifies the reference set is closed, detaches both FK fields, and retries at most three times; sustained contention returns 409.

| Priority | Rechecked boundaries |
|---|---|
| P0 | v2 paid dispatch fail-closed/denial audit; strict Cookie/Bearer channels and CSRF; tenant ownership; persisted lease output scope; Windows os.Root read/create/rename and path rejection. |
| P1 | Atomic approval/reservation/job and rollback; wallet conservation and idempotency; transaction-local helpers; ordered locks; SKIP LOCKED and epoch fencing; provider single-submit/uncertain-result behavior; complete SHA/size/MIME and immutable publication. |
| P2 | Bounded HTTP downloads and every redirect; restricted FFmpeg protocols/demuxers, subprocess deadlines and lease cancellation; real four-track rendering; internal/public SigV4 hosts and fixed region; aligned Go/Python/MCP/TS fields. |
| P3 | CSRF recovery, true logout, token-scoped SSE and lost-notification fallback; draft preservation, event coalescing and mutation locks. React output paths contain no raw HTML sinks; media links originate in HTTP(S) storage signatures. |
| P4 | Safe internal errors and unique conflicts; bounded batch asset lookup and latest-only docs; isolated queues and deterministic interleaving/negative tests. |

Review statements describe the paths inspected and regressions exercised, not a proof that every possible defect is absent.

## Key regression cases now present

- `internal/auth/cache_test.go`: stale DB read/cache fill versus revoke, atomic invalidation, retry after Redis failure, fail-closed cache failure and expiry.
- `internal/bridge/sandbox_security_test.go`: Windows device/UNC/drive-relative/ADS rejection and junction/symlink swaps during actual I/O; bounded HTTP(S) transfers.
- `internal/engine/hardening_test.go`, `reservation_approval_test.go`: MaxOpenConns=1 completion, same-worker stale epochs, exact output keys, stale revision/amount rejection, job-insert rollback and concurrent replay.
- `internal/project/hardening_test.go`, `library_delete_test.go`: deterministic PutDoc/dispatch, PATCH/complete and reaper/renewal interleavings; preserved take/master selection; dual-FK deletion deadlock, new references, bounded contention and tenant hiding.
- `internal/router/ownership_test.go`: concurrent submit, ambiguous response, persistence failure after acceptance, resumed polling, guarded late writes and confirmed-failure fallback.
- `internal/asset/service_test.go`: full SHA/size/MIME rejection, immutable snapshot versus staging replay, concurrent commit, DB failure and cleanup failure.
- `internal/project/performance_test.go`, `job_security_recipe_test.go`: bounded one-query library checks, latest bodies/counts under history growth, first doc staleness and semantic creative recipe matching.
- `internal/storage/s3_test.go`, `internal/project/timeline*_test.go`: offline public/internal signature hosts, no lookup, shot keys, clip timing, gaps/overlaps, track parameters and source versus target durations.
- `internal/httpapi/session_test.go`, `session_stream_test.go`, `errors_test.go`, `router_test.go`: refresh then first write, strict channels, logout, active-stream expiry/revocation, lost publication, DB timeout, request correlation/redaction, and atomic compatibility reservations.
- `web/src/__tests__/`: refresh CSRF, real logout and stale responses, session events, dirty drafts through reload/save/edit, per-shot locks, approval retry idempotency, event bounds and coalesced project/order/wallet reloads.
- `workers/studio_renderer/test_*.py`: download/resource/protocol limits, timeout/kill and deadline cancellation, heartbeat/lease loss, audio-only tracks, real overlay pixels/delayed audio RMS and multi-segment duration in Load smoke.

Follow-up completed on 2026-12-06: the complete isolated Standalone Docker stack and real Chrome/Nginx browser workflow passed **51/51 browser + 48/48 media assertions** through `check.ps1 -Standalone` (42.65s). Login/F5 CSRF, four uploads and playback, four-track compose, SSE progress/ready, cross-tab logout/reload and cleanup were exercised. See [Standalone browser smoke](STANDALONE_BROWSER_SMOKE.md) for evidence and the repeatable gate. Migration/rolling API-worker replacement with pre-existing leases and pre-upgrade upload signatures remains a separate recommended deployment exercise.

## Upgrade notes

- Migration 0005 expires existing RUNNING unfenced leases. Deploy API and worker updates together; old callbacks are intentionally rejected.
- Old canonical upload signatures issued before the upgrade remain valid until their original expiry (up to 15 minutes). On an existing deployment, revoke/rotate those storage signing credentials or wait for expiry before treating old objects as protected by the new staging policy.
- Ambiguous upstream submissions require reconciliation. They are deliberately not retried across providers.
- Development credentials are for local isolated use; production validation rejects them.
- Daily renderer tests mock process/media boundaries. `-Load` enables `STUDIO_RENDER_SMOKE=1` for actual FFmpeg smoke tests.
- The offline Race gate uses a pre-provisioned local `studio-hub-race-test` image and mounts the current checkout read-only. It never pulls images or downloads Go modules; provision dependency caches separately before running the gate.
- Go gates retain `t.Parallel()` and bound execution to two packages and eight parallel tests per package. The first final All attempt reached PostgreSQL's local 100-connection limit under CPU-count concurrency; after bounding test execution the complete gate passed. The Load gate still exercises its explicit 40 orders / 8 workers / 200 HTTP requests.
- Public `/billing/reservations` now approves an exact current server quote and queues its job; clients must supply the quoted credit amount and current revision, rather than using it as an independent wallet-freeze API.
- SSE notifications normally cancel immediately. A missed publication is detected at the next one-second DB validation; each validation is bounded to one second. Authentication/storage failures are not treated as an instruction to delete a valid browser session.

## Changed files by batch

Lists are derived from the reviewed Git checkpoints; ignored build/cache artifacts are excluded. No external repository files were changed.

### Batch 1

```text
.env.standalone.example
cmd/studio-bridge/main.go
deploy/docker-compose.standalone.yml
docs/CONTRACTS_V2_STUDIO_OS.md
internal/auth/cache.go
internal/auth/cache_test.go
internal/auth/service.go
internal/billing/security_test.go
internal/billing/service.go
internal/billing/service_test.go
internal/bridge/bridge_test.go
internal/bridge/client.go
internal/bridge/root_io.go
internal/bridge/sandbox.go
internal/bridge/sandbox_security_test.go
internal/config/config.go
internal/config/config_test.go
internal/engine/service.go
internal/httpapi/paid_dispatch_test.go
internal/httpapi/project_handlers.go
internal/httpapi/project_test.go
internal/httpapi/router.go
internal/httpapi/router_test.go
internal/httpapi/wave1_handlers.go
internal/httpapi/wave1_test.go
internal/project/security_test.go
internal/project/service.go
internal/storage/output_key.go
internal/storage/output_key_test.go
scripts/check.ps1
```

### Batch 2 (including shared migration/contracts)

```text
cmd/loadtest/main.go
cmd/worker/main.go
cmd/worker/main_test.go
internal/asset/service.go
internal/asset/service_test.go
internal/billing/security_test.go
internal/billing/service.go
internal/db/migrations/0005_p1_fencing_staging_idempotency.sql
internal/engine/hardening_test.go
internal/engine/models.go
internal/engine/service.go
internal/engine/service_test.go
internal/httpapi/project_test.go
internal/httpapi/wave1_test.go
internal/project/hardening_test.go
internal/project/job_security.go
internal/project/models.go
internal/project/security_test.go
internal/project/service.go
internal/project/service_test.go
internal/router/mock/provider.go
internal/router/orchestrator.go
internal/router/orchestrator_test.go
internal/router/ownership_test.go
internal/router/provider.go
internal/storage/s3.go
internal/storage/s3_test.go
pkg/workercontract/contract.go
pkg/workercontract/project_contract.go
scripts/check.ps1
workers/studio_renderer/test_renderer.py
workers/studio_renderer/test_worker.py
workers/studio_renderer/worker.py
```

### Batch 3 (including timeline contract)

```text
.env.standalone.example
cmd/api/main.go
cmd/worker/main.go
deploy/docker-compose.standalone.yml
deploy/nginx.conf
docs/CONTRACTS_V2_STUDIO_OS.md
docs/SECURITY_HARDENING_VERIFICATION.md
internal/asset/service.go
internal/asset/service_test.go
internal/config/config.go
internal/config/config_test.go
internal/engine/service.go
internal/httpapi/project_handlers.go
internal/httpapi/timeline_test.go
internal/project/security_test.go
internal/project/service.go
internal/project/timeline.go
internal/project/timeline_integration_test.go
internal/project/timeline_test.go
internal/storage/s3.go
internal/storage/s3_test.go
scripts/check.ps1
scripts/test-race.ps1
workers/studio_renderer/README.md
workers/studio_renderer/execution.py
workers/studio_renderer/renderer.py
workers/studio_renderer/test_renderer.py
workers/studio_renderer/test_safety.py
workers/studio_renderer/test_worker.py
workers/studio_renderer/worker.py
```

### Batch 4 and second-review follow-up

```text
deploy/Dockerfile.test
docs/CONTRACTS_V2_STUDIO_OS.md
docs/SECURITY_HARDENING_VERIFICATION.md
internal/auth/middleware.go
internal/auth/models.go
internal/auth/service.go
internal/auth/session_test.go
internal/bridge/project_client.go
internal/engine/reservation_approval_test.go
internal/engine/service.go
internal/httpapi/errors.go
internal/httpapi/errors_test.go
internal/httpapi/project_handlers.go
internal/httpapi/router.go
internal/httpapi/router_test.go
internal/httpapi/session_stream.go
internal/httpapi/session_stream_test.go
internal/httpapi/session_test.go
internal/httpapi/timeline_test.go
internal/httpapi/wave1_handlers.go
internal/project/job_security.go
internal/project/job_security_recipe_test.go
internal/project/library_delete_test.go
internal/project/models.go
internal/project/performance_test.go
internal/project/service.go
internal/realtime/revocation.go
internal/realtime/revocation_test.go
scripts/check.ps1
scripts/test-race.ps1
web/src/App.tsx
web/src/__tests__/api.test.ts
web/src/__tests__/app.test.tsx
web/src/__tests__/project_studio.test.tsx
web/src/__tests__/session_events.test.tsx
web/src/components/OrdersWorkbench.tsx
web/src/components/ProjectStudio.tsx
web/src/components/Sidebar.tsx
web/src/hooks/useMutationLocks.ts
web/src/hooks/useProjectDrafts.ts
web/src/hooks/useStudioEvents.ts
web/src/lib/api.ts
web/src/lib/timeline.ts
web/src/lib/types.ts
```
