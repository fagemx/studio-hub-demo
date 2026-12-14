"""Offline media fixtures and assertions for check.ps1 -Standalone.

Uses only Python's standard library, FFmpeg and FFprobe. Browser artifacts are
local files; decoder protocols cannot access HTTP or other network resources.
"""

from __future__ import annotations

import argparse
import array
import json
import math
import os
from pathlib import Path
import shutil
import subprocess
import sys
from typing import Any


class MediaVerificationError(RuntimeError):
    """An intentionally redacted operational failure."""


INPUT_FLAGS = ["-protocol_whitelist", "file,pipe", "-format_whitelist", "mov"]
SAMPLE_RATE = 48000
EXPECTED_TRACKS = {
    "video": {"start_ms": 0, "duration_ms": 3000},
    "voice": {"start_ms": 500, "duration_ms": 1000, "volume": 0.5},
    "sfx": {"start_ms": 1500, "duration_ms": 500, "volume": 0.5},
    "overlay": {"start_ms": 1000, "duration_ms": 1000, "position": "top-left", "opacity": 1},
}


def run_tool(name: str, args: list[str], *, timeout: float = 30) -> bytes:
    executable = shutil.which(name)
    if executable is None:
        raise MediaVerificationError(f"{name} executable is unavailable")
    try:
        result = subprocess.run(
            [executable, *args], stdin=subprocess.DEVNULL, stdout=subprocess.PIPE,
            stderr=subprocess.PIPE, timeout=timeout, check=False, shell=False,
        )
    except subprocess.TimeoutExpired:
        raise MediaVerificationError(f"{name} exceeded its local execution deadline") from None
    except OSError:
        raise MediaVerificationError(f"{name} could not be started") from None
    if result.returncode != 0:
        # Tool stderr can contain source metadata; never echo it into evidence.
        raise MediaVerificationError(f"{name} failed with exit code {result.returncode}")
    return result.stdout


def ffmpeg(args: list[str]) -> bytes:
    return run_tool("ffmpeg", ["-nostdin", "-hide_banner", "-loglevel", "error", "-y", *args])


def local_file(directory: Path, name: str) -> Path:
    path = directory / name
    if path.is_symlink() or path.resolve().parent != directory:
        raise MediaVerificationError("artifact files must stay inside the selected directory")
    return path


def create_fixtures(directory: Path) -> int:
    directory.mkdir(parents=True, exist_ok=True)
    video = local_file(directory, "video.mp4")
    ffmpeg([
        "-f", "lavfi", "-i", "color=c=black:s=320x180:r=30:d=4", "-an",
        "-c:v", "libx264", "-preset", "ultrafast", "-crf", "30", "-threads", "1",
        "-pix_fmt", "yuv420p", "-t", "4", "-movflags", "+faststart", str(video),
    ])
    for filename, frequency, duration in (("voice.wav", 440, 1), ("sfx.wav", 880, 0.5)):
        ffmpeg([
            "-f", "lavfi", "-i", f"sine=frequency={frequency}:sample_rate={SAMPLE_RATE}:duration={duration}",
            "-vn", "-ac", "1", "-c:a", "pcm_s16le", str(local_file(directory, filename)),
        ])
    ffmpeg([
        "-f", "lavfi", "-i", "color=c=red:s=80x80:r=1:d=1,format=rgb24",
        "-frames:v", "1", "-c:v", "png", "-threads", "1", "-update", "1",
        str(local_file(directory, "overlay.png")),
    ])
    for name in ("video.mp4", "voice.wav", "sfx.wav", "overlay.png"):
        if not 0 < local_file(directory, name).stat().st_size <= 2 * 1024 * 1024:
            raise MediaVerificationError("a generated fixture exceeds its small-file budget")
    print("[standalone-media] generated four small local fixtures")
    return 0


def number(value: Any) -> float | None:
    if isinstance(value, bool):
        return None
    try:
        result = float(value)
    except (TypeError, ValueError, OverflowError):
        return None
    return result if math.isfinite(result) else None


