from __future__ import annotations

import argparse
import json
import os
import signal
import sys
import tempfile
import threading
import time
import urllib.error
import urllib.request
import uuid
from pathlib import Path
from typing import Any

from workers.studio_renderer.renderer import (
    compose_project_timeline,
    render_legacy_order_mp4,
    render_shot_card_mp4,
    _HTTPOnlyRedirect,
    _validate_http_url,
)
from workers.studio_renderer.execution import RenderControl, check_execution, current_control, positive_setting

_shutdown = threading.Event()


class LeaseLost(RuntimeError):
    """The current attempt can no longer safely publish output."""


def _require_lease_token(body: dict[str, Any]) -> str:
    token = body.get("lease_token")
    if not isinstance(token, str) or not token.strip():
        raise ValueError("claimed work requires a nonempty lease_token")
    return token


class _LeaseGuard:
    def __init__(self, heartbeat: Any, interval: float = 15.0, *, control: RenderControl | None = None) -> None:
        self._heartbeat = heartbeat
        self._interval = interval
        self._stop = threading.Event()
        self._lost = threading.Event()
        self._lock = threading.Lock()
        self._thread: threading.Thread | None = None
        self._control = control
        if control is not None:
            control.on_cancel(self._stop.set)

    @property
    def lost(self) -> bool:
        return self._lost.is_set()

    def checkpoint(self, pct: int, message: str) -> None:
        with self._lock:
            if self._control is not None:
                self._control.check()
            if self.lost:
                raise LeaseLost("worker lease was lost")
            try:
                self._heartbeat(pct, message)
            except Exception as exc:
                self._lost.set()
                if self._control is not None:
                    self._control.cancel("worker lease was lost")
                raise LeaseLost(f"cannot verify worker lease: {exc}") from exc

    def start(self) -> None:
        def loop() -> None:
            while not self._stop.wait(self._interval):
                try:
                    self.checkpoint(50, "rendering in progress")
                except Exception:
                    return

        self._thread = threading.Thread(target=loop, daemon=True)
        self._thread.start()

    def stop(self) -> None:
        self._stop.set()
        if self._thread is not None:
            self._thread.join(timeout=6.0)
            if self._thread.is_alive():
                self._lost.set()


