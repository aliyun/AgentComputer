"""Base URL normalisation.

Accepted: ``http://host:8080``, ``https://host/prefix`` and
``https://host/prefix/api/v1`` (with or without a trailing slash). The
reverse-proxy prefix is kept; routes are appended by string concatenation so
it can never be swallowed by an absolute-path join.
"""

from __future__ import annotations

from urllib.parse import urlsplit, urlunsplit

API_PREFIX = "/api/v1"

# Entry points of the same server that are not the public REST API. Pointing
# the SDK at one of them is a configuration mistake, not something to probe.
_NON_REST_SEGMENTS = ("mcp", "admin", "docs", "sse")


def normalize_base_url(raw: object) -> str:
    """Return the API root (service root + ``/api/v1``) for ``raw``."""
    if not isinstance(raw, str):
        raise TypeError("base_url must be a string")
    text = raw.strip()
    if not text:
        raise ValueError("base_url is required")
    if any(ord(c) < 32 or ord(c) == 127 for c in text):
        raise ValueError("base_url must not contain control characters")
    if "://" not in text:
        raise ValueError("base_url must be an explicit http:// or https:// URL")
    try:
        parts = urlsplit(text)
        port = parts.port  # validates the port number
    except ValueError as exc:
        raise ValueError("base_url is not a valid URL") from exc
    del port
    scheme = parts.scheme.lower()
    if scheme not in ("http", "https"):
        raise ValueError("base_url scheme must be http or https")
    if parts.username is not None or parts.password is not None or "@" in parts.netloc:
        raise ValueError("base_url must not contain credentials; pass token= instead")
    if not parts.hostname:
        raise ValueError("base_url has no host")
    if parts.query or text.rstrip("/").endswith("?"):
        raise ValueError("base_url must not contain a query string")
    if parts.fragment or "#" in text:
        raise ValueError("base_url must not contain a fragment")

    path = parts.path.rstrip("/")
    if path.endswith("/api/v2"):
        raise ValueError("base_url must be the service root or end with /api/v1, not /api/v2")
    if path.endswith(API_PREFIX):
        path = path[: -len(API_PREFIX)]
    else:
        # Only endpoint suffixes are forbidden. Legitimate proxy prefixes may
        # themselves contain /api/v1; do not replace or discard that text.
        endpoints = ("health", "capabilities", "languages", "exec", "file", "exec/shell", "exec/code", "exec/capabilities",
                     "file/read_file", "file/read_multiple_files", "file/write_file", "file/modify_file", "file/delete_file",
                     "file/copy_file", "file/move_file", "file/list_directory", "file/create_directory", "file/tree",
                     "file/get_file_info", "file/search_files", "file/search_within_files", "file/list_allowed_directories",
                     "file/upload", "file/download")
        _, separator, secret_name = path.rpartition(API_PREFIX + "/secrets/")
        if path.endswith(API_PREFIX + "/secrets") or (separator and secret_name and "/" not in secret_name):
            raise ValueError("base_url must be the service root or end with /api/v1, not an endpoint")
        for prefix in (API_PREFIX, "/api/v2"):
            if any(path.endswith(prefix + "/" + route) for route in endpoints):
                raise ValueError("base_url must be the service root or end with /api/v1, not an endpoint")
    segments = [s for s in path.split("/") if s]
    if any(s.lower() in _NON_REST_SEGMENTS for s in segments):
        raise ValueError(
            "base_url points at a non-REST entry point; use the service root or the /api/v1 root"
        )
    root = urlunsplit((scheme, parts.netloc, path, "", ""))
    return root + API_PREFIX


def versioned_api_root(api_root: str, api_version: int) -> str:
    """Route an internal Call without changing the normalized public base_url."""
    if api_version == 1:
        return api_root
    if api_version != 2 or not api_root.endswith(API_PREFIX):
        raise ValueError("invalid internal API version or root")
    return api_root.removesuffix(API_PREFIX) + "/api/v2"
