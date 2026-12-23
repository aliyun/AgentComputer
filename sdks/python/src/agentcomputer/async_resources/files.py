"""Asynchronous host-file APIs, with offloaded local I/O and scoped downloads."""

from __future__ import annotations

import builtins
import os
import sys
from collections.abc import AsyncIterable, AsyncIterator, Sequence
from contextlib import AbstractAsyncContextManager, ExitStack, asynccontextmanager
from pathlib import PurePosixPath
from typing import Any, BinaryIO, Literal, Protocol, cast

import anyio
import httpx

from .._internal import operations
from .._internal.capabilities import CapabilityCache
from .._internal.codec import Call
from .._internal.downloads import DownloadState, LocalDownload, file_io, finish_io, local_path as _local_path
from .._internal.multipart import CHUNK_SIZE, AsyncMultipartStream, check_upload_size, file_size
from ..errors import ProtocolError, TransportError
from ..models.files import (
    DeleteResult,
    DirectoryListing,
    DownloadResult,
    FileContent,
    FileInfo,
    FileNode,
    FindResult,
    GrepResult,
    MkdirResult,
    MultiReadEntry,
    ReplaceResult,
    TransferResult,
    WriteResult,
)

__all__ = ["AsyncFilesResource", "AsyncDownloadStream"]


class _Transport(Protocol):
    def ensure_open(self) -> None: ...
    async def call(self, call: Call) -> Any: ...
    async def open(self, call: Call) -> httpx.Response: ...
    def map_error(self, call: Call, exc: httpx.RequestError) -> TransportError: ...


class _Owner(Protocol):
    @property
    def _transport(self) -> _Transport: ...

    @property
    def _cache(self) -> CapabilityCache: ...

    def _timeout(self, request_timeout: float | None) -> httpx.Timeout: ...


class _ClosingResponseStream(httpx.AsyncByteStream):
    """Shield even httpx's automatic close at the end of a raw iterator."""

    def __init__(self, source: httpx.AsyncByteStream) -> None:
        self._source = source

    async def __aiter__(self) -> AsyncIterator[bytes]:
        async for chunk in self._source:
            yield chunk

    async def aclose(self) -> None:
        # Response.aiter_raw marks its Response closed *before* awaiting this.
        # Without draining here, cancellation can leave the underlying stream
        # unclosed while a later Response.aclose is already a no-op.
        await finish_io(self._source.aclose())


class AsyncDownloadStream:
    """A single-use stream valid inside ``async with files.open_download(...)``.

    ``aiter_bytes`` preserves the raw HTTP representation, including any
    Content-Encoding. An externally decoded response may yield its buffered
    output instead; raw length is still checked separately. ``bytes_received``
    counts yielded output. Early exit closes the response and cancellation
    propagates after resource cleanup.
    """

    def __init__(self, response: httpx.Response, call: Call, owner: _Owner) -> None:
        self._state = DownloadState(response, call)
        self._owner = owner
        if isinstance(response.stream, httpx.AsyncByteStream):
            response.stream = _ClosingResponseStream(response.stream)

    @property
    def remote_path(self) -> str:
        """The requested absolute path on the Agent Computer host."""
        return self._state.remote_path

    @property
    def headers(self) -> httpx.Headers:
        """A copy of response headers, including Content-Disposition."""
        return self._state.headers.copy()

    @property
    def content_type(self) -> str | None:
        """The server's Content-Type, if provided."""
        return self._state.content_type

    @property
    def content_length(self) -> int | None:
        """Advertised raw representation length, not decoded output length."""
        return self._state.content_length

    @property
    def bytes_received(self) -> int:
        """The number of output bytes yielded so far."""
        return self._state.bytes_received

    @property
    def raw_bytes_received(self) -> int | None:
        """Raw bytes received, or None for an unaccountable pre-decoded buffer."""
        return self._state.raw_bytes_received

    @property
    def complete(self) -> bool:
        """Whether EOF was reached and the advertised raw length verified."""
        return self._state.complete

    @property
    def is_closed(self) -> bool:
        """Whether this SDK stream has been closed."""
        return self._state.closed

    async def aiter_bytes(self, chunk_size: int | None = None) -> AsyncIterator[bytes]:
        """Yield raw chunks once; verify raw Content-Length at EOF.

        None preserves transport chunk boundaries; a positive size rechunks
        output. HTTP errors keep their mapped class and cause. Errors and full
        consumption close the response; already-buffered mocks are also supported.
        """
        if chunk_size is not None:
            operations.strict_int(chunk_size, "chunk_size", 1)
        self._state.begin()
        response = self._state.response
        try:
            if self._state.replay_raw:
                if not isinstance(response.stream, httpx.AsyncByteStream):
                    raise ProtocolError(self._state.call.operation, "download response has no async raw stream")
                async for data in response.stream:
                    for chunk in self._state.split_chunk(data, chunk_size):
                        await anyio.lowlevel.checkpoint()
                        self._state.record_replayed(chunk)
                        yield chunk
            elif self._state.buffered:
                for chunk in self._state.buffered_chunks(chunk_size):
                    await anyio.lowlevel.checkpoint()
                    self._state.record(chunk)
                    yield chunk
            else:
                async for chunk in response.aiter_raw(chunk_size):
                    self._state.record(chunk)
                    yield chunk
            self._state.finish()
        except httpx.RequestError as exc:
            raise self._owner._transport.map_error(self._state.call, exc) from exc
        finally:
            active_error = sys.exc_info()[0] is not None
            with anyio.CancelScope(shield=True):
                try:
                    await self.aclose()
                except Exception:
                    if not active_error:
                        raise

    async def aclose(self) -> None:
        """Close the owned HTTP response, shielding cleanup from AnyIO cancellation."""
        if not self._state.closed:
            self._state.closed = True
            with anyio.CancelScope(shield=True):
                try:
                    await finish_io(self._state.response.aclose())
                except httpx.RequestError as exc:
                    raise self._owner._transport.map_error(self._state.call, exc) from exc