class StudioRendererClient:
    def __init__(self, api_url: str, worker_secret: str) -> None:
        self.api_url = api_url.rstrip("/")
        self.worker_secret = worker_secret

    def _post_json(self, path: str, body: dict[str, Any], timeout: int = 30) -> tuple[int, dict[str, Any] | None]:
        if control := current_control():
            timeout = min(float(timeout), 5.0, control.remaining()) if not control.cancelled.is_set() else min(float(timeout), 5.0)
        data = json.dumps(body).encode("utf-8")
        req = urllib.request.Request(
            f"{self.api_url}{path}",
            data=data,
            method="POST",
            headers={
                "Content-Type": "application/json",
                "Accept": "application/json",
                "X-Worker-Secret": self.worker_secret,
            },
        )
        try:
            with urllib.request.urlopen(req, timeout=timeout) as resp:
                raw = resp.read(1024 * 1024 + 1)
                if len(raw) > 1024 * 1024:
                    raise ValueError("worker API response exceeds byte limit")
                if resp.status == 204 or not raw:
                    return resp.status, None
                return resp.status, json.loads(raw.decode("utf-8"))
        except urllib.error.HTTPError as e:
            body_text = e.read(8192).decode("utf-8", errors="replace")
            if e.code in (401, 403, 409):
                raise LeaseLost(f"POST {path} rejected current lease (HTTP {e.code})") from e
            raise RuntimeError(f"POST {path} failed HTTP {e.code}: {body_text}") from e

    def put_file(self, presigned_url: str, file_path: Path, content_type: str) -> None:
        check_execution()
        _validate_http_url(presigned_url)
        size = file_path.stat().st_size
        if size <= 0 or size > positive_setting("STUDIO_RENDER_MAX_OUTPUT_BYTES", 512 * 1024 * 1024):
            raise ValueError("output exceeds upload byte limit")
        with file_path.open("rb") as source:
            class CheckedReader:
                def read(self, count: int = 64 * 1024) -> bytes:
                    check_execution()
                    return source.read(min(count, 64 * 1024))

            req = urllib.request.Request(presigned_url, data=CheckedReader(), method="PUT",
                                         headers={"Content-Type": content_type, "Content-Length": str(size)})
            timeout = min(5.0, current_control().remaining()) if current_control() is not None else 5.0
            opener = urllib.request.build_opener(urllib.request.ProxyHandler({}), _HTTPOnlyRedirect())
            with opener.open(req, timeout=timeout) as resp:
                if resp.status < 200 or resp.status >= 300:
                    raise RuntimeError(f"PUT upload failed HTTP {resp.status}")
        check_execution()

    # Project OS jobs
    def claim_project_job(self, worker_id: str, capabilities: list[str], lease_sec: int = 90) -> dict[str, Any] | None:
        status, data = self._post_json(
            "/internal/v1/project-jobs/claim",
            {"worker_id": worker_id, "capabilities": capabilities, "lease_seconds": lease_sec},
        )
        if status == 200 and data is not None:
            _require_lease_token(data)
            return data
        return None

    def heartbeat_project_job(self, job_id: str, worker_id: str, pct: int, msg: str, *, lease_token: str) -> None:
        _require_lease_token({"lease_token": lease_token})
        self._post_json(
            f"/internal/v1/project-jobs/{job_id}/heartbeat",
            {"lease_token": lease_token, "worker_id": worker_id, "progress_pct": pct, "progress_message": msg, "extend_seconds": 90},
            timeout=5,
        )

    def complete_project_job(self, job_id: str, body: dict[str, Any]) -> None:
        _require_lease_token(body)
        self._post_json(f"/internal/v1/project-jobs/{job_id}/complete", body)

    def fail_project_job(self, job_id: str, worker_id: str, code: str, msg: str, retryable: bool, *, lease_token: str) -> None:
        _require_lease_token({"lease_token": lease_token})
        self._post_json(
            f"/internal/v1/project-jobs/{job_id}/fail",
            {"lease_token": lease_token, "worker_id": worker_id, "error_code": code, "message": msg, "retryable": retryable},
        )

    # Legacy Wave 1 template orders
    def claim_legacy_job(self, worker_id: str, supported_types: list[str], lease_sec: int = 90) -> dict[str, Any] | None:
        status, data = self._post_json(
            "/internal/v1/workers/claim",
            {"worker_id": worker_id, "supported_types": supported_types, "lease_seconds": lease_sec},
        )
        if status == 200 and data is not None:
            _require_lease_token(data)
            return data
        return None

    def heartbeat_legacy_job(self, job_id: str, worker_id: str, pct: int, msg: str, *, lease_token: str) -> None:
        _require_lease_token({"lease_token": lease_token})
        self._post_json(
            f"/internal/v1/workers/jobs/{job_id}/heartbeat",
            {"lease_token": lease_token, "worker_id": worker_id, "progress_pct": pct, "progress_message": msg, "extend_seconds": 90},
            timeout=5,
        )

    def complete_legacy_job(self, job_id: str, body: dict[str, Any]) -> None:
        _require_lease_token(body)
        self._post_json(f"/internal/v1/workers/jobs/{job_id}/complete", body)

    def fail_legacy_job(self, job_id: str, worker_id: str, code: str, msg: str, retryable: bool, *, lease_token: str) -> None:
        _require_lease_token({"lease_token": lease_token})
        self._post_json(
            f"/internal/v1/workers/jobs/{job_id}/fail",
            {"lease_token": lease_token, "worker_id": worker_id, "error_code": code, "message": msg, "retryable": retryable},
        )


