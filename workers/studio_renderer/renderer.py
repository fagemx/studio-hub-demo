from __future__ import annotations

import json
import math
import os
import tempfile
import textwrap
import urllib.parse
import urllib.request
import warnings
from dataclasses import dataclass, field
from functools import lru_cache
from pathlib import Path
from typing import Any

from PIL import Image, ImageDraw, ImageFont

from workers.studio_renderer.execution import check_execution, current_control, positive_setting, run_process
from workers.studio_renderer.self_heal import (
    AUDIO_NORMALIZE_FILTER,
    EVEN_PAD_FILTER,
    MAX_CAPTION_SCAN_CHARS,
    REPAIR_CLAMP_OVERLONG_CAPTION,
    REPAIR_INJECT_BOUNDED_SILENCE,
    REPAIR_NORMALIZE_AUDIO_48K_STEREO,
    REPAIR_PAD_EVEN_DIMENSIONS,
    AutoHealCollector,
    build_bounded_silence_input,
    clamp_caption,
    even_ceil,
    inspect_media_info,
    pad_image_even,
)

ASPECT_DIMENSIONS: dict[str, tuple[int, int]] = {
    "9:16": (720, 1280),
    "16:9": (1280, 720),
    "1:1": (720, 720),
}

FONT_CANDIDATES = [
    # Windows CJK fonts
    r"C:\Windows\Fonts\msjhbd.ttc",
    r"C:\Windows\Fonts\msjh.ttc",
    r"C:\Windows\Fonts\msyhbd.ttc",
    r"C:\Windows\Fonts\msyh.ttc",
    # Linux Noto CJK fonts (installed in deploy/Dockerfile.renderer)
    "/usr/share/fonts/opentype/noto/NotoSansCJK-Bold.ttc",
    "/usr/share/fonts/opentype/noto/NotoSansCJK-Regular.ttc",
    "/usr/share/fonts/truetype/noto/NotoSansCJK-Bold.ttc",
    "/usr/share/fonts/truetype/dejavu/DejaVuSans-Bold.ttf",
    # macOS fallback
    "/System/Library/Fonts/PingFang.ttc",
]


def _find_font_path() -> str | None:
    env_font = os.environ.get("STUDIO_FONT_PATH", "").strip()
    if env_font and os.path.isfile(env_font):
        return env_font
    for p in FONT_CANDIDATES:
        if os.path.isfile(p):
            return p
    return None


@lru_cache(maxsize=64)
def _load_truetype_cached(path: str, size: int) -> ImageFont.FreeTypeFont:
    return ImageFont.truetype(path, size=size)


def _load_font(size: int) -> ImageFont.FreeTypeFont | ImageFont.ImageFont:
    path = _find_font_path()
    if path:
        try:
            return _load_truetype_cached(path, size)
        except OSError:
            pass
    try:
        return ImageFont.load_default(size=size)
    except TypeError:
        return ImageFont.load_default()


def _hex_to_rgb(hex_color: str, fallback: tuple[int, int, int] = (56, 189, 248)) -> tuple[int, int, int]:
    raw = (hex_color or "").strip().lstrip("#")
    if len(raw) == 6:
        try:
            return (int(raw[0:2], 16), int(raw[2:4], 16), int(raw[4:6], 16))
        except ValueError:
            return fallback
    return fallback


def _wrap_cjk_text(text: str, max_units: int, max_lines: int = 5) -> list[str]:
    cleaned = " ".join((text or "").replace("\r", "\n").split())
    if not cleaned:
        return []
    lines: list[str] = []
    cur = ""
    units = 0.0
    for ch in cleaned:
        w = 1.0 if ord(ch) > 127 else 0.55
        if units + w > max_units and cur:
            lines.append(cur.strip())
            cur = ch
            units = w
            if len(lines) >= max_lines:
                break
        else:
            cur += ch
            units += w
    if cur and len(lines) < max_lines:
        lines.append(cur.strip())
    return lines


def _run_ffmpeg(args: list[str], *, compose: bool = False) -> None:
    cmd = ["ffmpeg", "-y", "-hide_banner", "-loglevel", "error", "-nostdin", "-xerror",
           "-threads", "2", "-filter_threads", "1", "-filter_complex_threads", "1", *args]
    setting = "STUDIO_RENDER_COMPOSE_TIMEOUT_SECONDS" if compose else "STUDIO_RENDER_FFMPEG_TIMEOUT_SECONDS"
    proc = run_process(cmd, positive_setting(setting, 300 if compose else 120))
    if proc.returncode != 0:
        raise RuntimeError(f"ffmpeg failed ({proc.returncode}): {proc.stderr.strip()}")


def _probe_media(path: Path) -> dict[str, Any]:
    if path.exists() and path.stat().st_size == 0:
        raise ValueError("media file is empty (0 bytes)")
    cmd = [
        "ffprobe",
        "-v",
        "error",
        "-protocol_whitelist", "file,pipe",
        "-format_whitelist", "mov,matroska,webm,wav,mp3,ogg,flac,image2,png_pipe,jpeg_pipe,webp_pipe,gif,aac",
        "-show_entries",
        "format=duration,format_name:stream=codec_type,codec_name,pix_fmt,width,height,channels,channel_layout,sample_rate",
        "-of",
        "json",
        str(path),
    ]
    proc = run_process(cmd, positive_setting("STUDIO_RENDER_FFPROBE_TIMEOUT_SECONDS", 15))
    if proc.returncode != 0:
        return {}
    try:
        info = json.loads(proc.stdout)
        pixel_limit = positive_setting("STUDIO_RENDER_MAX_IMAGE_PIXELS", 16_000_000)
        for stream in info.get("streams", []):
            if stream.get("codec_type") == "video":
                pixels = int(stream.get("width") or 0) * int(stream.get("height") or 0)
                if pixels <= 0 or pixels > pixel_limit:
                    raise ValueError("media dimensions exceed pixel limit")
            if stream.get("codec_type") == "audio":
                channels = int(stream.get("channels") or 0)
                sample_rate = int(stream.get("sample_rate") or 0)
                if channels > 8 or sample_rate > 192000:
                    raise ValueError("audio stream exceeds channel/sample-rate limit")
                if ("channels" in stream and channels <= 0) or ("sample_rate" in stream and sample_rate <= 0):
                    raise ValueError("audio stream has invalid channel/sample-rate")
        return info
    except json.JSONDecodeError:
        return {}


