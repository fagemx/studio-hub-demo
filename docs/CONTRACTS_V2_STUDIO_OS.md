# Studio Hub v2 — Standalone Pluggable Studio OS Architecture & Contracts

> **Status**: Locked for Implementation (Wave 3 / Step 1)
> **Scope**: Transform the repository root into a **100% standalone, deployable, loosely-coupled multi-studio OS** with pluggable Workflow Packs (`packs/`), Project & Versioned Docs (`project_docs`), Workspace Libraries (`library_items`), Multi-Take Provenance (`shot_takes`), Built-in Standalone Renderer (`workers/studio_renderer`), upgraded MCP Bridge, React Project/Editing Desk UI, and single-command Docker production bundle.

---

## 1. Core Architectural Invariant

**"Core does not know verticals; verticals do not know providers."**

1. **Zero External Repo Coupling**:
   - the repository root MUST boot, render real playable MP4 videos across all 4 starter categories (`meme`, `youtube`, `ecom`, `drama`), compose timelines, and pass all tests without external project checkouts.
2. **Additive Compatibility**:
   - All Wave 0–2 APIs (`/api/v1/auth/*`, `/api/v1/billing/*`, `/api/v1/catalog/*`, `/api/v1/assets/*`, `/api/v1/orders/*`, `/internal/v1/workers/*`, `/api/v1/events`) remain 100% intact and passing.
3. **Hard Spend-Gate Preserved**:
   - All 0-credit Project OS operations (create project, edit docs, manage libraries, render built-in cards, export handoff packs, attach external/local takes, switch takes, compose timeline) work from BOTH Web and `bridge_mcp` (Codex).
   - Any paid external provider dispatch (`cost_credits > 0`) MUST enforce `web_session` + CSRF (`403 spend_confirmation_web_only` + `audit_events` for `bridge_mcp`), and honor `STUDIO_NO_SPEND=1`.
4. **PostgreSQL Lock Ordering (Deadlock-Free)**:
   - Legacy Order domain: `job_steps` -> `orders` -> `redeem_codes` -> `wallets` -> `credit_reservations`.
   - Project OS domain: `project_jobs` -> `shot_takes` -> `project_shots` -> `projects` -> `project_docs` / `library_items`.
   - Never run outer `s.db` queries inside a `Transaction(func(tx *gorm.DB))`.

---

## 2. Pluggable Packs Contract (`packs/<slug>/pack.json`)

Packs live under `packs/<slug>/pack.json` (embedded in Go as fallback AND hot-overridable at runtime via `STUDIO_PACKS_DIR`).

Starter packs included out-of-the-box (each 9–14s short format, 3–4 shots):
- `meme-short` (`category: meme`, default `9:16`, 3 shots)
- `explainer-short` (`category: youtube`, default `16:9`, supports `16:9`, `9:16`, 4 shots)
- `ad-short` (`category: ecom`, default `9:16`, supports `9:16`, `16:9`, `1:1`, 4 shots — 4-slot ad structure)
- `drama-short` (`category: drama`, default `9:16`, supports `9:16`, `16:9`, 4 shots — outline/cast/takes structure)

---

## 3. Database Schema (`0004_project_os.sql`)

Tables:
- `library_items`: workspace-scoped `character | voice | hook_card | style_card | brand_kit` referencing `subject_assets`.
- `projects`: workspace-scoped creative project referencing `pack_slug` (loose string), holding `active_master_storage_key`, `active_master_manifest_key`, `active_master_rev`, `last_compose_status`.
- `project_docs`: append-only versioned creative documents (`research | brief | outline | script | storyboard | timeline | notes`), unique `(project_id, doc_kind, rev_no)`.
- `project_shots`: ordered slots (`video | voice | overlay | sfx`) with `capability`, `provider`, `prompt`, `narration`, `character_item_id`, `voice_item_id`, `params_json`, `active_take_id`, `source_doc_rev`, `stale`.
- `shot_takes`: versioned candidates (`take_no`) with `intake_mode` (`worker | pack_import | local_upload`), `capability`, `provider`, `status` (`QUEUED | RENDERING | READY | FAILED`), `asset_id`, `storage_key`, `duration_ms`, `cost_credits`, `source_recipe_json`.
- `project_jobs`: transactional `FOR UPDATE SKIP LOCKED` queue for `shot_render` and `project_compose` tasks with lease expiry, retry backoff (`available_at`), and `capability` routing.

