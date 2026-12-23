"""``GET /capabilities``: a startup snapshot of what the server implements and
has enabled. It is not a health check and not authorisation for a specific
command or path."""

from __future__ import annotations

from collections.abc import Mapping

from pydantic import StrictBool, StrictInt, StrictStr

from ._base import WireModel

__all__ = [
    "FeatureState",
    "ExecLimits",
    "UploadLimit",
    "FileLimits",
    "CapabilityLimits",
    "CapabilitiesInfo",
]


class FeatureState(WireModel):
    """``enabled`` implies ``supported``."""

    supported: StrictBool
    enabled: StrictBool

    @property
    def available(self) -> bool:
        return self.supported and self.enabled


class ExecLimits(WireModel):
    """Budgets of one exec endpoint. Output limits are bytes kept per stream,
    excluding the truncation notice, not the size of the JSON response."""

    default_timeout_seconds: StrictInt
    max_timeout_seconds: StrictInt
    stdout_max_bytes: StrictInt
    stderr_max_bytes: StrictInt


class UploadLimit(WireModel):
    """Bounds the content bytes of an uploaded file part, not the whole
    multipart body. Either ``unlimited`` with ``max_bytes=None`` or a positive
    ``max_bytes``."""

    unlimited: StrictBool
    max_bytes: StrictInt | None


class FileLimits(WireModel):
    """Read limits are not write limits; ``grep_default_max_results`` is the
    default for a grep naming no limit, not a cap."""

    text_read_max_bytes: StrictInt
    base64_read_max_bytes: StrictInt
    read_many_max_paths: StrictInt
    grep_default_max_results: StrictInt
    grep_max_file_bytes: StrictInt
    upload: UploadLimit


class CapabilityLimits(WireModel):
    """Each entry is ``None`` exactly when its base capability is not enabled."""

    shell: ExecLimits | None
    code: ExecLimits | None
    files: FileLimits | None


class CapabilitiesInfo(WireModel):
    """``server_version`` is a build identifier for diagnostics only; never
    infer capabilities from it. ``features`` keeps keys unknown to this SDK."""

    api_version: StrictStr
    server_version: StrictStr
    mode: StrictStr
    features: Mapping[str, FeatureState]
    limits: CapabilityLimits

    def feature(self, name: str) -> FeatureState | None:
        return self.features.get(name)
