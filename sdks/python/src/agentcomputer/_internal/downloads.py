"""Shared download accounting and atomic local publication; no HTTP requests."""

from __future__ import annotations

import asyncio
import os
import tempfile
from collections.abc import Awaitable, Callable, Iterator
from pathlib import Path
from typing import BinaryIO, TypeVar

import anyio
import httpx

from ..errors import ProtocolError
from .codec import Call

_T = TypeVar("_T")


async def finish_io(awaitable: Awaitable[_T]) -> _T:
    """Finish owned I/O before propagating AnyIO or native asyncio cancellation.

    An asyncio task can be cancelled outside AnyIO's scope machinery. Drain the
    shielded task even then, so file workers and HTTP cleanup cannot outlive the
    SDK's finally blocks. Repeated cancellation still propagates after draining.
    """
    with anyio.CancelScope(shield=True):
        try:
            asyncio.get_running_loop()
        except RuntimeError:  # e.g. Trio; AnyIO shielding is sufficient.
            return await awaitable
        task = asyncio.ensure_future(awaitable)
        try:
            return await asyncio.shield(task)
        except asyncio.CancelledError:
            while not task.done():
                try:
                    await asyncio.shield(task)
                except asyncio.CancelledError:
                    continue
                except Exception:
                    break
            if not task.cancelled():
                task.exception()  # Retrieve failures, but preserve cancellation.
            raise
    raise RuntimeError("owned cleanup unexpectedly exited without a result")


async def file_io(function: Callable[..., _T], *args: object) -> _T:
    """Offload local I/O with anyio, draining workers before resource cleanup.

    Callers keep ownership state outside the worker and release it in finally;
    this also covers cancellation while a file is being opened or written.
    """
    return await finish_io(anyio.to_thread.run_sync(function, *args))


def local_path(value: str | os.PathLike[str]) -> Path:
    """Validate a local filesystem path without resolving a remote path."""
    if not isinstance(value, (str, os.PathLike)):
        raise TypeError("local_path must be a str or os.PathLike[str]")
    text = os.fspath(value)
    if not isinstance(text, str):
        raise TypeError("local_path must not be a bytes path")
    if not text or "\x00" in text:
        raise ValueError("local_path must be nonempty and must not contain NUL")
    return Path(text)


