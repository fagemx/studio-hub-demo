from __future__ import annotations

import json
import array
import math
import os
import shutil
import tempfile
import unittest
import wave
from pathlib import Path
from unittest.mock import patch

from PIL import Image

from workers.studio_renderer.renderer import (
    _probe_media,
    compose_project_timeline,
    render_legacy_order_mp4,
    render_shot_card_mp4,
    _run_ffmpeg,
)


@unittest.skipUnless(os.environ.get("STUDIO_RENDER_SMOKE") == "1", "real FFmpeg rendering belongs to the Load smoke gate")
class StudioRendererTests(unittest.TestCase):
    def test_render_shot_card_all_aspects(self) -> None:
        for aspect, (exp_w, exp_h) in [("9:16", (720, 1280)), ("16:9", (1280, 720)), ("1:1", (720, 720))]:
            with self.subTest(aspect=aspect):
                with tempfile.TemporaryDirectory() as tmp:
                    out = render_shot_card_mp4(
                        Path(tmp),
                        aspect=aspect,
                        duration_ms=1000,
                        title="01 測試鏡頭",
                        prompt="跨平台統一配方與 0 點秒重剪",
                        narration="這是中文測試字幕與旁白。",
                        badge="TEST · CARD",
                        accent_hex="#38BDF8",
                        character_name="林清晏",
                        voice_name="本機克隆女聲",
                        visual_style="data_chart",
                        chart_bars=[{"label": "舊流程", "value": 80}, {"label": "新流程", "value": 20}],
                    )
                    self.assertTrue(out.video_path.exists())
                    self.assertGreater(out.video_path.stat().st_size, 2000)
                    info = _probe_media(out.video_path)
                    v_streams = [s for s in info.get("streams", []) if s.get("codec_type") == "video"]
                    a_streams = [s for s in info.get("streams", []) if s.get("codec_type") == "audio"]
                    self.assertEqual(len(v_streams), 1)
                    self.assertEqual(len(a_streams), 1)
                    self.assertEqual(v_streams[0].get("width"), exp_w)
                    self.assertEqual(v_streams[0].get("height"), exp_h)

    def test_compose_timeline_multi_shot_and_manifest(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            work = Path(tmp)
            clips = [
                {
                    "shot_id": "s1",
                    "shot_key": "S01_hook",
                    "shot_title": "01 開頭鉤子",
                    "duration_ms": 1000,
                    "prompt": "痛點鉤子卡片",
                    "narration": "還在五個平台來回傳檔？",
                    "provider": "builtin_studio",
                    "params": {"accent_color": "#FB7185", "badge": "HOOK"},
                },
                {
                    "shot_id": "s2",
                    "shot_key": "S02_cta",
                    "shot_title": "02 行動呼籲",
                    "duration_ms": 1200,
                    "prompt": "獨立工作室一鍵合片",
                    "narration": "立即開始你的專案。",
                    "provider": "builtin_studio",
                    "params": {"accent_color": "#10B981", "badge": "CTA"},
                },
            ]
            out = compose_project_timeline(
                work,
                project_title="獨立測試廣告",
                pack_slug="ad-short",
                aspect="9:16",
                clips=clips,
            )
            self.assertTrue(out.video_path.exists())
            self.assertLessEqual(abs(out.duration_ms - 2200), 100)
            manifest = json.loads(out.manifest_path.read_text(encoding="utf-8"))
            self.assertEqual(manifest["clip_count"], 2)
            self.assertEqual(manifest["total_duration_ms"], out.duration_ms)
            self.assertEqual(len(manifest["jianying_draft_skeleton"]["segments"]), 2)
            info = _probe_media(out.video_path)
            audio = [stream for stream in info["streams"] if stream["codec_type"] == "audio"]
            self.assertEqual(len(audio), 1)
            self.assertEqual(int(audio[0]["sample_rate"]), 48000)
            self.assertEqual(audio[0]["channels"], 2)
            print(f"[renderer-smoke] two clips: {out.duration_ms}ms, AAC 48000Hz stereo", flush=True)

    def test_real_four_track_compose_mixes_audio_and_places_overlay(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            work = Path(tmp)
            source_video = work / "source_video.mp4"
            voice, sfx, overlay = work / "voice.wav", work / "sfx.wav", work / "overlay.png"
            _run_ffmpeg(["-f", "lavfi", "-i", "color=c=blue:s=160x288:r=30:d=2", "-an",
                         "-c:v", "libx264", "-preset", "ultrafast", "-pix_fmt", "yuv420p", str(source_video)])
            for path, frequency in ((voice, 1000), (sfx, 700)):
                samples = array.array("h", (int(10000 * math.sin(2 * math.pi * frequency * sample / 48000)) for sample in range(57600)))
                with wave.open(str(path), "wb") as output:
                    output.setparams((1, 2, 48000, len(samples), "NONE", "not compressed"))
                    output.writeframes(samples.tobytes())
            Image.new("RGBA", (64, 64), (255, 0, 0, 255)).save(overlay)
            sources = {"video": source_video, "voice": voice, "sfx": sfx, "overlay": overlay}

            def local_download(url: str, destination: Path) -> bool:
                shutil.copyfile(sources[url.rsplit("/", 1)[-1]], destination)
                return True

            clips = [
                {"shot_key": "S1", "track": "video", "duration_ms": 2000, "volume": 0, "storage_key": "video"},
                {"shot_key": "V1", "track": "voice", "start_ms": 200, "duration_ms": 800, "volume": 0.5, "storage_key": "voice"},
                {"shot_key": "FX1", "track": "sfx", "start_ms": 1200, "duration_ms": 500, "volume": 0.3, "storage_key": "sfx"},
                {"shot_key": "O1", "track": "overlay", "start_ms": 500, "duration_ms": 1000, "position": "top-left", "opacity": 1, "storage_key": "overlay"},
            ]
            with patch("workers.studio_renderer.renderer._download_url", side_effect=local_download):
                result = compose_project_timeline(work / "render", project_title="Four track smoke", pack_slug="ad-short", aspect="9:16",
                                                  clips=clips, asset_urls={key: "http://object/" + key for key in sources})
            self.assertLessEqual(abs(result.duration_ms - 2000), 100)
            manifest = json.loads(result.manifest_path.read_text(encoding="utf-8"))
            self.assertEqual(manifest["total_duration_ms"], result.duration_ms)
            self.assertEqual({track["track"] for track in manifest["tracks"]}, {"video", "voice", "sfx", "overlay"})
            frame = work / "frame.png"
            _run_ffmpeg(["-ss", "0.75", "-i", str(result.video_path), "-frames:v", "1", str(frame)])
            with Image.open(frame) as image:
                corner, background = image.getpixel((30, 30)), image.getpixel((200, 200))
                self.assertGreater(corner[0], 180)
                self.assertLess(corner[2], 80)
                self.assertGreater(background[2], 180)
                self.assertLess(background[0], 80)
            mixed = work / "mixed.wav"
            _run_ffmpeg(["-i", str(result.video_path), "-vn", "-ac", "1", "-ar", "48000", "-c:a", "pcm_s16le", str(mixed)])
            with wave.open(str(mixed), "rb") as audio:
                values = array.array("h", audio.readframes(audio.getnframes()))

            def rms(start: float, end: float) -> float:
                section = values[int(start * 48000):int(end * 48000)]
                return math.sqrt(sum(value * value for value in section) / len(section))

            self.assertLess(rms(0.02, 0.1), 100)
            self.assertGreater(rms(0.4, 0.6), 500)
            self.assertGreater(rms(1.3, 1.5), 500)

    def test_legacy_template_order_renders_standalone(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            out = render_legacy_order_mp4(
                Path(tmp),
                {
                    "aspect": "16:9",
                    "line_slug": "yt-explainer-v1",
                    "mode": "preview_animatic",
                    "inputs": {
                        "title": "獨立講解示範",
                        "script_or_topic": "第一段提出痛點。第二段亮出數據對比。第三段給出結論。",
                    },
                },
            )
            self.assertTrue(out.video_path.exists())
            self.assertEqual(out.width, 1280)
            self.assertEqual(out.height, 720)
            self.assertLessEqual(abs(out.duration_ms - 7500), 100)
            info = _probe_media(out.video_path)
            self.assertTrue(any(stream["codec_type"] == "audio" for stream in info["streams"]))
            print(f"[renderer-smoke] legacy three clips: {out.duration_ms}ms with audio", flush=True)


if __name__ == "__main__":
    unittest.main()