def safe_manifest_number(value: Any) -> int | float | None:
    # Manifest numbers must be JSON numbers, not values coerced from strings.
    return value if type(value) in (int, float) and number(value) is not None else None


class Verification:
    def __init__(self) -> None:
        self.report: dict[str, Any] = {
            "schema": "studio_hub_standalone_media_verification_v1", "passed": False,
            "checks": [], "errors": [],
        }

    def check(self, name: str, passed: bool, observed: Any, expected: Any) -> None:
        self.report["checks"].append({
            "name": name, "passed": bool(passed), "observed": observed, "expected": expected,
        })

    def inspect_manifest(self, manifest: Any, duration_ms: float, width: int, height: int) -> None:
        if not isinstance(manifest, dict):
            raise MediaVerificationError("manifest must be a JSON object")
        self.check("manifest_schema", manifest.get("schema") == "studio_hub_master_v2",
                   "studio_hub_master_v2" if manifest.get("schema") == "studio_hub_master_v2" else "unexpected",
                   "studio_hub_master_v2")
        self.check("manifest_renderer", manifest.get("renderer") == "studio_renderer_four_track_v1",
                   "studio_renderer_four_track_v1" if manifest.get("renderer") == "studio_renderer_four_track_v1" else "unexpected",
                   "studio_renderer_four_track_v1")
        planned = safe_manifest_number(manifest.get("planned_duration_ms"))
        measured = safe_manifest_number(manifest.get("total_duration_ms"))
        self.check("manifest_planned_duration_ms", planned == 3000, planned, 3000)
        self.check("manifest_measured_duration_ms", measured is not None and abs(measured - duration_ms) <= 100,
                   measured, {"ffprobe_duration_ms": round(duration_ms, 3), "tolerance_ms": 100})
        self.check("manifest_dimensions", manifest.get("width") == width and manifest.get("height") == height,
                   {"width": safe_manifest_number(manifest.get("width")), "height": safe_manifest_number(manifest.get("height"))},
                   {"width": width, "height": height})
        self.check("manifest_clip_count", manifest.get("clip_count") == 4,
                   safe_manifest_number(manifest.get("clip_count")), 4)
        self.check("manifest_video_gaps", manifest.get("gaps") == [],
                   0 if manifest.get("gaps") == [] else "unexpected", 0)
        tracks = manifest.get("tracks")
        if not isinstance(tracks, list) or len(tracks) > 128:
            raise MediaVerificationError("manifest tracks are absent or invalid")
        names = [track.get("track") if isinstance(track, dict) else None for track in tracks]
        complete = len(names) == 4 and all(names.count(name) == 1 for name in EXPECTED_TRACKS)
        self.check("manifest_four_tracks", complete,
                   {name: names.count(name) for name in EXPECTED_TRACKS}, {name: 1 for name in EXPECTED_TRACKS})
        for name, expected in EXPECTED_TRACKS.items():
            matches = [track for track in tracks if isinstance(track, dict) and track.get("track") == name]
            if len(matches) != 1:
                continue
            track = matches[0]
            for field, wanted in expected.items():
                actual = track.get(field)
                observed = safe_manifest_number(actual) if field != "position" else (actual if actual == wanted else "unexpected")
                valid = type(actual) is str and actual == wanted if field == "position" else observed == wanted
                self.check(f"{name}_{field}", valid, observed, wanted)
            for field, wanted in (
                ("requested_duration_ms", expected["duration_ms"]),
                ("end_ms", expected["start_ms"] + expected["duration_ms"]),
            ):
                actual = safe_manifest_number(track.get(field))
                self.check(f"{name}_{field}", actual == wanted, actual, wanted)
            if name == "video":
                source = safe_manifest_number(track.get("source_duration_ms"))
                self.check("video_source_duration_preserved_ms", source == 4000, source, 4000)

    def inspect_pixel(self, master: Path, seconds: float, x: int, y: int, color: str) -> None:
        raw = ffmpeg([
            "-ss", f"{seconds:.3f}", *INPUT_FLAGS, "-i", str(master), "-map", "0:v:0",
            "-vf", f"format=rgb24,crop=1:1:{x}:{y}", "-frames:v", "1", "-an",
            "-c:v", "rawvideo", "-threads", "1", "-pix_fmt", "rgb24", "-f", "rawvideo", "pipe:1",
        ])
        if len(raw) != 3:
            raise MediaVerificationError("pixel decoding did not produce one RGB pixel")
        red, green, blue = raw
        valid = max(raw) <= 35 if color == "black" else red >= 180 and green <= 70 and blue <= 70
        self.check(f"pixel_{seconds:g}s_{x}_{y}", valid, list(raw), color)

    def inspect_audio(self, master: Path) -> None:
        raw = ffmpeg([
            *INPUT_FLAGS, "-i", str(master), "-map", "0:a:0", "-vn", "-ac", "1", "-ar", str(SAMPLE_RATE),
            "-t", "3.2", "-c:a", "pcm_s16le", "-f", "s16le", "pipe:1",
        ])
        if len(raw) % 2 or len(raw) > int(3.3 * SAMPLE_RATE * 2):
            raise MediaVerificationError("audio decoding exceeded its bounded PCM output")
        samples = array.array("h")
        samples.frombytes(raw)
        if sys.byteorder != "little":
            samples.byteswap()
        for label, start, end, audible in (
            ("before_voice", 0.1, 0.3, False), ("voice_offset", 0.7, 0.9, True),
            ("sfx_offset", 1.6, 1.8, True), ("after_audio", 2.4, 2.6, False),
        ):
            section = samples[round(start * SAMPLE_RATE):round(end * SAMPLE_RATE)]
            if len(section) != round((end - start) * SAMPLE_RATE):
                raise MediaVerificationError("decoded audio did not cover every assertion window")
            rms = math.sqrt(sum(sample * sample for sample in section) / len(section))
            self.check(f"audio_{label}", rms > 500 if audible else rms < 100,
                       {"start_ms": round(start * 1000), "end_ms": round(end * 1000), "rms_s16": round(rms, 3)},
                       {"rms_s16_min_exclusive": 500} if audible else {"rms_s16_max_exclusive": 100})
            if audible:
                # Positive-going crossings distinguish the two tones even if
                # their tracks are accidentally swapped with equal loudness.
                crossings = sum(left <= 0 < right for left, right in zip(section, section[1:]))
                frequency = crossings * SAMPLE_RATE / (len(section) - 1)
                expected_hz = 440 if label == "voice_offset" else 880
                self.check(f"audio_{label}_frequency_hz", abs(frequency - expected_hz) <= 20,
                           {"estimated_hz": round(frequency, 3), "positive_crossings": crossings},
                           {"value": expected_hz, "tolerance": 20})

    def inspect(self, directory: Path) -> None:
        master, manifest_path = local_file(directory, "master.mp4"), local_file(directory, "manifest.json")
        if not master.is_file() or not 0 < master.stat().st_size <= 64 * 1024 * 1024:
            raise MediaVerificationError("master.mp4 is absent or outside its 64 MiB smoke budget")
        if not manifest_path.is_file() or not 0 < manifest_path.stat().st_size <= 1024 * 1024:
            raise MediaVerificationError("manifest.json is absent or exceeds its 1 MiB budget")
        probe = json.loads(run_tool("ffprobe", [
            "-v", "error", *INPUT_FLAGS, "-show_entries",
            "format=duration:stream=codec_type,codec_name,sample_rate,channels,width,height,pix_fmt",
            "-of", "json", str(master),
        ], timeout=15))
        streams = probe.get("streams", [])
        video = [stream for stream in streams if stream.get("codec_type") == "video"]
        audio = [stream for stream in streams if stream.get("codec_type") == "audio"]
        self.check("one_video_one_audio", len(video) == len(audio) == 1,
                   {"video": len(video), "audio": len(audio)}, {"video": 1, "audio": 1})
        if len(video) != 1 or len(audio) != 1:
            raise MediaVerificationError("master must have exactly one video and one audio stream")
        v, a = video[0], audio[0]
        self.check("video_h264", v.get("codec_name") == "h264", "h264" if v.get("codec_name") == "h264" else "unexpected", "h264")
        self.check("video_yuv420p", v.get("pix_fmt") == "yuv420p", "yuv420p" if v.get("pix_fmt") == "yuv420p" else "unexpected", "yuv420p")
        self.check("audio_aac", a.get("codec_name") == "aac", "aac" if a.get("codec_name") == "aac" else "unexpected", "aac")
        self.check("audio_sample_rate", number(a.get("sample_rate")) == SAMPLE_RATE, number(a.get("sample_rate")), SAMPLE_RATE)
        self.check("audio_stereo", a.get("channels") == 2, number(a.get("channels")), 2)
        duration = number(probe.get("format", {}).get("duration"))
        width, height = v.get("width"), v.get("height")
        if duration is None or not 0 < duration <= 10 or type(width) is not int or type(height) is not int:
            raise MediaVerificationError("master duration or dimensions are invalid")
        if not 120 <= width <= 4096 or not 120 <= height <= 4096:
            raise MediaVerificationError("master dimensions are outside the bounded smoke canvas")
        self.check("duration_ms", abs(duration * 1000 - 3000) <= 150,
                   round(duration * 1000, 3), {"value": 3000, "tolerance": 150})
        manifest = json.loads(manifest_path.read_text(encoding="utf-8"))
        self.inspect_manifest(manifest, duration * 1000, width, height)
        # Renderer keeps the 80x80 image at (20,20); these samples test both
        # timing and placement, including pixels outside the overlay rectangle.
        for seconds, x, y, color in (
            (0.3, 40, 40, "black"), (1.2, 40, 40, "red"), (2.4, 40, 40, "black"),
            (1.2, 10, 40, "black"), (1.2, 40, 10, "black"),
            (1.2, width // 2, height // 2, "black"),
        ):
            self.inspect_pixel(master, seconds, x, y, color)
        self.inspect_audio(master)


def verify_artifacts(directory: Path) -> int:
    verification = Verification()
    try:
        verification.inspect(directory)
    except MediaVerificationError as err:
        verification.report["errors"].append(str(err))
    except (OSError, ValueError, TypeError, KeyError, AttributeError, OverflowError):
        verification.report["errors"].append("local media artifacts are malformed or unreadable")
    checks = verification.report["checks"]
    passed = bool(checks) and not verification.report["errors"] and all(check["passed"] for check in checks)
    verification.report["passed"] = passed
    evidence = local_file(directory, "media-verification.json")
    evidence.write_text(json.dumps(verification.report, indent=2, allow_nan=False) + "\n", encoding="utf-8")
    print(json.dumps({"passed": passed, "checks": len(checks), "evidence": "media-verification.json"}))
    return 0 if passed else 1


def main() -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("command", choices=("fixtures", "verify"))
    parser.add_argument("directory", type=Path)
    args = parser.parse_args()
    if os.environ.get("STUDIO_NO_SPEND") != "1":
        print("[standalone-media] STUDIO_NO_SPEND=1 is required", file=sys.stderr)
        return 1
    try:
        directory = args.directory.resolve()
        return create_fixtures(directory) if args.command == "fixtures" else verify_artifacts(directory)
    except MediaVerificationError as err:
        print(f"[standalone-media] {err}", file=sys.stderr)
    except (OSError, ValueError):
        print("[standalone-media] selected artifact directory is unavailable", file=sys.stderr)
    return 1


if __name__ == "__main__":
    raise SystemExit(main())