class DownloadState:
    """Account yielded output separately from raw HTTP representation bytes.

    Live downloads use raw chunks. Pre-buffered MockTransport responses need
    a fallback: a public, repeatable ``ByteStream`` still holds the original
    representation. Otherwise buffered content may already be decoded, and
    httpx's public raw counter is used rather than its decoded output length.
    """

    def __init__(self, response: httpx.Response, call: Call) -> None:
        self.response = response
        self.call = call
        self.remote_path = (call.params or {})["path"]
        self.headers = response.headers.copy()
        self.content_type = self.headers.get("content-type")
        length = self.headers.get("content-length")
        if length is not None:
            length = length.strip()
            if not length or not length.isascii() or not length.isdigit():
                raise ProtocolError(call.operation, "invalid Content-Length in download response")
            try:
                self.content_length: int | None = int(length)
            except ValueError:
                raise ProtocolError(call.operation, "invalid Content-Length in download response") from None
        else:
            self.content_length = None
        self.bytes_received = 0
        self.raw_bytes_received: int | None = 0
        self.complete = False
        self.closed = False
        self._started = False
        self.buffered = response.is_stream_consumed
        self.replay_raw = False
        self._buffered_raw_length: int | None = None
        if self.buffered:
            if response.num_bytes_downloaded:
                self._buffered_raw_length = response.num_bytes_downloaded
            elif all(
                encoding.strip().lower() in ("", "identity")
                for encoding in self.headers.get("content-encoding", "").split(",")
            ):
                self._buffered_raw_length = len(response.content)
            else:
                # Response(content=...) has already decoded its buffer but its
                # raw counter is zero. Public response.stream retains the raw
                # ByteStream even when a Client has wrapped it. Iterate through
                # that public interface at consumption time (sync or async),
                # rather than relying on private wrapper fields or decoded size.
                self.replay_raw = True
                self._buffered_raw_length = 0

    @staticmethod
    def split_chunk(data: bytes, chunk_size: int | None) -> Iterator[bytes]:
        """Split one buffered/raw chunk without collecting the rest of the stream."""
        size = chunk_size or len(data) or 1
        for offset in range(0, len(data), size):
            yield data[offset : offset + size]

    def buffered_chunks(self, chunk_size: int | None) -> Iterator[bytes]:
        """Reuse a known buffer, which may already have been externally decoded."""
        yield from self.split_chunk(self.response.content, chunk_size)

    def record_replayed(self, chunk: bytes) -> None:
        """Account raw bytes obtained directly from a buffered response's stream."""
        self._buffered_raw_length = (self._buffered_raw_length or 0) + len(chunk)
        self.record(chunk)

    def begin(self) -> None:
        """Downloads are single-consumer streams, valid only inside their context."""
        if self.closed:
            raise RuntimeError("the download stream is closed")
        if self._started:
            raise RuntimeError("the download stream can only be consumed once")
        self._started = True

    def record(self, chunk: bytes) -> None:
        """Record output bytes and reject a representation longer than advertised."""
        if self.closed:
            raise RuntimeError("the download stream is closed")
        self.bytes_received += len(chunk)
        self._record_raw()
        if (
            self.content_length is not None
            and self.raw_bytes_received is not None
            and self.raw_bytes_received > self.content_length
        ):
            raise ProtocolError(self.call.operation, "download exceeds Content-Length")

    def _record_raw(self) -> None:
        self.raw_bytes_received = (
            self._buffered_raw_length if self.buffered else self.response.num_bytes_downloaded
        )

    def finish(self) -> None:
        """Validate exact raw Content-Length only after reaching end of stream."""
        self._record_raw()
        if (
            self.replay_raw and not self.raw_bytes_received
            and (self.response.content or self.content_length not in (None, 0))
        ):
            raise ProtocolError(self.call.operation, "cannot recover raw bytes of an already decoded response")
        if self.content_length is not None and self.raw_bytes_received != self.content_length:
            raise ProtocolError(self.call.operation, "download ended before Content-Length was received")
        self.complete = True


class LocalDownload:
    """A unique same-directory temporary file, published only after verification.

    ``os.link`` gives atomic no-overwrite semantics, including competing
    writers and dangling symlinks. Unsupported hard links are an error, never
    a reason to silently fall back to an overwrite-prone rename.
    """

    def __init__(self, target: Path, overwrite: bool) -> None:
        self.target = target
        self.overwrite = overwrite
        self.temporary: str | None = None
        self.file: BinaryIO | None = None

    def open(self) -> None:
        """Create the temporary file; never truncate the final destination."""
        if not self.overwrite and os.path.lexists(self.target):
            raise FileExistsError(f"download destination already exists: {self.target}")
        fd, self.temporary = tempfile.mkstemp(prefix=".agentcomputer-", suffix=".tmp", dir=self.target.parent)
        try:
            self.file = os.fdopen(fd, "wb")
        except BaseException:
            os.close(fd)
            self.cleanup()
            raise

    def write(self, chunk: bytes) -> None:
        """Write one received chunk to the temporary file."""
        if self.file is None:
            raise RuntimeError("the local download file is not open")
        self.file.write(chunk)

    def publish(self) -> None:
        """Flush/close then atomically publish a fully verified file."""
        if self.file is None or self.temporary is None:
            raise RuntimeError("the local download file is not open")
        self.file.close()
        self.file = None
        if self.overwrite:
            os.replace(self.temporary, self.target)
        else:
            os.link(self.temporary, self.target)
            os.unlink(self.temporary)
        self.temporary = None

    def cleanup(self) -> None:
        """Close the owned descriptor and remove any unpublished temporary file."""
        try:
            if self.file is not None:
                self.file.close()
        finally:
            self.file = None
            if self.temporary is not None:
                try:
                    os.unlink(self.temporary)
                except FileNotFoundError:
                    pass
                finally:
                    self.temporary = None