def _process_project_attempt(client: StudioRendererClient, worker_id: str, env: dict[str, Any], *, control: RenderControl) -> None:
    job_id = str(env["job_id"])
    lease_token = _require_lease_token(env)
    job_kind = str(env["job_kind"])
    aspect = str(env.get("aspect") or "9:16")
    payload = env.get("payload") if isinstance(env.get("payload"), dict) else {}
    asset_urls = env.get("asset_urls") if isinstance(env.get("asset_urls"), dict) else {}
    targets = env.get("output_targets") or {}

    lease = _LeaseGuard(lambda pct, msg: client.heartbeat_project_job(job_id, worker_id, pct, msg, lease_token=lease_token), control=control)

    try:
        lease.checkpoint(15, f"starting {job_kind}")
        lease.start()
        with tempfile.TemporaryDirectory(prefix="studio_renderer_") as tmp:
            work_dir = Path(tmp)
            if job_kind == "shot_render":
                params = payload.get("params") if isinstance(payload.get("params"), dict) else {}
                char_info = payload.get("character") if isinstance(payload.get("character"), dict) else {}
                voice_info = payload.get("voice") if isinstance(payload.get("voice"), dict) else {}
                ref_url = None
                if char_info.get("primary_asset_id"):
                    ref_url = asset_urls.get(str(char_info["primary_asset_id"]))
                rendered = render_shot_card_mp4(
                    work_dir,
                    aspect=aspect,
                    duration_ms=int(payload.get("duration_ms") or 3000),
                    title=str(payload.get("shot_title") or payload.get("shot_key") or "Shot"),
                    prompt=str(payload.get("prompt") or ""),
                    narration=str(payload.get("narration") or ""),
                    badge=str(params.get("badge") or f"{payload.get('shot_key', 'SHOT')} · v{payload.get('take_no', 1)}"),
                    accent_hex=str(params.get("accent_color") or "#38BDF8"),
                    provider_label=str(payload.get("provider") or env.get("provider") or "builtin_studio"),
                    character_name=str(char_info.get("name") or ""),
                    voice_name=str(voice_info.get("name") or ""),
                    visual_style=str(params.get("visual_style") or "default"),
                    chart_bars=params.get("chart_bars") if isinstance(params.get("chart_bars"), list) else None,
                    ref_image_url=ref_url,
                )
            elif job_kind == "project_compose":
                rendered = compose_project_timeline(
                    work_dir,
                    project_title=str(payload.get("project_title") or "Studio Project"),
                    pack_slug=str(payload.get("pack_slug") or "custom"),
                    aspect=aspect,
                    clips=payload.get("clips") if isinstance(payload.get("clips"), list) else [],
                    asset_urls=asset_urls,
                )
            else:
                raise ValueError(f"unsupported project job kind: {job_kind}")

            lease.checkpoint(85, "uploading rendered media")
            if targets.get("media_put_url"):
                client.put_file(targets["media_put_url"], rendered.video_path, "video/mp4")
            if targets.get("manifest_put_url") and rendered.manifest_path.exists():
                lease.checkpoint(95, "uploading manifest")
                client.put_file(targets["manifest_put_url"], rendered.manifest_path, "application/json")

            auto_healed = list(getattr(rendered, "auto_healed", None) or [])
            qc_report = {
                "renderer": "studio_renderer",
                "job_kind": job_kind,
                "width": rendered.width,
                "height": rendered.height,
                "duration_ms": rendered.duration_ms,
                "auto_healed": auto_healed,
            }
            lease.stop()
            lease.checkpoint(99, "completing rendered media")
            client.complete_project_job(
                job_id,
                {
                    "lease_token": lease_token,
                    "worker_id": worker_id,
                    "media_storage_key": targets["media_storage_key"],
                    "manifest_storage_key": targets.get("manifest_storage_key", ""),
                    "duration_ms": rendered.duration_ms,
                    "provider_name": "studio_renderer",
                    "result": {
                        "width": rendered.width,
                        "height": rendered.height,
                        "duration_ms": rendered.duration_ms,
                        "auto_healed": auto_healed,
                        "qc_report": qc_report,
                    },
                },
            )
            print(f"[studio-renderer] completed project job {job_id} ({job_kind}, {rendered.duration_ms}ms)", flush=True)
    except LeaseLost as exc:
        print(f"[studio-renderer] stopped stale project attempt {job_id}: {exc}", file=sys.stderr, flush=True)
    except Exception as exc:
        print(f"[studio-renderer] failed project job {job_id}: {exc}", file=sys.stderr, flush=True)
        try:
            lease.stop()
            if not lease.lost:
                client.fail_project_job(job_id, worker_id, "render_error", str(exc), retryable=True, lease_token=lease_token)
        except Exception:
            pass
    finally:
        lease.stop()


def _process_legacy_attempt(client: StudioRendererClient, worker_id: str, env: dict[str, Any], *, control: RenderControl) -> None:
    job_id = str(env["job_id"])
    lease_token = _require_lease_token(env)
    targets = env.get("output_targets") or {}
    mode = str(env.get("mode") or "preview_animatic")
    lease = _LeaseGuard(lambda pct, msg: client.heartbeat_legacy_job(job_id, worker_id, pct, msg, lease_token=lease_token), control=control)
    try:
        lease.checkpoint(20, f"standalone rendering ({mode})")
        lease.start()
        with tempfile.TemporaryDirectory(prefix="studio_legacy_") as tmp:
            rendered = render_legacy_order_mp4(Path(tmp), env)
            lease.checkpoint(85, "uploading output mp4")
            if targets.get("video_put_url"):
                client.put_file(targets["video_put_url"], rendered.video_path, "video/mp4")
            if targets.get("manifest_put_url") and rendered.manifest_path.exists():
                lease.checkpoint(95, "uploading manifest")
                client.put_file(targets["manifest_put_url"], rendered.manifest_path, "application/json")
            auto_healed = list(getattr(rendered, "auto_healed", None) or [])
            qc_report = {
                "renderer": "studio_renderer_standalone",
                "width": rendered.width,
                "height": rendered.height,
                "duration_ms": rendered.duration_ms,
                "auto_healed": auto_healed,
            }
            if targets.get("report_put_url"):
                report_path = Path(tmp) / "qc_report_upload.json"
                report_path.write_text(json.dumps(qc_report, ensure_ascii=False, indent=2), encoding="utf-8")
                lease.checkpoint(97, "uploading qc report")
                client.put_file(targets["report_put_url"], report_path, "application/json")
            actual_credits = 0 if mode == "preview_animatic" else 9
            lease.stop()
            lease.checkpoint(99, "completing output mp4")
            client.complete_legacy_job(
                job_id,
                {
                    "lease_token": lease_token,
                    "worker_id": worker_id,
                    "video_storage_key": targets["video_storage_key"],
                    "manifest_storage_key": targets.get("manifest_storage_key", ""),
                    "actual_credits": actual_credits,
                    "provider_cost_usd_micros": 0,
                    "provider_name": "studio_renderer",
                    "qc_report": qc_report,
                },
            )
            print(f"[studio-renderer] completed legacy order job {job_id} ({mode})", flush=True)
    except LeaseLost as exc:
        print(f"[studio-renderer] stopped stale legacy attempt {job_id}: {exc}", file=sys.stderr, flush=True)
    except Exception as exc:
        print(f"[studio-renderer] failed legacy job {job_id}: {exc}", file=sys.stderr, flush=True)
        try:
            lease.stop()
            if not lease.lost:
                client.fail_legacy_job(job_id, worker_id, "render_error", str(exc), retryable=True, lease_token=lease_token)
        except Exception:
            pass
    finally:
        lease.stop()


