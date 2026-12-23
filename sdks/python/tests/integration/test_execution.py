from __future__ import annotations

import asyncio
import json
import shlex
import uuid

import httpx
import pytest

from agentcomputer import AgentComputer, AsyncAgentComputer, AuthenticationError, ExecutionError, RequestTimeoutError

pytestmark = pytest.mark.integration
NOTICE = "\n... (output truncated)"


@pytest.mark.parametrize("suffix", ["", "/", "/api/v1", "/api/v1/"])
async def test_service_url_health_capabilities_languages(api, suffix, request):
    cls = AgentComputer if api.style == "sync" else AsyncAgentComputer
    client = cls(api.service_root + suffix, api.config.token)
    try:
        async def call(name):
            return await asyncio.to_thread(getattr(client, name)) if api.style == "sync" else await getattr(client, name)()
        assert (await call("health")).status == "ok"
        caps = await call("capabilities")
        request.config._agentcomputer_mode = caps.mode
        assert isinstance(caps.server_version, str) and caps.server_version
        assert caps.api_version == "v1"
        assert caps.mode in {"local", "local-restricted", "docker"}
        languages = await call("languages")
        assert languages.mode == caps.mode
        assert isinstance(languages.languages, list)
        assert set(caps.features) >= {"shell", "code", "files", "shell.cwd", "shell.env", "code.cwd", "code.env", "shell.structured_result", "code.structured_result"}
        assert not caps.feature("shell.structured_result").available
        assert not caps.feature("code.structured_result").available
        assert caps.limits.shell.default_timeout_seconds == 120
        assert caps.limits.code.default_timeout_seconds == 30
        limit = caps.limits.files.upload
        if caps.mode == "local-restricted":
            assert limit.unlimited and limit.max_bytes is None
        else:
            assert not limit.unlimited and limit.max_bytes == 8 * 1024 * 1024
    finally:
        if api.style == "sync":
            await asyncio.to_thread(client.close)
        else:
            await client.aclose()


async def test_authentication_all_public_routes(api):
    files = ("read_file", "read_multiple_files", "write_file", "modify_file", "delete_file", "copy_file", "move_file", "list_directory", "create_directory", "tree", "get_file_info", "search_files", "search_within_files", "list_allowed_directories", "upload")
    routes = [("GET", "/capabilities"), ("GET", "/languages"), ("POST", "/exec/shell"), ("POST", "/exec/code"), ("GET", "/file/download")]
    routes += [("POST", "/file/" + name) for name in files]
    assert len(routes) == 20
    async with httpx.AsyncClient(trust_env=False, timeout=20) as http:
        for auth in (None, "Bearer invalid-integration-credential"):
            headers = {} if auth is None else {"Authorization": auth}
            health = await http.get(api.client.base_url + "/health", headers=headers)
            assert health.status_code == 200
            for method, route in routes:
                response = await http.request(method, api.client.base_url + route, headers=headers, json={})
                assert response.status_code == 401, (method, route, response.status_code)
                assert isinstance(response.json()["error"], str)
                assert response.headers["content-type"].startswith("text/plain")
    cls = AgentComputer if api.style == "sync" else AsyncAgentComputer
    for token, expected_status in ((None, None), ("invalid-integration-credential", 401)):
        bad = cls(api.config.url, token)
        try:
            with pytest.raises(AuthenticationError) as caught:
                if api.style == "sync":
                    await asyncio.to_thread(bad.languages)
                else:
                    await bad.languages()
            assert caught.value.status_code == expected_status
        finally:
            if api.style == "sync":
                await asyncio.to_thread(bad.close)
            else:
                await bad.aclose()
    await api.call("health")
    await api.call("languages")
    assert api.events[-2]["anonymous"] and not api.events[-1]["anonymous"]


async def test_shell_exact_outputs_exit_and_check(api):
    command = "printf 'stdout-空'; printf 'stderr-é' >&2; exit 17"
    result = await api.call("shell.run", command)
    assert (result.stdout, result.stderr, result.exit_code, result.ok) == ("stdout-空", "stderr-é", 17, False)
    with pytest.raises(ExecutionError) as caught:
        await api.call("shell.run", command, check=True)
    assert caught.value.result == result
    assert result.language is None
    assert api.events[-1]["status"] == 200


