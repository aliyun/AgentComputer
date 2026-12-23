"""Synchronous HTTP transport. Only connection establishment may be retried."""
from __future__ import annotations

import logging
import time
from importlib.metadata import version
from typing import Any

import httpx

from ..errors import APIError, ClientClosedError, RequestTimeoutError, TransportError
from .codec import (
    ERROR_BODY_LIMIT,
    Call,
    decode_success,
    error_from_response,
    missing_token,
)
from .urls import versioned_api_root

_LOG = logging.getLogger("agentcomputer.transport")
_USER_AGENT = "agentcomputer-python/" + version("agentcomputer-sdk")


def transport_error(call: Call, exc: httpx.RequestError) -> TransportError:
    unknown = not call.read_only and not isinstance(
        exc, (httpx.ConnectError, httpx.ConnectTimeout, httpx.PoolTimeout)
    )
    cls = RequestTimeoutError if isinstance(exc, httpx.TimeoutException) else TransportError
    # str(exc) can contain the URL or request values; retain it only as cause.
    return cls(call.operation, exc.__class__.__name__, outcome_unknown=unknown)


def request_headers(call: Call, token: str | None) -> dict[str, str]:
    headers = {"User-Agent": _USER_AGENT, "Accept": call.accept, **call.headers}
    if not call.anonymous:
        if not token:
            raise missing_token(call.operation)
        headers["Authorization"] = "Bearer " + token
    return headers


def redirect_error(call: Call, response: httpx.Response) -> APIError:
    # Do not echo an arbitrary Location (it may contain credentials).
    return APIError(call.operation, response.status_code,
                    "redirect not followed; configure the final REST API address")


class SyncTransport:
    def __init__(self, api_root: str, token: str | None, client: httpx.Client,
                 owns_client: bool, read_attempts: int) -> None:
        self.api_root, self.token, self.client = api_root, token, client
        self.owns_client, self.read_attempts = owns_client, read_attempts
        self.closed = False

    def ensure_open(self) -> None:
        if self.closed:
            raise ClientClosedError()

    @staticmethod
    def map_error(call: Call, exc: httpx.RequestError) -> TransportError:
        return transport_error(call, exc)

    def open(self, call: Call) -> httpx.Response:
        self.ensure_open()
        headers = request_headers(call, self.token)
        attempts = self.read_attempts if call.read_only and call.content is None and not call.no_retry else 1
        for attempt in range(attempts):
            if attempt:
                time.sleep(0.25 * attempt)
            kwargs: dict[str, Any] = dict(params=call.params, headers=headers, timeout=call.timeout)
            if call.has_json:
                kwargs["json"] = call.json
            if call.content is not None:
                kwargs["content"] = call.content
            try:
                request = self.client.build_request(call.method, versioned_api_root(self.api_root, call.api_version) + call.path, **kwargs)
                # Caller-owned client defaults may change after construction.
                request.headers.pop("Cookie", None)
                if call.anonymous:
                    request.headers.pop("Authorization", None)
                response = self.client.send(request, stream=True, follow_redirects=False, auth=None)
            except httpx.RequestError as exc:
                if isinstance(exc, (httpx.ConnectError, httpx.ConnectTimeout)) and attempt + 1 < attempts:
                    continue
                raise transport_error(call, exc) from exc
            try:
                if 300 <= response.status_code < 400:
                    raise redirect_error(call, response)
                if not 200 <= response.status_code < 300:
                    body, truncated = self._error_body(response)
                    raise error_from_response(call, response.status_code, body, truncated, response.headers)
                return response
            except httpx.RequestError as exc:
                response.close()
                raise transport_error(call, exc) from exc
            except BaseException:
                response.close()
                raise
        raise AssertionError("unreachable")

    @staticmethod
    def _error_body(response: httpx.Response) -> tuple[bytes, bool]:
        if response.is_stream_consumed:
            body = response.content
            return body[:ERROR_BODY_LIMIT], len(body) > ERROR_BODY_LIMIT
        chunks = bytearray()
        for chunk in response.iter_bytes():
            remaining = ERROR_BODY_LIMIT + 1 - len(chunks)
            chunks.extend(chunk[:remaining])
            if len(chunks) > ERROR_BODY_LIMIT:
                break
        return bytes(chunks[:ERROR_BODY_LIMIT]), len(chunks) > ERROR_BODY_LIMIT

    def call(self, call: Call, *, with_headers: bool = False) -> Any:
        started = time.monotonic()
        response = self.open(call)
        try:
            received_at = time.monotonic()
            try:
                body = response.read()
            except httpx.RequestError as exc:
                raise transport_error(call, exc) from exc
            result = decode_success(call, response.status_code, body, response.headers)
            return (result, response.headers, received_at) if with_headers else result
        finally:
            response.close()
            _LOG.debug("operation=%s status=%s elapsed=%.3f", call.operation,
                       response.status_code, time.monotonic() - started)

    def close(self) -> None:
        if not self.closed:
            self.closed = True
            if self.owns_client:
                self.client.close()
