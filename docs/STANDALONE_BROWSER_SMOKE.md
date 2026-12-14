# Standalone Docker browser release smoke

Run from the repository root. This release gate exercises the deployed Nginx/Web,
API, PostgreSQL, Redis, MinIO, router worker and Python renderer together.
It is intentionally separate from daily unit/integration gates.

## Provision dependencies

Provisioning may download public build dependencies. It does not call generation
services. Install local Chrome, Python and FFmpeg/ffprobe first, then prepare the
repository's pinned npm packages and Docker images:

```powershell
$env:STUDIO_NO_SPEND = '1'
npm --prefix web ci --ignore-scripts --no-audit --no-fund
docker compose -p studio-hub-smoke -f deploy/docker-compose.standalone.yml pull postgres redis minio
docker compose -p studio-hub-smoke -f deploy/docker-compose.standalone.yml build
```

The base PostgreSQL, Redis and MinIO images must also be present locally.
Rebuild the smoke images after any application/renderer/compose changes;
verification never silently substitutes host binaries or stale mounted source.

## Run verification

```powershell
$env:STUDIO_NO_SPEND = '1'
.\scripts\check.ps1 -Standalone
```

The runner requires local images, uses `--pull never --no-build`, creates a new
random Compose project and volumes, checks an internal compute network with no
external egress, and verifies no-spend mode in all three compute services. PostgreSQL,
Redis and API are only reachable inside that network. The browser is restricted
to the Web and public MinIO origins; application/worker responses are real. Nginx
and MinIO also join an ingress bridge with outbound NAT disabled: Docker Desktop
does not publish ports for containers attached only to an internal network.

Default loopback ports: Web 8080, smoke MinIO 19002, console 19003. Existing
development MinIO 19000/19001 and PostgreSQL/Redis are untouched. Override smoke
ports using `STUDIO_SMOKE_WEB_PORT`, `STUDIO_SMOKE_MINIO_PORT`, and
`STUDIO_SMOKE_MINIO_CONSOLE_PORT`; the signed public origin is updated with them.
Occupied ports fail before any smoke services start.

Browser fixtures use a fresh user/workspace/project. Four tiny local media files
exercise video, audio-only voice, audio-only SFX and image overlay. Browser API
requests prepare track/timing fixtures because the current UI has no timing or
track controls. Login, refresh and first write, uploads, attachments, dispatch,
compose, playback and logout are performed through the UI.

Verification checks real SSE progress/completion through Nginx and cross-tab
revocation, CSRF in memory only, expired session after logout/F5, host-reachable
signed upload/playback, H.264/AAC playback, overlay appearance/disappearance,
audio offsets, and measured manifest duration. Errors are surfaced rather than
replacing failed requests with mock responses.

Evidence is stored under ignored `.cache/standalone-smoke/<run-id>/`: redacted
summary/metadata, screenshots, real master/manifest and measured media evidence.
No HAR, browser trace, cookie values, CSRF tokens or signed query strings are
committed. Only the runner's random project and volumes are removed in `finally`;
cleanup failures fail the gate.

## Execution record

RAN on 2026-12-06 (Asia/Taipei), source product checkpoint `5eace0c` plus smoke
contract `3a44297`. The browser used local **Chrome 159.0.8154.59**, headless,
controlled by pinned Playwright 1.56.1. All seven services ran as Linux Docker
containers built from this repository; the host supplied only the browser and
offline fixture/media verification tools.

| RAN | Result | Elapsed |
|---|---|---|
| `check.ps1 -Standalone` | PASS: **51/51 browser assertions**, **48/48 media assertions**, deployment/isolation/no-spend/cleanup assertions | **42.65s** (browser 12.426s) |
| `check.ps1 -Fast` | PASS: Web typecheck and existing **40/40 Vitest tests**; release browser smoke is excluded from this gate | Typecheck 3.93s + tests 6.30s |

### Login and F5 CSRF

UI registration/login traversed the deployed Nginx proxy. The session Cookie was
HttpOnly/SameSite=Lax and invisible to JavaScript. After a real page reload, the
first mutation was a UI document save: it returned 200 and used the CSRF token
recovered by cookie-authenticated, no-store `/auth/me`. Neither localStorage nor
sessionStorage contained the token.

