from __future__ import annotations

import array
import json
import math
import os
import shutil
import tempfile
import time
import unittest
import wave
from pathlib import Path
from unittest.mock import Mock, patch

from PIL import Image, ImageDraw

from workers.studio_renderer import renderer, self_heal, worker


def _write_wav(path: Path, *, sample_rate: int, channels: int, duration_sec: float, freq_hz: float = 880.0) -> None:
    frame_count = int(sample_rate * duration_sec)
    samples = array.array("h")
    for idx in range(frame_count):
        val = int(10000 * math.sin(2.0 * math.pi * freq_hz * idx / sample_rate))
        for _ in range(channels):
            samples.append(val)
    with wave.open(str(path), "wb") as out:
        out.setparams((channels, 2, sample_rate, frame_count, "NONE", "not compressed"))
        out.writeframes(samples.tobytes())


def _wav_rms(path: Path, start_sec: float, end_sec: float) -> float:
    with wave.open(str(path), "rb") as audio:
        rate = audio.getframerate()
        channels = audio.getnchannels()
        values = array.array("h", audio.readframes(audio.getnframes()))
    start_idx = int(start_sec * rate) * channels
    end_idx = int(end_sec * rate) * channels
    section = values[start_idx:end_idx]
    if not section:
        return 0.0
    return math.sqrt(sum(v * v for v in section) / len(section))


