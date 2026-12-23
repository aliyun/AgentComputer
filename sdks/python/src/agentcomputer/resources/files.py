"""Synchronous host-file APIs and explicitly scoped download streams."""

from __future__ import annotations

import builtins
import os
import sys
from collections.abc import Iterator, Sequence
from contextlib import AbstractContextManager, contextmanager
from pathlib import PurePosixPath
from typing import Any, BinaryIO, Literal, Protocol, cast

import httpx

from .._internal import operations
from .._internal.capabilities import CapabilityCache
from .._internal.codec import Call
from .._internal.downloads import DownloadState, LocalDownload, local_path as _local_path
from .._internal.multipart import CHUNK_SIZE, MultipartStream, check_upload_size, file_size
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

__all__ = ["FilesResource", "DownloadStream"]


class _Transport(Protocol):
    def ensure_open(self) -> None: ...
    def call(self, call: Call) -> Any: ...
    def open(self, call: Call) -> httpx.Response: ...
    def map_error(self, call: Call, exc: httpx.RequestError) -> TransportError: ...


class _Owner(Protocol):
    @property
    def _transport(self) -> _Transport: ...

    @property
    def _cache(self) -> CapabilityCache: ...

    def _timeout(self, request_timeout: float | None) -> httpx.Timeout: ...


class DownloadStream:
    """A single-use download, valid inside ``files.open_download(...)``.

    ``iter_bytes`` preserves the raw HTTP representation, including any
    Content-Encoding. A response already decoded by an external transport may
    yield its decoded buffer instead; its raw length is still checked separately.
    ``bytes_received`` counts the bytes actually yielded to the caller.
    Leaving the context or iteration early closes the response, without
    pretending the unconsumed file has been verified.
    """

    def __init__(self, response: httpx.Response, call: Call, owner: _Owner) -> None:
        self._state = DownloadState(response, call)
        self._owner = owner

    @property
    def remote_path(self) -> str:
        """The requested absolute path on the Agent Computer host."""
        return self._state.remote_path

    @property
    def headers(self) -> httpx.Headers:
        """A copy of the response headers, including Content-Disposition."""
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

    def iter_bytes(self, chunk_size: int | None = None) -> Iterator[bytes]:
        """Yield raw chunks once; short/long reads raise ProtocolError.

        None preserves transport chunk boundaries; a positive size rechunks
        output. HTTP failures use the owner's error mapping, keeping the cause.
        Full consumption and errors close the response.
        """
        if chunk_size is not None:
            operations.strict_int(chunk_size, "chunk_size", 1)
        self._state.begin()
        response = self._state.response
        try:
            if self._state.replay_raw:
                if not isinstance(response.stream, httpx.SyncByteStream):
                    raise ProtocolError(self._state.call.operation, "download response has no sync raw stream")
                for data in response.stream:
                    for chunk in self._state.split_chunk(data, chunk_size):
                        self._state.record_replayed(chunk)
                        yield chunk
            else:
                chunks = (
                    self._state.buffered_chunks(chunk_size)
                    if self._state.buffered else response.iter_raw(chunk_size)
                )
                for chunk in chunks:
                    self._state.record(chunk)
                    yield chunk
            self._state.finish()
        except httpx.RequestError as exc:
            raise self._owner._transport.map_error(self._state.call, exc) from exc
        finally:
            if sys.exc_info()[0] is None:
                self.close()
            else:
                try:
                    self.close()
                except Exception:
                    pass  # Preserve the stream failure/GeneratorExit.

    def close(self) -> None:
        """Close the owned HTTP response, including an incompletely read one."""
        if not self._state.closed:
            self._state.closed = True
            try:
                self._state.response.close()
            except httpx.RequestError as exc:
                raise self._owner._transport.map_error(self._state.call, exc) from exc