async def test_shell_cwd_env_literal_and_nonpersistent(api, workspace):
    host, execution = workspace
    cwd_host, cwd_exec = host + "/cwd 空 $LITERAL", execution + "/cwd 空 $LITERAL"
    await api.call("files.mkdir", cwd_host)
    key = "SDK_ENV_" + uuid.uuid4().hex.upper()
    value = "$PATH:/literal 'quoted' 空"
    command = "pwd; printf '%s\\n' \"$PWD\"; printf '%s\\n' \"${" + key + "-ABSENT}\"; printf '<%s>\\n' \"$SDK_EMPTY\"; test -n \"$PATH\""
    configured = await api.call("shell.run", command, cwd=cwd_exec, env={key: value, "SDK_EMPTY": ""}, check=True)
    assert configured.stdout.splitlines() == [cwd_exec, cwd_exec, value, "<>"]
    fresh = await api.call("shell.run", "pwd; printf '%s' \"${" + key + "-ABSENT}\"", env={})
    lines = fresh.stdout.splitlines()
    assert lines[0] != cwd_exec and lines[-1] == "ABSENT"
    assert fresh.ok


def code_payload(language, key):
    if language == "python":
        return "import os,json; print(json.dumps([os.getcwd(),os.environ.get('PWD'),os.environ.get(" + repr(key) + "),os.environ.get('SDK_EMPTY')],ensure_ascii=False))"
    if language == "javascript":
        return "console.log(JSON.stringify([process.cwd(),process.env.PWD,process.env[" + json.dumps(key) + "]??null,process.env.SDK_EMPTY??null]))"
    return 'package main\nimport("os";"encoding/json";"fmt")\nfunc main(){cwd,_:=os.Getwd();var v any;var empty any;if x,ok:=os.LookupEnv(' + json.dumps(key) + ');ok{v=x};if x,ok:=os.LookupEnv("SDK_EMPTY");ok{empty=x};b,_:=json.Marshal([]any{cwd,os.Getenv("PWD"),v,empty});fmt.Println(string(b))}'


@pytest.mark.parametrize("language", ["python", "javascript", "golang"])
async def test_code_runtime_outputs_and_cwd_env(api, workspace, language):
    if language not in (await api.call("languages")).languages:
        pytest.skip("runtime not advertised: " + language)
    host, execution = workspace
    await api.call("files.mkdir", host + "/code 空")
    cwd = execution + "/code 空"
    key = "SDK_CODE_" + uuid.uuid4().hex.upper()
    value = "$PATH:/literal 空"
    source = code_payload(language, key)
    result = await api.call("code.run", source, language=language, cwd=cwd, env={key: value, "SDK_EMPTY": ""}, execution_timeout=90, request_timeout=120, check=True)
    assert json.loads(result.stdout) == [cwd, cwd, value, ""]
    assert result.language == language and result.stderr == ""
    next_result = await api.call("code.run", source, language=language, execution_timeout=90, request_timeout=120, check=True)
    payload = json.loads(next_result.stdout)
    assert payload[0] != cwd and payload[2:] == [None, None]
    sources = {
        "python": "import sys; print('code-out'); print('code-err',file=sys.stderr); sys.exit(19)",
        "javascript": "console.log('code-out');console.error('code-err');process.exit(19)",
        "golang": 'package main\nimport("os";"fmt")\nfunc main(){fmt.Println("code-out");fmt.Fprintln(os.Stderr,"code-err");os.Exit(19)}',
    }
    failed = await api.call("code.run", sources[language], language=language, execution_timeout=90, request_timeout=120)
    # Go's current executor invokes `go run`: preserve its wire exit 1 and stderr,
    # rather than inventing the child program's exit 19 as the API exit code.
    expected = ("code-out\n", "code-err\nexit status 19\n", 1) if language == "golang" else ("code-out\n", "code-err\n", 19)
    assert (failed.stdout, failed.stderr, failed.exit_code) == expected


@pytest.mark.parametrize("kind", ["shell", "code"])
async def test_missing_cwd_never_falls_back(api, workspace, kind):
    if kind == "code" and "python" not in (await api.call("languages")).languages:
        pytest.skip("python not advertised")
    source = "printf must-not-run" if kind == "shell" else "print('must-not-run')"
    result = await api.call(kind + ".run", source, cwd=workspace[1] + "/missing", request_timeout=60)
    assert result.exit_code != 0 and result.stdout == ""
    with pytest.raises(ExecutionError) as caught:
        await api.call(kind + ".run", source, cwd=workspace[1] + "/missing", check=True)
    assert caught.value.result.exit_code != 0 and caught.value.result.stdout == ""


