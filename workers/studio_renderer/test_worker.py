from __future__ import annotations

import threading
import unittest
from pathlib import Path
from types import SimpleNamespace
from unittest.mock import Mock, patch

from workers.studio_renderer import worker


class WorkerLeaseContractTests(unittest.TestCase):
    def setUp(self) -> None:
        self.client = worker.StudioRendererClient("http://api.invalid", "test-only")
        self.client._post_json = Mock(return_value=(200, {}))
        self.client.put_file = Mock()

    def envelope(self, kind: str = "shot_render") -> dict:
        return {
            "job_id": "job-test",
            "lease_token": "attempt-original-token",
            "job_kind": kind,
            "aspect": "9:16",
            "payload": {"duration_ms": 1000, "clips": []},
            "output_targets": {
                "media_storage_key": "attempt/video.mp4", "media_put_url": "http://store/media",
                "video_storage_key": "attempt/video.mp4", "video_put_url": "http://store/video",
                "manifest_storage_key": "attempt/manifest.json", "manifest_put_url": "http://store/manifest",
            },
        }

    @staticmethod
    def rendered(directory: Path, *args, **kwargs) -> SimpleNamespace:
        video, manifest = directory / "out.mp4", directory / "manifest.json"
        video.write_bytes(b"test media")
        manifest.write_text("{}", encoding="utf-8")
        return SimpleNamespace(video_path=video, manifest_path=manifest, width=720, height=1280, duration_ms=1000)

    def assert_callbacks_fenced(self, ending: str) -> None:
        calls = self.client._post_json.call_args_list
        self.assertTrue(calls)
        for call in calls:
            path, body = call.args
            self.assertEqual(body["lease_token"], "attempt-original-token", path)
            self.assertEqual(body["worker_id"], "worker-test", path)
        self.assertTrue(calls[-1].args[0].endswith(ending))

    def test_project_and_compose_callbacks_echo_claim_token(self) -> None:
        for kind, render_name in (("shot_render", "render_shot_card_mp4"), ("project_compose", "compose_project_timeline")):
            with self.subTest(kind=kind), patch.object(worker, render_name, side_effect=self.rendered) as render:
                self.client._post_json.reset_mock()
                worker._process_project_job(self.client, "worker-test", self.envelope(kind))
                render.assert_called_once()
                self.assert_callbacks_fenced("/complete")

    def test_legacy_callbacks_echo_claim_token(self) -> None:
        with patch.object(worker, "render_legacy_order_mp4", side_effect=self.rendered):
            worker._process_legacy_job(self.client, "worker-test", self.envelope())
        self.assert_callbacks_fenced("/complete")

    def test_render_failure_reports_same_attempt_token(self) -> None:
        for process, render_name in ((worker._process_project_job, "render_shot_card_mp4"), (worker._process_legacy_job, "render_legacy_order_mp4")):
            with self.subTest(process=process.__name__), patch.object(worker, render_name, side_effect=RuntimeError("fake renderer failure")):
                self.client._post_json.reset_mock()
                process(self.client, "worker-test", self.envelope())
                self.assert_callbacks_fenced("/fail")

    def test_missing_or_blank_claim_token_never_renders(self) -> None:
        for process in (worker._process_project_job, worker._process_legacy_job):
            for token in (None, "", "   "):
                with self.subTest(process=process.__name__, token=token):
                    env = self.envelope()
                    env["lease_token"] = token
                    with self.assertRaisesRegex(ValueError, "lease_token"):
                        process(self.client, "worker-test", env)
        self.client._post_json.assert_not_called()
        self.client.put_file.assert_not_called()

    def test_claim_client_rejects_unfenced_envelope(self) -> None:
        self.client._post_json.return_value = (200, {"job_id": "missing-token"})
        with self.assertRaisesRegex(ValueError, "lease_token"):
            self.client.claim_project_job("worker", ["studio.card"])
        with self.assertRaisesRegex(ValueError, "lease_token"):
            self.client.claim_legacy_job("worker", ["studio_renderer"])

    def test_lost_lease_before_upload_suppresses_publication_and_fail(self) -> None:
        def heartbeat(path: str, body: dict, **_kwargs):
            if path.endswith("/heartbeat") and body["progress_pct"] == 85:
                raise worker.LeaseLost("stale attempt")
            return 200, {}

        self.client._post_json.side_effect = heartbeat
        with patch.object(worker, "render_shot_card_mp4", side_effect=self.rendered):
            worker._process_project_job(self.client, "worker-test", self.envelope())
        self.client.put_file.assert_not_called()
        self.assertTrue(all(call.args[0].endswith("/heartbeat") for call in self.client._post_json.call_args_list))

    def test_legacy_background_heartbeat_continues_during_render(self) -> None:
        seen = threading.Event()
        real_guard = worker._LeaseGuard

        def heartbeat(path: str, body: dict, **_kwargs):
            if body.get("progress_pct") == 50:
                seen.set()
            return 200, {}

        def render(directory: Path, env: dict):
            self.assertTrue(seen.wait(1.0), "long render was not renewed")
            return self.rendered(directory)

        self.client._post_json.side_effect = heartbeat
        with patch.object(worker, "_LeaseGuard", side_effect=lambda callback, **kwargs: real_guard(callback, interval=0.01, **kwargs)), \
                patch.object(worker, "render_legacy_order_mp4", side_effect=render):
            worker._process_legacy_job(self.client, "worker-test", self.envelope())
        self.assert_callbacks_fenced("/complete")


if __name__ == "__main__":
    unittest.main()