def _run_scoped(process: Any, client: StudioRendererClient, worker_id: str, env: dict[str, Any]) -> None:
    with RenderControl() as control:
        def watch_shutdown() -> None:
            while not control.cancelled.wait(0.1):
                if _shutdown.is_set():
                    control.cancel("worker shutdown requested")
                    return

        watcher = threading.Thread(target=watch_shutdown, daemon=True)
        watcher.start()
        try:
            process(client, worker_id, env, control=control)
        finally:
            control.cancel("worker job ended")
            watcher.join(timeout=1.0)


def _process_project_job(client: StudioRendererClient, worker_id: str, env: dict[str, Any]) -> None:
    _run_scoped(_process_project_attempt, client, worker_id, env)


def _process_legacy_job(client: StudioRendererClient, worker_id: str, env: dict[str, Any]) -> None:
    _run_scoped(_process_legacy_attempt, client, worker_id, env)


def main() -> None:
    parser = argparse.ArgumentParser(description="Studio Hub Standalone Built-in Renderer Worker")
    parser.add_argument("--api-url", default=os.environ.get("STUDIO_API_URL", "http://127.0.0.1:18080"))
    parser.add_argument("--worker-secret", default=os.environ.get("STUDIO_WORKER_SECRET", "dev_worker_secret_change_me"))
    parser.add_argument("--capabilities", default=os.environ.get("STUDIO_RENDERER_CAPABILITIES", "studio.card,studio.compose"))
    parser.add_argument("--legacy-types", default=os.environ.get("STUDIO_LEGACY_WORKER_TYPES", "studio_renderer,channel_studio"))
    parser.add_argument("--poll-interval", type=float, default=1.0)
    args = parser.parse_args()
    _shutdown.clear()

    worker_id = f"studio-renderer-{uuid.uuid4().hex[:8]}"
    capabilities = [c.strip() for c in args.capabilities.split(",") if c.strip()]
    legacy_types = [t.strip() for t in args.legacy_types.split(",") if t.strip()]
    client = StudioRendererClient(args.api_url, args.worker_secret)

    stopping = False

    def _on_signal(_signum: int, _frame: Any) -> None:
        nonlocal stopping
        stopping = True
        _shutdown.set()

    signal.signal(signal.SIGINT, _on_signal)
    signal.signal(signal.SIGTERM, _on_signal)

    print(
        f"[studio-renderer] started worker_id={worker_id} api={args.api_url} "
        f"capabilities={capabilities} legacy_types={legacy_types}",
        flush=True,
    )

    while not stopping:
        did_work = False
        try:
            if capabilities:
                pjob = client.claim_project_job(worker_id, capabilities)
                if pjob is not None:
                    did_work = True
                    _process_project_job(client, worker_id, pjob)
            if not stopping and legacy_types:
                ljob = client.claim_legacy_job(worker_id, legacy_types)
                if ljob is not None:
                    did_work = True
                    _process_legacy_job(client, worker_id, ljob)
        except Exception as exc:
            print(f"[studio-renderer] poll warning: {exc}", file=sys.stderr, flush=True)
            time.sleep(max(2.0, args.poll_interval))
            continue

        if not did_work:
            time.sleep(args.poll_interval)

    print(f"[studio-renderer] stopped cleanly ({worker_id})", flush=True)


if __name__ == "__main__":
    main()
