"""Streaming, single-file multipart bodies using only public httpx APIs."""

from __future__ import annotations

import io
import os
import secrets
import stat
from collections.abc import AsyncIterable, AsyncIterator, Iterator
from typing import BinaryIO

import httpx

from ..models.capabilities import CapabilitiesInfo

CHUNK_SIZE = 64 * 1024


def check_source(source: BinaryIO) -> None:
    """Validate a caller-owned binary reader without reading or seeking it."""
    if isinstance(source, io.TextIOBase) or not callable(getattr(source, "read", None)):
        raise TypeError("source must be a binary file-like object with read(size)")


def check_async_source(source: AsyncIterable[bytes]) -> None:
    """Validate an asynchronous source without starting its iteration."""
    if not isinstance(source, AsyncIterable):
        raise TypeError("source must be an AsyncIterable[bytes]")


def file_size(source: BinaryIO) -> int | None:
    """Return a freshly opened regular file's size without reading its data."""
    info = os.fstat(source.fileno())
    return info.st_size if stat.S_ISREG(info.st_mode) else None


def check_upload_size(snapshot: CapabilitiesInfo | None, size: int | None) -> None:
    """Use only a fresh snapshot and a known file-part size; never discover."""
    if snapshot is None or snapshot.limits.files is None or size is None:
        return
    limit = snapshot.limits.files.upload
    if not limit.unlimited and limit.max_bytes is not None and size > limit.max_bytes:
        raise ValueError(f"uploaded file exceeds upload.max_bytes ({limit.max_bytes})")


def _framing(filename: str, boundary: str) -> tuple[bytes, bytes]:
    if not isinstance(filename, str):
        raise TypeError("filename must be a str")
    if not filename:
        raise ValueError("filename must not be empty")
    if any(ord(char) < 32 or ord(char) == 127 for char in filename):
        raise ValueError("filename must not contain control characters")
    # RFC quoted-string escaping: preserve spaces and UTF-8, while preventing
    # quotes/backslashes from changing the disposition parameters.
    escaped = filename.replace("\\", "\\\\").replace('"', '\\"')
    try:
        name = escaped.encode("utf-8")
    except UnicodeEncodeError:
        raise ValueError("filename must be valid UTF-8") from None
    prefix = (
        f"--{boundary}\r\n".encode("ascii")
        + b'Content-Disposition: form-data; name="file"; filename="'
        + name
        + b'"\r\nContent-Type: application/octet-stream\r\n\r\n'
    )
    return prefix, f"\r\n--{boundary}--\r\n".encode("ascii")


def _chunk(value: object) -> bytes:
    if not isinstance(value, bytes):
        raise TypeError("upload source must yield/read bytes, not text or other values")
    return value


class MultipartStream(httpx.SyncByteStream):
    """One binary ``file`` part. The source is never pre-read or closed.

    ``size`` describes just the file part; ``content_length`` includes the
    complete multipart framing and is unknown for caller-provided streams.
    """

    def __init__(self, source: BinaryIO, filename: str, *, size: int | None = None) -> None:
        check_source(source)
        self.boundary = secrets.token_hex(24)
        self._prefix, self._suffix = _framing(filename, self.boundary)
        self._source = source
        self._size = size
        self.content_length = None if size is None else len(self._prefix) + size + len(self._suffix)
        self._started = False

    def __iter__(self) -> Iterator[bytes]:
        """Read bounded chunks from the source's current position, once."""
        if self._started:
            raise RuntimeError("an upload body cannot be replayed")
        self._started = True
        yield self._prefix
        received = 0
        while True:
            chunk = _chunk(self._source.read(CHUNK_SIZE))
            if not chunk:
                break
            received += len(chunk)
            if self._size is not None and received > self._size:
                raise ValueError("local upload source changed size during transfer")
            yield chunk
        if self._size is not None and received != self._size:
            raise ValueError("local upload source changed size during transfer")
        yield self._suffix

    def close(self) -> None:
        """Leave the source open; its owner is responsible for closing it."""


class AsyncMultipartStream(httpx.AsyncByteStream):
    """Async single-file multipart body; the supplied iterable stays caller-owned."""

    def __init__(
        self, source: AsyncIterable[bytes], filename: str, *, size: int | None = None
    ) -> None:
        check_async_source(source)
        self.boundary = secrets.token_hex(24)
        self._prefix, self._suffix = _framing(filename, self.boundary)
        self._source = source
        self._size = size
        self.content_length = None if size is None else len(self._prefix) + size + len(self._suffix)
        self._started = False

    async def __aiter__(self) -> AsyncIterator[bytes]:
        """Frame the source incrementally without collecting or closing it."""
        if self._started:
            raise RuntimeError("an upload body cannot be replayed")
        self._started = True
        yield self._prefix
        received = 0
        async for value in self._source:
            chunk = _chunk(value)
            received += len(chunk)
            if self._size is not None and received > self._size:
                raise ValueError("local upload source changed size during transfer")
            if chunk:
                yield chunk
        if self._size is not None and received != self._size:
            raise ValueError("local upload source changed size during transfer")
        yield self._suffix

    async def aclose(self) -> None:
        """Do not close the caller's asynchronous source."""
