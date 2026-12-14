from __future__ import annotations

import io
import json
import subprocess
import tempfile
import unittest
import urllib.request
from pathlib import Path
from unittest.mock import Mock, patch

from PIL import Image

from workers.studio_renderer import execution, renderer, worker


class _Response:
    def __init__(self, data: bytes, headers: dict | None = None) -> None:
        self.body = io.BytesIO(data)
        self.headers = headers or {}
        self.read_sizes: list[int] = []
        self.status = 200

    def __enter__(self):
        return self

    def __exit__(self, *_args):
        pass

    def read(self, count: int) -> bytes:
        self.read_sizes.append(count)
        return self.body.read(count)


class RendererSafetyTests(unittest.TestCase):
    def test_download_rejects_unsafe_scheme_and_redirect_before_network(self) -> None:
        with tempfile.TemporaryDirectory() as tmp, patch.object(renderer.urllib.request, "build_opener") as opener:
            for url in ("file:///etc/passwd", "ftp://host/file", "data:plain,test", "http://user:pass@host/file"):
                with self.subTest(url=url), self.assertRaises(ValueError):
                    renderer._download_url(url, Path(tmp) / "asset")
            opener.assert_not_called()
            redirect = renderer._HTTPOnlyRedirect()
            for target in ("file:///outside", "ftp://host/file", "http://user:pass@host/file"):
                with self.subTest(target=target), self.assertRaises(ValueError):
                    redirect.redirect_request(urllib.request.Request("https://object.test/file"), None, 302, "Found", {}, target)

    def test_download_stream_limit_removes_partial_file(self) -> None:
        with tempfile.TemporaryDirectory() as tmp, patch.dict("os.environ", {"STUDIO_RENDER_MAX_DOWNLOAD_BYTES": "8"}):
            for headers in ({}, {"Content-Length": "9"}):
                response = _Response(b"123456789", headers)
                opener = Mock()
                opener.open.return_value = response
                destination = Path(tmp) / "asset"
                with self.subTest(headers=headers), patch.object(renderer.urllib.request, "build_opener", return_value=opener):
                    with self.assertRaisesRegex(ValueError, "byte limit"):
                        renderer._download_url("https://object.test/file", destination)
                    self.assertFalse(destination.exists())
                    self.assertTrue(all(0 < size <= 64 * 1024 for size in response.read_sizes))

    def test_download_uses_bounded_reads_and_checks_job_cancellation(self) -> None:
        response = _Response(b"tiny media")
        opener = Mock()
        opener.open.return_value = response
        with tempfile.TemporaryDirectory() as tmp, patch.object(renderer.urllib.request, "build_opener", return_value=opener):
            destination = Path(tmp) / "asset"
            self.assertTrue(renderer._download_url("http://object.test/file", destination))
            self.assertEqual(destination.read_bytes(), b"tiny media")
            with execution.RenderControl(5) as control:
                control.cancel("cancel before download")
                with self.assertRaises(execution.RenderCancelled):
                    renderer._download_url("http://object.test/file", destination)
                self.assertFalse(destination.exists())

    def test_probe_and_encoder_have_separate_configured_timeouts(self) -> None:
        result = execution.ProcessResult(0, '{"streams": [], "format": {}}', "")
        with patch.object(renderer, "run_process", return_value=result) as run:
            renderer._probe_media(Path("input.mp4"))
            self.assertEqual(run.call_args.args[1], 15)
            self.assertIn("-protocol_whitelist", run.call_args.args[0])
            self.assertIn("-format_whitelist", run.call_args.args[0])
            renderer._run_ffmpeg(["output.mp4"])
            self.assertEqual(run.call_args.args[1], 120)
            renderer._run_ffmpeg(["output.mp4"], compose=True)
            self.assertEqual(run.call_args.args[1], 300)

    def test_subprocess_timeout_kills_and_reaps(self) -> None:
        process = Mock()
        process.poll.return_value = None
        with patch.object(execution.subprocess, "Popen", return_value=process), \
                patch.object(execution.time, "monotonic", side_effect=[0, 2]):
            with self.assertRaises(execution.RenderDeadlineExceeded):
                execution.run_process(["ffmpeg", "fake"], 1)
        process.kill.assert_called_once()
        process.wait.assert_called_once()

    def test_lease_cancellation_kills_registered_process_and_stops_renewal(self) -> None:
        process = Mock()
        with execution.RenderControl(5) as control:
            control.register(process)
            guard = worker._LeaseGuard(Mock(side_effect=worker.LeaseLost("expired")), control=control)
            with self.assertRaises(worker.LeaseLost):
                guard.checkpoint(20, "running")
            self.assertTrue(control.cancelled.is_set())
            self.assertTrue(guard._stop.is_set())
            process.kill.assert_called_once()

    def test_job_deadline_stops_uploads_and_reports_failure_with_original_token(self) -> None:
        client = worker.StudioRendererClient("http://api.invalid", "test-only")
        client._post_json = Mock(return_value=(200, {}))
        client.put_file = Mock()

        def exceed_deadline(*_args, **_kwargs):
            execution.current_control().cancel("job deadline exceeded", deadline=True)
            execution.check_execution()

        envelope = {"job_id": "test", "lease_token": "original", "job_kind": "shot_render", "payload": {}}
        with patch.object(worker, "render_shot_card_mp4", side_effect=exceed_deadline):
            worker._process_project_job(client, "worker", envelope)
        client.put_file.assert_not_called()
        self.assertTrue(client._post_json.call_args.args[0].endswith("/fail"))
        self.assertEqual(client._post_json.call_args.args[1]["lease_token"], "original")
        self.assertIn("deadline", client._post_json.call_args.args[1]["message"])

    def test_shutdown_cancels_active_job_before_publication(self) -> None:
        client = worker.StudioRendererClient("http://api.invalid", "test-only")
        client._post_json = Mock(return_value=(200, {}))
        client.put_file = Mock()
        process = Mock()

        def render_until_shutdown(*_args, **_kwargs):
            control = execution.current_control()
            control.register(process)
            worker._shutdown.set()
            self.assertTrue(control.cancelled.wait(1), "shutdown watcher did not cancel active job")
            control.check()

        envelope = {"job_id": "test", "lease_token": "original", "job_kind": "shot_render", "payload": {}}
        try:
            with patch.object(worker, "render_shot_card_mp4", side_effect=render_until_shutdown):
                worker._process_project_job(client, "worker", envelope)
        finally:
            worker._shutdown.clear()
        client.put_file.assert_not_called()
        process.kill.assert_called_once()
        self.assertTrue(client._post_json.call_args.args[0].endswith("/fail"))
        self.assertIn("shutdown", client._post_json.call_args.args[1]["message"])

    def test_output_upload_streams_without_worker_credentials(self) -> None:
        client = worker.StudioRendererClient("http://api.invalid", "test-only")
        transferred = bytearray()

        def upload(request, **_kwargs):
            self.assertNotIsInstance(request.data, bytes)
            self.assertIsNone(request.get_header("X-worker-secret"))
            while chunk := request.data.read(3):
                transferred.extend(chunk)
            return _Response(b"")

        opener = Mock()
        opener.open.side_effect = upload
        with tempfile.TemporaryDirectory() as tmp, patch.object(worker.urllib.request, "build_opener", return_value=opener):
            path = Path(tmp) / "out.mp4"
            path.write_bytes(b"tiny output")
            client.put_file("http://object/output", path, "video/mp4")
        self.assertEqual(transferred, b"tiny output")

    def test_image_pixels_and_probe_dimensions_are_bounded(self) -> None:
        with tempfile.TemporaryDirectory() as tmp, patch.dict("os.environ", {"STUDIO_RENDER_MAX_IMAGE_PIXELS": "4"}):
            path = Path(tmp) / "tiny.png"
            Image.new("RGB", (3, 3)).save(path)
            with self.assertRaisesRegex(ValueError, "pixel limit"):
                renderer._safe_image(path)
            result = execution.ProcessResult(0, '{"streams":[{"codec_type":"video","width":3,"height":3}]}', "")
            with patch.object(renderer, "run_process", return_value=result), self.assertRaisesRegex(ValueError, "pixel limit"):
                renderer._probe_media(path)

    def test_card_output_path_cannot_escape(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            for name in ("../outside.mp4", "..\\outside.mp4", "/outside.mp4", "clip.mp4:stream"):
                with self.subTest(name=name), self.assertRaises(ValueError):
                    renderer.render_shot_card_mp4(Path(tmp), aspect="9:16", duration_ms=1000, title="", prompt="", output_name=name)


class TimelineContractTests(unittest.TestCase):
    def test_plan_rejects_invalid_inputs_and_bounds_track_duration(self) -> None:
        base = {"track": "video", "duration_ms": 2000}
        cases = [[], [{"track": "voice", "duration_ms": 500}], [base] * 129,
                 [base, {"track": "video", "start_ms": 1000, "duration_ms": 1000}],
                 [base, {"track": "voice", "start_ms": 2000, "duration_ms": 500}],
                 [{**base, "duration_ms": 60001}], [{**base, "start_ms": 600000}],
                 [{**base, "position": "10:evil"}], [{**base, "volume": float("nan")}]]
        for clips in cases:
            with self.subTest(clips=str(clips)[:100]), self.assertRaises(ValueError):
                renderer._timeline_plan(clips)
        plan, total = renderer._timeline_plan([base, {"track": "voice", "duration_ms": 5000, "start_ms": 500}])
        self.assertEqual(total, 2000)
        self.assertEqual(plan[1]["duration_ms"], 1500)
        self.assertEqual(plan[1]["requested_duration_ms"], 5000)

    def test_four_track_graph_accepts_audio_only_and_safe_numeric_paths(self) -> None:
        calls: list[tuple[list[str], bool]] = []

        def encode(args: list[str], *, compose: bool = False) -> None:
            calls.append((args, compose))
            Path(args[-1]).write_bytes(b"mock encoded media")

        def download(_url: str, destination: Path) -> bool:
            destination.write_bytes(b"mock source")
            return True

        def probe(path: Path) -> dict:
            if path.name == "master.mp4":
                return {"format": {"duration": "2.005"}, "streams": [{"codec_type": "video"}, {"codec_type": "audio"}]}
            if path.parent.name in ("seg_001", "seg_002"):
                return {"streams": [{"codec_type": "audio"}]}
            return {"streams": [{"codec_type": "video", "width": 720, "height": 1280}], "format": {"format_name": "mov"}}

        clips = [
            {"shot_key": "x/../../outside", "track": "video", "duration_ms": 2000, "storage_key": "video"},
            {"track": "voice", "start_ms": 500, "duration_ms": 5000, "volume": 0.5, "storage_key": "voice"},
            {"track": "sfx", "start_ms": 1000, "duration_ms": 500, "volume": 0.25, "storage_key": "sfx"},
            {"track": "overlay", "start_ms": 250, "duration_ms": 750, "text": "Safe transparent overlay", "position": "top-right", "opacity": 0.5},
        ]
        with tempfile.TemporaryDirectory() as tmp, patch.object(renderer, "_run_ffmpeg", side_effect=encode), \
                patch.object(renderer, "_download_url", side_effect=download), patch.object(renderer, "_probe_media", side_effect=probe):
            output = renderer.compose_project_timeline(Path(tmp), project_title="test", pack_slug="test", aspect="9:16", clips=clips,
                                                       asset_urls={key: "http://object/" + key for key in ("video", "voice", "sfx")})
            manifest = json.loads(output.manifest_path.read_text(encoding="utf-8"))
            self.assertEqual(output.duration_ms, 2005)
            self.assertEqual(manifest["total_duration_ms"], 2005)
            self.assertEqual({track["track"] for track in manifest["tracks"]}, {"video", "voice", "sfx", "overlay"})
            self.assertEqual(manifest["tracks"][1]["duration_ms"], 1500)
            self.assertTrue((Path(tmp) / "seg_000" / "source.media").exists())
            self.assertFalse((Path(tmp).parent / "outside").exists())
        graphs = [args[args.index("-filter_complex") + 1] for args, _ in calls if "-filter_complex" in args]
        self.assertIn("concat=n=1:v=1:a=1", graphs[0])
        self.assertIn("aresample=48000,atrim=duration=2.000,asetpts=PTS-STARTPTS", graphs[0])
        self.assertFalse(any("copy" in args for args, _ in calls))
        graph = graphs[-1]
        for fragment in ("adelay=500:all=1", "adelay=1000:all=1", "volume=0.500000", "amix=inputs=3", "colorchannelmixer=aa=0.500000", "overlay=x=main_w-overlay_w-20:y=20"):
            self.assertIn(fragment, graph)
        self.assertTrue(all("x/../../outside" not in arg for args, _ in calls for arg in args))

    def test_supplied_bad_media_never_becomes_a_standin(self) -> None:
        with tempfile.TemporaryDirectory() as tmp, patch.object(renderer, "render_shot_card_mp4") as card, \
                patch.object(renderer, "_download_url", side_effect=lambda _url, path: path.write_bytes(b"invalid")), \
                patch.object(renderer, "_probe_media", return_value={}):
            with self.assertRaisesRegex(ValueError, "no decodable"):
                renderer.compose_project_timeline(Path(tmp), project_title="", pack_slug="", aspect="9:16",
                                                   clips=[{"track": "video", "duration_ms": 1000, "storage_key": "bad"}],
                                                   asset_urls={"bad": "http://object/bad"})
            card.assert_not_called()


if __name__ == "__main__":
    unittest.main()