def _has_audio_stream(path: Path) -> bool:
    info = _probe_media(path)
    for stream in info.get("streams", []):
        if stream.get("codec_type") == "audio":
            return True
    return False


def _validate_http_url(url: str) -> None:
    parts = urllib.parse.urlsplit(url)
    if parts.scheme not in ("http", "https") or not parts.hostname or parts.username is not None or parts.password is not None:
        raise ValueError("media URL must use http/https without embedded credentials")


class _HTTPOnlyRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, req, fp, code, msg, headers, newurl):
        _validate_http_url(newurl)
        return super().redirect_request(req, fp, code, msg, headers, newurl)


def _download_url(url: str, dest: Path, timeout: int = 30) -> bool:
    limit = int(positive_setting("STUDIO_RENDER_MAX_DOWNLOAD_BYTES", 200 * 1024 * 1024))
    try:
        check_execution()
        _validate_http_url(url)
        req = urllib.request.Request(url, method="GET")
        # No system proxy is needed for signed object transfers, including MinIO.
        opener = urllib.request.build_opener(urllib.request.ProxyHandler({}), _HTTPOnlyRedirect())
        request_timeout = min(float(timeout), 5.0)
        if control := current_control():
            request_timeout = min(request_timeout, control.remaining())
        with opener.open(req, timeout=request_timeout) as resp, dest.open("wb") as output:
            if (declared := resp.headers.get("Content-Length")) is not None and int(declared) > limit:
                raise ValueError("media download exceeds byte limit")
            count = 0
            while True:
                check_execution()
                chunk = resp.read(min(64 * 1024, limit - count + 1))
                if not chunk:
                    break
                count += len(chunk)
                if count > limit:
                    raise ValueError("media download exceeds byte limit")
                if control := current_control():
                    control.consume_download(len(chunk))
                output.write(chunk)
        if count == 0:
            raise ValueError("media download is empty")
        check_execution()
        return True
    except Exception:
        dest.unlink(missing_ok=True)
        raise


def _safe_image(path: Path) -> Image.Image:
    check_execution()
    if not path.exists():
        raise FileNotFoundError(f"image file not found: {path.name}")
    if path.stat().st_size == 0:
        raise ValueError("image file is empty (0 bytes)")
    with warnings.catch_warnings():
        warnings.simplefilter("error", Image.DecompressionBombWarning)
        with Image.open(path) as source:
            if source.width <= 0 or source.height <= 0 or source.width * source.height > positive_setting("STUDIO_RENDER_MAX_IMAGE_PIXELS", 16_000_000):
                raise ValueError("image exceeds pixel limit")
            source.load()
            return source.convert("RGBA")