class SelfHealUnitTests(unittest.TestCase):
    def test_inspect_media_detects_odd_dimensions_and_enforces_caps_before_padding(self) -> None:
        odd_portrait = self_heal.inspect_media_info(
            {"streams": [{"codec_type": "video", "width": 1079, "height": 1920}]}
        )
        self.assertTrue(odd_portrait.needs_even_pad)
        self.assertEqual((odd_portrait.even_width, odd_portrait.even_height), (1080, 1920))

        odd_both = self_heal.inspect_media_info(
            {"streams": [{"codec_type": "video", "width": 127, "height": 129}]}
        )
        self.assertTrue(odd_both.needs_even_pad)
        self.assertEqual((odd_both.even_width, odd_both.even_height), (128, 130))

        even_video = self_heal.inspect_media_info(
            {"streams": [{"codec_type": "video", "width": 720, "height": 1280}]}
        )
        self.assertFalse(even_video.needs_even_pad)
        self.assertEqual((even_video.even_width, even_video.even_height), (720, 1280))

        # Pixel bomb rejected BEFORE padding.
        with self.assertRaisesRegex(ValueError, "pixel limit"):
            self_heal.inspect_media_info(
                {"streams": [{"codec_type": "video", "width": 4001, "height": 4001}]}
            )
        # Amplification edge case: 1x16_000_000 padded -> 2x16_000_000 exceeds cap.
        with self.assertRaisesRegex(ValueError, "pixel limit"):
            self_heal.inspect_media_info(
                {"streams": [{"codec_type": "video", "width": 1, "height": 16_000_000}]}
            )
        # Corrupt zero/negative dimensions rejected.
        for bad_w, bad_h in ((0, 100), (100, 0), (-1, 100)):
            with self.subTest(bad=(bad_w, bad_h)), self.assertRaisesRegex(ValueError, "pixel limit"):
                self_heal.inspect_media_info(
                    {"streams": [{"codec_type": "video", "width": bad_w, "height": bad_h}]}
                )

    def test_pad_image_even_preserves_aspect_and_enforces_pixel_cap(self) -> None:
        img = Image.new("RGBA", (127, 129), (10, 20, 30, 255))
        img.putpixel((126, 128), (250, 200, 150, 255))
        padded, did_pad, orig_dim, even_dim = self_heal.pad_image_even(img, fill=(11, 13, 20, 255))
        self.assertTrue(did_pad)
        self.assertEqual(orig_dim, (127, 129))
        self.assertEqual(even_dim, (128, 130))
        self.assertEqual(padded.size, (128, 130))
        # Original pixels preserved at exact coordinates (no stretching).
        self.assertEqual(padded.getpixel((126, 128)), (250, 200, 150, 255))
        self.assertEqual(padded.getpixel((127, 129)), (11, 13, 20, 255))

        same, did_pad_again, _, _ = self_heal.pad_image_even(padded)
        self.assertFalse(did_pad_again)
        self.assertEqual(same.size, (128, 130))

        # Pixel cap enforced before padding.
        with patch.dict("os.environ", {"STUDIO_RENDER_MAX_IMAGE_PIXELS": "100"}):
            with self.assertRaisesRegex(ValueError, "pixel limit"):
                self_heal.pad_image_even(Image.new("RGBA", (11, 11)))

    def test_inspect_media_detects_audio_normalization_and_enforces_audio_caps(self) -> None:
        for sr, ch, layout, expected in (
            ("22050", 1, "mono", True),
            ("44100", 2, "stereo", True),
            ("48000", 1, "mono", True),
            ("48000", 6, "5.1", True),
            ("48000", 2, "stereo", False),
            (None, None, None, False),
        ):
            stream = {"codec_type": "audio"}
            if sr is not None:
                stream["sample_rate"] = sr
            if ch is not None:
                stream["channels"] = ch
            if layout is not None:
                stream["channel_layout"] = layout
            with self.subTest(stream=stream):
                insp = self_heal.inspect_media_info({"streams": [stream]})
                self.assertTrue(insp.has_audio)
                self.assertEqual(insp.needs_audio_normalize, expected)

        for bad_stream in (
            {"codec_type": "audio", "channels": 16, "sample_rate": "48000"},
            {"codec_type": "audio", "channels": 2, "sample_rate": "384000"},
            {"codec_type": "audio", "channels": 0, "sample_rate": "48000"},
            {"codec_type": "audio", "channels": 2, "sample_rate": "0"},
        ):
            with self.subTest(bad_stream=bad_stream), self.assertRaisesRegex(ValueError, "audio stream"):
                self_heal.inspect_media_info({"streams": [bad_stream]})

    def test_bounded_silence_enforces_clip_duration_caps(self) -> None:
        args = self_heal.build_bounded_silence_input(2.5)
        self.assertEqual(args, ["-f", "lavfi", "-t", "2.500", "-i", "anullsrc=r=48000:cl=stereo"])
        for bad in (0.0, -1.0, float("nan"), float("inf"), 60.5, 65.0):
            with self.subTest(bad=bad), self.assertRaisesRegex(ValueError, "duration limit"):
                self_heal.build_bounded_silence_input(bad)

        # Timeline gap cap override allows > 60s up to max_seconds (600s) while still rejecting > 600s.
        gap_args = self_heal.build_bounded_silence_input(65.0, max_seconds=600.0)
        self.assertEqual(gap_args, ["-f", "lavfi", "-t", "65.000", "-i", "anullsrc=r=48000:cl=stereo"])
        with self.assertRaisesRegex(ValueError, "duration limit"):
            self_heal.build_bounded_silence_input(601.0, max_seconds=600.0)
        for bad_max in (0, -5.0, float("nan"), float("inf"), True):
            with self.subTest(bad_max=bad_max), self.assertRaisesRegex(ValueError, "max_seconds"):
                self_heal.build_bounded_silence_input(5.0, max_seconds=bad_max)

        # _blank_segment uses STUDIO_RENDER_MAX_TIMELINE_SECONDS so 65s gaps succeed and 601s gaps fail fast.
        calls: list[list[str]] = []
        with tempfile.TemporaryDirectory() as tmp, patch.object(
            renderer, "_run_ffmpeg", side_effect=lambda ffmpeg_args, **_kw: calls.append(ffmpeg_args)
        ):
            renderer._blank_segment(Path(tmp) / "gap_65s.mp4", 720, 1280, 65_000)
            self.assertEqual(len(calls), 1)
            self.assertIn("anullsrc=r=48000:cl=stereo", calls[0])
            self.assertIn("65.000", calls[0])
            with self.assertRaisesRegex(ValueError, "duration limit"):
                renderer._blank_segment(Path(tmp) / "gap_601s.mp4", 720, 1280, 601_000)

    def test_badge_clamps_wide_cjk_under_28_chars_and_keeps_short_badge_clean(self) -> None:
        cjk_badge_24 = "中文測試標題徽章超寬內容範例測試文字自動截斷保護"
        self.assertEqual(len(cjk_badge_24), 24)
        self.assertLessEqual(len(cjk_badge_24), 28)

        with tempfile.TemporaryDirectory() as tmp:
            work = Path(tmp)
            # 1. Clean short badges (ASCII & short CJK) produce zero auto_healed entries.
            for idx, short_badge in enumerate(("STUDIO CARD", "STUDIO PREVIEW", "中文徽章")):
                heals = self_heal.AutoHealCollector()
                renderer.render_card_png(
                    work / f"short_{idx}.png",
                    aspect="9:16",
                    title="01 測試鏡頭",
                    prompt="簡短內容",
                    badge=short_badge,
                    auto_healed=heals,
                )
                self.assertEqual(heals.to_list(), [], f"unexpected heal for clean badge {short_badge!r}")

            # 2. 24-char CJK badge (<= 28 chars) exceeds pill_w and triggers CLAMP_OVERLONG_CAPTION,
            #    fitting cleanly inside pill_w across aspects.
            orig_text = ImageDraw.ImageDraw.text
            for aspect in ("9:16", "16:9"):
                with self.subTest(aspect=aspect):
                    heals = self_heal.AutoHealCollector()
                    drawn_texts: list[tuple[str, object]] = []

                    def spy_text(
                        draw_self: ImageDraw.ImageDraw,
                        xy: tuple[float, float],
                        text: str,
                        *args: object,
                        **kwargs: object,
                    ) -> None:
                        drawn_texts.append((text, kwargs.get("font")))
                        return orig_text(draw_self, xy, text, *args, **kwargs)

                    with patch.object(ImageDraw.ImageDraw, "text", new=spy_text):
                        w, _h = renderer.render_card_png(
                            work / f"cjk_badge_{aspect.replace(':', 'x')}.png",
                            aspect=aspect,
                            title="01 測試鏡頭",
                            prompt="簡短內容",
                            badge=cjk_badge_24,
                            auto_healed=heals,
                        )
                    self.assertEqual(
                        [(e["code"], e["target"]) for e in heals.to_list()],
                        [(self_heal.REPAIR_CLAMP_OVERLONG_CAPTION, "badge")],
                    )
                    self.assertTrue(drawn_texts)
                    badge_drawn, badge_font = drawn_texts[0]
                    scale = w / 720.0
                    pad = max(36, w // 14)
                    inner_w = w - 2 * (pad + 34)
                    pill_w = min(inner_w, int(240 * scale))
                    bbox = ImageDraw.Draw(Image.new("RGB", (w, 100))).textbbox((0, 0), badge_drawn, font=badge_font)
                    self.assertLessEqual(16 + bbox[2], pill_w)

    def test_clamp_overlong_caption_wraps_cjk_ascii_scales_font_and_bounds_adversarial_text(self) -> None:
        # 1. Normal short caption -> zero repair.
        short = self_heal.clamp_caption(
            "Studio Hub 中文測試標題",
            load_font=renderer._load_font,
            max_width_px=550,
            max_height_px=120,
            base_font_px=34,
            min_font_px=16,
            base_max_lines=1,
            hard_max_lines=2,
        )
        self.assertFalse(short.healed)
        self.assertFalse(short.truncated)
        self.assertEqual(short.font_px, 34)
        self.assertEqual(len(short.lines), 1)

        # 2. Moderately overlong CJK + ASCII caption -> wraps & scales down without truncation.
        medium_text = "跨平台統一短片配方 StudioHub deterministic self-healing media normalization pipeline 確保輸出穩定"
        medium = self_heal.clamp_caption(
            medium_text,
            load_font=renderer._load_font,
            max_width_px=520,
            max_height_px=110,
            base_font_px=28,
            min_font_px=14,
            base_max_lines=2,
            hard_max_lines=4,
        )
        self.assertTrue(medium.healed)
        self.assertFalse(medium.truncated)
        self.assertLess(medium.font_px, 28)
        self.assertGreaterEqual(medium.font_px, 14)
        self.assertLessEqual(len(medium.lines) * medium.line_height_px, 110)
        font_med = renderer._load_font(medium.font_px)
        for line in medium.lines:
            self.assertLessEqual(self_heal._measure_text(line, font_med, medium.font_px), 520.5)

        # 3. Very long caption -> clamps at min_font_px with clean ellipsis.
        huge_text = ("這是超長測試字幕加上 English words 與數字 2026 " * 30).strip()
        huge = self_heal.clamp_caption(
            huge_text,
            load_font=renderer._load_font,
            max_width_px=500,
            max_height_px=80,
            base_font_px=26,
            min_font_px=14,
            base_max_lines=2,
            hard_max_lines=4,
        )
        self.assertTrue(huge.healed)
        self.assertTrue(huge.truncated)
        self.assertEqual(huge.font_px, 14)
        self.assertTrue(huge.lines[-1].endswith("..."))
        font_min = renderer._load_font(huge.font_px)
        for line in huge.lines:
            self.assertLessEqual(self_heal._measure_text(line, font_min, huge.font_px), 500.5)

        # 4. Unbroken ASCII token -> splits cleanly within max_width_px.
        unbroken = self_heal.clamp_caption(
            "SUPERLONGTOKEN" * 20,
            load_font=renderer._load_font,
            max_width_px=300,
            max_height_px=90,
            base_font_px=24,
            min_font_px=14,
            base_max_lines=2,
            hard_max_lines=4,
        )
        self.assertTrue(unbroken.healed)
        font_unb = renderer._load_font(unbroken.font_px)
        for line in unbroken.lines:
            self.assertLessEqual(self_heal._measure_text(line, font_unb, unbroken.font_px), 300.5)

        # 5. Adversarial 100k-char payload finishes fast without OOM/timeout.
        started = time.monotonic()
        bomb = self_heal.clamp_caption(
            "爆量字幕測試 OVERLONG_CAPTION_STRESS " * 4000,
            load_font=renderer._load_font,
            max_width_px=500,
            max_height_px=90,
            base_font_px=26,
            min_font_px=14,
            base_max_lines=2,
            hard_max_lines=4,
        )
        elapsed = time.monotonic() - started
        self.assertLess(elapsed, 0.5)
        self.assertTrue(bomb.healed)
        self.assertTrue(bomb.truncated)
        self.assertTrue(bomb.lines[-1].endswith("..."))

    def test_shot_card_clean_and_repaired_auto_healed_schema(self) -> None:
        def fake_ffmpeg(args: list[str], *, compose: bool = False) -> None:
            Path(args[-1]).write_bytes(b"mock mp4")

        with tempfile.TemporaryDirectory() as tmp, patch.object(renderer, "_run_ffmpeg", side_effect=fake_ffmpeg):
            work = Path(tmp)
            # Clean shot card -> auto_healed == []
            clean = renderer.render_shot_card_mp4(
                work / "clean",
                aspect="9:16",
                duration_ms=1000,
                title="01 測試鏡頭",
                prompt="乾淨簡短提示詞",
                narration="簡短字幕。",
            )
            self.assertEqual(clean.auto_healed, [])
            clean_manifest = json.loads(clean.manifest_path.read_text(encoding="utf-8"))
            clean_qc = json.loads(clean.qc_report_path.read_text(encoding="utf-8"))
            self.assertEqual(clean_manifest["auto_healed"], [])
            self.assertEqual(clean_qc["auto_healed"], [])

            # Odd ref image + overlong captions -> structured auto_healed entries in BOTH manifest & qc_report.
            odd_ref = work / "odd_ref.png"
            Image.new("RGB", (127, 129), (40, 80, 120)).save(odd_ref, "PNG")

            def fake_download(_url: str, dest: Path) -> bool:
                shutil.copyfile(odd_ref, dest)
                return True

            with patch.object(renderer, "_download_url", side_effect=fake_download):
                repaired = renderer.render_shot_card_mp4(
                    work / "repaired",
                    aspect="9:16",
                    duration_ms=1000,
                    title="超長標題測試 " * 12,
                    prompt="這是非常非常長的主視覺提示詞加上 English description " * 25,
                    narration="這是超過安全字幕上限的旁白測試文字再加上英文內容 " * 18,
                    badge="OVERLONG STUDIO BADGE LABEL EXCEEDING SAFE WIDTH " * 3,
                    ref_image_url="http://object.test/odd_ref.png",
                )
            manifest = json.loads(repaired.manifest_path.read_text(encoding="utf-8"))
            qc_report = json.loads(repaired.qc_report_path.read_text(encoding="utf-8"))
            self.assertEqual(manifest["auto_healed"], repaired.auto_healed)
            self.assertEqual(qc_report["auto_healed"], repaired.auto_healed)
            codes_by_target = {(e["code"], e["target"]) for e in repaired.auto_healed}
            self.assertIn((self_heal.REPAIR_PAD_EVEN_DIMENSIONS, "ref_image"), codes_by_target)
            self.assertIn((self_heal.REPAIR_CLAMP_OVERLONG_CAPTION, "title"), codes_by_target)
            self.assertIn((self_heal.REPAIR_CLAMP_OVERLONG_CAPTION, "prompt"), codes_by_target)
            self.assertIn((self_heal.REPAIR_CLAMP_OVERLONG_CAPTION, "narration"), codes_by_target)
            self.assertIn((self_heal.REPAIR_CLAMP_OVERLONG_CAPTION, "badge"), codes_by_target)
            for entry in repaired.auto_healed:
                self.assertEqual(set(entry.keys()), {"code", "target", "detail"})
                self.assertTrue(entry["detail"].strip())

    def test_compose_mocked_filters_and_all_four_repair_codes(self) -> None:
        calls: list[list[str]] = []

        def fake_ffmpeg(args: list[str], *, compose: bool = False) -> None:
            calls.append(args)
            Path(args[-1]).write_bytes(b"mock mp4")

        def fake_download(_url: str, dest: Path) -> bool:
            dest.write_bytes(b"mock media bytes")
            return True

        def fake_probe(path: Path) -> dict:
            if path.name == "master.mp4":
                return {
                    "format": {"duration": "3.000"},
                    "streams": [
                        {"codec_type": "video", "width": 720, "height": 1280, "pix_fmt": "yuv420p"},
                        {"codec_type": "audio", "sample_rate": "48000", "channels": 2, "channel_layout": "stereo"},
                    ],
                }
            if path.parent.name == "seg_000":
                return {
                    "format": {"format_name": "mov"},
                    "streams": [{"codec_type": "video", "width": 1079, "height": 1920}],
                }
            if path.parent.name == "seg_001":
                return {
                    "format": {"format_name": "mov"},
                    "streams": [
                        {"codec_type": "video", "width": 720, "height": 1280},
                        {"codec_type": "audio", "sample_rate": "22050", "channels": 1, "channel_layout": "mono"},
                    ],
                }
            if path.parent.name == "seg_002":
                return {
                    "format": {"format_name": "wav"},
                    "streams": [{"codec_type": "audio", "sample_rate": "22050", "channels": 1, "channel_layout": "mono"}],
                }
            return {"streams": []}

        clips = [
            {"track": "video", "duration_ms": 1500, "storage_key": "odd_silent"},
            {"track": "video", "duration_ms": 1500, "storage_key": "even_22k_mono"},
            {"track": "voice", "start_ms": 200, "duration_ms": 1000, "storage_key": "voice_22k"},
            {"track": "overlay", "start_ms": 100, "duration_ms": 1000, "text": "超長覆蓋字幕測試 OVERLONG OVERLAY " * 30},
        ]
        with tempfile.TemporaryDirectory() as tmp, patch.object(renderer, "_run_ffmpeg", side_effect=fake_ffmpeg), \
                patch.object(renderer, "_download_url", side_effect=fake_download), \
                patch.object(renderer, "_probe_media", side_effect=fake_probe):
            out = renderer.compose_project_timeline(
                Path(tmp),
                project_title="Self Heal Compose",
                pack_slug="ad-short",
                aspect="9:16",
                clips=clips,
                asset_urls={k: f"http://object.test/{k}" for k in ("odd_silent", "even_22k_mono", "voice_22k")},
            )
            manifest = json.loads(out.manifest_path.read_text(encoding="utf-8"))
            qc_report = json.loads(out.qc_report_path.read_text(encoding="utf-8"))
            # Overlay PNG dimensions must be even.
            with Image.open(Path(tmp) / "seg_003" / "overlay.png") as ov_img:
                self.assertEqual(ov_img.width % 2, 0)
                self.assertEqual(ov_img.height % 2, 0)

        self.assertEqual(manifest["auto_healed"], out.auto_healed)
        self.assertEqual(qc_report["auto_healed"], out.auto_healed)
        pairs = {(e["code"], e["target"]) for e in out.auto_healed}
        self.assertEqual(
            pairs,
            {
                (self_heal.REPAIR_PAD_EVEN_DIMENSIONS, "video[0]"),
                (self_heal.REPAIR_INJECT_BOUNDED_SILENCE, "video[0]"),
                (self_heal.REPAIR_NORMALIZE_AUDIO_48K_STEREO, "video[1]"),
                (self_heal.REPAIR_NORMALIZE_AUDIO_48K_STEREO, "voice[2]"),
                (self_heal.REPAIR_CLAMP_OVERLONG_CAPTION, "overlay[3]:text"),
            },
        )
        # Verify exact FFmpeg repair filter fragments.
        seg0_call = calls[0]
        self.assertIn("pad=ceil(iw/2)*2:ceil(ih/2)*2", seg0_call[seg0_call.index("-vf") + 1])
        self.assertIn("anullsrc=r=48000:cl=stereo", seg0_call)
        seg1_call = calls[1]
        self.assertNotIn("pad=ceil(iw/2)*2:ceil(ih/2)*2", seg1_call[seg1_call.index("-vf") + 1])
        self.assertIn("aresample=48000,aformat=sample_fmts=fltp:channel_layouts=stereo", seg1_call[seg1_call.index("-af") + 1])
        final_graph = calls[-1][calls[-1].index("-filter_complex") + 1]
        self.assertIn("aresample=48000,aformat=sample_fmts=fltp:channel_layouts=stereo", final_graph)

    def test_legacy_and_worker_propagate_auto_healed_into_qc_report_and_result(self) -> None:
        client = worker.StudioRendererClient("http://api.invalid", "test-only")
        client._post_json = Mock(return_value=(200, {}))
        uploaded_payloads: dict[str, bytes] = {}

        def fake_put(url: str, file_path: Path, _ctype: str) -> None:
            uploaded_payloads[url] = file_path.read_bytes()

        client.put_file = Mock(side_effect=fake_put)

        def fake_ffmpeg(args: list[str], *, compose: bool = False) -> None:
            Path(args[-1]).write_bytes(b"mock mp4")

        def fake_probe(path: Path) -> dict:
            if path.name == "master.mp4":
                return {"format": {"duration": "7.500"}, "streams": [{"codec_type": "video"}, {"codec_type": "audio"}]}
            return {
                "format": {"format_name": "mov", "duration": "2.500"},
                "streams": [
                    {"codec_type": "video", "width": 1280, "height": 720},
                    {"codec_type": "audio", "sample_rate": "48000", "channels": 2, "channel_layout": "stereo"},
                ],
            }

        legacy_env = {
            "job_id": "legacy-heal-1",
            "lease_token": "tok-1",
            "aspect": "16:9",
            "line_slug": "yt-explainer-v1",
            "mode": "preview_animatic",
            "inputs": {
                "title": "超長模板標題測試 " * 15,
                "script_or_topic": "這是一段沒有句號的超長腳本內容加上 English narrative text " * 25,
            },
            "output_targets": {
                "video_storage_key": "k/video.mp4",
                "video_put_url": "http://store/video",
                "manifest_storage_key": "k/manifest.json",
                "manifest_put_url": "http://store/manifest",
                "report_storage_key": "k/qc_report.json",
                "report_put_url": "http://store/qc_report",
            },
        }
        with patch.object(renderer, "_run_ffmpeg", side_effect=fake_ffmpeg), \
                patch.object(renderer, "_probe_media", side_effect=fake_probe):
            worker._process_legacy_job(client, "worker-heal", legacy_env)

        complete_path, complete_body = client._post_json.call_args_list[-1].args
        self.assertTrue(complete_path.endswith("/complete"))
        qc_report = complete_body["qc_report"]
        self.assertTrue(any(e["code"] == self_heal.REPAIR_CLAMP_OVERLONG_CAPTION for e in qc_report["auto_healed"]))
        uploaded_manifest = json.loads(uploaded_payloads["http://store/manifest"].decode("utf-8"))
        uploaded_qc = json.loads(uploaded_payloads["http://store/qc_report"].decode("utf-8"))
        self.assertEqual(uploaded_manifest["auto_healed"], qc_report["auto_healed"])
        self.assertEqual(uploaded_qc["auto_healed"], qc_report["auto_healed"])

        # Project shot_render job propagates auto_healed into complete_project_job result + qc_report.
        client._post_json.reset_mock()
        proj_env = {
            "job_id": "proj-heal-1",
            "lease_token": "tok-2",
            "job_kind": "shot_render",
            "aspect": "9:16",
            "payload": {
                "duration_ms": 1000,
                "shot_title": "超長鏡頭標題測試 " * 12,
                "prompt": "簡短內容",
            },
            "output_targets": {
                "media_storage_key": "p/shot.mp4",
                "media_put_url": "http://store/p_media",
                "manifest_storage_key": "p/manifest.json",
                "manifest_put_url": "http://store/p_manifest",
            },
        }
        with patch.object(renderer, "_run_ffmpeg", side_effect=fake_ffmpeg):
            worker._process_project_job(client, "worker-heal", proj_env)

        proj_path, proj_body = client._post_json.call_args_list[-1].args
        self.assertTrue(proj_path.endswith("/complete"))
        self.assertTrue(any(e["code"] == self_heal.REPAIR_CLAMP_OVERLONG_CAPTION for e in proj_body["result"]["auto_healed"]))
        self.assertEqual(proj_body["result"]["qc_report"]["auto_healed"], proj_body["result"]["auto_healed"])

    def test_corrupt_empty_missing_and_pixel_bomb_inputs_fail_fast(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            work = Path(tmp)
            # 1. 0-byte image fails fast.
            zero_img = work / "zero.png"
            zero_img.write_bytes(b"")
            with self.assertRaisesRegex(ValueError, "empty"):
                renderer._safe_image(zero_img)
            with self.assertRaisesRegex(ValueError, "empty"):
                renderer._probe_media(zero_img)

            # 2. Missing reference image fails fast.
            with self.assertRaises(FileNotFoundError):
                renderer.render_card_png(
                    work / "card.png",
                    aspect="9:16",
                    title="t",
                    prompt="p",
                    ref_image_path=work / "does_not_exist.png",
                )

            # 3. Garbage & truncated PNG fail fast.
            garbage = work / "garbage.png"
            garbage.write_bytes(b"not a png at all")
            with self.assertRaises(Exception):
                renderer._safe_image(garbage)

            valid_png = work / "valid.png"
            Image.new("RGB", (64, 64), (10, 20, 30)).save(valid_png, "PNG")
            trunc_png = work / "trunc.png"
            trunc_png.write_bytes(valid_png.read_bytes()[:45])
            with self.assertRaises(OSError):
                renderer._safe_image(trunc_png)

            # 4. 0-byte media download fails fast in compose.
            def write_empty(_url: str, dest: Path) -> bool:
                dest.write_bytes(b"")
                return True

            with patch.object(renderer, "_download_url", side_effect=write_empty):
                with self.assertRaisesRegex(ValueError, "empty"):
                    renderer.compose_project_timeline(
                        work / "c_empty",
                        project_title="t",
                        pack_slug="p",
                        aspect="9:16",
                        clips=[{"track": "video", "duration_ms": 1000, "storage_key": "z"}],
                        asset_urls={"z": "http://object.test/z"},
                    )

            # 5. Odd-dimension pixel bomb rejected BEFORE padding.
            odd_big = work / "odd_big.png"
            Image.new("RGB", (127, 129), (1, 2, 3)).save(odd_big, "PNG")
            with patch.dict("os.environ", {"STUDIO_RENDER_MAX_IMAGE_PIXELS": "1000"}):
                with self.assertRaisesRegex(ValueError, "pixel limit"):
                    renderer.render_card_png(
                        work / "card_bomb.png",
                        aspect="9:16",
                        title="t",
                        prompt="p",
                        ref_image_path=odd_big,
                    )

            # 6. Disallowed protocols still fail fast.
            for url in ("file:///etc/passwd", "rtsp://host/live", "ftp://host/file.mp4"):
                with self.subTest(url=url), self.assertRaises(ValueError):
                    renderer._download_url(url, work / "bad_proto")


@unittest.skipUnless(os.environ.get("STUDIO_RENDER_SMOKE") == "1", "real FFmpeg self-healing tests require STUDIO_RENDER_SMOKE=1")
class SelfHealRealFFmpegRegressionTests(unittest.TestCase):
    def test_real_odd_dimension_image_and_mp4_repair_to_yuv420p(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            work = Path(tmp)
            odd_png = work / "odd_127x129.png"
            Image.new("RGB", (127, 129), (30, 140, 220)).save(odd_png, "PNG")

            odd_mp4 = work / "odd_127x129.mp4"
            # FFmpeg 6 rounds the color source down to even dimensions before
            # encoding unless we select a full-resolution pixel format here.
            renderer._run_ffmpeg([
                "-f", "lavfi", "-i", "color=c=#22AA66:s=127x129:r=30:d=1,format=yuv444p",
                "-an", "-c:v", "libx264", "-preset", "ultrafast", "-pix_fmt", "yuv444p",
                str(odd_mp4),
            ])
            source = next(s for s in renderer._probe_media(odd_mp4)["streams"] if s["codec_type"] == "video")
            self.assertEqual((source["width"], source["height"]), (127, 129))

            odd_overlay = work / "odd_overlay.png"
            Image.new("RGBA", (63, 65), (240, 40, 40, 255)).save(odd_overlay, "PNG")

            sources = {"odd_png": odd_png, "odd_mp4": odd_mp4, "odd_overlay": odd_overlay}

            def local_download(url: str, dest: Path) -> bool:
                shutil.copyfile(sources[url.rsplit("/", 1)[-1]], dest)
                return True

            # 1. shot_render with odd ref_image_url.
            with patch.object(renderer, "_download_url", side_effect=local_download):
                card_out = renderer.render_shot_card_mp4(
                    work / "shot_odd",
                    aspect="9:16",
                    duration_ms=1000,
                    title="奇數圖片測試",
                    prompt="自動偶數補邊",
                    ref_image_url="http://object.test/odd_png",
                )
            card_info = renderer._probe_media(card_out.video_path)
            card_v = [s for s in card_info["streams"] if s["codec_type"] == "video"][0]
            self.assertEqual(card_v["pix_fmt"], "yuv420p")
            self.assertEqual(card_v["width"] % 2, 0)
            self.assertEqual(card_v["height"] % 2, 0)
            card_manifest = json.loads(card_out.manifest_path.read_text(encoding="utf-8"))
            card_qc = json.loads(card_out.qc_report_path.read_text(encoding="utf-8"))
            self.assertEqual(card_manifest["auto_healed"], card_qc["auto_healed"])
            self.assertTrue(any(e["code"] == self_heal.REPAIR_PAD_EVEN_DIMENSIONS and e["target"] == "ref_image" for e in card_manifest["auto_healed"]))

            # 2. project_compose with odd MP4 + odd PNG + odd PNG overlay + odd MP4 video overlay.
            clips = [
                {"track": "video", "duration_ms": 1000, "storage_key": "odd_mp4"},
                {"track": "video", "duration_ms": 1000, "storage_key": "odd_png"},
                {"track": "overlay", "start_ms": 100, "duration_ms": 800, "position": "top-left", "storage_key": "odd_overlay"},
                {"track": "overlay", "start_ms": 1100, "duration_ms": 800, "position": "bottom-right", "opacity": 0.8, "storage_key": "odd_mp4"},
            ]
            with patch.object(renderer, "_download_url", side_effect=local_download):
                comp_out = renderer.compose_project_timeline(
                    work / "comp_odd",
                    project_title="Odd Dims Smoke",
                    pack_slug="ad-short",
                    aspect="9:16",
                    clips=clips,
                    asset_urls={k: f"http://object.test/{k}" for k in sources},
                )
            comp_info = renderer._probe_media(comp_out.video_path)
            v_stream = [s for s in comp_info["streams"] if s["codec_type"] == "video"][0]
            a_stream = [s for s in comp_info["streams"] if s["codec_type"] == "audio"][0]
            self.assertEqual(v_stream["pix_fmt"], "yuv420p")
            self.assertEqual(v_stream["width"], 720)
            self.assertEqual(v_stream["height"], 1280)
            self.assertEqual(int(a_stream["sample_rate"]), 48000)
            self.assertEqual(a_stream["channels"], 2)

            manifest = json.loads(comp_out.manifest_path.read_text(encoding="utf-8"))
            qc_report = json.loads(comp_out.qc_report_path.read_text(encoding="utf-8"))
            self.assertEqual(manifest["auto_healed"], qc_report["auto_healed"])
            pad_targets = {e["target"] for e in manifest["auto_healed"] if e["code"] == self_heal.REPAIR_PAD_EVEN_DIMENSIONS}
            self.assertEqual(pad_targets, {"video[0]", "video[1]", "overlay[2]", "overlay[3]"})

    def test_real_22050hz_mono_audio_normalizes_to_48k_stereo(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            work = Path(tmp)
            voice_22k = work / "voice_22k_mono.wav"
            _write_wav(voice_22k, sample_rate=22050, channels=1, duration_sec=1.2, freq_hz=900.0)

            clip_wav = work / "clip_22k_mono.wav"
            _write_wav(clip_wav, sample_rate=22050, channels=1, duration_sec=1.5, freq_hz=440.0)
            vid_22k = work / "vid_22k_mono.mp4"
            renderer._run_ffmpeg([
                "-f", "lavfi", "-i", "color=c=#1E293B:s=160x288:r=30:d=1.5",
                "-i", str(clip_wav),
                "-c:v", "libx264", "-preset", "ultrafast", "-pix_fmt", "yuv420p",
                "-c:a", "aac", "-ac", "1", "-ar", "22050", "-shortest",
                str(vid_22k),
            ])

            sources = {"vid": vid_22k, "voice": voice_22k}

            def local_download(url: str, dest: Path) -> bool:
                shutil.copyfile(sources[url.rsplit("/", 1)[-1]], dest)
                return True

            clips = [
                {"track": "video", "duration_ms": 1500, "volume": 0.4, "storage_key": "vid"},
                {"track": "voice", "start_ms": 200, "duration_ms": 1000, "volume": 0.8, "storage_key": "voice"},
            ]
            with patch.object(renderer, "_download_url", side_effect=local_download):
                out = renderer.compose_project_timeline(
                    work / "comp_audio",
                    project_title="22k Mono Smoke",
                    pack_slug="ad-short",
                    aspect="9:16",
                    clips=clips,
                    asset_urls={k: f"http://object.test/{k}" for k in sources},
                )
            info = renderer._probe_media(out.video_path)
            a_streams = [s for s in info["streams"] if s["codec_type"] == "audio"]
            self.assertEqual(len(a_streams), 1)
            self.assertEqual(int(a_streams[0]["sample_rate"]), 48000)
            self.assertEqual(a_streams[0]["channels"], 2)

            manifest = json.loads(out.manifest_path.read_text(encoding="utf-8"))
            qc_report = json.loads(out.qc_report_path.read_text(encoding="utf-8"))
            self.assertEqual(manifest["auto_healed"], qc_report["auto_healed"])
            norm_targets = {e["target"] for e in manifest["auto_healed"] if e["code"] == self_heal.REPAIR_NORMALIZE_AUDIO_48K_STEREO}
            self.assertEqual(norm_targets, {"video[0]", "voice[1]"})

            extracted = work / "out.wav"
            renderer._run_ffmpeg(["-i", str(out.video_path), "-vn", "-ac", "2", "-ar", "48000", "-c:a", "pcm_s16le", str(extracted)])
            self.assertGreater(_wav_rms(extracted, 0.3, 1.0), 300.0)

    def test_real_silentless_clip_concat_with_audible_clip_injects_bounded_silence(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            work = Path(tmp)
            stereo_wav = work / "stereo_48k.wav"
            _write_wav(stereo_wav, sample_rate=48000, channels=2, duration_sec=1.0, freq_hz=1000.0)

            audible = work / "audible.mp4"
            renderer._run_ffmpeg([
                "-f", "lavfi", "-i", "color=c=#0F172A:s=160x288:r=30:d=1",
                "-i", str(stereo_wav),
                "-c:v", "libx264", "-preset", "ultrafast", "-pix_fmt", "yuv420p",
                "-c:a", "aac", "-ac", "2", "-ar", "48000", "-shortest",
                str(audible),
            ])
            silentless = work / "silentless.mp4"
            renderer._run_ffmpeg([
                "-f", "lavfi", "-i", "color=c=#1E3A8A:s=160x288:r=30:d=1",
                "-an", "-c:v", "libx264", "-preset", "ultrafast", "-pix_fmt", "yuv420p",
                str(silentless),
            ])

            sources = {"audible": audible, "silentless": silentless}

            def local_download(url: str, dest: Path) -> bool:
                shutil.copyfile(sources[url.rsplit("/", 1)[-1]], dest)
                return True

            clips = [
                {"track": "video", "duration_ms": 1000, "volume": 1.0, "storage_key": "audible"},
                {"track": "video", "duration_ms": 1000, "volume": 1.0, "storage_key": "silentless"},
            ]
            with patch.object(renderer, "_download_url", side_effect=local_download):
                out = renderer.compose_project_timeline(
                    work / "comp_silence",
                    project_title="Silence Inject Smoke",
                    pack_slug="ad-short",
                    aspect="9:16",
                    clips=clips,
                    asset_urls={k: f"http://object.test/{k}" for k in sources},
                )
            self.assertLessEqual(abs(out.duration_ms - 2000), 120)
            info = renderer._probe_media(out.video_path)
            a_stream = [s for s in info["streams"] if s["codec_type"] == "audio"][0]
            self.assertEqual(int(a_stream["sample_rate"]), 48000)
            self.assertEqual(a_stream["channels"], 2)

            manifest = json.loads(out.manifest_path.read_text(encoding="utf-8"))
            qc_report = json.loads(out.qc_report_path.read_text(encoding="utf-8"))
            self.assertEqual(manifest["auto_healed"], qc_report["auto_healed"])
            self.assertEqual(len(manifest["auto_healed"]), 1)
            self.assertEqual(manifest["auto_healed"][0]["code"], self_heal.REPAIR_INJECT_BOUNDED_SILENCE)
            self.assertEqual(manifest["auto_healed"][0]["target"], "video[1]")

            extracted = work / "concat.wav"
            renderer._run_ffmpeg(["-i", str(out.video_path), "-vn", "-ac", "2", "-ar", "48000", "-c:a", "pcm_s16le", str(extracted)])
            self.assertGreater(_wav_rms(extracted, 0.2, 0.8), 500.0)
            self.assertLess(_wav_rms(extracted, 1.2, 1.8), 50.0)

    def test_real_overlong_caption_renders_across_shot_compose_and_legacy(self) -> None:
        long_cjk_ascii = (
            "超長字幕回歸測試 StudioHub Wave4 deterministic self-healing "
            "確保中英文混排自動換行與字體縮放不會溢出畫面或造成記憶體爆炸 "
        ) * 8

        with tempfile.TemporaryDirectory() as tmp:
            work = Path(tmp)
            # 1. shot_render
            shot_out = renderer.render_shot_card_mp4(
                work / "shot",
                aspect="9:16",
                duration_ms=1000,
                title=long_cjk_ascii,
                prompt=long_cjk_ascii,
                narration=long_cjk_ascii,
            )
            shot_manifest = json.loads(shot_out.manifest_path.read_text(encoding="utf-8"))
            shot_qc = json.loads(shot_out.qc_report_path.read_text(encoding="utf-8"))
            self.assertEqual(shot_manifest["auto_healed"], shot_qc["auto_healed"])
            self.assertTrue(any(e["code"] == self_heal.REPAIR_CLAMP_OVERLONG_CAPTION for e in shot_manifest["auto_healed"]))
            v_info = [s for s in renderer._probe_media(shot_out.video_path)["streams"] if s["codec_type"] == "video"][0]
            self.assertEqual(v_info["pix_fmt"], "yuv420p")

            # 2. project_compose with overlong text overlay
            comp_out = renderer.compose_project_timeline(
                work / "comp",
                project_title="Overlong Overlay",
                pack_slug="ad-short",
                aspect="9:16",
                clips=[
                    {"track": "video", "duration_ms": 1000, "shot_title": "正常標題", "prompt": "正常內容"},
                    {"track": "overlay", "start_ms": 100, "duration_ms": 800, "text": long_cjk_ascii},
                ],
            )
            comp_manifest = json.loads(comp_out.manifest_path.read_text(encoding="utf-8"))
            comp_qc = json.loads(comp_out.qc_report_path.read_text(encoding="utf-8"))
            self.assertEqual(comp_manifest["auto_healed"], comp_qc["auto_healed"])
            self.assertEqual(
                [(e["code"], e["target"]) for e in comp_manifest["auto_healed"]],
                [(self_heal.REPAIR_CLAMP_OVERLONG_CAPTION, "overlay[1]:text")],
            )

            # 3. legacy template order
            leg_out = renderer.render_legacy_order_mp4(
                work / "legacy",
                {
                    "aspect": "16:9",
                    "line_slug": "yt-explainer-v1",
                    "mode": "preview_animatic",
                    "inputs": {
                        "title": long_cjk_ascii,
                        "script_or_topic": long_cjk_ascii,
                    },
                },
            )
            leg_manifest = json.loads(leg_out.manifest_path.read_text(encoding="utf-8"))
            leg_qc = json.loads(leg_out.qc_report_path.read_text(encoding="utf-8"))
            self.assertEqual(leg_manifest["auto_healed"], leg_qc["auto_healed"])
            self.assertTrue(any(e["code"] == self_heal.REPAIR_CLAMP_OVERLONG_CAPTION for e in leg_manifest["auto_healed"]))

    def test_real_clean_inputs_emit_empty_auto_healed(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            work = Path(tmp)
            stereo_wav = work / "clean_48k.wav"
            _write_wav(stereo_wav, sample_rate=48000, channels=2, duration_sec=1.0, freq_hz=660.0)
            clean_vid = work / "clean.mp4"
            renderer._run_ffmpeg([
                "-f", "lavfi", "-i", "color=c=#0B0D14:s=160x288:r=30:d=1",
                "-i", str(stereo_wav),
                "-c:v", "libx264", "-preset", "ultrafast", "-pix_fmt", "yuv420p",
                "-c:a", "aac", "-ac", "2", "-ar", "48000", "-shortest",
                str(clean_vid),
            ])
            sources = {"vid": clean_vid, "voice": stereo_wav}

            def local_download(url: str, dest: Path) -> bool:
                shutil.copyfile(sources[url.rsplit("/", 1)[-1]], dest)
                return True

            with patch.object(renderer, "_download_url", side_effect=local_download):
                out = renderer.compose_project_timeline(
                    work / "clean_comp",
                    project_title="Clean Compose",
                    pack_slug="ad-short",
                    aspect="9:16",
                    clips=[
                        {"track": "video", "duration_ms": 1000, "storage_key": "vid"},
                        {"track": "voice", "start_ms": 0, "duration_ms": 800, "storage_key": "voice"},
                        {"track": "overlay", "start_ms": 0, "duration_ms": 800, "text": "Clean overlay"},
                    ],
                    asset_urls={k: f"http://object.test/{k}" for k in sources},
                )
            manifest = json.loads(out.manifest_path.read_text(encoding="utf-8"))
            qc_report = json.loads(out.qc_report_path.read_text(encoding="utf-8"))
            self.assertEqual(out.auto_healed, [])
            self.assertEqual(manifest["auto_healed"], [])
            self.assertEqual(qc_report["auto_healed"], [])

    def test_real_corrupt_truncated_disallowed_and_pixel_bomb_fail_fast(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            work = Path(tmp)
            valid_mp4 = work / "valid.mp4"
            renderer._run_ffmpeg([
                "-f", "lavfi", "-i", "color=c=blue:s=160x288:r=30:d=1",
                "-an", "-c:v", "libx264", "-preset", "ultrafast", "-pix_fmt", "yuv420p",
                str(valid_mp4),
            ])
            trunc_mp4 = work / "trunc.mp4"
            trunc_mp4.write_bytes(valid_mp4.read_bytes()[:80])

            valid_png = work / "valid.png"
            Image.new("RGB", (127, 129), (10, 20, 30)).save(valid_png, "PNG")
            trunc_png = work / "trunc.png"
            trunc_png.write_bytes(valid_png.read_bytes()[:45])

            zero_file = work / "zero.mp4"
            zero_file.write_bytes(b"")

            garbage = work / "garbage.bin"
            garbage.write_bytes(b"\x00\x01\xffCORRUPT_HEADER_GARBAGE_DATA_1234567890")

            hls_playlist = work / "evil.m3u8"
            hls_playlist.write_text("#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:10\nhttp://127.0.0.1/seg.ts\n", encoding="utf-8")

            cases = [
                ("zero_bytes", zero_file, "video"),
                ("truncated_mp4", trunc_mp4, "video"),
                ("truncated_png", trunc_png, "video"),
                ("garbage_video", garbage, "video"),
                ("garbage_voice", garbage, "voice"),
                ("disallowed_hls", hls_playlist, "video"),
            ]
            for name, bad_path, track in cases:
                with self.subTest(case=name):
                    def local_download(_url: str, dest: Path, p: Path = bad_path) -> bool:
                        shutil.copyfile(p, dest)
                        return True

                    clips = (
                        [{"track": "video", "duration_ms": 1000, "storage_key": "bad"}]
                        if track == "video"
                        else [
                            {"track": "video", "duration_ms": 1000, "shot_title": "ok", "prompt": "ok"},
                            {"track": "voice", "start_ms": 0, "duration_ms": 800, "storage_key": "bad"},
                        ]
                    )
                    with patch.object(renderer, "_download_url", side_effect=local_download):
                        with self.assertRaises((ValueError, OSError, RuntimeError)):
                            renderer.compose_project_timeline(
                                work / f"run_{name}",
                                project_title="Corrupt Fail Fast",
                                pack_slug="ad-short",
                                aspect="9:16",
                                clips=clips,
                                asset_urls={"bad": "http://object.test/bad"},
                            )

            # Oversized odd-dimension PNG fails pixel cap BEFORE padding in real compose.
            def dl_odd(_url: str, dest: Path) -> bool:
                shutil.copyfile(valid_png, dest)
                return True

            with patch.dict("os.environ", {"STUDIO_RENDER_MAX_IMAGE_PIXELS": "10000"}), \
                    patch.object(renderer, "_download_url", side_effect=dl_odd):
                with self.assertRaisesRegex(ValueError, "pixel limit"):
                    renderer.compose_project_timeline(
                        work / "run_pixel_bomb",
                        project_title="Bomb",
                        pack_slug="ad-short",
                        aspect="9:16",
                        clips=[{"track": "video", "duration_ms": 1000, "storage_key": "bomb"}],
                        asset_urls={"bomb": "http://object.test/bomb"},
                    )


if __name__ == "__main__":
    unittest.main()
