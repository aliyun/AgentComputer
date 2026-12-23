from __future__ import annotations

import gzip
import io
from email import policy
from email.parser import BytesParser

import httpx
import pytest

from agentcomputer import errors, models

pytestmark = pytest.mark.anyio

REMOTE = "/host/目录 with spaces/a+b?x=#file.bin"


class BoundedSource(io.BytesIO):
    def read(self, size=-1):
        assert 0 < size <= 1024 * 1024, "upload must use bounded reads, not consume the entire source"
        return super().read(size)


def multipart_parts(request):
    message = BytesParser(policy=policy.default).parsebytes(
        b"Content-Type: " + request.headers["content-type"].encode() + b"\r\nMIME-Version: 1.0\r\n\r\n" + request.content)
    return list(message.iter_parts())


async def test_upload_stream_filename_query_encoding_and_caller_stream_ownership(box_factory, mode):
    raw = b"\x00\xffcontent\r\n" * 20000
    filename = 'a "quoted" report.bin'
    local_source = BoundedSource(raw)
    produced = []
    async def async_source():
        for start in range(0, len(raw), 65536):
            chunk = raw[start:start + 65536]
            produced.append(chunk)
            yield chunk
    def handler(request):
        assert request.method == "POST" and request.url.path == "/api/v1/file/upload"
        assert request.url.params["path"] == REMOTE
        assert list(request.url.params.keys()) == ["path"]
        parts = multipart_parts(request)
        assert len(parts) == 1 and parts[0].get_param("name", header="Content-Disposition") == "file"
        # RFC quoted-string escaping must survive multipart parsing.
        assert parts[0].get_filename() == filename
        assert parts[0].get_payload(decode=True) == raw
        return httpx.Response(200, json={"success": True, "data": {"path": "/actual/directory/" + filename,
                                           "bytes_written": len(raw), "size": len(raw), "created": True}})
    session = box_factory(handler)
    source = async_source() if mode == "async" else local_source
    result = await session.call("files.upload_stream", source, REMOTE, filename=filename)
    assert isinstance(result, models.WriteResult)
    assert result.path == "/actual/directory/" + filename  # returned destination is authoritative
    assert not local_source.closed
    if mode == "async":
        assert b"".join(produced) == raw
        await source.aclose()
    local_source.close()
    assert len(session.requests) == 1


async def test_upload_local_path_uses_basename_and_returns_actual_remote_path(box_factory, tmp_path):
    local = tmp_path / "本地 file.bin"
    local.write_bytes(b"\x00\xff")
    def handler(request):
        part = multipart_parts(request)[0]
        # Compare encoded body separately: Python's email parser may expose
        # raw non-ASCII filename differently from HTTP multipart consumers.
        assert local.name.encode("utf-8") in request.content
        assert part.get_payload(decode=True) == b"\x00\xff"
        assert request.url.params["path"] == "/host/directory"
        return httpx.Response(200, json={"success": True, "data": {
            "path": "/host/directory/" + local.name, "bytes_written": 2, "size": 2, "created": True}})
    session = box_factory(handler)
    result = await session.call("files.upload", local, "/host/directory")
    assert result.path == "/host/directory/" + local.name
    assert len(session.requests) == 1


@pytest.mark.parametrize("failure", [httpx.ConnectError, httpx.ReadError, httpx.ReadTimeout])
async def test_upload_not_replayed_and_provided_source_not_closed(box_factory, mode, failure):
    source = BoundedSource(b"payload")
    async def chunks():
        yield b"payload"
    async_source = chunks()
    def handler(request):
        raise failure("upload failed", request=request)
    session = box_factory(handler)
    with pytest.raises(errors.TransportError):
        await session.call("files.upload_stream", async_source if mode == "async" else source, REMOTE, filename="payload.bin")
    assert len(session.requests) == 1 and not source.closed
    await async_source.aclose()
    source.close()


async def test_upload_source_failure_does_not_replay_or_close_caller_source(box_factory, mode):
    class BrokenSource(BoundedSource):
        def read(self, size=-1):
            raise OSError("source read interrupted")
    source = BrokenSource(b"payload")
    async def broken():
        yield b"first"
        raise OSError("source read interrupted")
    async_source = broken()
    session = box_factory(lambda r: pytest.fail("incomplete upload must not produce a response"))
    with pytest.raises((OSError, errors.TransportError)):
        await session.call("files.upload_stream", async_source if mode == "async" else source, REMOTE, filename="broken.bin")
    assert len(session.requests) <= 1 and not source.closed
    await async_source.aclose()
    source.close()