### Upload and playback

All four UI uploads used bounded multipart POSTs directly to
`http://127.0.0.1:19002`, then server-side commit to READY. No API CSRF header was
sent to storage. Browser storage requests, including manifest fetch, succeeded
without proxy URL rewriting or mocked responses. The built-in take, uploaded
4-second source, and final master all played in Chrome with advancing
`currentTime`, nonzero dimensions and no media error.

### Four-track compose

UI attachment and compose produced a measured **3000ms**, **1280x720 H.264 /
yuv420p + AAC 48kHz stereo** master. The source video was 4000ms and the target
remained 3000ms, confirming source/target duration separation.

| Track | Effective interval | Measured evidence |
|---|---|---|
| Video | 0–3000ms | Black base, 4s source trimmed to 3s |
| Voice | 500–1500ms, volume 0.5 | 440.046Hz; audible in 700–900ms window |
| SFX | 1500–2000ms, volume 0.5 | 880.092Hz; audible in 1600–1800ms window |
| Overlay | 1000–2000ms, top-left, opacity 1 | Pixel (40,40) = [253,0,0] at 1.2s; black before/after and outside the overlay |

Audio RMS was zero in the 100–300ms and 2400–2600ms silence windows. Both audio
sources were audio-only WAVs. Manifest track timing, placement, volume, opacity,
planned/actual duration and source duration all matched the rendered bytes.

### SSE and logout

Native EventSources connected through Nginx and received four real progress
events for each built-in/compose job before its corresponding ready event.
Responses were `text/event-stream` from Nginx. Logout in the first tab caused
`session_revoked` in the second tab, closed both streams, expired the Cookie and
returned `/auth/me` 401. Both tabs were reloaded and each new `/auth/me` response
was explicitly checked as 401 before confirming no session/SSE revival. The
server metric reported **zero active SSE connections** afterward.

### Isolation, evidence and fixes

The final run used `studio-hub-smoke-bc6591136d14`, five fresh migrations,
loopback Web/MinIO ports, an internal-only compute network, and
`STUDIO_NO_SPEND=1` in API/router-worker/renderer. No provider invocations,
reservations, ledger entries or queued/running project jobs remained. No browser
request attempted an external origin; no unexpected HTTP or JavaScript failures
occurred. All smoke containers, both networks and all three volumes were
removed; existing development PostgreSQL/Redis/MinIO retained their original
ports. Provisioned images and ignored evidence were retained for repeat runs.

The first startup exposed a **test topology issue**: Docker Desktop did not
publish ports for internal-only containers. The smoke override now attaches
only Nginx/MinIO to an ingress network with outbound NAT disabled, while all
compute/data services stay internal. Evidence capture is also separated from
cleanup with nested `finally` blocks, so log-write failures cannot skip Docker
cleanup or process-environment restoration. No application runtime fix was
needed in the exercised flows.

Final ignored evidence directory: `.cache/standalone-smoke/bc6591136d14/`:

- `summary.json`: 51 browser assertions, request paths/statuses, Chrome version and SSE IDs/order.
- `media-verification.json`: 48 measured codec/timing/pixel/RMS/frequency assertions.
- `deployment-verification.json`: five migrations, no-spend/isolation, zero active SSE/billing/provider activity and cleanup completion.
- `01-authenticated.png` through `07-logged-out.png`: seven browser screenshots; `06-four-track-master-playing.png` shows the red overlay at 1.2s.
- `master.mp4`, `manifest.json`: actual composed media and provenance.
- `startup.log`, `services.log`, `cleanup.log`: deployment evidence with secrets redacted.

Run log: `.cache/standalone-smoke/run-final.log`; daily gate log:
`.cache/standalone-smoke/fast.log`. These files, media, credentials and browser
state are not committed.

Changed files: `docs/CONTRACTS_V2_STUDIO_OS.md`,
`docs/SECURITY_HARDENING_VERIFICATION.md`, this document,
`deploy/docker-compose.smoke.yml`, `scripts/check.ps1`,
`scripts/test-standalone.ps1`, `scripts/standalone-media.py`,
`web/package.json`, `web/package-lock.json`, `web/e2e/standalone.mjs`.