async def test_timeout_124_is_not_a_structured_timeout(api):
    user_exit = await api.call("shell.run", "exit 124")
    deadline = await api.call("shell.run", "sleep 3", execution_timeout=1, request_timeout=20)
    assert user_exit.exit_code == deadline.exit_code == 124
    for result in (user_exit, deadline):
        assert not result.ok
        for invented in ("timed_out", "termination_reason", "duration_ms", "stdout_truncated", "stderr_truncated", "execution_id"):
            assert not hasattr(result, invented)
    if "python" in (await api.call("languages")).languages:
        code = await api.call("code.run", "import time; time.sleep(3)", execution_timeout=1, request_timeout=20)
        assert code.exit_code == 124 and not hasattr(code, "timed_out")


async def test_client_timeout_unknown_and_no_replay(api, workspace):
    marker = workspace[0] + "/once.txt"
    command = "printf x >> " + shlex.quote(workspace[1] + "/once.txt") + "; sleep 2"
    with pytest.raises(RequestTimeoutError) as caught:
        await api.call("shell.run", command, request_timeout=0.5)
    assert caught.value.outcome_unknown
    # Wait through a separate real request, not a polling/sleep retry loop.
    assert (await api.call("shell.run", "sleep 2; printf survivor", request_timeout=20)).stdout == "survivor"
    assert await api.call("files.read_text", marker) == "x"
    posts = [e for e in api.sent if e["route"].endswith("/exec/shell")]
    assert len(posts) == 2  # timed-out execution and survivor, with no automatic replay


@pytest.mark.parametrize("kind", ["shell", "code"])
async def test_env_concurrency_isolation(api, kind):
    if kind == "code" and "python" not in (await api.call("languages")).languages:
        pytest.skip("python not advertised")
    key = "SDK_CONCURRENT_" + uuid.uuid4().hex.upper()
    source = "sleep 1; printf '%s' \"${" + key + "-ABSENT}\"" if kind == "shell" else "import time,os; time.sleep(1); print(os.environ.get(" + repr(key) + ",'ABSENT'),end='')"
    results = await asyncio.gather(*(api.call(kind + ".run", source, env={key: value}) for value in ("left 空", "right $PATH", "third")))
    assert [r.stdout for r in results] == ["left 空", "right $PATH", "third"]
    assert all(r.ok for r in results)
    baseline = await api.call(kind + ".run", source)
    assert baseline.stdout == "ABSENT"


async def test_async_cancellation_does_not_cancel_other_request(api):
    if api.style != "async":
        pytest.skip("task cancellation applies to native async client")
    # A request hook signals that the cancellation target has actually been sent.
    entered = asyncio.Event()
    async def sent(request):
        if request.url.path.endswith("/exec/shell") and b"cancel-target" in request.content:
            entered.set()
    api.http.event_hooks["request"].append(sent)
    target = asyncio.create_task(api.call("shell.run", "sleep 3; printf cancel-target", request_timeout=20))
    other = asyncio.create_task(api.call("shell.run", "sleep 2; printf survivor", request_timeout=20))
    await asyncio.wait_for(entered.wait(), 10)
    target.cancel()
    with pytest.raises(asyncio.CancelledError):
        await target
    result = await other
    assert result.stdout == "survivor" and result.ok
    assert (await api.call("health")).status == "ok"


@pytest.mark.parametrize("kind", ["shell", "code"])
async def test_utf8_truncation_both_streams(api, kind):
    caps = await api.call("capabilities")
    limit = getattr(caps.limits, kind)
    char = "界"
    if kind == "shell":
        source = "printf a; printf b >&2; for ((i=0;i<20000;i++)); do printf '界'; printf '界' >&2; done"
    else:
        if "python" not in (await api.call("languages")).languages:
            pytest.skip("python not advertised")
        source = "import sys; sys.stdout.write('a'+'界'*20000); sys.stderr.write('b'+'界'*20000)"
    result = await api.call(kind + ".run", source, request_timeout=90, check=True)
    for text, maximum, initial in ((result.stdout, limit.stdout_max_bytes, "a"), (result.stderr, limit.stderr_max_bytes, "b")):
        assert text.endswith(NOTICE)
        prefix = text[:-len(NOTICE)]
        encoded = prefix.encode("utf-8", errors="strict")
        assert maximum - 3 < len(encoded) <= maximum
        assert prefix == initial + char * ((maximum - 1) // 3) and "\ufffd" not in text
    assert not hasattr(result, "truncated") and not hasattr(result, "total_bytes")
