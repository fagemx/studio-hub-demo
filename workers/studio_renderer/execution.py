"""Bounded, cancellable local execution shared by rendering and worker leases."""
from __future__ import annotations

import contextvars
import math
import os
import subprocess
import tempfile
import threading
import time
from dataclasses import dataclass
from typing import Any


class RenderCancelled(RuntimeError):
    pass


class RenderDeadlineExceeded(RenderCancelled):
    pass


def positive_setting(name: str, default: float) -> float:
    try:
        value = float(os.environ.get(name, str(default)))
    except ValueError as exc:
        raise ValueError(f"{name} must be a positive finite number") from exc
    if not math.isfinite(value) or value <= 0:
        raise ValueError(f"{name} must be a positive finite number")
    return value


_current: contextvars.ContextVar[RenderControl | None] = contextvars.ContextVar("studio_render_control", default=None)


class RenderControl:
    def __init__(self, seconds: float | None = None) -> None:
        budget = seconds if seconds is not None else positive_setting("STUDIO_RENDER_MAX_JOB_SECONDS", 600)
        self.deadline = time.monotonic() + budget
        self.cancelled = threading.Event()
        self._lock = threading.Lock()
        self._processes: set[subprocess.Popen] = set()
        self._callbacks: list[Any] = []
        self._reason = "render cancelled"
        self._deadline_exceeded = False
        self._downloaded = 0
        self._timer = threading.Timer(budget, self.cancel, args=("render job deadline exceeded",), kwargs={"deadline": True})
        self._timer.daemon = True
        self._token: contextvars.Token | None = None

    def __enter__(self) -> RenderControl:
        self._token = _current.set(self)
        self._timer.start()
        return self

    def __exit__(self, *_args) -> None:
        self._timer.cancel()
        self.cancel("render scope closed")
        if self._token is not None:
            _current.reset(self._token)

    def on_cancel(self, callback: Any) -> None:
        with self._lock:
            self._callbacks.append(callback)
            cancelled = self.cancelled.is_set()
        if cancelled:
            callback()

    def cancel(self, reason: str = "render cancelled", *, deadline: bool = False) -> None:
        with self._lock:
            if self.cancelled.is_set():
                return
            self._reason, self._deadline_exceeded = reason, deadline
            self.cancelled.set()
            processes, callbacks = list(self._processes), list(self._callbacks)
        for process in processes:
            try:
                process.kill()
            except OSError:
                pass
        for callback in callbacks:
            callback()

    def check(self) -> None:
        if time.monotonic() >= self.deadline and not self.cancelled.is_set():
            self.cancel("render job deadline exceeded", deadline=True)
        if self.cancelled.is_set():
            error = RenderDeadlineExceeded if self._deadline_exceeded else RenderCancelled
            raise error(self._reason)

    def remaining(self) -> float:
        self.check()
        return max(0.001, self.deadline - time.monotonic())

    def register(self, process: subprocess.Popen) -> None:
        with self._lock:
            self._processes.add(process)
            cancelled = self.cancelled.is_set()
        if cancelled:
            process.kill()
            self.check()

    def unregister(self, process: subprocess.Popen) -> None:
        with self._lock:
            self._processes.discard(process)

    def consume_download(self, count: int) -> None:
        self.check()
        self._downloaded += count
        if self._downloaded > positive_setting("STUDIO_RENDER_MAX_TOTAL_DOWNLOAD_BYTES", 512 * 1024 * 1024):
            raise ValueError("render job exceeds total download byte limit")


def current_control() -> RenderControl | None:
    return _current.get()


def check_execution() -> None:
    if control := current_control():
        control.check()


@dataclass
class ProcessResult:
    returncode: int
    stdout: str
    stderr: str


def run_process(command: list[str], timeout: float) -> ProcessResult:
    """Kill/reap on timeout or lease loss; keep process output out of RAM."""
    check_execution()
    control = current_control()
    deadline = time.monotonic() + timeout
    if control is not None:
        deadline = min(deadline, control.deadline)
    with tempfile.TemporaryFile() as stdout, tempfile.TemporaryFile() as stderr:
        process = subprocess.Popen(command, stdout=stdout, stderr=stderr, stdin=subprocess.DEVNULL)
        try:
            if control is not None:
                control.register(process)
            while True:
                check_execution()
                remaining = deadline - time.monotonic()
                if remaining <= 0:
                    raise RenderDeadlineExceeded(f"{command[0]} exceeded its {timeout:g}s execution limit")
                try:
                    process.wait(timeout=min(0.1, remaining))
                    break
                except subprocess.TimeoutExpired:
                    continue
            check_execution()
            stdout.seek(0)
            stderr.seek(0)
            out = stdout.read(2 * 1024 * 1024 + 1)
            err = stderr.read(64 * 1024)
            if len(out) > 2 * 1024 * 1024:
                raise ValueError("media probe output exceeds byte limit")
            return ProcessResult(process.returncode, out.decode("utf-8", errors="replace"), err.decode("utf-8", errors="replace"))
        finally:
            if process.poll() is None:
                process.kill()
            process.wait()
            if control is not None:
                control.unregister(process)
