"""Deterministic pre-flight media inspection and Tier 2 self-repair helpers."""
from __future__ import annotations

import math
from dataclasses import dataclass
from typing import Any, Callable

from PIL import Image

from workers.studio_renderer.execution import positive_setting

REPAIR_PAD_EVEN_DIMENSIONS = "PAD_EVEN_DIMENSIONS"
REPAIR_NORMALIZE_AUDIO_48K_STEREO = "NORMALIZE_AUDIO_48K_STEREO"
REPAIR_INJECT_BOUNDED_SILENCE = "INJECT_BOUNDED_SILENCE"
REPAIR_CLAMP_OVERLONG_CAPTION = "CLAMP_OVERLONG_CAPTION"

VALID_REPAIR_CODES = frozenset(
    {
        REPAIR_PAD_EVEN_DIMENSIONS,
        REPAIR_NORMALIZE_AUDIO_48K_STEREO,
        REPAIR_INJECT_BOUNDED_SILENCE,
        REPAIR_CLAMP_OVERLONG_CAPTION,
    }
)

TARGET_AUDIO_SAMPLE_RATE = 48000
TARGET_AUDIO_CHANNELS = 2
AUDIO_NORMALIZE_FILTER = "aresample=48000,aformat=sample_fmts=fltp:channel_layouts=stereo"
EVEN_PAD_FILTER = "pad=ceil(iw/2)*2:ceil(ih/2)*2"
MAX_CAPTION_SCAN_CHARS = 4096


@dataclass(frozen=True)
class AutoHealEntry:
    code: str
    target: str
    detail: str

    def to_dict(self) -> dict[str, str]:
        return {"code": self.code, "target": self.target, "detail": self.detail}


class AutoHealCollector:
    """Collects structured auto-repair events to uphold the No Silent Lies invariant."""

    def __init__(self) -> None:
        self._entries: list[AutoHealEntry] = []

    def record(self, code: str, target: str, detail: str) -> AutoHealEntry:
        if code not in VALID_REPAIR_CODES:
            raise ValueError(f"unsupported auto-heal repair code: {code}")
        entry = AutoHealEntry(code=code, target=str(target), detail=str(detail))
        self._entries.append(entry)
        return entry

    def extend(self, entries: list[dict[str, str]] | AutoHealCollector, *, target_prefix: str = "") -> None:
        items = entries.to_list() if isinstance(entries, AutoHealCollector) else list(entries)
        for item in items:
            target = str(item["target"])
            if target_prefix:
                target = f"{target_prefix}:{target}"
            self.record(str(item["code"]), target, str(item["detail"]))

    def to_list(self) -> list[dict[str, str]]:
        return [entry.to_dict() for entry in self._entries]

    def __len__(self) -> int:
        return len(self._entries)


def _max_image_pixels(max_pixels: int | None = None) -> int:
    if max_pixels is not None:
        if max_pixels <= 0:
            raise ValueError("max_pixels must be positive")
        return int(max_pixels)
    return int(positive_setting("STUDIO_RENDER_MAX_IMAGE_PIXELS", 16_000_000))


def even_ceil(value: int) -> int:
    if value <= 0:
        raise ValueError("media dimensions must be positive")
    return value if value % 2 == 0 else value + 1


def _optional_int(value: Any) -> int | None:
    if value is None or value == "":
        return None
    if isinstance(value, bool):
        raise ValueError("stream metric must be numeric")
    try:
        return int(value)
    except (TypeError, ValueError) as exc:
        raise ValueError(f"invalid numeric stream metadata: {value!r}") from exc


@dataclass(frozen=True)
class MediaInspection:
    has_video: bool
    has_audio: bool
    width: int | None
    height: int | None
    even_width: int | None
    even_height: int | None
    needs_even_pad: bool
    sample_rate: int | None
    channels: int | None
    channel_layout: str | None
    needs_audio_normalize: bool