---

## 4. HTTP API Contract (`/api/v1/*` & `/internal/v1/project-jobs/*`)

### Public Catalog
- `GET /api/v1/packs` -> `{ "packs": [PackSpec...] }`
- `GET /api/v1/packs/:slug` -> `PackSpec`

### Authenticated Workspace Libraries (`web_session` or `bridge_mcp`)
- `GET /api/v1/library?kind=...` -> `{ "items": [LibraryItemView...] }`
- `POST /api/v1/library` -> creates item (`201`)
- `PATCH /api/v1/library/:id` -> updates item (`200`)
- `DELETE /api/v1/library/:id` -> deletes item (`200`)

### Authenticated Projects, Docs, Shots, Takes & Compose (`web_session` or `bridge_mcp`)
- `GET /api/v1/projects?limit=30` -> `{ "projects": [ProjectSummary...] }`
- `POST /api/v1/projects` -> creates project from `pack_slug`, seeds starter `project_docs` & `project_shots` (`201`, returns `ProjectDetail`)
- `GET /api/v1/projects/:id` -> `ProjectDetail` (project, pack, latest docs + doc revision counts, shots with takes & presigned URLs, linked library items, active master presigned URL)
- `PATCH /api/v1/projects/:id` -> update title/aspect/status/settings
- `PUT /api/v1/projects/:id/docs/:kind` -> saves a new `rev_no` for `doc_kind`; if `kind` is `research | brief | outline | script`, marks existing shots `stale = true` (`200`)
- `GET /api/v1/projects/:id/docs/:kind/history` -> `{ "docs": [ProjectDoc...] }`
- `POST /api/v1/projects/:id/shots` -> add shot slot (`201`)
- `PATCH /api/v1/projects/:id/shots/:shotId` -> edit shot prompt/narration/duration/capability/provider/character/voice/params/sort_order (`200`)
- `DELETE /api/v1/projects/:id/shots/:shotId` -> delete shot (`200`)
- `POST /api/v1/projects/:id/shots/:shotId/takes` -> dispatch async `shot_render` job creating `Take vN` with immutable `source_recipe_json`.
  - Free capabilities (`builtin_studio`, `local_tts`, `mock`) allowed on both Web and `bridge_mcp` (`202`).
  - Paid external providers (`cost_credits > 0`) rejected with `403 spend_confirmation_web_only` when called from `bridge_mcp`.
- `POST /api/v1/projects/:id/shots/:shotId/takes/attach` -> attach a committed `READY` `subject_asset` (from local upload or external platform like Jimeng) as `Take vN` (`intake_mode: pack_import | local_upload`) with full `source_recipe_json`, optionally auto-selecting it (`201`).
- `GET /api/v1/projects/:id/shots/:shotId/handoff-pack` -> exports portable JSON handoff bundle (compiled prompt, narration, character/voice specs, presigned reference asset URLs, target provider instructions) for external platforms (`200`).
- `POST /api/v1/projects/:id/shots/:shotId/select-take` -> switches `active_take_id` (0 credits, instant, `200`).
- `POST /api/v1/projects/:id/compose` -> queues 0-credit `project_compose` job assembling all shots' active takes + narration/audio/subtitles into `active_master_storage_key` (`202`).