class AsyncFilesResource:
    """Async file operations on the Agent Computer host, never a container filesystem.

    Remote paths are absolute ``str``/``PurePosixPath`` values; local Path
    objects belong only in upload/download. Files never discover capabilities;
    a fresh owner's cache can provide known limits. Local file I/O is offloaded
    with anyio, and caller-provided upload iterables are never closed by the SDK.
    request_timeout limits network phases, not total transfer wall-clock time.
    """

    def __init__(self, owner: _Owner) -> None:
        """Bind this resource to its owning async client's transport and policies."""
        self._owner = owner

    def _timeout(self, request_timeout: float | None) -> httpx.Timeout:
        self._owner._transport.ensure_open()
        return self._owner._timeout(request_timeout)

    async def _call(self, call: Call) -> Any:
        return await self._owner._transport.call(call)

    async def read(
        self, path: str | PurePosixPath, *,
        encoding: Literal["utf-8", "base64"] | None = None,
        start_line: int = 0, end_line: int = 0, request_timeout: float | None = None,
    ) -> FileContent:
        """Read using automatic, UTF-8 or base64 encoding, with server read limits.

        UTF-8 line ranges are 0-based and right-open; end_line=0 reads to EOF.
        Ranged reads may normalize line endings. Download files exceeding the
        JSON endpoint's size limits instead of relying on implicit fallback.
        """
        return cast(FileContent, await self._call(operations.read(
            path, encoding, start_line, end_line, self._timeout(request_timeout)
        )))

    async def read_text(
        self, path: str | PurePosixPath, *, start_line: int = 0, end_line: int = 0,
        request_timeout: float | None = None,
    ) -> str:
        """Read explicitly as UTF-8, strictly decoding without replacement bytes."""
        result = await self.read(
            path, encoding="utf-8", start_line=start_line, end_line=end_line,
            request_timeout=request_timeout,
        )
        return result.as_text()

    async def read_bytes(
        self, path: str | PurePosixPath, *, request_timeout: float | None = None,
    ) -> bytes:
        """Read via base64 and strictly decode; the base read limit is 1 MiB."""
        result = await self.read(path, encoding="base64", request_timeout=request_timeout)
        return result.as_bytes()

    async def read_many(
        self, paths: Sequence[str | PurePosixPath], *, request_timeout: float | None = None,
    ) -> builtins.list[MultiReadEntry]:
        """Read 1–50 paths (or the fresh cached limit), preserving order and per-file failures."""
        timeout = self._timeout(request_timeout)
        snapshot = self._owner._cache.get()
        max_paths = operations.READ_MANY_MAX_PATHS
        if snapshot is not None and snapshot.limits.files is not None:
            max_paths = snapshot.limits.files.read_many_max_paths
        return cast(builtins.list[MultiReadEntry], await self._call(operations.read_many(paths, max_paths, timeout)))

    async def write(
        self, path: str | PurePosixPath, content: str, *,
        encoding: Literal["utf-8", "base64"] = "utf-8", append: bool = False,
        leading_newline: bool = False, trailing_newline: bool = False,
        request_timeout: float | None = None,
    ) -> WriteResult:
        """Write UTF-8 text or a base64 wire string; optionally append/add newlines.

        Ordinary writes are not atomic publishes, and read limits never reject
        writes in this SDK.
        """
        return cast(WriteResult, await self._call(operations.write(
            path, content, encoding, append, leading_newline, trailing_newline,
            self._timeout(request_timeout),
        )))

    async def write_bytes(
        self, path: str | PurePosixPath, content: bytes | bytearray | memoryview, *,
        append: bool = False, request_timeout: float | None = None,
    ) -> WriteResult:
        """Base64-encode binary content locally and write without adding newlines."""
        return cast(WriteResult, await self._call(operations.write_bytes(
            path, content, append, self._timeout(request_timeout)
        )))

    async def replace(
        self, path: str | PurePosixPath, find: str, replace: str, *,
        all_occurrences: bool = True, regex: bool = False,
        request_timeout: float | None = None,
    ) -> ReplaceResult:
        """Replace literal text, or use the server's Go regexp/replacement syntax.

        This is not Python re; first-match regex replacement may expand its
        replacement differently from the server's all-occurrences branch.
        """
        return cast(ReplaceResult, await self._call(operations.replace(
            path, find, replace, all_occurrences, regex, self._timeout(request_timeout)
        )))

    async def delete(
        self, path: str | PurePosixPath, *, recursive: bool = False,
        request_timeout: float | None = None,
    ) -> DeleteResult:
        """Delete a file; directories require recursive=True even when empty."""
        return cast(DeleteResult, await self._call(operations.delete(path, recursive, self._timeout(request_timeout))))

    async def copy(
        self, source: str | PurePosixPath, destination: str | PurePosixPath, *,
        request_timeout: float | None = None,
    ) -> TransferResult:
        """Copy a file/directory recursively; directory copies skip symlinks."""
        return cast(TransferResult, await self._call(operations.transfer(
            "copy_file", source, destination, self._timeout(request_timeout)
        )))

    async def move(
        self, source: str | PurePosixPath, destination: str | PurePosixPath, *,
        request_timeout: float | None = None,
    ) -> TransferResult:
        """Rename remotely; cross-filesystem errors never fall back to copy/delete."""
        return cast(TransferResult, await self._call(operations.transfer(
            "move_file", source, destination, self._timeout(request_timeout)
        )))

    async def list(
        self, path: str | PurePosixPath, *, request_timeout: float | None = None,
    ) -> DirectoryListing:
        """List a directory with its path and entries; this is not a paginated API."""
        return cast(DirectoryListing, await self._call(operations.list_directory(path, self._timeout(request_timeout))))

    async def mkdir(
        self, path: str | PurePosixPath, *, request_timeout: float | None = None,
    ) -> MkdirResult:
        """Create a directory and parents; created=False means it already existed."""
        return cast(MkdirResult, await self._call(operations.mkdir(path, self._timeout(request_timeout))))

    async def tree(
        self, path: str | PurePosixPath, *, depth: int = operations.DEFAULT_TREE_DEPTH,
        follow_symlinks: bool = False, request_timeout: float | None = None,
    ) -> FileNode:
        """Return a tree at positive depth; unlike grep, zero is not unlimited.

        Inaccessible entries may be skipped, so this is not a consistent snapshot.
        """
        return cast(FileNode, await self._call(operations.tree(
            path, depth, follow_symlinks, self._timeout(request_timeout)
        )))

    async def stat(
        self, path: str | PurePosixPath, *, request_timeout: float | None = None,
    ) -> FileInfo:
        """Get host metadata; created is not a portable guarantee of birth time."""
        return cast(FileInfo, await self._call(operations.stat(path, self._timeout(request_timeout))))

    async def find(
        self, path: str | PurePosixPath, pattern: str, *, request_timeout: float | None = None,
    ) -> FindResult:
        """Find by a glob matching the final filename, not the whole host path."""
        return cast(FindResult, await self._call(operations.find(path, pattern, self._timeout(request_timeout))))

    async def grep(
        self, path: str | PurePosixPath, substring: str, *, depth: int = 0,
        max_results: int = operations.DEFAULT_GREP_MAX_RESULTS,
        request_timeout: float | None = None,
    ) -> GrepResult:
        """Search literal text; depth=0 is unlimited and returned lines are 1-based.

        max_results is not capped at the server default. Files may be skipped;
        truncated is the server flag, not a precise remaining match count.
        """
        return cast(GrepResult, await self._call(operations.grep(
            path, substring, depth, max_results, self._timeout(request_timeout)
        )))

    async def allowed_directories(self, *, request_timeout: float | None = None) -> builtins.list[str]:
        """Return the host directory whitelist without discovering capabilities."""
        return cast(builtins.list[str], await self._call(operations.allowed_directories(self._timeout(request_timeout))))

    async def upload(
        self, local_path: str | os.PathLike[str], remote_path: str | PurePosixPath, *,
        request_timeout: float | None = None,
    ) -> WriteResult:
        """Stream a local file using anyio-offloaded open/stat/read/close operations.

        Known regular-file size supplies the full multipart Content-Length and
        is checked against a fresh cached upload limit before sending. A remote
        directory uses the local basename; WriteResult.path is authoritative.
        Failure/cancellation closes the SDK-owned source, never replaying it.
        """
        timeout = self._timeout(request_timeout)
        remote = operations.remote_path(remote_path, "remote_path")
        local = _local_path(local_path)
        owned = ExitStack()
        try:
            source: BinaryIO = await file_io(lambda: owned.enter_context(local.open("rb")))
            size = await file_io(file_size, source)
            check_upload_size(self._owner._cache.get(), size)

            async def chunks() -> AsyncIterator[bytes]:
                while True:
                    chunk = await file_io(source.read, CHUNK_SIZE)
                    if not chunk:
                        break
                    yield chunk

            body = AsyncMultipartStream(chunks(), local.name, size=size)
            return cast(WriteResult, await self._call(operations.upload(
                remote, body, body.boundary, body.content_length, timeout
            )))
        finally:
            active_error = sys.exc_info()[0] is not None
            try:
                await file_io(owned.close)
            except Exception:
                if not active_error:
                    raise

    async def upload_stream(
        self, source: AsyncIterable[bytes], remote_path: str | PurePosixPath, *, filename: str,
        request_timeout: float | None = None,
    ) -> WriteResult:
        """Upload an async byte iterable; never pre-read, collect or close it.

        filename is safely quoted into the single ``file`` part. For a remote
        directory it selects a basename; WriteResult.path is the actual target.
        Unknown sizes remain server-validated and no discovery request is sent.
        """
        timeout = self._timeout(request_timeout)
        remote = operations.remote_path(remote_path, "remote_path")
        body = AsyncMultipartStream(source, filename)
        return cast(WriteResult, await self._call(operations.upload(
            remote, body, body.boundary, body.content_length, timeout
        )))

    def open_download(
        self, remote_path: str | PurePosixPath, *, request_timeout: float | None = None,
    ) -> AbstractAsyncContextManager[AsyncDownloadStream]:
        """Return a required async context yielding download metadata and chunks.

        Use ``async with`` directly, not await. The transport checks HTTP success
        and never follows redirects; even unread responses are closed on exit.
        """
        call = operations.download(
            operations.remote_path(remote_path, "remote_path"), self._timeout(request_timeout)
        )
        return self._open_download(call)

    @asynccontextmanager
    async def _open_download(self, call: Call) -> AsyncIterator[AsyncDownloadStream]:
        self._owner._transport.ensure_open()
        response = await self._owner._transport.open(call)
        stream: AsyncDownloadStream | None = None
        try:
            stream = AsyncDownloadStream(response, call, self._owner)
            yield stream
        finally:
            active_error = sys.exc_info()[0] is not None
            with anyio.CancelScope(shield=True):
                try:
                    if stream is not None:
                        await stream.aclose()
                    else:
                        await finish_io(response.aclose())
                except httpx.RequestError as exc:
                    if not active_error:
                        raise self._owner._transport.map_error(call, exc) from exc
                except Exception:
                    if not active_error:
                        raise

    async def download(
        self, remote_path: str | PurePosixPath, local_path: str | os.PathLike[str], *,
        overwrite: bool = False, request_timeout: float | None = None,
    ) -> DownloadResult:
        """Verify raw length, then atomically publish to an explicit local target.

        Local I/O is anyio-offloaded. A unique temporary file shares the target
        directory. overwrite=False uses an atomic hard link (no overwrite race);
        overwrite=True uses os.replace. Failures/cancellation remove the temp
        file and propagate. bytes_received counts yielded output, never a
        Content-Disposition-derived path or a remote consistency guarantee.
        """
        self._owner._transport.ensure_open()
        target = _local_path(local_path)
        operations.strict_bool(overwrite, "overwrite")
        staged = LocalDownload(target, overwrite)
        try:
            async with self.open_download(remote_path, request_timeout=request_timeout) as stream:
                await file_io(staged.open)
                async for chunk in stream.aiter_bytes(CHUNK_SIZE):
                    await file_io(staged.write, chunk)
                result = DownloadResult(
                    path=str(target), remote_path=stream.remote_path,
                    bytes_received=stream.bytes_received, content_type=stream.content_type,
                )
            # Observe a pending AnyIO cancellation before publishing a new target.
            await anyio.lowlevel.checkpoint()
            await file_io(staged.publish)
            return result
        finally:
            active_error = sys.exc_info()[0] is not None
            try:
                await file_io(staged.cleanup)
            except Exception:
                if not active_error:
                    raise
