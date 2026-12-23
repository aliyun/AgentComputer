from __future__ import annotations

import asyncio
import io

import pytest

from agentcomputer import RemoteFileError

pytestmark = pytest.mark.integration


async def test_unicode_directory_upload_and_bounded_stream(api, workspace, tmp_path):
    directory = workspace[0] + "/目录 with spaces"
    await api.call("files.mkdir", directory)
    data = bytes(range(256)) * 4097
    local = tmp_path / "数据 空.bin"
    local.write_bytes(data)
    result = await api.call("files.upload", local, directory, request_timeout=90)
    assert result.path == directory + "/数据 空.bin"
    assert result.created and result.size == result.bytes_written == len(data)
    destination = tmp_path / "download.bin"
    download = await api.call("files.download", result.path, destination, request_timeout=90)
    assert download.bytes_received == len(data) and destination.read_bytes() == data
    streamed = await api.upload_stream(b"\x00\xffstream", directory, filename="stream 空.bin")
    assert streamed.path == directory + "/stream 空.bin"
    assert await api.call("files.read_bytes", streamed.path) == b"\x00\xffstream"
    empty = await api.upload_stream(b"", directory, filename="empty.bin")
    assert empty.bytes_written == empty.size == 0
    assert await api.call("files.read_bytes", empty.path) == b""


async def test_upload_limit_and_existing_target_preservation(api, workspace, tmp_path):
    caps = await api.call("capabilities")
    limit = caps.limits.files.upload
    remote = workspace[0] + "/retain.bin"
    await api.call("files.write_bytes", remote, b"old-target")
    if limit.unlimited:
        # No invented upper bound: prove that the other deployments' 8 MiB cap does not apply here.
        payload = b"z" * (8 * 1024 * 1024 + 1)
        uploaded = await api.upload_stream(payload, remote)
        assert uploaded.size == len(payload) and not uploaded.created
        local = tmp_path / "unlimited.bin"
        await api.call("files.download", remote, local, request_timeout=90)
        assert local.read_bytes() == payload
    else:
        assert limit.max_bytes == 8 * 1024 * 1024
        # A streamed source has no known size. It reaches Go, not an SDK cached-size shortcut.
        with pytest.raises(RemoteFileError) as caught:
            await api.upload_stream(b"z" * (limit.max_bytes + 1), remote)
        assert caught.value.error_type == "too_large" and caught.value.status_code == 413
        assert await api.call("files.read_bytes", remote) == b"old-target"
        assert not any(e.name.startswith(".upload-") for e in (await api.call("files.list", workspace[0])).entries)
        exact = await api.upload_stream(b"e" * limit.max_bytes, remote)
        assert exact.size == limit.max_bytes and not exact.created


async def test_interrupted_upload_preserves_existing_target_and_source_ownership(api, workspace):
    remote = workspace[0] + "/interrupted.bin"
    await api.call("files.write_bytes", remote, b"old-target")
    class BrokenReader(io.BytesIO):
        def __init__(self):
            super().__init__(b"first-chunk")
            self.calls = 0
        def read(self, size=-1):
            self.calls += 1
            if self.calls > 1:
                raise OSError("intentional fixture source interruption")
            return super().read(size)
    if api.style == "sync":
        source = BrokenReader()
        with pytest.raises(OSError, match="intentional fixture"):
            await api.call("files.upload_stream", source, remote, filename="interrupted.bin")
        assert not source.closed
    else:
        async def broken():
            yield b"first-chunk"
            raise OSError("intentional fixture source interruption")
        with pytest.raises(OSError, match="intentional fixture"):
            await api.call("files.upload_stream", broken(), remote, filename="interrupted.bin")
    # A following real request confirms the pool still works and the rename never published.
    assert (await api.call("health")).status == "ok"
    assert await api.call("files.read_bytes", remote) == b"old-target"
    assert not any(e.name.startswith(".upload-") for e in (await api.call("files.list", workspace[0])).entries)


async def test_download_stream_early_exit_then_complete(api, workspace):
    remote = workspace[0] + "/stream.bin"
    data = bytes(range(256)) * 8193
    await api.upload_stream(data, remote)
    if api.style == "sync":
        def sync_checks():
            with api.client.files.open_download(remote) as first:
                chunks = first.iter_bytes(chunk_size=1024)
                assert next(chunks) == data[:1024]
                assert not first.complete and first.bytes_received == 1024
            assert first.is_closed and not first.complete
            chunks.close()
            with api.client.files.open_download(remote) as second:
                assert second.content_length == len(data)
                assert "attachment" in second.headers["content-disposition"]
                received = b"".join(second.iter_bytes(chunk_size=65536))
                assert received == data and second.complete and second.bytes_received == len(data)
            assert second.is_closed
        await asyncio.to_thread(sync_checks)
    else:
        async with api.client.files.open_download(remote) as first:
            chunks = first.aiter_bytes(chunk_size=1024)
            assert await anext(chunks) == data[:1024]
            assert not first.complete and first.bytes_received == 1024
        assert first.is_closed and not first.complete
        await chunks.aclose()
        async with api.client.files.open_download(remote) as second:
            assert second.content_length == len(data)
            assert "attachment" in second.headers["content-disposition"]
            received = b"".join([chunk async for chunk in second.aiter_bytes(chunk_size=65536)])
            assert received == data and second.complete and second.bytes_received == len(data)
        assert second.is_closed
    assert (await api.call("health")).status == "ok"


async def test_download_no_overwrite_concurrent_publication(api, workspace, tmp_path):
    remote = workspace[0] + "/download.bin"
    data = b"\x00\xffcomplete" * 10000
    await api.upload_stream(data, remote)
    target = tmp_path / "race.bin"
    outcomes = await asyncio.gather(*(api.call("files.download", remote, target) for _ in range(2)), return_exceptions=True)
    assert sum(isinstance(item, FileExistsError) for item in outcomes) == 1
    assert sum(not isinstance(item, BaseException) for item in outcomes) == 1
    assert target.read_bytes() == data
    assert not list(tmp_path.glob(".agentcomputer-*.tmp"))
    target.write_bytes(b"local-old")
    with pytest.raises(FileExistsError):
        await api.call("files.download", remote, target)
    assert target.read_bytes() == b"local-old"
    await api.call("files.download", remote, target, overwrite=True)
    assert target.read_bytes() == data