### Internal Worker Lease API for Project Jobs (`X-Worker-Secret`)
- `POST /internal/v1/project-jobs/claim` -> `{ worker_id, capabilities, lease_seconds }` -> `200 ProjectJobEnvelope` or `204`
- `POST /internal/v1/project-jobs/:id/heartbeat` -> extends lease + emits SSE `project.job_progress`
- `POST /internal/v1/project-jobs/:id/complete` -> marks `shot_take` READY (auto-selecting if shot has no active take yet, clearing `stale`) OR updates `projects.active_master_*` (`READY`), emits SSE `project.take_ready` / `project.compose_ready`
- `POST /internal/v1/project-jobs/:id/fail` -> polynomial retry backoff or terminal `FAILED`, emits SSE `project.job_failed`

---

## 5. Standalone Built-in Renderer (`workers/studio_renderer/`)

- Pure Python 3.12 + Pillow + FFmpeg (zero external repository paths).
- Claims:
  - Project jobs (`capabilities`: `studio.card`, `studio.voice`, `studio.compose`)
  - Legacy Wave 1 template orders (`supported_types`: `studio_renderer`, `channel_studio`) so Template Wall orders work 100% standalone too.
- Produces H.264 `yuv420p` + AAC 48kHz stereo MP4s for `9:16`, `16:9`, and `1:1` + JSON provenance manifest (with Jianying timeline draft skeleton).

---

## 6. Security Hardening Contract (review adc2221)

Four verified batches are applied in order. Verification always uses `STUDIO_NO_SPEND=1`, no external repository and no paid cloud API.

### Batch 1 (no migration)
- Non-Web paid dispatch is audited and returns `403 spend_confirmation_web_only` first. Web paid dispatch with no-spend disabled returns `501 paid_provider_billing_not_enabled` without creating a take or job. Free providers and no-spend simulations remain available.
- Reservation references must identify an owned order and its owned revision, locked before the wallet; foreign/missing references return `404 order_or_revision_not_found`.
- The public `/billing/reservations` compatibility route invokes the same atomic approval orchestration as `/orders/:id/approve-spend`. It requires the current revision and exact quoted credits, rechecks them under the order lock, and links the reservation and queued job in one transaction; it never exposes standalone wallet freezing.
- After commit, only a newly inserted final render triggers `order.paid_queued` and a worker wakeup. Replaying an approval returns the original job and current state without publishing either signal. A reused credit reservation alone does not establish that the job already exists.
- Worker outputs must belong to the job's workspace/domain and reject traversal; Batch 2 requires exact per-lease targets.
- Bridge opens, creates and renames through `os.Root` relative to explicitly granted canonical roots; UNC/device paths, drive-relative paths and ADS are rejected.
- Redis revocation atomically writes a tombstone and deletes cached auth. Cache reads/fills check tombstones; fills use Lua to reject revoked tokens. Tombstones outlive every possible delayed stale fill.
- Production rejects public placeholder admin/worker/S3/database credentials; local published ports bind loopback.

### Batch 2
- Migration `0005_p1_fencing_staging_idempotency.sql` adds job `lease_token`, `expected_media_key`, `expected_manifest_key`, asset `staging_storage_key`, and provider submission ownership fields.
- Each claim persists a fresh lease token and lease-specific output keys. Both worker envelopes and heartbeat/complete/fail include `lease_token`. Callbacks require an unexpired RUNNING lease, matching owner and token; completion requires exact expected keys. Reapers lock and recheck expiry without impersonating callbacks.
- Provider submissions carry a stable per-job/provider idempotency key and single submit ownership. Ambiguous submission cannot be retried without upstream idempotency/reconciliation.
- Assets expose only bounded multipart POST to staging. Publication verifies complete SHA-256, exact declared size and MIME and binds publication to the verified object version/bytes; later staging writes cannot change canonical assets.
- Shot/project patches update requested columns only. Completion preserves selected takes; stale reflects the selected take's upstream doc revisions.