@pytest.mark.parametrize("encoded", [False, True])
async def test_download_binary_raw_length_and_atomic_publication(box_factory, tracked_stream, tmp_path, encoded):
    original = b"\x00\xff\r\n" * 40000
    raw = gzip.compress(original) if encoded else original
    stream = tracked_stream([raw[:100], raw[100:]])
    headers = {"Content-Length": str(len(raw)), "Content-Type": "application/octet-stream",
               "Content-Disposition": 'attachment; filename="../../untrusted.bin"'}
    if encoded:
        headers["Content-Encoding"] = "gzip"  # server ignored Accept-Encoding: identity
    def handler(request):
        assert request.url.params["path"] == REMOTE
        assert request.headers["accept-encoding"] == "identity"
        return httpx.Response(200, headers=headers, stream=stream)
    session = box_factory(handler)
    local = tmp_path / "explicit.bin"
    result = await session.call("files.download", REMOTE, local)
    assert isinstance(result, models.DownloadResult)
    assert result.path == str(local) and result.bytes_received == len(raw)
    assert local.read_bytes() == raw
    assert stream.closed and set(tmp_path.iterdir()) == {local}


@pytest.mark.parametrize("existing", [False, True])
@pytest.mark.parametrize("failure", ["short", "interrupted"])
async def test_failed_download_removes_temp_and_preserves_existing_target(box_factory, tracked_stream, tmp_path, existing, failure):
    local = tmp_path / "result.bin"
    if existing:
        local.write_bytes(b"old-content")
    underlying = httpx.ReadError("connection dropped") if failure == "interrupted" else None
    stream = tracked_stream([b"short"], error=underlying)
    session = box_factory(lambda r: httpx.Response(200, headers={"Content-Length": "100"}, stream=stream))
    with pytest.raises(errors.ProtocolError if failure == "short" else errors.TransportError):
        await session.call("files.download", REMOTE, local, overwrite=True)
    assert stream.closed
    assert set(tmp_path.iterdir()) == ({local} if existing else set())
    if existing:
        assert local.read_bytes() == b"old-content"
    assert len(session.requests) == 1  # a partially received download is never restarted


async def test_open_download_early_exit_always_closes_response(box_factory, tracked_stream, mode):
    stream = tracked_stream([b"first", b"second"])
    session = box_factory(lambda r: httpx.Response(200, headers={"Content-Length": "11"}, stream=stream))
    async with session.download_stream(REMOTE) as download:
        if mode == "async":
            iterator = download.aiter_bytes()
            assert await anext(iterator) == b"first"
        else:
            iterator = download.iter_bytes()
            assert next(iterator) == b"first"
    assert stream.closed
    assert len(session.requests) == 1


async def test_open_download_complete_iteration_validates_short_read(box_factory, tracked_stream):
    stream = tracked_stream([b"short"])
    session = box_factory(lambda r: httpx.Response(200, headers={"Content-Length": "8"}, stream=stream))
    with pytest.raises(errors.ProtocolError):
        async with session.download_stream(REMOTE) as download:
            await session.chunks(download)
    assert stream.closed


async def test_download_error_status_checked_before_writing(box_factory, tmp_path):
    local = tmp_path / "result.bin"
    payload = {"success": False, "message": "denied", "data": {"path": REMOTE, "error_type": "permission_denied", "retryable": False}}
    session = box_factory(lambda r: httpx.Response(403, json=payload))
    with pytest.raises(errors.RemoteFileError):
        await session.call("files.download", REMOTE, local)
    assert not local.exists() and list(tmp_path.iterdir()) == []


async def test_download_existing_destination_not_overwritten(box_factory, tracked_stream, tmp_path):
    local = tmp_path / "result.bin"
    local.write_bytes(b"old")
    stream = tracked_stream([b"new"])
    session = box_factory(lambda r: httpx.Response(200, headers={"Content-Length": "3"}, stream=stream))
    with pytest.raises(FileExistsError):
        await session.call("files.download", REMOTE, local)
    assert local.read_bytes() == b"old"
    assert set(tmp_path.iterdir()) == {local}
    if session.requests:
        assert stream.closed


async def test_download_final_atomic_no_clobber_against_local_race(box_factory, tracked_stream, tmp_path):
    local = tmp_path / "result.bin"
    # Created after any initial exists() check, before final publication.
    stream = tracked_stream([b"new"], on_finish=lambda: local.write_bytes(b"race-winner"))
    session = box_factory(lambda r: httpx.Response(200, headers={"Content-Length": "3"}, stream=stream))
    with pytest.raises(FileExistsError):
        await session.call("files.download", REMOTE, local, overwrite=False)
    assert local.read_bytes() == b"race-winner"
    assert set(tmp_path.iterdir()) == {local} and stream.closed


async def test_download_connection_retries_only_before_bytes_delivered(box_factory, tracked_stream, tmp_path):
    stream = tracked_stream([b"ok"])
    attempts = 0
    def handler(request):
        nonlocal attempts
        attempts += 1
        if attempts < 3:
            raise httpx.ConnectError("connect failed", request=request)
        return httpx.Response(200, headers={"Content-Length": "2"}, stream=stream)
    session = box_factory(handler)
    local = tmp_path / "result.bin"
    await session.call("files.download", REMOTE, local)
    assert attempts == 3 and local.read_bytes() == b"ok" and stream.closed