def inspect_media_info(info: dict[str, Any], *, max_pixels: int | None = None) -> MediaInspection:
    """Pre-flight inspection of ffprobe metadata enforcing hard caps before repair planning."""
    pixel_limit = _max_image_pixels(max_pixels)
    streams = info.get("streams") if isinstance(info, dict) else None
    if not isinstance(streams, list):
        streams = []

    video_stream = next((s for s in streams if isinstance(s, dict) and s.get("codec_type") == "video"), None)
    audio_stream = next((s for s in streams if isinstance(s, dict) and s.get("codec_type") == "audio"), None)

    width: int | None = None
    height: int | None = None
    even_width: int | None = None
    even_height: int | None = None
    needs_even_pad = False

    if video_stream is not None:
        width = _optional_int(video_stream.get("width"))
        height = _optional_int(video_stream.get("height"))
        if width is not None or height is not None:
            if width is None or height is None or width <= 0 or height <= 0:
                raise ValueError("media dimensions exceed pixel limit")
            if width * height > pixel_limit:
                raise ValueError("media dimensions exceed pixel limit")
            even_width = even_ceil(width)
            even_height = even_ceil(height)
            if even_width * even_height > pixel_limit:
                raise ValueError("media dimensions exceed pixel limit")
            needs_even_pad = (width % 2 != 0) or (height % 2 != 0)

    sample_rate: int | None = None
    channels: int | None = None
    channel_layout: str | None = None
    needs_audio_normalize = False

    if audio_stream is not None:
        sample_rate = _optional_int(audio_stream.get("sample_rate"))
        channels = _optional_int(audio_stream.get("channels"))
        raw_layout = audio_stream.get("channel_layout")
        channel_layout = str(raw_layout).strip() if raw_layout else None
        if channels is not None and (channels <= 0 or channels > 8):
            raise ValueError("audio stream exceeds channel/sample-rate limit")
        if sample_rate is not None and (sample_rate <= 0 or sample_rate > 192000):
            raise ValueError("audio stream exceeds channel/sample-rate limit")
        needs_audio_normalize = (
            (sample_rate is not None and sample_rate != TARGET_AUDIO_SAMPLE_RATE)
            or (channels is not None and channels != TARGET_AUDIO_CHANNELS)
            or (bool(channel_layout) and channel_layout.lower() != "stereo")
        )

    return MediaInspection(
        has_video=video_stream is not None,
        has_audio=audio_stream is not None,
        width=width,
        height=height,
        even_width=even_width,
        even_height=even_height,
        needs_even_pad=needs_even_pad,
        sample_rate=sample_rate,
        channels=channels,
        channel_layout=channel_layout,
        needs_audio_normalize=needs_audio_normalize,
    )


def pad_image_even(
    image: Image.Image,
    *,
    fill: tuple[int, int, int, int] = (0, 0, 0, 0),
    max_pixels: int | None = None,
) -> tuple[Image.Image, bool, tuple[int, int], tuple[int, int]]:
    """Pad odd image dimensions to even pixels preserving aspect ratio, enforcing pixel caps first."""
    pixel_limit = _max_image_pixels(max_pixels)
    w, h = image.width, image.height
    if w <= 0 or h <= 0 or w * h > pixel_limit:
        raise ValueError("image exceeds pixel limit")
    even_w, even_h = even_ceil(w), even_ceil(h)
    if even_w == w and even_h == h:
        return image, False, (w, h), (w, h)
    if even_w * even_h > pixel_limit:
        raise ValueError("image exceeds pixel limit")
    bands = len(image.getbands())
    bg = fill[:bands] if bands > 1 else fill[0]
    padded = Image.new(image.mode, (even_w, even_h), bg)
    padded.paste(image, (0, 0))
    return padded, True, (w, h), (even_w, even_h)


def build_bounded_silence_input(duration_sec: float, max_seconds: float | None = None) -> list[str]:
    """Return bounded FFmpeg lavfi args for exact-duration 48kHz stereo silence."""
    duration = float(duration_sec)
    if max_seconds is None:
        max_duration = positive_setting("STUDIO_RENDER_MAX_CLIP_SECONDS", 60)
    else:
        if isinstance(max_seconds, bool):
            raise ValueError("max_seconds must be positive")
        max_duration = float(max_seconds)
        if not math.isfinite(max_duration) or max_duration <= 0:
            raise ValueError("max_seconds must be positive")
    if not math.isfinite(duration) or duration <= 0 or duration > max_duration:
        raise ValueError("media segment exceeds duration limit")
    return ["-f", "lavfi", "-t", f"{duration:.3f}", "-i", "anullsrc=r=48000:cl=stereo"]


def _measure_text(text: str, font: Any, font_px: int) -> float:
    if not text:
        return 0.0
    if hasattr(font, "getlength"):
        try:
            return float(font.getlength(text))
        except Exception:
            pass
    return sum(float(font_px) if ord(ch) > 127 else float(font_px) * 0.58 for ch in text)


