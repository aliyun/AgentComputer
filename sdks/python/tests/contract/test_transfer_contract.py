from __future__ import annotations

import asyncio
import base64
import copy

import httpx
import pytest

from agentcomputer import ProtocolError, RemoteFileError, TransportError


@pytest.mark.parametrize("failure", ["short", "long", "interrupted"])
async def test_download_faults_preserve_local_target_and_close_response(replay, records, tmp_path, failure):
    captured = records["download"]
    data = base64.b64decode(captured["body_base64"])
    closed = []
    class SyncBody(httpx.SyncByteStream):
        def __iter__(self):
            yield data[:2]
            if failure == "interrupted":
                raise httpx.ReadError("intentional download fixture interruption")
            yield data[2:]
        def close(self):
            closed.append(True)
    class AsyncBody(httpx.AsyncByteStream):
        async def __aiter__(self):
            yield data[:2]
            if failure == "interrupted":
                raise httpx.ReadError("intentional download fixture interruption")
            yield data[2:]
        async def aclose(self):
            closed.append(True)
    def handler(request):
        assert request.url.path == "/api/v1/file/download"
        assert request.headers["authorization"] == "Bearer fixture-credential"
        headers = captured["headers"].copy()
        headers["content-length"] = str(len(data) + (1 if failure == "short" else -1 if failure == "long" else 0))
        return httpx.Response(captured["status"], headers=headers, stream=SyncBody() if replay.style == "sync" else AsyncBody())
    transport = httpx.MockTransport(handler)
    http = httpx.Client(transport=transport) if replay.style == "sync" else httpx.AsyncClient(transport=transport)
    client = type(replay.client)("http://contract.test", "fixture-credential", http_client=http, read_attempts=1)
    target = tmp_path / "existing.bin"
    target.write_bytes(b"old-local")
    try:
        with pytest.raises(TransportError if failure == "interrupted" else ProtocolError):
            if replay.style == "sync":
                await asyncio.to_thread(client.files.download, "/fixture/remote.bin", target, overwrite=True)
            else:
                await client.files.download("/fixture/remote.bin", target, overwrite=True)
        assert target.read_bytes() == b"old-local"
        assert not list(tmp_path.glob(".agentcomputer-*.tmp"))
        assert closed
    finally:
        if replay.style == "sync":
            client.close()
            assert not http.is_closed  # injected client retains ownership
            http.close()
        else:
            await client.aclose()
            assert not http.is_closed
            await http.aclose()


async def test_disabled_files_error_contract_without_reconfiguring_server(replay, records):
    # Derived negative case follows internal/api/handler_fs.go's disabled router.
    # It is intentionally not written into the unchanged live-response captures.
    item = copy.deepcopy(records["read_missing"])
    item["status"] = 503
    item["response"] = {"success": False, "message": "filesystem access is disabled", "data": {"error_type": "unavailable"}}
    replay.response = item
    with pytest.raises(RemoteFileError) as caught:
        await replay.call("files.read", "/fixture/path")
    assert caught.value.status_code == 503 and caught.value.error_type == "unavailable"
    assert caught.value.path is None and caught.value.errno_name is None and caught.value.retryable is None