### Batch 3
- `STUDIO_S3_ENDPOINT` is internal. `STUDIO_S3_PUBLIC_ENDPOINT` optionally overrides the browser/bridge signing endpoint; `STUDIO_S3_REGION` defaults to `us-east-1`. Worker GET/PUT uses the internal client; browser/bridge GET/POST uses the public client. Signed URLs are never rewritten.
- Timeline clips preserve track, start_ms, duration_ms, volume, position, opacity, media key and text. Video defaults to sequential sort order; voice/sfx/overlay defaults to offset zero unless params.start_ms is specified. Inputs are bounded and validated.
- Clip durations are at most 60s and the video timeline at most 600s. Video gaps produce black frames and overlaps are rejected. Auxiliary tracks beginning outside the video timeline are rejected; tails are clipped and recorded in the manifest. Volume is 0..4; opacity is 0..1. Position is one of `top-left`, `top-right`, `bottom-left`, `bottom-right`, `center` (default).
- Voice/SFX accepts audio-only takes and mixes at offsets; overlay uses image/video media or transparent text. Unsupported media is rejected rather than replaced silently. Manifest records effective track timing and actual ffprobe duration.
- Renderer paths use sequence numbers, never shot keys. HTTP(S)-only downloads stream with size limits. Probe, encode and whole jobs have deadlines; all clips and complete timelines have duration bounds.

### Batch 4
- Cookie-authenticated `/auth/me` includes csrf_token; Bearer responses omit it. Session responses are no-store; frontend CSRF remains memory-only.
- POST `/auth/logout` requires normal auth/CSRF, revokes the session, expires the Cookie and cancels its SSE connections. Principals include expires_at; SSE cannot outlive it. Revocations propagate across Redis and in-process subscribers.
- Connected streams also validate the token directly in the database every second with a bounded query deadline, so a lost revocation notification cannot leave a remote stream open indefinitely. Validation failure closes the stream with `reconnect` / `auth_unavailable`.
- Refreshes preserve dirty docs/shots, coalesce event reloads and prevent duplicate mutation entry.
- HTTP 500 responses contain stable errors/request IDs, never internal errors. Unique conflicts return 409.
- Library assets are deduplicated, capped at 50 and checked with one READY/workspace query. Project details load latest doc bodies only and return doc_revision_counts.
- Tests use isolated queues/capabilities. Daily renderer tests mock process/media boundaries; real rendering runs only in the Load gate.

## 7. Standalone browser release smoke

- `scripts/check.ps1 -Standalone` runs a release-only real-browser smoke against the complete Compose deployment (PostgreSQL, Redis, MinIO, API, router worker, built-in renderer and Nginx/Web). It does not join or reset existing development services.
- Provision public build/browser dependencies before verification. Verification uses local images (`--pull never`, no build), an internal compute/data Docker network, `STUDIO_NO_SPEND=1`, fresh project-scoped volumes and loopback-only published ports. Only Nginx and MinIO additionally join the ingress network (outbound NAT disabled) so Docker Desktop can publish their ports. Smoke MinIO ports may use 19002/19003 to avoid the development MinIO on 19000/19001; Web defaults to 8080.
- The browser uses the deployed Web build and Nginx API/SSE proxy. It exercises UI login, F5 then first CSRF write, bounded direct multipart upload to the public S3 host, attachment/playback, real four-track compose, streamed completion, cross-tab logout and revoked-session persistence after reload. Browser fetch is permitted for isolated fixture setup where the UI has no track/timing controls; rendering/upload/compose/session behavior is never mocked.
- Assertions include playable H.264/AAC media, genuine audio-only voice/SFX, overlay pixels and audio offsets, manifest duration/tracks, request/error visibility, no persistent browser CSRF storage, cookie expiry and SSE cancellation. Evidence is redacted and written under ignored `.cache/standalone-smoke/`; no credentials or signed URLs are committed.
- The runner cleans up only its explicitly named smoke Compose project and volumes. Failed runs retain redacted evidence, and cleanup failures are reported. Standalone E2E is never part of daily `-Fast` / `-All`.