def _tokenize_mixed_text(text: str) -> list[tuple[str, bool]]:
    """Split text into ASCII word tokens and individual CJK/wide characters preserving inter-token spaces."""
    tokens: list[tuple[str, bool]] = []
    ascii_buf: list[str] = []
    pending_space = False

    def flush_ascii() -> None:
        nonlocal pending_space
        if ascii_buf:
            tokens.append(("".join(ascii_buf), pending_space))
            ascii_buf.clear()
            pending_space = False

    for ch in text:
        if ch.isspace():
            flush_ascii()
            if tokens:
                pending_space = True
        elif ord(ch) > 127:
            flush_ascii()
            tokens.append((ch, pending_space))
            pending_space = False
        else:
            ascii_buf.append(ch)
    flush_ascii()
    return tokens


def _wrap_tokens_to_width(
    tokens: list[tuple[str, bool]],
    font: Any,
    font_px: int,
    max_width_px: int,
) -> tuple[list[str], bool]:
    lines: list[str] = []
    current = ""
    broke_token = False

    for token, needs_space in tokens:
        sep = " " if (current and needs_space) else ""
        candidate = f"{current}{sep}{token}"
        if _measure_text(candidate, font, font_px) <= max_width_px:
            current = candidate
            continue

        if current:
            lines.append(current)
            current = ""

        if _measure_text(token, font, font_px) <= max_width_px:
            current = token
            continue

        # Single unbroken token exceeds max_width_px: split deterministically by character.
        broke_token = True
        chunk = ""
        for ch in token:
            next_chunk = chunk + ch
            if chunk and _measure_text(next_chunk, font, font_px) > max_width_px:
                lines.append(chunk)
                chunk = ch
            else:
                chunk = next_chunk
        current = chunk

    if current:
        lines.append(current)
    return lines, broke_token


def _truncate_line_with_ellipsis(line: str, font: Any, font_px: int, max_width_px: int, ellipsis: str) -> str:
    base = line.rstrip()
    if _measure_text(base + ellipsis, font, font_px) <= max_width_px:
        return base + ellipsis
    # Binary search longest prefix that fits with ellipsis.
    lo, hi = 0, len(base)
    while lo < hi:
        mid = (lo + hi + 1) // 2
        candidate = base[:mid].rstrip() + ellipsis
        if _measure_text(candidate, font, font_px) <= max_width_px:
            lo = mid
        else:
            hi = mid - 1
    if lo > 0:
        return base[:lo].rstrip() + ellipsis
    return ellipsis if _measure_text(ellipsis, font, font_px) <= max_width_px else ""


@dataclass(frozen=True)
class ClampedCaption:
    lines: list[str]
    font_px: int
    line_height_px: int
    healed: bool
    truncated: bool
    original_chars: int
    detail: str


