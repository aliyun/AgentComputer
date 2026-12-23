from __future__ import annotations

import asyncio
import json
import threading
from concurrent.futures import ThreadPoolExecutor

import httpx
import pytest

from agentcomputer import errors

pytestmark = pytest.mark.anyio


async def test_concurrent_calls_have_independent_cwd_env_without_global_lock(box_factory, mode):
    seen = []
    if mode == "async":
        both_entered = asyncio.Event()
        async def handler(request):
            body = json.loads(request.content)
            seen.append(body)
            if len(seen) == 2:
                both_entered.set()
            await both_entered.wait()
            return httpx.Response(200, json={"stdout": body["env"]["VALUE"], "stderr": "", "exit_code": 0})
    else:
        barrier = threading.Barrier(2, timeout=5)
        def handler(request):
            body = json.loads(request.content)
            seen.append(body)
            barrier.wait()
            return httpx.Response(200, json={"stdout": body["env"]["VALUE"], "stderr": "", "exit_code": 0})
    session = box_factory(handler, assume_exec_options=True)
    if mode == "async":
        results = await asyncio.wait_for(asyncio.gather(
            session.run(cwd="/one", env={"VALUE": "one"}),
            session.run(cwd="/two", env={"VALUE": "two"})), timeout=5)
    else:
        def run_threads():
            with ThreadPoolExecutor(max_workers=2) as pool:
                jobs = [pool.submit(session.box.shell.run, "true", cwd="/" + value, env={"VALUE": value})
                        for value in ("one", "two")]
                return [job.result(timeout=5) for job in jobs]
        results = await asyncio.to_thread(run_threads)
    assert [result.stdout for result in results] == ["one", "two"]
    assert {(body["cwd"], body["env"]["VALUE"]) for body in seen} == {("/one", "one"), ("/two", "two")}
    assert len(session.requests) == 2


async def test_slow_older_discovery_cannot_replace_newer_cached_features(box_factory, mode, capabilities_payload, execution_payload):
    older = capabilities_payload()
    newer = capabilities_payload()
    newer["features"]["shell.env"]["enabled"] = False
    entered = asyncio.Event() if mode == "async" else threading.Event()
    release = asyncio.Event() if mode == "async" else threading.Event()

    class SlowBody(httpx.SyncByteStream, httpx.AsyncByteStream):
        def __iter__(self):
            entered.set()
            assert release.wait(5)
            yield json.dumps(older).encode()

        async def __aiter__(self):
            entered.set()
            await asyncio.wait_for(release.wait(), 5)
            yield json.dumps(older).encode()

        def close(self):
            pass

        async def aclose(self):
            pass

    discoveries = 0
    def handler(request):
        nonlocal discoveries
        if request.method == "POST":
            return httpx.Response(200, json=execution_payload)
        discoveries += 1
        if discoveries == 1:
            return httpx.Response(200, headers={"Cache-Control": "max-age=60"}, stream=SlowBody())
        return httpx.Response(200, headers={"Cache-Control": "max-age=60"}, json=newer)

    session = box_factory(handler)
    old_call = asyncio.create_task(session.run(cwd="/older")) if mode == "async" else asyncio.create_task(
        asyncio.to_thread(session.box.shell.run, "true", cwd="/older"))
    try:
        if mode == "async":
            await asyncio.wait_for(entered.wait(), 5)
        else:
            assert await asyncio.to_thread(entered.wait, 5)
        await session.run(cwd="/newer")
    finally:
        release.set()
        await asyncio.wait_for(old_call, 5)
    assert discoveries == 2
    # The next call must see the newer disabled flag, not the slow body's flag.
    with pytest.raises(errors.CapabilityUnavailableError) as caught:
        await session.run(env={"A": "B"})
    assert (caught.value.feature, caught.value.reason) == ("shell.env", "disabled")
    assert [r.method for r in session.requests] == ["GET", "GET", "POST", "POST"]


@pytest.mark.parametrize("mode", ["async"])
async def test_cancel_one_execution_does_not_cancel_another_or_replay(box_factory):
    started = asyncio.Event()
    survivor_entered = asyncio.Event()
    release_survivor = asyncio.Event()
    cancelled_remote_exchange = asyncio.Event()
    async def handler(request):
        body = json.loads(request.content)
        if body["command"] == "cancel me":
            started.set()
            try:
                await asyncio.Event().wait()
            finally:
                cancelled_remote_exchange.set()
        survivor_entered.set()
        await release_survivor.wait()
        return httpx.Response(200, json={"stdout": "survived", "stderr": "", "exit_code": 0})
    session = box_factory(handler)
    cancelled = asyncio.create_task(session.call("shell.run", "cancel me"))
    survivor = None
    try:
        await asyncio.wait_for(started.wait(), 5)
        survivor = asyncio.create_task(session.call("shell.run", "keep running"))
        await asyncio.wait_for(survivor_entered.wait(), 5)
        cancelled.cancel()
        with pytest.raises(asyncio.CancelledError):
            await cancelled
        assert cancelled_remote_exchange.is_set() and not survivor.done()
        release_survivor.set()
        assert (await asyncio.wait_for(survivor, 5)).stdout == "survived"
        assert len(session.requests) == 2
        assert not session.http_client.is_closed
    finally:
        release_survivor.set()
        for task in (cancelled, survivor):
            if task is not None and not task.done():
                task.cancel()
                try:
                    await task
                except asyncio.CancelledError:
                    pass


@pytest.mark.parametrize("mode", ["async"])
async def test_cancel_download_closes_response_and_deletes_partial_file(box_factory, tmp_path):
    paused = asyncio.Event()
    class PausedStream(httpx.AsyncByteStream):
        closed = False
        async def __aiter__(self):
            yield b"partial"
            paused.set()
            await asyncio.Event().wait()
        async def aclose(self):
            self.closed = True
    stream = PausedStream()
    session = box_factory(lambda r: httpx.Response(200, headers={"Content-Length": "100"}, stream=stream))
    local = tmp_path / "download.bin"
    local.write_bytes(b"old")
    task = asyncio.create_task(session.call("files.download", "/host/remote", local, overwrite=True))
    try:
        await asyncio.wait_for(paused.wait(), 5)
        task.cancel()
        with pytest.raises(asyncio.CancelledError):
            await task
        assert stream.closed
        assert local.read_bytes() == b"old"
        assert set(tmp_path.iterdir()) == {local}
        assert len(session.requests) == 1
    finally:
        if not task.done():
            task.cancel()
            try:
                await task
            except asyncio.CancelledError:
                pass


async def test_shared_file_conflict_is_reported_not_hidden_or_retried(box_factory):
    count = 0
    def handler(request):
        nonlocal count
        count += 1
        if count == 1:
            return httpx.Response(200, json={"success": True, "data": {
                "path": "/host/shared", "bytes_written": 3, "size": 3, "created": True}})
        return httpx.Response(409, json={"success": False, "message": "write conflict", "data": {
            "error_type": "conflict", "path": "/host/shared", "retryable": True}})
    session = box_factory(handler)
    await session.call("files.write", "/host/shared", "one")
    with pytest.raises(errors.RemoteFileError) as caught:
        await session.call("files.write", "/host/shared", "two")
    assert caught.value.status_code == 409 and caught.value.error_type == "conflict"
    assert len(session.requests) == 2
