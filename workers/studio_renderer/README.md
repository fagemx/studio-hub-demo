# Standalone Studio Renderer (`workers/studio_renderer`)

100% self-contained Python 3.12 + Pillow + FFmpeg render worker built into the repository root.
Zero external host path or sibling repository dependencies.

## Capabilities Claimed

1. **Project OS Jobs** (`/internal/v1/project-jobs/*`):
   - `studio.card` — renders crisp 9:16 / 16:9 / 1:1 dark-mode motion cards, data charts, hook boards, and scene animatics with embedded character/voice badges and subtitle capsules.
   - `studio.compose` — composes a video base, mixes audio-only voice/SFX takes, and overlays image/video takes or transparent text into H.264/AAC with a measured-duration provenance manifest and Jianying draft skeleton.
2. **Legacy Wave 1 Template Orders** (`/internal/v1/workers/*`):
   - `studio_renderer`, `channel_studio` — renders multi-card playable short videos standalone for the Template Wall.

## Timeline inputs

Each clip has `track`, `start_ms`, `duration_ms`, `volume`, `position`, `opacity` and optional `storage_key`. Video defaults to sequential order and may have black gaps; overlapping video clips are rejected. Auxiliary tracks default to zero offset and are trimmed to the end of the video base. A track starting beyond that base is rejected. Voice/SFX requires an audio stream. A supplied invalid take fails the job rather than being replaced with a card. A video clip without media may render a card; an overlay without media renders transparent text.

Positions are `top-left`, `top-right`, `bottom-left`, `bottom-right`, `center` (default). Volume is 0..4 and opacity is 0..1. Paths use generated sequence numbers; labels never select local paths. Downloads and their redirects permit only HTTP(S), and media demuxing cannot fetch nested network resources.

## Execution limits

| Environment setting | Default |
|---|---:|
| `STUDIO_RENDER_MAX_DOWNLOAD_BYTES` | 200 MiB per input |
| `STUDIO_RENDER_MAX_TOTAL_DOWNLOAD_BYTES` | 512 MiB per job |
| `STUDIO_RENDER_MAX_OUTPUT_BYTES` | 512 MiB per uploaded output |
| `STUDIO_RENDER_MAX_IMAGE_PIXELS` | 16,000,000 |
| `STUDIO_RENDER_MAX_CLIPS` | 128 |
| `STUDIO_RENDER_MAX_CLIP_SECONDS` | 60 |
| `STUDIO_RENDER_MAX_TIMELINE_SECONDS` | 600 |
| `STUDIO_RENDER_FFPROBE_TIMEOUT_SECONDS` | 15 |
| `STUDIO_RENDER_FFMPEG_TIMEOUT_SECONDS` | 120 |
| `STUDIO_RENDER_COMPOSE_TIMEOUT_SECONDS` | 300 |
| `STUDIO_RENDER_MAX_JOB_SECONDS` | 600 |

All settings must be positive finite numbers. A lost lease, whole-job deadline or shutdown signal cancels active media processes and stops renewals. Transfers stream bounded chunks; partial downloads are removed on failure. Unit tests mock process boundaries; real FFmpeg and four-track audio/pixel smoke tests run only with `STUDIO_RENDER_SMOKE=1` through the Load gate.
