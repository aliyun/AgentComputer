"""Results of the file endpoints. Paths are host paths on the Agent Computer server
(inside its whitelist), never container paths."""

from __future__ import annotations

import base64
import binascii

from pydantic import AwareDatetime, Field, StrictBool, StrictInt, StrictStr, model_validator

from ._base import WireModel

__all__ = [
    "FileContent",
    "MultiReadEntry",
    "WriteResult",
    "ReplaceResult",
    "DeleteResult",
    "TransferResult",
    "DirEntry",
    "DirectoryListing",
    "MkdirResult",
    "FileNode",
    "FileInfo",
    "FindMatch",
    "FindResult",
    "GrepMatch",
    "GrepResult",
    "DownloadResult",
]


def _decode(content: str, encoding: str | None, path: str) -> bytes:
    if encoding == "base64":
        try:
            return base64.b64decode(content.encode("ascii"), validate=True)
        except (binascii.Error, UnicodeEncodeError) as exc:
            raise ValueError(f"content of {path} is not valid base64") from exc
    if encoding == "utf-8":
        return content.encode("utf-8")
    raise ValueError(f"unknown content encoding {encoding!r}")


class FileContent(WireModel):
    """``read_file``. ``content`` is the wire string: text for ``utf-8``,
    base64 for ``base64``. ``partial`` means a line range was applied."""

    path: StrictStr
    content: StrictStr
    encoding: StrictStr
    mime_type: StrictStr
    size: StrictInt
    line_count: StrictInt | None = None
    partial: StrictBool = False

    def as_bytes(self) -> bytes:
        """Strictly decode ``content`` according to ``encoding``."""
        return _decode(self.content, self.encoding, self.path)

    def as_text(self, encoding: str = "utf-8") -> str:
        """The text, without ever replacing undecodable bytes."""
        if self.encoding == "utf-8" and encoding.lower().replace("_", "-") in ("utf-8", "utf8"):
            return self.content
        return self.as_bytes().decode(encoding, errors="strict")

    def __repr__(self) -> str:
        return (
            f"FileContent(path={self.path!r}, encoding={self.encoding!r}, size={self.size}, "
            f"partial={self.partial}, content=<{len(self.content)} chars>)"
        )


class MultiReadEntry(WireModel):
    """One path of ``read_multiple_files``. A failure is reported per entry
    through ``error`` / ``error_type`` and does not fail the whole call.
    Successful entries require an encoding; omitted content means empty."""

    path: StrictStr
    content: StrictStr | None = None
    encoding: StrictStr | None = None
    mime_type: StrictStr | None = None
    size: StrictInt | None = None
    line_count: StrictInt | None = None
    error: StrictStr | None = None
    error_type: StrictStr | None = None

    @model_validator(mode="after")
    def _require_success_encoding(self) -> MultiReadEntry:
        # Go omits empty content/size, but every successful read has an encoding.
        if self.ok and not self.encoding:
            raise ValueError("successful read entry requires encoding")
        return self

    @property
    def ok(self) -> bool:
        return not self.error and not self.error_type

    def as_bytes(self) -> bytes:
        if not self.ok:
            raise ValueError(f"reading {self.path} failed: {self.error_type or self.error}")
        return _decode(self.content or "", self.encoding, self.path)


class WriteResult(WireModel):
    """``write_file`` and uploads. ``path`` is the actual destination; an
    upload into an existing directory lands at ``<dir>/<filename>``."""

    path: StrictStr
    bytes_written: StrictInt
    size: StrictInt
    created: StrictBool


class ReplaceResult(WireModel):
    path: StrictStr
    replacements: StrictInt
    size: StrictInt


class DeleteResult(WireModel):
    path: StrictStr
    type: StrictStr


class TransferResult(WireModel):
    source: StrictStr
    destination: StrictStr
    type: StrictStr


class DirEntry(WireModel):
    name: StrictStr
    path: StrictStr
    type: StrictStr
    size: StrictInt


class DirectoryListing(WireModel):
    path: StrictStr
    entries: list[DirEntry]


class MkdirResult(WireModel):
    """``created`` is false when the directory already existed."""

    path: StrictStr
    created: StrictBool


class FileNode(WireModel):
    name: StrictStr
    path: StrictStr
    type: StrictStr
    size: StrictInt = 0
    modified: AwareDatetime
    children: list[FileNode] = Field(default_factory=list)


class FileInfo(WireModel):
    """``get_file_info``. ``created`` is whatever the server's platform
    reports; it is not a reliable birth time everywhere."""

    path: StrictStr
    name: StrictStr
    size: StrictInt
    permissions: StrictStr
    is_directory: StrictBool
    is_file: StrictBool
    mime_type: StrictStr
    created: AwareDatetime
    modified: AwareDatetime
    accessed: AwareDatetime


class FindMatch(WireModel):
    path: StrictStr
    type: StrictStr
    size: StrictInt


class FindResult(WireModel):
    """``search_files``: a glob on the final path element, not the whole path."""

    path: StrictStr
    pattern: StrictStr
    matches: list[FindMatch]


class GrepMatch(WireModel):
    """``line`` is 1-based. Read just that line with
    ``read(path, start_line=line - 1, end_line=line)``."""

    path: StrictStr
    line: StrictInt
    text: StrictStr


class GrepResult(WireModel):
    """``search_within_files``: a literal substring search. ``truncated`` is
    the server's flag as-is; it is not a count of remaining matches."""

    path: StrictStr
    substring: StrictStr
    matches: list[GrepMatch]
    truncated: StrictBool


class DownloadResult(WireModel):
    """A finished :meth:`download`. ``path`` is the local file written."""

    path: StrictStr
    remote_path: StrictStr
    bytes_received: StrictInt
    content_type: StrictStr | None = None


FileNode.model_rebuild()