def clamp_caption(
    text: str,
    *,
    load_font: Callable[[int], Any],
    max_width_px: int,
    max_height_px: int,
    base_font_px: int,
    min_font_px: int,
    base_max_lines: int,
    hard_max_lines: int,
    line_spacing: float = 1.35,
    ellipsis: str = "...",
    max_scan_chars: int = MAX_CAPTION_SCAN_CHARS,
) -> ClampedCaption:
    """Deterministically wrap words/CJK, scale down to min_font_px, and truncate cleanly if still over budget."""
    raw = text or ""
    raw_len = len(raw)
    pre_truncated = False
    if raw_len > max_scan_chars * 4:
        raw = raw[: max_scan_chars * 4]
        pre_truncated = True

    cleaned = " ".join(raw.replace("\r", "\n").split())
    if not cleaned:
        return ClampedCaption(
            lines=[],
            font_px=base_font_px,
            line_height_px=max(1, int(round(base_font_px * line_spacing))),
            healed=False,
            truncated=False,
            original_chars=0,
            detail="",
        )

    original_chars = raw_len if pre_truncated else len(cleaned)
    if len(cleaned) > max_scan_chars:
        cleaned = cleaned[:max_scan_chars]
        pre_truncated = True

    safe_w = max(24, int(max_width_px))
    safe_h = max(16, int(max_height_px))
    safe_min_font = max(8, min(int(min_font_px), int(base_font_px)))
    safe_base_font = max(safe_min_font, int(base_font_px))
    safe_base_lines = max(1, int(base_max_lines))
    safe_hard_lines = max(safe_base_lines, int(hard_max_lines))

    tokens = _tokenize_mixed_text(cleaned)

    def eval_size(size: int) -> tuple[list[str], bool, int, int]:
        font = load_font(size)
        line_h = max(size + 2, int(round(size * line_spacing)))
        allowed = max(1, min(safe_hard_lines, safe_h // line_h))
        lines, broke = _wrap_tokens_to_width(tokens, font, size, safe_w)
        return lines, broke, line_h, allowed

    base_lines, base_broke, base_line_h, _ = eval_size(safe_base_font)
    fits_base = (
        not pre_truncated
        and not base_broke
        and len(base_lines) <= safe_base_lines
        and len(base_lines) * base_line_h <= safe_h
    )
    if fits_base:
        return ClampedCaption(
            lines=base_lines,
            font_px=safe_base_font,
            line_height_px=base_line_h,
            healed=False,
            truncated=False,
            original_chars=original_chars,
            detail="",
        )

    # Fast-path check at min_font_px so huge inputs never waste work scanning larger sizes.
    min_lines, min_broke, min_line_h, min_allowed = eval_size(safe_min_font)
    if pre_truncated or len(min_lines) > min_allowed:
        min_font = load_font(safe_min_font)
        kept = list(min_lines[:min_allowed])
        if kept:
            kept[-1] = _truncate_line_with_ellipsis(kept[-1], min_font, safe_min_font, safe_w, ellipsis)
        detail = (
            f"clamped overlong caption ({original_chars} chars): "
            f"{len(kept)} line(s), font {safe_base_font}px->{safe_min_font}px, truncated with ellipsis"
        )
        return ClampedCaption(
            lines=kept,
            font_px=safe_min_font,
            line_height_px=min_line_h,
            healed=True,
            truncated=True,
            original_chars=original_chars,
            detail=detail,
        )

    # Build descending candidate sizes from base down to min_font_px.
    candidates: list[int] = []
    size = max(safe_min_font, safe_base_font - 2) if safe_base_font > safe_min_font else safe_min_font
    while size > safe_min_font:
        candidates.append(size)
        size -= 2
    if not candidates or candidates[-1] != safe_min_font:
        candidates.append(safe_min_font)

    evaluated: list[tuple[int, list[str], bool, int, int]] = []
    for cand in candidates:
        if cand == safe_min_font:
            evaluated.append((cand, min_lines, min_broke, min_line_h, min_allowed))
        else:
            lines, broke, line_h, allowed = eval_size(cand)
            evaluated.append((cand, lines, broke, line_h, allowed))

    # Pass 1: largest scaled font fitting within base_max_lines without mid-word splits.
    for cand, lines, broke, line_h, allowed in evaluated:
        if not broke and len(lines) <= min(safe_base_lines, allowed) and len(lines) * line_h <= safe_h:
            detail = (
                f"clamped overlong caption ({original_chars} chars): "
                f"{len(lines)} line(s), font {safe_base_font}px->{cand}px"
            )
            return ClampedCaption(
                lines=lines,
                font_px=cand,
                line_height_px=line_h,
                healed=True,
                truncated=False,
                original_chars=original_chars,
                detail=detail,
            )

    # Pass 2: largest scaled font fitting within allowed_lines without mid-word splits.
    for cand, lines, broke, line_h, allowed in evaluated:
        if not broke and len(lines) <= allowed and len(lines) * line_h <= safe_h:
            detail = (
                f"clamped overlong caption ({original_chars} chars): "
                f"{len(lines)} line(s), font {safe_base_font}px->{cand}px"
            )
            return ClampedCaption(
                lines=lines,
                font_px=cand,
                line_height_px=line_h,
                healed=True,
                truncated=False,
                original_chars=original_chars,
                detail=detail,
            )

    # Pass 3: largest scaled font fitting within allowed_lines when an unbroken token required splitting.
    for cand, lines, _broke, line_h, allowed in evaluated:
        if len(lines) <= allowed and len(lines) * line_h <= safe_h:
            detail = (
                f"clamped overlong caption ({original_chars} chars): "
                f"{len(lines)} line(s), font {safe_base_font}px->{cand}px"
            )
            return ClampedCaption(
                lines=lines,
                font_px=cand,
                line_height_px=line_h,
                healed=True,
                truncated=False,
                original_chars=original_chars,
                detail=detail,
            )

    # Fallback: truncate at min_font_px.
    min_font = load_font(safe_min_font)
    kept = list(min_lines[:min_allowed])
    if kept:
        kept[-1] = _truncate_line_with_ellipsis(kept[-1], min_font, safe_min_font, safe_w, ellipsis)
    detail = (
        f"clamped overlong caption ({original_chars} chars): "
        f"{len(kept)} line(s), font {safe_base_font}px->{safe_min_font}px, truncated with ellipsis"
    )
    return ClampedCaption(
        lines=kept,
        font_px=safe_min_font,
        line_height_px=min_line_h,
        healed=True,
        truncated=True,
        original_chars=original_chars,
        detail=detail,
    )