class FilesResource:
    """File operations on the Agent Computer host, not on a container filesystem.

    Remote paths must be absolute ``str``/``PurePosixPath`` values; local
    ``Path`` objects are accepted only by upload/download. These methods never
    discover capabilities. A fresh owner cache may supply known file limits.
    ``request_timeout`` is a network-phase timeout, not a total wall-clock
    deadline for a whole transfer.
    """

    def __init__(self, owner: _Owner) -> None:
        """Bind this resource to its owning client's transport and timeout policy."""
        self._owner = owner

    def _timeout(self, request_timeout: float | None) -> httpx.Timeout:
        self._owner._transport.ensure_open()
        return self._owner._timeout(request_timeout)

    def _call(self, call: Call) -> Any:
        return self._owner._transport.call(call)

    def read(
        self, path: str | PurePosixPath, *,
        encoding: Literal["utf-8", "base64"] | None = None,
        start_line: int = 0, end_line: int = 0, request_timeout: float | None = None,
    ) -> FileContent:
        """Read a file, using automatic encoding unless explicitly selected.

        UTF-8 line ranges are 0-based and right-open; end_line=0 reads to EOF.
        Ranged reads may normalize line endings. The server enforces read-size
        limits; use download for files too large for the JSON read endpoint.
        """
        return cast(FileContent, self._call(operations.read(
            path, encoding, start_line, end_line, self._timeout(request_timeout)
        )))

    def read_text(
        self, path: str | PurePosixPath, *, start_line: int = 0, end_line: int = 0,
        request_timeout: float | None = None,
    ) -> str:
        """Read explicitly as UTF-8, strictly decoding without replacement bytes."""
        return self.read(
            path, encoding="utf-8", start_line=start_line, end_line=end_line,
            request_timeout=request_timeout,
        ).as_text()

    def read_bytes(
        self, path: str | PurePosixPath, *, request_timeout: float | None = None,
    ) -> bytes:
        """Read via base64 and decode strictly; the base read limit is 1 MiB."""
        return self.read(path, encoding="base64", request_timeout=request_timeout).as_bytes()

    def read_many(
        self, paths: Sequence[str | PurePosixPath], *, request_timeout: float | None = None,
    ) -> builtins.list[MultiReadEntry]:
        """Read 1–50 paths (or the fresh cached limit), preserving order and per-file errors."""
        timeout = self._timeout(request_timeout)
        snapshot = self._owner._cache.get()
        max_paths = operations.READ_MANY_MAX_PATHS
        if snapshot is not None and snapshot.limits.files is not None:
            max_paths = snapshot.limits.files.read_many_max_paths
        return cast(builtins.list[MultiReadEntry], self._call(operations.read_many(paths, max_paths, timeout)))

    def write(
        self, path: str | PurePosixPath, content: str, *,
        encoding: Literal["utf-8", "base64"] = "utf-8", append: bool = False,
        leading_newline: bool = False, trailing_newline: bool = False,
        request_timeout: float | None = None,
    ) -> WriteResult:
        """Write UTF-8 text or a base64 wire string; optionally append/add newlines.

        Ordinary writes are not atomic publishes. Read limits are not write
        limits; this SDK never uses them to reject a write.
        """
        return cast(WriteResult, self._call(operations.write(
            path, content, encoding, append, leading_newline, trailing_newline,
            self._timeout(request_timeout),
        )))

    def write_bytes(
        self, path: str | PurePosixPath, content: bytes | bytearray | memoryview, *,
        append: bool = False, request_timeout: float | None = None,
    ) -> WriteResult:
        """Base64-encode binary content locally and write it without adding newlines."""
        return cast(WriteResult, self._call(operations.write_bytes(
            path, content, append, self._timeout(request_timeout)
        )))

    def replace(
        self, path: str | PurePosixPath, find: str, replace: str, *,
        all_occurrences: bool = True, regex: bool = False,
        request_timeout: float | None = None,
    ) -> ReplaceResult:
        """Replace literal text, or use Go regexp/replacement semantics.

        This is not Python re syntax. The server's first-match regex branch
        may expand replacements differently from its all-occurrences branch.
        """
        return cast(ReplaceResult, self._call(operations.replace(
            path, find, replace, all_occurrences, regex, self._timeout(request_timeout)
        )))

    def delete(
        self, path: str | PurePosixPath, *, recursive: bool = False,
        request_timeout: float | None = None,
    ) -> DeleteResult:
        """Delete a file; directories require recursive=True even when empty."""
        return cast(DeleteResult, self._call(operations.delete(path, recursive, self._timeout(request_timeout))))

    def copy(
        self, source: str | PurePosixPath, destination: str | PurePosixPath, *,
        request_timeout: float | None = None,
    ) -> TransferResult:
        """Copy a file/directory; recursive directory copies skip symlinks."""
        return cast(TransferResult, self._call(operations.transfer(
            "copy_file", source, destination, self._timeout(request_timeout)
        )))

    def move(
        self, source: str | PurePosixPath, destination: str | PurePosixPath, *,
        request_timeout: float | None = None,
    ) -> TransferResult:
        """Rename remotely; cross-filesystem failures never fall back to copy/delete."""
        return cast(TransferResult, self._call(operations.transfer(
            "move_file", source, destination, self._timeout(request_timeout)
        )))

    def list(
        self, path: str | PurePosixPath, *, request_timeout: float | None = None,
    ) -> DirectoryListing:
        """List a directory with its path and entries; this endpoint is not paginated."""
        return cast(DirectoryListing, self._call(operations.list_directory(path, self._timeout(request_timeout))))

    def mkdir(
        self, path: str | PurePosixPath, *, request_timeout: float | None = None,
    ) -> MkdirResult:
        """Create a directory and parents; created=False means it already existed."""
        return cast(MkdirResult, self._call(operations.mkdir(path, self._timeout(request_timeout))))

    def tree(
        self, path: str | PurePosixPath, *, depth: int = operations.DEFAULT_TREE_DEPTH,
        follow_symlinks: bool = False, request_timeout: float | None = None,
    ) -> FileNode:
        """Return a non-paginated tree; depth must be positive (unlike grep's zero).

        Inaccessible entries may be skipped; this is not a consistent snapshot.
        """
        return cast(FileNode, self._call(operations.tree(
            path, depth, follow_symlinks, self._timeout(request_timeout)
        )))

    def stat(
        self, path: str | PurePosixPath, *, request_timeout: float | None = None,
    ) -> FileInfo:
        """Get server metadata; created is not a portable guarantee of birth time."""
        return cast(FileInfo, self._call(operations.stat(path, self._timeout(request_timeout))))

    def find(
        self, path: str | PurePosixPath, pattern: str, *, request_timeout: float | None = None,
    ) -> FindResult:
        """Find by a glob matching the final filename, not the whole remote path."""
        return cast(FindResult, self._call(operations.find(path, pattern, self._timeout(request_timeout))))

    def grep(
        self, path: str | PurePosixPath, substring: str, *, depth: int = 0,
        max_results: int = operations.DEFAULT_GREP_MAX_RESULTS,
        request_timeout: float | None = None,
    ) -> GrepResult:
        """Search a literal substring; depth=0 is unlimited and hit lines are 1-based.

        max_results is not capped at the server default. Unreadable/large files
        may be skipped and truncated is the server's flag, not a remaining count.
        """
        return cast(GrepResult, self._call(operations.grep(
            path, substring, depth, max_results, self._timeout(request_timeout)
        )))

    def allowed_directories(self, *, request_timeout: float | None = None) -> builtins.list[str]:
        """Return the host directory whitelist without discovering capabilities."""
        return cast(builtins.list[str], self._call(operations.allowed_directories(self._timeout(request_timeout))))

    def upload(
        self, local_path: str | os.PathLike[str], remote_path: str | PurePosixPath, *,
        request_timeout: float | None = None,
    ) -> WriteResult:
        """Stream a local file, closing its SDK-owned handle on every exit.

        A known regular-file size supplies the complete multipart Content-Length
        and is checked against a fresh cached upload limit before sending.
        A remote directory uses the local basename; WriteResult.path is the
        actual destination. This mutating request is never replayed by this API.
        """
        timeout = self._timeout(request_timeout)
        remote = operations.remote_path(remote_path, "remote_path")
        local = _local_path(local_path)
        with local.open("rb") as source:
            size = file_size(source)
            check_upload_size(self._owner._cache.get(), size)
            body = MultipartStream(source, local.name, size=size)
            return cast(WriteResult, self._call(operations.upload(
                remote, body, body.boundary, body.content_length, timeout
            )))

    def upload_stream(
        self, source: BinaryIO, remote_path: str | PurePosixPath, *, filename: str,
        request_timeout: float | None = None,
    ) -> WriteResult:
        """Upload a binary reader from its current position; never seek, pre-read or close it.

        filename is required and safely quoted as the single ``file`` part's
        name. For a remote directory it selects the destination basename;
        WriteResult.path is authoritative. Unknown sizes remain server-validated.
        """
        timeout = self._timeout(request_timeout)
        remote = operations.remote_path(remote_path, "remote_path")
        body = MultipartStream(source, filename)
        return cast(WriteResult, self._call(operations.upload(
            remote, body, body.boundary, body.content_length, timeout
        )))

    def open_download(
        self, remote_path: str | PurePosixPath, *, request_timeout: float | None = None,
    ) -> AbstractContextManager[DownloadStream]:
        """Return a required ``with`` context yielding download metadata and chunks.

        The transport checks HTTP success before exposing data and never follows
        redirects. The response is closed even if no bytes or only a prefix are read.
        """
        call = operations.download(
            operations.remote_path(remote_path, "remote_path"), self._timeout(request_timeout)
        )
        return self._open_download(call)

    @contextmanager
    def _open_download(self, call: Call) -> Iterator[DownloadStream]:
        self._owner._transport.ensure_open()
        response = self._owner._transport.open(call)
        stream: DownloadStream | None = None
        try:
            stream = DownloadStream(response, call, self._owner)
            yield stream
        finally:
            active_error = sys.exc_info()[0] is not None
            try:
                if stream is not None:
                    stream.close()
                else:
                    response.close()
            except httpx.RequestError as exc:
                if not active_error:
                    raise self._owner._transport.map_error(call, exc) from exc
            except Exception:
                if not active_error:
                    raise

    def download(
        self, remote_path: str | PurePosixPath, local_path: str | os.PathLike[str], *,
        overwrite: bool = False, request_timeout: float | None = None,
    ) -> DownloadResult:
        """Download to an explicit local file, verifying raw length before publication.

        A unique temporary file is created in the destination directory. With
        overwrite=False, final publication uses an atomic hard link and cannot
        overwrite a competing writer; overwrite=True uses os.replace. Failures
        remove the temporary file and preserve an existing destination. Returned
        bytes_received counts yielded output. No filename from response headers
        is used as a local path, and length is not a remote consistency snapshot.
        """
        self._owner._transport.ensure_open()
        target = _local_path(local_path)
        operations.strict_bool(overwrite, "overwrite")
        staged = LocalDownload(target, overwrite)
        try:
            with self.open_download(remote_path, request_timeout=request_timeout) as stream:
                staged.open()
                for chunk in stream.iter_bytes(CHUNK_SIZE):
                    staged.write(chunk)
                result = DownloadResult(
                    path=str(target), remote_path=stream.remote_path,
                    bytes_received=stream.bytes_received, content_type=stream.content_type,
                )
            staged.publish()
            return result
        finally:
            if sys.exc_info()[0] is None:
                staged.cleanup()
            else:
                try:
                    staged.cleanup()
                except Exception:
                    pass  # Keep the original transfer/local I/O error.