def render_card_png(
    out_png: Path,
    *,
    aspect: str,
    title: str,
    prompt: str,
    narration: str = "",
    badge: str = "STUDIO CARD",
    accent_hex: str = "#38BDF8",
    provider_label: str = "builtin_studio",
    character_name: str = "",
    voice_name: str = "",
    visual_style: str = "default",
    chart_bars: list[dict[str, Any]] | None = None,
    ref_image_path: Path | None = None,
    auto_healed: AutoHealCollector | None = None,
) -> tuple[int, int]:
    width, height = ASPECT_DIMENSIONS.get(aspect, (720, 1280))
    accent = _hex_to_rgb(accent_hex)
    bg_top = (11, 13, 20)
    bg_bot = (18, 22, 34)

    img = Image.new("RGB", (width, height), bg_top)
    draw = ImageDraw.Draw(img, "RGBA")

    # Subtle vertical gradient
    for y in range(0, height, 4):
        t = y / max(height - 1, 1)
        r = int(bg_top[0] + (bg_bot[0] - bg_top[0]) * t)
        g = int(bg_top[1] + (bg_bot[1] - bg_top[1]) * t)
        b = int(bg_top[2] + (bg_bot[2] - bg_top[2]) * t)
        draw.rectangle([(0, y), (width, min(y + 4, height))], fill=(r, g, b, 255))

    # Subtle studio grid lines
    grid_step = 64
    for gx in range(0, width, grid_step):
        draw.line([(gx, 0), (gx, height)], fill=(255, 255, 255, 10), width=1)
    for gy in range(0, height, grid_step):
        draw.line([(0, gy), (width, gy)], fill=(255, 255, 255, 10), width=1)

    # Top accent glow bar + soft corner radial highlight
    draw.rectangle([(0, 0), (width, 8)], fill=(*accent, 255))
    draw.ellipse(
        [(-width // 4, -height // 6), (width // 2, height // 3)],
        fill=(*accent, 28),
    )

    pad = max(36, width // 14)
    card_top = pad + 18
    card_bot = height - pad - 18

    # Main translucent glass card
    draw.rounded_rectangle(
        [(pad, card_top), (width - pad, card_bot)],
        radius=28,
        fill=(22, 27, 40, 220),
        outline=(*accent, 110),
        width=2,
    )

    # Fonts scaled to canvas width
    scale = width / 720.0
    min_scale = min(scale, 1.25)
    base_badge_px = max(16, int(20 * scale))
    base_title_px = max(24, int(34 * scale))
    base_body_px = max(26, int(40 * scale))
    f_meta = _load_font(max(15, int(18 * scale)))
    base_sub_px = max(20, int(26 * scale))

    inner_x = pad + 34
    inner_w = width - 2 * inner_x
    cursor_y = card_top + 32

    # Badge pill + provider pill
    badge_raw = " ".join((badge or "STUDIO CARD").upper().split()) or "STUDIO CARD"
    pill_w = min(inner_w, int(240 * scale))
    badge_clamped = clamp_caption(
        badge_raw,
        load_font=_load_font,
        max_width_px=max(80, pill_w - 32),
        max_height_px=max(24, int(34 * scale)),
        base_font_px=base_badge_px,
        min_font_px=max(11, int(12 * min_scale)),
        base_max_lines=1,
        hard_max_lines=1,
        line_spacing=1.15,
    )
    badge_text = badge_clamped.lines[0] if badge_clamped.lines else "STUDIO CARD"
    f_badge = _load_font(badge_clamped.font_px)
    if badge_clamped.healed and auto_healed is not None:
        auto_healed.record(REPAIR_CLAMP_OVERLONG_CAPTION, "badge", badge_clamped.detail)

    draw.rounded_rectangle(
        [(inner_x, cursor_y), (inner_x + pill_w, cursor_y + int(38 * scale))],
        radius=19,
        fill=(*accent, 48),
        outline=(*accent, 200),
        width=2,
    )
    draw.text((inner_x + 16, cursor_y + 7), badge_text, font=f_badge, fill=(245, 248, 255, 255))

    prov_text = f"SRC: {provider_label}"
    draw.text(
        (width - inner_x - int(220 * scale), cursor_y + 9),
        prov_text[:24],
        font=f_meta,
        fill=(161, 172, 194, 230),
    )
    cursor_y += int(62 * scale)

    # Optional character / voice binding chips
    chips: list[str] = []
    if character_name:
        chips.append(f"角色: {character_name}")
    if voice_name:
        chips.append(f"聲音: {voice_name}")
    if chips:
        chip_x = inner_x
        for ch_text in chips:
            cw = min(inner_w // 2, int((len(ch_text) * 16 + 34) * scale))
            draw.rounded_rectangle(
                [(chip_x, cursor_y), (chip_x + cw, cursor_y + int(34 * scale))],
                radius=12,
                fill=(39, 46, 66, 235),
                outline=(148, 163, 184, 90),
                width=1,
            )
            draw.text((chip_x + 12, cursor_y + 6), ch_text[:18], font=f_meta, fill=(226, 232, 240, 255))
            chip_x += cw + 12
        cursor_y += int(48 * scale)

    # Shot title (deterministic wrap + bounded font downscale + ellipsis fallback)
    if title:
        title_clamped = clamp_caption(
            title,
            load_font=_load_font,
            max_width_px=inner_w,
            max_height_px=max(int(52 * scale), int(round(base_title_px * 1.25 * 2))),
            base_font_px=base_title_px,
            min_font_px=max(14, int(18 * min_scale)),
            base_max_lines=1,
            hard_max_lines=2,
            line_spacing=1.25,
        )
        if title_clamped.healed and auto_healed is not None:
            auto_healed.record(REPAIR_CLAMP_OVERLONG_CAPTION, "title", title_clamped.detail)
        f_title = _load_font(title_clamped.font_px)
        for tline in title_clamped.lines:
            draw.text((inner_x, cursor_y), tline, font=f_title, fill=(*accent, 255))
            cursor_y += title_clamped.line_height_px
        cursor_y += max(8, int(10 * scale))

    # Optional reference image thumbnail (enforce hard caps BEFORE odd-dimension padding)
    if ref_image_path is not None:
        ref_rgba = _safe_image(ref_image_path)
        ref_rgba, ref_padded, orig_dim, even_dim = pad_image_even(ref_rgba, fill=(11, 13, 20, 255))
        if ref_padded and auto_healed is not None:
            auto_healed.record(
                REPAIR_PAD_EVEN_DIMENSIONS,
                "ref_image",
                f"padded odd dimensions {orig_dim[0]}x{orig_dim[1]} to {even_dim[0]}x{even_dim[1]} preserving aspect ratio",
            )
        ref_img = ref_rgba.convert("RGB")
        thumb_h = int(170 * scale)
        thumb_w = min(int(thumb_h * (ref_img.width / max(ref_img.height, 1))), inner_w)
        ref_img = ref_img.resize((max(1, thumb_w), max(1, thumb_h)))
        img.paste(ref_img, (inner_x, cursor_y))
        draw.rectangle([(inner_x, cursor_y), (inner_x + thumb_w, cursor_y + thumb_h)], outline=(*accent, 180), width=2)
        cursor_y += thumb_h + int(24 * scale)

    # Main visual prompt headline
    body_base_lines = 3 if aspect == "16:9" else 5
    body_hard_lines = 5 if aspect == "16:9" else 8
    body_clamped = clamp_caption(
        prompt or title or "Studio Hub Shot",
        load_font=_load_font,
        max_width_px=inner_w,
        max_height_px=int(body_base_lines * (56 * scale)),
        base_font_px=base_body_px,
        min_font_px=max(14, int(18 * min_scale)),
        base_max_lines=body_base_lines,
        hard_max_lines=body_hard_lines,
        line_spacing=1.4,
    )
    if body_clamped.healed and auto_healed is not None:
        auto_healed.record(REPAIR_CLAMP_OVERLONG_CAPTION, "prompt", body_clamped.detail)
    f_body = _load_font(body_clamped.font_px)
    for line in body_clamped.lines:
        draw.text((inner_x, cursor_y), line, font=f_body, fill=(248, 250, 252, 255))
        cursor_y += body_clamped.line_height_px

    # Optional data chart block for explainer packs
    if visual_style == "data_chart" or (chart_bars and len(chart_bars) > 0):
        bars = chart_bars or [
            {"label": "舊流程", "value": 82},
            {"label": "Studio Hub", "value": 24},
        ]
        cursor_y += int(20 * scale)
        bar_max_w = inner_w - int(150 * scale)
        for idx, bar in enumerate(bars[:4]):
            label = str(bar.get("label", f"項 {idx + 1}"))[:12]
            val = max(5, min(100, int(bar.get("value", 50))))
            bar_y = cursor_y + idx * int(44 * scale)
            if bar_y + int(34 * scale) > card_bot - int(140 * scale):
                break
            draw.text((inner_x, bar_y + 4), label, font=f_meta, fill=(203, 213, 225, 255))
            bx = inner_x + int(130 * scale)
            bw = max(24, int(bar_max_w * (val / 100.0)))
            draw.rounded_rectangle(
                [(bx, bar_y + 2), (bx + bar_max_w, bar_y + int(28 * scale))],
                radius=8,
                fill=(30, 41, 59, 200),
            )
            fill_c = (*accent, 230) if idx == len(bars) - 1 else (148, 163, 184, 190)
            draw.rounded_rectangle(
                [(bx, bar_y + 2), (bx + bw, bar_y + int(28 * scale))],
                radius=8,
                fill=fill_c,
            )
            draw.text((bx + bw + 8, bar_y + 4), f"{val}%", font=f_meta, fill=(241, 245, 249, 255))

    # Bottom subtitle capsule (Narration) — placed inside 9:16 / 16:9 safe zone above player controls
    if narration:
        sub_base_line_h = max(int(36 * scale), int(round(base_sub_px * 1.38)))
        sub_clamped = clamp_caption(
            narration,
            load_font=_load_font,
            max_width_px=max(80, inner_w - 16),
            max_height_px=2 * sub_base_line_h,
            base_font_px=base_sub_px,
            min_font_px=max(12, int(14 * min_scale)),
            base_max_lines=2,
            hard_max_lines=4,
            line_spacing=1.38,
        )
        if sub_clamped.healed and auto_healed is not None:
            auto_healed.record(REPAIR_CLAMP_OVERLONG_CAPTION, "narration", sub_clamped.detail)
        if sub_clamped.lines:
            f_sub = _load_font(sub_clamped.font_px)
            box_h = int(28 * scale) + len(sub_clamped.lines) * sub_clamped.line_height_px
            safe_bottom_pad = int(170 * scale) if aspect == "9:16" else int(96 * scale)
            sub_bottom = card_bot - safe_bottom_pad
            sub_top = max(card_top + 16, sub_bottom - box_h)
            draw.rounded_rectangle(
                [(inner_x - 8, sub_top), (width - inner_x + 8, sub_bottom)],
                radius=16,
                fill=(7, 10, 18, 235),
                outline=(*accent, 140),
                width=2,
            )
            sy = sub_top + int(14 * scale)
            for sl in sub_clamped.lines:
                draw.text((inner_x + 8, sy), sl, font=f_sub, fill=(255, 255, 255, 255))
                sy += sub_clamped.line_height_px

    out_png.parent.mkdir(parents=True, exist_ok=True)
    img.save(out_png, format="PNG")
    return width, height


@dataclass
class RenderOutput:
    video_path: Path
    manifest_path: Path
    duration_ms: int
    width: int
    height: int
    auto_healed: list[dict[str, str]] = field(default_factory=list)
    qc_report: dict[str, Any] = field(default_factory=dict)
    qc_report_path: Path | None = None


def render_shot_card_mp4(
    work_dir: Path,
    *,
    aspect: str,
    duration_ms: int,
    title: str,
    prompt: str,
    narration: str = "",
    badge: str = "STUDIO CARD",
    accent_hex: str = "#38BDF8",
    provider_label: str = "builtin_studio",
    character_name: str = "",
    voice_name: str = "",
    visual_style: str = "default",
    chart_bars: list[dict[str, Any]] | None = None,
    ref_image_url: str | None = None,
    output_name: str = "shot.mp4",
) -> RenderOutput:
    check_execution()
    if Path(output_name).name != output_name or any(c in output_name for c in ("/", "\\", ":")) or not output_name.endswith(".mp4"):
        raise ValueError("output_name must be a local MP4 filename")
    work_dir.mkdir(parents=True, exist_ok=True)
    dur_ms = int(duration_ms or 3000)
    if dur_ms < 500 or dur_ms > positive_setting("STUDIO_RENDER_MAX_CLIP_SECONDS", 60) * 1000:
        raise ValueError("shot duration exceeds clip duration limit")
    dur_sec = dur_ms / 1000.0

    heals = AutoHealCollector()
    ref_path: Path | None = None
    if ref_image_url:
        cand = work_dir / "ref_asset.img"
        if _download_url(ref_image_url, cand):
            ref_path = cand

    png_path = work_dir / f"{Path(output_name).stem}.png"
    w, h = render_card_png(
        png_path,
        aspect=aspect,
        title=title,
        prompt=prompt,
        narration=narration,
        badge=badge,
        accent_hex=accent_hex,
        provider_label=provider_label,
        character_name=character_name,
        voice_name=voice_name,
        visual_style=visual_style,
        chart_bars=chart_bars,
        ref_image_path=ref_path,
        auto_healed=heals,
    )

    out_mp4 = work_dir / output_name
    fade_out_start = max(0.0, dur_sec - 0.25)
    vf = f"scale={w}:{h},format=yuv420p,fade=t=in:st=0:d=0.2,fade=t=out:st={fade_out_start:.2f}:d=0.2"
    # Soft unobtrusive stereo audio bed so HTML5 players & NLE timeline concatenation always have clean 48kHz AAC.
    af = f"volume=0.03,afade=t=in:st=0:d=0.15,afade=t=out:st={fade_out_start:.2f}:d=0.2"

    _run_ffmpeg([
        "-loop", "1",
        "-t", f"{dur_sec:.3f}",
        "-i", str(png_path),
        "-f", "lavfi",
        "-t", f"{dur_sec:.3f}",
        "-i", "sine=frequency=220:sample_rate=48000",
        "-vf", vf,
        "-af", af,
        "-r", "30",
        "-c:v", "libx264",
        "-threads", "2",
        "-preset", "ultrafast",
        "-tune", "stillimage",
        "-pix_fmt", "yuv420p",
        "-c:a", "aac",
        "-ac", "2",
        "-ar", "48000",
        "-b:a", "128k",
        "-maxrate", "4M", "-bufsize", "8M",
        "-shortest",
        "-movflags", "+faststart",
        str(out_mp4),
    ])

    auto_healed_list = heals.to_list()
    manifest_path = work_dir / f"{Path(output_name).stem}_manifest.json"
    manifest = {
        "renderer": "studio_renderer_v1",
        "aspect": aspect,
        "width": w,
        "height": h,
        "duration_ms": dur_ms,
        "provider": provider_label,
        "title": title,
        "visual_style": visual_style,
        "auto_healed": auto_healed_list,
    }
    manifest_path.write_text(json.dumps(manifest, ensure_ascii=False, indent=2), encoding="utf-8")

    qc_report = {
        "renderer": "studio_renderer_v1",
        "aspect": aspect,
        "width": w,
        "height": h,
        "duration_ms": dur_ms,
        "auto_healed": auto_healed_list,
    }
    qc_report_path = work_dir / f"{Path(output_name).stem}_qc_report.json"
    qc_report_path.write_text(json.dumps(qc_report, ensure_ascii=False, indent=2), encoding="utf-8")

    return RenderOutput(
        video_path=out_mp4,
        manifest_path=manifest_path,
        duration_ms=dur_ms,
        width=w,
        height=h,
        auto_healed=auto_healed_list,
        qc_report=qc_report,
        qc_report_path=qc_report_path,
    )


def _is_still_image(info: dict[str, Any]) -> bool:
    return info.get("format", {}).get("format_name") in ("png_pipe", "jpeg_pipe", "webp_pipe", "image2")


_MEDIA_INPUT_FLAGS = ["-threads", "1", "-protocol_whitelist", "file,pipe", "-format_whitelist",
                      "mov,matroska,webm,wav,mp3,ogg,flac,image2,png_pipe,jpeg_pipe,webp_pipe,gif,aac"]
_ENCODE_FLAGS = ["-r", "30", "-c:v", "libx264", "-threads", "2", "-preset", "ultrafast", "-pix_fmt", "yuv420p",
                 "-maxrate", "4M", "-bufsize", "8M", "-c:a", "aac", "-ac", "2", "-ar", "48000", "-b:a", "128k"]
_POSITIONS = {
    "top-left": ("20", "20"), "top-right": ("main_w-overlay_w-20", "20"),
    "bottom-left": ("20", "main_h-overlay_h-20"),
    "bottom-right": ("main_w-overlay_w-20", "main_h-overlay_h-20"),
    "center": ("(main_w-overlay_w)/2", "(main_h-overlay_h)/2"),
}


def _normalize_segment(
    src: Path,
    dst: Path,
    width: int,
    height: int,
    fallback_dur_sec: float,
    *,
    volume: float = 1.0,
    info: dict[str, Any] | None = None,
    auto_healed: AutoHealCollector | None = None,
    target: str = "segment",
) -> None:
    duration = float(fallback_dur_sec)
    if not math.isfinite(duration) or duration <= 0 or duration > positive_setting("STUDIO_RENDER_MAX_CLIP_SECONDS", 60):
        raise ValueError("media segment exceeds duration limit")
    if src.exists() and src.stat().st_size == 0:
        raise ValueError("media file is empty (0 bytes)")
    info = info if info is not None else _probe_media(src)
    inspection = inspect_media_info(info)
    if not inspection.has_video:
        raise ValueError("video take has no decodable video stream")

    input_args = [*_MEDIA_INPUT_FLAGS]
    pad_even = inspection.needs_even_pad
    pad_detail: str | None = None
    if inspection.needs_even_pad and inspection.width is not None and inspection.height is not None:
        pad_detail = f"padded odd dimensions {inspection.width}x{inspection.height} to {inspection.even_width}x{inspection.even_height}"

    if _is_still_image(info):
        still_img = _safe_image(src)
        still_img, img_padded, orig_dim, even_dim = pad_image_even(still_img, fill=(11, 13, 20, 255))
        if img_padded:
            pad_even = True
            pad_detail = f"padded odd dimensions {orig_dim[0]}x{orig_dim[1]} to {even_dim[0]}x{even_dim[1]}"
        still = dst.with_name("source_still.png")
        still_img.save(still, "PNG")
        src = still
        input_args += ["-loop", "1"]

    if pad_even and auto_healed is not None:
        auto_healed.record(
            REPAIR_PAD_EVEN_DIMENSIONS,
            target,
            pad_detail or "padded odd dimensions to even pixels for yuv420p compatibility",
        )

    input_args += ["-t", f"{duration:.3f}", "-i", str(src)]
    vf_prefix = f"{EVEN_PAD_FILTER}:color=#0B0D14," if pad_even else ""
    vf = (
        f"{vf_prefix}scale={width}:{height}:force_original_aspect_ratio=decrease,"
        f"pad={width}:{height}:(ow-iw)/2:(oh-ih)/2:color=#0B0D14,setsar=1,"
        f"fps=30,tpad=stop_mode=clone:stop_duration={duration:.3f},"
        f"trim=duration={duration:.3f},setpts=PTS-STARTPTS,format=yuv420p"
    )

    if not inspection.has_audio:
        input_args += build_bounded_silence_input(duration)
        audio_index = "1:a:0"
        af = f"{AUDIO_NORMALIZE_FILTER},atrim=duration={duration:.3f},asetpts=PTS-STARTPTS,volume={volume:.6f}"
        if auto_healed is not None:
            auto_healed.record(
                REPAIR_INJECT_BOUNDED_SILENCE,
                target,
                f"synthesized {int(round(duration * 1000))}ms bounded 48000Hz stereo silence for video clip without audio stream",
            )
    else:
        audio_index = "0:a:0"
        af = f"{AUDIO_NORMALIZE_FILTER},asetpts=PTS-STARTPTS,apad,atrim=duration={duration:.3f},volume={volume:.6f}"
        if inspection.needs_audio_normalize and auto_healed is not None:
            sr_desc = f"{inspection.sample_rate}Hz" if inspection.sample_rate is not None else "unknown-Hz"
            ch_desc = f"{inspection.channels}ch" if inspection.channels is not None else (inspection.channel_layout or "unknown-ch")
            auto_healed.record(
                REPAIR_NORMALIZE_AUDIO_48K_STEREO,
                target,
                f"normalized audio ({sr_desc}, {ch_desc}) to 48000Hz stereo fltp",
            )

    _run_ffmpeg([*input_args, "-map", "0:v:0", "-map", audio_index, "-vf", vf, "-af", af,
                 *_ENCODE_FLAGS, "-t", f"{duration:.3f}", "-movflags", "+faststart", str(dst)])


def _blank_segment(dst: Path, width: int, height: int, duration_ms: int) -> None:
    duration = duration_ms / 1000.0
    max_timeline = positive_setting("STUDIO_RENDER_MAX_TIMELINE_SECONDS", 600)
    _run_ffmpeg(["-f", "lavfi", "-i", f"color=c=#0B0D14:s={width}x{height}:r=30:d={duration:.3f}",
                 *build_bounded_silence_input(duration, max_seconds=max_timeline),
                 *_ENCODE_FLAGS, "-t", f"{duration:.3f}", str(dst)], compose=True)


def _clip_number(value: Any, name: str, minimum: float, maximum: float, *, integral: bool = False) -> float | int:
    if isinstance(value, bool):
        raise ValueError(f"{name} must be numeric")
    try:
        number = float(value)
    except (TypeError, ValueError) as exc:
        raise ValueError(f"{name} must be numeric") from exc
    if not math.isfinite(number) or number < minimum or number > maximum or (integral and number != int(number)):
        raise ValueError(f"{name} is outside its allowed range")
    return int(number) if integral else number


def _timeline_plan(clips: list[dict[str, Any]]) -> tuple[list[dict[str, Any]], int]:
    if not clips or len(clips) > positive_setting("STUDIO_RENDER_MAX_CLIPS", 128):
        raise ValueError("timeline clip count is outside its allowed range")
    maximum = int(positive_setting("STUDIO_RENDER_MAX_TIMELINE_SECONDS", 600) * 1000)
    max_clip = int(positive_setting("STUDIO_RENDER_MAX_CLIP_SECONDS", 60) * 1000)
    cursor, plan = 0, []
    for index, clip in enumerate(clips):
        check_execution()
        if not isinstance(clip, dict):
            raise ValueError("timeline clip must be an object")
        params = clip.get("params") if isinstance(clip.get("params"), dict) else {}
        track = clip.get("track") or "video"
        if track not in ("video", "voice", "sfx", "overlay"):
            raise ValueError("timeline track is not supported")
        duration = _clip_number(clip.get("duration_ms", 3000), "duration_ms", 1, max_clip, integral=True)
        start = _clip_number(clip.get("start_ms", params.get("start_ms", cursor if track == "video" else 0)),
                             "start_ms", 0, maximum, integral=True)
        volume = _clip_number(clip.get("volume", params.get("volume", 1)), "volume", 0, 4)
        opacity = _clip_number(clip.get("opacity", params.get("opacity", 1)), "opacity", 0, 1)
        position = clip.get("position", params.get("position", "center"))
        if not isinstance(position, str) or position not in _POSITIONS:
            raise ValueError("overlay position is not supported")
        if track == "video":
            cursor = max(cursor, start + duration)
        plan.append({**clip, "index": index, "track": track, "start_ms": start, "duration_ms": duration,
                     "requested_duration_ms": duration, "volume": volume, "opacity": opacity,
                     "position": position, "params": params})
    videos = sorted((c for c in plan if c["track"] == "video"), key=lambda c: (c["start_ms"], c["index"]))
    if not videos:
        raise ValueError("timeline needs at least one video track")
    end = 0
    for clip in videos:
        if clip["start_ms"] < end:
            raise ValueError("video clips overlap")
        end = clip["start_ms"] + clip["duration_ms"]
    if end > maximum:
        raise ValueError("timeline exceeds duration limit")
    for clip in plan:
        if clip["track"] != "video":
            if clip["start_ms"] >= end:
                raise ValueError("auxiliary track starts beyond the video timeline")
            clip["duration_ms"] = min(clip["duration_ms"], end - clip["start_ms"])
    return plan, end


def _text_overlay(
    path: Path,
    text: str,
    width: int,
    height: int,
    *,
    auto_healed: AutoHealCollector | None = None,
    target: str = "overlay",
) -> None:
    check_execution()
    base_font_px = max(18, min(42, width // 20))
    max_text_w = max(40, width - 120)
    max_text_h = max(60, min(height - 80, 6 * (base_font_px + 12)))
    clamped = clamp_caption(
        text,
        load_font=_load_font,
        max_width_px=max_text_w,
        max_height_px=max_text_h,
        base_font_px=base_font_px,
        min_font_px=14,
        base_max_lines=6,
        hard_max_lines=10,
        line_spacing=1.35,
    )
    if not clamped.lines:
        raise ValueError("text overlay needs nonempty text or media")
    if clamped.healed and auto_healed is not None:
        auto_healed.record(REPAIR_CLAMP_OVERLONG_CAPTION, target, clamped.detail)
    canvas_w = even_ceil(max(2, min(width - 40, width - 80)))
    canvas_h = even_ceil(max(2, min(height - 40, 40 + len(clamped.lines) * clamped.line_height_px)))
    image = Image.new("RGBA", (canvas_w, canvas_h), (0, 0, 0, 0))
    draw = ImageDraw.Draw(image)
    font = _load_font(clamped.font_px)
    for index, line in enumerate(clamped.lines):
        draw.text(
            (20, 20 + index * clamped.line_height_px),
            line,
            font=font,
            fill=(255, 255, 255, 255),
            stroke_width=2,
            stroke_fill=(0, 0, 0, 220),
        )
    image.save(path, "PNG")


def _actual_duration_ms(info: dict[str, Any]) -> int:
    try:
        value = float(info.get("format", {}).get("duration", 0))
    except (TypeError, ValueError) as exc:
        raise ValueError("output duration could not be measured") from exc
    if not math.isfinite(value) or value <= 0:
        raise ValueError("output duration could not be measured")
    return round(value * 1000)


def compose_project_timeline(
    work_dir: Path, *, project_title: str, pack_slug: str, aspect: str,
    clips: list[dict[str, Any]], asset_urls: dict[str, str] | None = None,
) -> RenderOutput:
    """Render a video base, mix audio-only voice/SFX and overlay images/video/text."""
    check_execution()
    plan, duration_ms = _timeline_plan(clips)
    if aspect not in ASPECT_DIMENSIONS:
        raise ValueError("unsupported timeline aspect")
    width, height = ASPECT_DIMENSIONS[aspect]
    work_dir.mkdir(parents=True, exist_ok=True)
    heals = AutoHealCollector()
    urls = asset_urls or {}
    videos = sorted((c for c in plan if c["track"] == "video"), key=lambda c: (c["start_ms"], c["index"]))
    auxiliary = [c for c in plan if c["track"] != "video"]
    total_downloaded = 0
    for clip in plan:
        check_execution()
        # Never put shot keys, titles, providers or other client metadata in paths.
        seg_dir = work_dir / f"seg_{clip['index']:03d}"
        seg_dir.mkdir(parents=True, exist_ok=True)
        clip["directory"] = seg_dir
        clip_target = f"{clip['track']}[{clip['index']}]"
        clip["heal_target"] = clip_target
        storage_key = str(clip.get("storage_key") or "")
        clip["source_used"] = "builtin_card" if clip["track"] == "video" else "generated_text_overlay"
        if storage_key:
            if storage_key not in urls or not urls[storage_key]:
                raise ValueError("selected take has no media download URL")
            source = seg_dir / "source.media"
            _download_url(urls[storage_key], source)
            file_size = source.stat().st_size
            if file_size == 0:
                raise ValueError("media file is empty (0 bytes)")
            total_downloaded += file_size
            if total_downloaded > positive_setting("STUDIO_RENDER_MAX_TOTAL_DOWNLOAD_BYTES", 512 * 1024 * 1024):
                raise ValueError("timeline exceeds total download byte limit")
            info = _probe_media(source)
            inspection = inspect_media_info(info)
            expected = "audio" if clip["track"] in ("voice", "sfx") else "video"
            has_expected = inspection.has_audio if expected == "audio" else inspection.has_video
            if not has_expected:
                raise ValueError(f"{clip['track']} take has no decodable {expected} stream")
            clip["source"], clip["info"], clip["inspection"] = source, info, inspection
            clip["source_used"] = str(clip.get("take_provider") or clip.get("provider") or "take")
        elif clip["track"] in ("voice", "sfx"):
            raise ValueError("voice/sfx track requires an audio take")
        if clip["track"] == "overlay":
            image = seg_dir / "overlay.png"
            if "source" not in clip:
                _text_overlay(
                    image,
                    str(clip.get("text") or clip.get("narration") or clip.get("prompt") or clip.get("shot_title") or ""),
                    width,
                    height,
                    auto_healed=heals,
                    target=f"{clip_target}:text",
                )
                clip["source"], clip["still"] = image, True
            elif _is_still_image(clip["info"]):
                rgba = _safe_image(clip["source"])
                rgba, img_padded, orig_dim, even_dim = pad_image_even(rgba, fill=(0, 0, 0, 0))
                if img_padded:
                    heals.record(
                        REPAIR_PAD_EVEN_DIMENSIONS,
                        clip_target,
                        f"padded odd dimensions {orig_dim[0]}x{orig_dim[1]} to {even_dim[0]}x{even_dim[1]} preserving aspect ratio",
                    )
                rgba.thumbnail((max(2, (width - 40) // 2 * 2), max(2, (height - 40) // 2 * 2)))
                rgba, _, _, _ = pad_image_even(rgba, fill=(0, 0, 0, 0))
                rgba.save(image, "PNG")
                clip["source"], clip["still"] = image, True
            else:
                clip["still"] = False
                if clip["inspection"].needs_even_pad:
                    clip["pad_even_video"] = True
                    heals.record(
                        REPAIR_PAD_EVEN_DIMENSIONS,
                        clip_target,
                        f"padded odd dimensions {clip['inspection'].width}x{clip['inspection'].height} to "
                        f"{clip['inspection'].even_width}x{clip['inspection'].even_height}",
                    )
    normalized, gaps, cursor = [], [], 0
    for index, clip in enumerate(videos):
        check_execution()
        if clip["start_ms"] > cursor:
            gap_path = work_dir / f"gap_{index:03d}.mp4"
            _blank_segment(gap_path, width, height, clip["start_ms"] - cursor)
            normalized.append((gap_path, clip["start_ms"] - cursor))
            gaps.append({"start_ms": cursor, "duration_ms": clip["start_ms"] - cursor})
        segment = clip["directory"] / "norm.mp4"
        if "source" in clip:
            _normalize_segment(
                clip["source"],
                segment,
                width,
                height,
                clip["duration_ms"] / 1000,
                volume=clip["volume"],
                info=clip["info"],
                auto_healed=heals,
                target=clip["heal_target"],
            )
        else:
            params = clip["params"]
            rendered = render_shot_card_mp4(
                clip["directory"], aspect=aspect, duration_ms=clip["duration_ms"],
                title=str(clip.get("shot_title") or clip.get("shot_key") or "Shot"),
                prompt=str(clip.get("prompt") or clip.get("shot_title") or "Shot"),
                narration=str(clip.get("narration") or ""), badge=str(params.get("badge") or "STUDIO PREVIEW"),
                accent_hex=str(params.get("accent_color") or "#38BDF8"), provider_label=str(clip.get("provider") or "builtin_studio"),
                visual_style=str(params.get("visual_style") or "default"),
                chart_bars=params.get("chart_bars") if isinstance(params.get("chart_bars"), list) else None,
                output_name="card.mp4",
            )
            heals.extend(rendered.auto_healed, target_prefix=clip["heal_target"])
            _normalize_segment(rendered.video_path, segment, width, height, clip["duration_ms"] / 1000, volume=clip["volume"])
        normalized.append((segment, clip["duration_ms"]))
        cursor = clip["start_ms"] + clip["duration_ms"]
    base = work_dir / "base.mp4"
    concat_args, concat_filters, concat_inputs = [], [], []
    for input_index, (path, segment_ms) in enumerate(normalized):
        segment_seconds = segment_ms / 1000
        concat_args += [*_MEDIA_INPUT_FLAGS, "-i", str(path)]
        # AAC packets carry encoder priming and padding. Decode each segment,
        # trim to its intended samples and reset PTS before concatenation;
        # copying packets from independent encoders can produce backward DTS.
        concat_filters += [
            f"[{input_index}:v]trim=duration={segment_seconds:.3f},setpts=PTS-STARTPTS[cv{input_index}]",
            f"[{input_index}:a]aresample=48000,atrim=duration={segment_seconds:.3f},asetpts=PTS-STARTPTS,"
            f"aformat=sample_fmts=fltp:channel_layouts=stereo[ca{input_index}]",
        ]
        concat_inputs += [f"[cv{input_index}][ca{input_index}]"]
    concat_filters.append("".join(concat_inputs) + f"concat=n={len(normalized)}:v=1:a=1[basev][basea]")
    _run_ffmpeg([*concat_args, "-filter_complex", ";".join(concat_filters), "-map", "[basev]", "-map", "[basea]",
                 *_ENCODE_FLAGS, "-t", f"{duration_ms / 1000:.3f}", "-movflags", "+faststart", str(base)], compose=True)
    args = [*_MEDIA_INPUT_FLAGS, "-i", str(base)]
    filters = [f"[0:a]{AUDIO_NORMALIZE_FILTER},atrim=duration={duration_ms / 1000:.3f},asetpts=PTS-STARTPTS[basea]"]
    audio_labels, video_label = ["[basea]"], "[0:v]"
    for input_index, clip in enumerate(auxiliary, 1):
        duration, start = clip["duration_ms"] / 1000, clip["start_ms"] / 1000
        args += [*_MEDIA_INPUT_FLAGS]
        if clip.get("still"):
            args += ["-loop", "1"]
        args += ["-t", f"{duration:.3f}", "-i", str(clip["source"])]
        if clip["track"] in ("voice", "sfx"):
            inspection = clip["inspection"]
            if inspection.needs_audio_normalize:
                sr_desc = f"{inspection.sample_rate}Hz" if inspection.sample_rate is not None else "unknown-Hz"
                ch_desc = f"{inspection.channels}ch" if inspection.channels is not None else (inspection.channel_layout or "unknown-ch")
                heals.record(
                    REPAIR_NORMALIZE_AUDIO_48K_STEREO,
                    clip["heal_target"],
                    f"normalized audio ({sr_desc}, {ch_desc}) to 48000Hz stereo fltp",
                )
            label = f"a{input_index}"
            filters.append(f"[{input_index}:a]atrim=duration={duration:.3f},asetpts=PTS-STARTPTS,{AUDIO_NORMALIZE_FILTER},"
                           f"apad,atrim=duration={duration:.3f},"
                           f"volume={clip['volume']:.6f},adelay={clip['start_ms']}:all=1[{label}]")
            audio_labels.append(f"[{label}]")
        else:
            overlay, next_video = f"overlay{input_index}", f"v{input_index}"
            pad_prefix = f"format=rgba,{EVEN_PAD_FILTER}:color=black@0," if clip.get("pad_even_video") else ""
            filters.append(f"[{input_index}:v]{pad_prefix}scale=w='min(iw,{width - 40})':h='min(ih,{height - 40})':force_original_aspect_ratio=decrease,"
                           f"setsar=1,fps=30,format=rgba,colorchannelmixer=aa={clip['opacity']:.6f},"
                           f"tpad=stop_mode=clone:stop_duration={duration:.3f},trim=duration={duration:.3f},"
                           f"setpts=PTS-STARTPTS+{start:.3f}/TB[{overlay}]")
            x, y = _POSITIONS[clip["position"]]
            filters.append(f"{video_label}[{overlay}]overlay=x={x}:y={y}:enable='between(t,{start:.3f},{start + duration:.3f})':"
                           f"eof_action=pass:repeatlast=0[{next_video}]")
            video_label = f"[{next_video}]"
    if len(audio_labels) > 1:
        filters.append("".join(audio_labels) + f"amix=inputs={len(audio_labels)}:duration=first:dropout_transition=0:normalize=0[aout]")
    else:
        filters.append("[basea]anull[aout]")
    filters.append(f"{video_label}format=yuv420p[vout]")
    out = work_dir / "master.mp4"
    _run_ffmpeg([*args, "-filter_complex", ";".join(filters), "-map", "[vout]", "-map", "[aout]",
                 *_ENCODE_FLAGS, "-t", f"{duration_ms / 1000:.3f}", "-movflags", "+faststart", str(out)], compose=True)
    actual_duration = _actual_duration_ms(_probe_media(out))
    if actual_duration > positive_setting("STUDIO_RENDER_MAX_TIMELINE_SECONDS", 600) * 1000 + 100:
        raise ValueError("output exceeded timeline duration limit")
    tracks = []
    for clip in plan:
        tracks.append({key: clip.get(key, "") for key in ("index", "track", "shot_id", "shot_key", "shot_title", "take_id", "take_no",
                                                         "storage_key", "source_used", "start_ms", "duration_ms", "requested_duration_ms",
                                                         "source_duration_ms", "volume", "position", "opacity")})
        tracks[-1]["end_ms"] = clip["start_ms"] + clip["duration_ms"]
    auto_healed_list = heals.to_list()
    manifest = {
        "schema": "studio_hub_master_v2", "renderer": "studio_renderer_four_track_v1", "project_title": project_title,
        "pack_slug": pack_slug, "aspect": aspect, "width": width, "height": height,
        "total_duration_ms": actual_duration, "planned_duration_ms": duration_ms, "clip_count": len(plan), "tracks": tracks, "gaps": gaps,
        "auto_healed": auto_healed_list,
        "jianying_draft_skeleton": {
            "canvas_config": {"width": width, "height": height, "ratio": aspect}, "fps": 30,
            "segments": [{"track": clip["track"], "storage_key": str(clip.get("storage_key") or ""),
                          "target_timerange": {"start": clip["start_ms"] * 1000, "duration": clip["duration_ms"] * 1000},
                          "subtitle": str(clip.get("narration") or "")} for clip in plan],
        },
    }
    manifest_path = work_dir / "manifest.json"
    manifest_path.write_text(json.dumps(manifest, ensure_ascii=False, indent=2), encoding="utf-8")

    qc_report = {
        "renderer": "studio_renderer_four_track_v1",
        "aspect": aspect,
        "width": width,
        "height": height,
        "duration_ms": actual_duration,
        "planned_duration_ms": duration_ms,
        "clip_count": len(plan),
        "auto_healed": auto_healed_list,
    }
    qc_report_path = work_dir / "qc_report.json"
    qc_report_path.write_text(json.dumps(qc_report, ensure_ascii=False, indent=2), encoding="utf-8")

    return RenderOutput(
        video_path=out,
        manifest_path=manifest_path,
        duration_ms=actual_duration,
        width=width,
        height=height,
        auto_healed=auto_healed_list,
        qc_report=qc_report,
        qc_report_path=qc_report_path,
    )


def render_legacy_order_mp4(work_dir: Path, envelope: dict[str, Any]) -> RenderOutput:
    """Renders legacy Wave 1 Template Wall orders (meme-puppet-v1 / yt-explainer-v1) standalone
    without requiring any external project installation.
    """
    aspect = str(envelope.get("aspect") or "9:16")
    line_slug = str(envelope.get("line_slug") or "studio-short")
    mode = str(envelope.get("mode") or "preview_animatic")
    inputs = envelope.get("inputs") if isinstance(envelope.get("inputs"), dict) else {}

    raw_script = str(
        inputs.get("script_or_topic")
        or inputs.get("episode_script")
        or inputs.get("selling_points")
        or inputs.get("product_name")
        or "Studio Hub 獨立運算短片"
    ).strip()
    title = str(inputs.get("title") or inputs.get("product_name") or line_slug)

    parts = [p.strip() for p in raw_script.replace("。", "\n").replace("！", "\n").splitlines() if p.strip()]
    if not parts:
        parts = [raw_script]
    if len(parts) == 1:
        wrapped = textwrap.wrap(parts[0], width=28) or parts
        if len(wrapped) > 3:
            parts = [*wrapped[:2], " ".join(wrapped[2:])[: MAX_CAPTION_SCAN_CHARS * 2]]
        else:
            parts = wrapped

    accent = "#38BDF8" if "yt" in line_slug else "#F59E0B"
    badge_prefix = "PREVIEW" if mode == "preview_animatic" else "FINAL"
    clips = []
    for idx, text in enumerate(parts[:4]):
        clips.append({
            "shot_key": f"B{idx + 1:02d}",
            "shot_title": f"{title} · 第 {idx + 1} 段",
            "duration_ms": 2500,
            "prompt": text,
            "narration": text,
            "provider": "studio_renderer",
            "params": {
                "badge": f"{badge_prefix} · {line_slug}",
                "accent_color": accent,
                "visual_style": "data_chart" if ("yt" in line_slug and idx == 1) else "default",
            },
        })

    return compose_project_timeline(
        work_dir,
        project_title=title,
        pack_slug=line_slug,
        aspect=aspect,
        clips=clips,
        asset_urls=envelope.get("asset_urls") if isinstance(envelope.get("asset_urls"), dict) else {},
    )
