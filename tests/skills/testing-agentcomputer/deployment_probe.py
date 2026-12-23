#!/usr/bin/env python3
"""Agent Computer 部署探查（路线 B）：只读管理查询与低负载执行探针。

配置唯一来源是已登录 Admin GET /settings 的有效 effective 值。
Settings 不可用、恢复中或 schema 未知时停止执行探针，不读取旧文件、数据库或 key。
不写 Settings、不切模式、不切工具、不删容器、不重启、不自动备份。
执行请求可能按服务契约创建/唤醒 computer；需要零运行时影响时不要运行本工具。

环境变量：
  AGENT_COMPUTER_URL    服务地址（默认 http://127.0.0.1:8080）
  AGENT_COMPUTER_TOKEN  认证 token（必需；不输出）
  AGENT_COMPUTER_SSH    宿主侧只读检查的 SSH 目标（可选）

开关：--concurrency N（默认 8，1–16）；--json（机器可读汇总）。
需要切换执行模式时，使用 tests/run_matrix.py 创建独立测试实例。
"""
from __future__ import annotations

import argparse
import concurrent.futures
import http.client
import http.cookiejar
import json
import os
import re
import shlex
import ssl
import subprocess
import sys
import time
import urllib.error
import urllib.parse
import urllib.request

URL = os.environ.get("AGENT_COMPUTER_URL", "http://127.0.0.1:8080").rstrip("/")
TOK = os.environ.get("AGENT_COMPUTER_TOKEN", "")
SSH = os.environ.get("AGENT_COMPUTER_SSH", "")
API, ADMIN = URL + "/api/v1", URL + "/admin/api"


class NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, req, fp, code, msg, headers, newurl):
        return None


jar = http.cookiejar.CookieJar()
opener = urllib.request.build_opener(NoRedirect(), urllib.request.HTTPCookieProcessor(jar))
RESULTS: list[tuple[bool, str]] = []
OBSERVATIONS: list[str] = []
QUIET = False
VOLUMES: list[tuple[str, str]] = []


def safe_text(value: str) -> str:
    return value.replace(TOK, "<redacted>") if TOK else value


def check(ok: bool, msg: str) -> bool:
    RESULTS.append((bool(ok), safe_text(msg)))
    if not QUIET:
        print(("   通过  " if ok else "   失败  ") + safe_text(msg))
    return bool(ok)


def info(msg: str) -> None:
    if not QUIET:
        print("         " + safe_text(msg))


def note(msg: str) -> None:
    OBSERVATIONS.append(safe_text(msg))
    if not QUIET:
        print("   >> " + safe_text(msg))


def head(title: str) -> None:
    if not QUIET:
        print("\n" + "=" * 76 + f"\n{title}\n" + "=" * 76)


def req(method: str, url: str, data=None, headers=None, timeout=90):
    """返回状态与响应；错误只返回类型，不暴露服务返回值或认证材料。"""
    if isinstance(data, str):
        data = data.encode()
    request = urllib.request.Request(url, data=data, method=method, headers=dict(headers or {}))
    try:
        with opener.open(request, timeout=timeout) as response:
            return response.status, response.read().decode(errors="replace")
    except urllib.error.HTTPError as error:
        return error.code, ""
    except Exception as error:
        return 0, type(error).__name__


def api(method, path, obj=None, timeout=90):
    # Fail closed even when called directly: only the small read/execute surface.
    allowed = {("GET", "/languages"), ("GET", "/health"),
               ("POST", "/exec/shell"), ("POST", "/exec/code"),
               ("POST", "/file/list_allowed_directories")}
    if (method, path) not in allowed:
        raise ValueError("Probe API operation is not allowed")
    return req(method, API + path, json.dumps(obj) if obj is not None else None,
               {"Authorization": TOK, "Content-Type": "application/json"}, timeout)


def admin(method, path, obj=None, timeout=90):
    if not (method == "GET" and path in ("/settings", "/overview", "/tools", "/containers", "/logs?type=audit")
            or method == "POST" and path == "/login"):
        raise ValueError("Probe Admin operation is not allowed")
    return req(method, ADMIN + path, json.dumps(obj) if obj is not None else None,
               {"Content-Type": "application/json"}, timeout)


def ssh(cmd: str, timeout=90) -> str:
    if not SSH:
        return ""
    try:
        result = subprocess.run(["ssh", "-o", "BatchMode=yes", SSH, cmd],
                                capture_output=True, text=True, timeout=timeout)
        # Do not print stderr: remote errors may contain sensitive data.
        return result.stdout.strip() if result.returncode == 0 else ""
    except (OSError, subprocess.TimeoutExpired):
        return ""


def jbody(text: str):
    try:
        return json.loads(text)
    except (ValueError, TypeError):
        return {}


def exec_sh(cmd: str, timeout=30) -> str:
    status, body = api("POST", "/exec/shell", {"command": cmd, "timeout": timeout}, timeout + 15)
    parsed = jbody(body)
    return parsed.get("stdout", "") if status == 200 and isinstance(parsed, dict) else ""


def clean_path(value) -> bool:
    return isinstance(value, str) and value.startswith("/") and not any(ord(c) < 32 for c in value)


def load_effective_settings(facts: dict) -> dict | None:
    """Only schema 3 effective public metadata is exportable; desired and credentials are not."""
    VOLUMES.clear()
    facts["settings"] = {"supported": False, "source": "admin GET /settings effective",
                         "reason": "unknown"}
    status, body = admin("GET", "/settings")
    view = jbody(body)
    if status != 200 or not isinstance(view, dict):
        reason = f"unavailable_http_{status}"
    elif type(view.get("schema_version")) is not int or view["schema_version"] != 3:
        reason = "unsupported_schema"
    elif view.get("storage_ready") is not True or view.get("recovery") is not False:
        reason = "storage_not_ready_or_recovery"
    elif not isinstance(view.get("effective"), dict) or view["effective"].get("mode") not in (
            "local", "local-restricted", "docker"):
        reason = "effective_unknown"
    elif type(view.get("revision")) is not int or view["revision"] < 1 or not isinstance(view.get("boot_id"), str) or not view["boot_id"]:
        reason = "invalid_metadata"
    else:
        reason = ""
    if reason:
        facts["settings"]["reason"] = reason
        check(False, "Settings 不支持/未知（" + reason + "）；停止执行探针，不回退文件或默认值")
        return None

    effective = view["effective"]
    public = {"mode": effective["mode"]}
    for field in ("audit_log_file", "log_file"):
        value = effective.get(field)
        if value == "" or clean_path(value):
            public[field] = value
    fs = effective.get("filesystem")
    if isinstance(fs, dict):
        public["filesystem"] = {}
        paths = fs.get("allowed_directories")
        if isinstance(paths, list) and all(clean_path(p) for p in paths):
            public["filesystem"]["allowed_directories"] = paths
        size = fs.get("max_upload_size")
        if type(size) is int and size >= 0:
            public["filesystem"]["max_upload_size"] = size
    restricted = effective.get("restricted_execution")
    if isinstance(restricted, dict) and isinstance(restricted.get("network"), str):
        public["restricted_execution"] = {"network": restricted["network"]}
    se = effective.get("docker_execution")
    if isinstance(se, dict):
        docker = {}
        for field in ("network", "memory", "image", "idle_timeout"):
            if isinstance(se.get(field), str):
                docker[field] = se[field]
        for field in ("state_dir", "working_dir"):
            if clean_path(se.get(field)):
                docker[field] = se[field]
        if isinstance(se.get("cpus"), str):
            docker["cpus"] = se["cpus"]
        ports = se.get("ports")
        if isinstance(ports, list) and all(isinstance(p, str) for p in ports):
            docker["ports"] = ports
        volumes = se.get("volumes")
        if isinstance(volumes, list) and all(isinstance(v, dict) and clean_path(v.get("host_path"))
                                           and clean_path(v.get("container_path")) for v in volumes):
            docker["volumes"] = [{"host_path": v["host_path"], "container_path": v["container_path"]}
                                  for v in volumes]
        public["docker_execution"] = docker
    facts["settings"] = {"supported": True, "source": "admin GET /settings effective",
                         "schema_version": 3, "revision": view["revision"],
                         "boot_id": view["boot_id"], "effective": public}
    if type(view.get("generation")) is int:
        facts["settings"]["generation"] = view["generation"]
    if public["mode"] == "docker":
        VOLUMES.extend((v["host_path"], v["container_path"])
                       for v in public.get("docker_execution", {}).get("volumes", []))
        info(f"effective 工作区映射: {VOLUMES or '未知，无法验证映射'}")
    check(True, "运行配置来自已登录 GET /settings 的有效 effective（schema 3）")
    return public


def build_identity() -> dict:
    status, body = admin("GET", "/overview")
    view = jbody(body)
    identity = {k: view.get(k) for k in ("version", "uptime", "mode")} if status == 200 and isinstance(view, dict) else {}
    if SSH:
        identity["binary_sha256"] = ssh("pid=$(systemctl show agentcomputer -p MainPID --value); "
                                        "sha256sum /proc/$pid/exe 2>/dev/null | cut -d' ' -f1")
        identity["main_pid"] = ssh("systemctl show agentcomputer -p MainPID --value")
        identity["active_since"] = ssh("systemctl show agentcomputer -p ActiveEnterTimestamp --value")
    return identity


def compare_identity(before: dict, after: dict) -> bool:
    digest = before.get("binary_sha256")
    if (not isinstance(digest, str) or not re.fullmatch(r"[0-9a-f]{64}", digest)
            or not str(before.get("main_pid", "")).isdigit() or int(before["main_pid"]) <= 0
            or not before.get("active_since")):
        return check(False, "无法验证构建身份：缺少有效运行二进制 sha256/进程指纹，版本字符串不足以证明身份稳定")
    stable = all(before.get(k) == after.get(k) for k in ("binary_sha256", "main_pid", "active_since"))
    return check(stable, "运行二进制/进程身份全程一致" if stable else "构建或进程身份漂移，结果须拆分重测")


def management_queries(facts: dict) -> None:
    head("2. 只读管理查询")
    for path in ("/tools", "/containers"):
        status, body = admin("GET", path)
        check(status == 200, f"GET {path} -> {status}")
        parsed = jbody(body)
        if path == "/tools" and isinstance(parsed, dict):
            facts["tools"] = {k: parsed[k] for k in ("total", "enabled", "canToggle", "settling") if k in parsed}
        elif path == "/containers":
            containers = parsed if isinstance(parsed, list) else parsed.get("containers", []) if isinstance(parsed, dict) else []
            facts["containers"] = [{k: c[k] for k in ("id", "status", "active", "image") if k in c}
                                   for c in containers if isinstance(c, dict)]


def container_reality_check(facts: dict) -> None:
    head("6. 容器身份与状态核对（不创建、不删除）")
    if not SSH:
        note("无 SSH，无法核对 Docker 状态与容器标签")
        return
    for container in facts.get("containers", []):
        cid = container.get("id", "")
        if not isinstance(cid, str) or not re.fullmatch(r"[0-9a-f]{12,64}", cid):
            note("容器 ID 未公开或格式未知，无法核对")
            continue
        raw = ssh(f"docker inspect {cid} --format '{{{{json .State}}}}'")
        state = jbody(raw)
        if not isinstance(state, dict) or "Status" not in state:
            check(False, f"无法验证容器 {cid[:12]} 的实际状态")
            continue
        actual = "frozen" if state.get("Paused") else state.get("Status")
        check(actual == container.get("status"), f"容器 {cid[:12]} Admin={container.get('status')} Docker={actual}")
        check(state.get("OOMKilled") is False, f"容器 {cid[:12]} 无 OOMKilled 标记")
        health = state.get("Health")
        if isinstance(health, dict):
            check(health.get("Status") == "healthy", f"容器 {cid[:12]} 健康状态={health.get('Status')}")
        else:
            note(f"容器 {cid[:12]} 健康状态未公开，无法验证")
        labels = jbody(ssh(f"docker inspect {cid} --format '{{{{json .Config.Labels}}}}'"))
        if isinstance(labels, dict):
            check(bool(labels.get("agentcomputer.owner")), f"容器 {cid[:12]} 有归属标签")
            if labels.get("agentcomputer.role") == "computer-v1":
                check(bool(labels.get("agentcomputer.policy")), f"computer {cid[:12]} 有策略标签")


def audit_facets() -> None:
    head("7. 审计只读观察")
    status, body = admin("GET", "/logs?type=audit")
    parsed = jbody(body)
    lines = parsed.get("lines", []) if isinstance(parsed, dict) else []
    events = [jbody(line) for line in lines if isinstance(line, str)]
    events = [e for e in events if isinstance(e, dict) and e.get("schema_version") == 1]
    info(f"审计查询 HTTP={status}，可见 JSON 事件数={len(events)}（不输出日志原文）")
    note("分页日志不证明完整分面覆盖；完整审计/Secrets 脱敏回归走隔离验证器")


def computer_gateway_check(facts: dict) -> None:
    head("8. computer 网关鉴权与 TLS（不读取凭据内容）")
    effective = facts.get("settings", {}).get("effective", {})
    if effective.get("mode") != "docker":
        return
    se = effective.get("docker_execution", {})
    ports = se.get("ports")
    state_dir = se.get("state_dir")
    if not isinstance(ports, list):
        note("effective 未公开有效端口映射，网关无法验证；不猜默认端口")
        return
    bindings = {}
    for mapping in ports:
        parts = mapping.split(":")
        if len(parts) == 3 and parts[1].isdigit() and parts[2].isdigit():
            bindings[parts[2]] = (parts[0], int(parts[1]))
    if "8931" in bindings:
        bind, port = bindings["8931"]
        check(bind == "127.0.0.1", "MCP 网关仅绑定宿主 loopback")
        if SSH and bind == "127.0.0.1" and 0 < port < 65536:
            code = ssh(f"curl -s -o /dev/null -w '%{{http_code}}' http://127.0.0.1:{port}/mcp "
                       "-X POST -H 'Content-Type: application/json' "
                       "-d '{\"jsonrpc\":\"2.0\",\"id\":1,\"method\":\"initialize\",\"params\":{\"protocolVersion\":\"2024-11-05\",\"capabilities\":{},\"clientInfo\":{\"name\":\"probe\",\"version\":\"1\"}}}'")
            check(code == "401", f"MCP 网关匿名 -> {code or '未知'}（期望 401）")
    ctx = None
    ca = ""
    if SSH and clean_path(state_dir):
        paths = [shlex.quote(state_dir.rstrip("/") + "/" + name)
                 for name in ("api-token", "novnc-password", "ca.crt")]
        metadata = ssh("stat -c '%n %u:%g %a' -- " + " ".join(paths))
        info("凭据文件属性（仅 stat）: " + (metadata or "未知"))
        rows = [line.rsplit(" ", 2) for line in metadata.splitlines()]
        for name in ("api-token", "novnc-password"):
            path = state_dir.rstrip("/") + "/" + name
            attributes = next((row[1:] for row in rows if len(row) == 3 and row[0] == path), None)
            if attributes is None:
                note(f"{name} 文件属性未知，无法验证权限；不读取内容")
            else:
                check(attributes == ["2000:2000", "600"], f"{name} 属主 uid/gid 2000 且权限 0600")
        ca = ssh("cat -- " + shlex.quote(state_dir.rstrip("/") + "/ca.crt"))
        if "BEGIN CERTIFICATE" in ca:
            try:
                ctx = ssl.create_default_context(cadata=ca)
            except (ssl.SSLError, ValueError):
                note("公开 CA 无效，TLS 无法验证")
    note("有效网关凭据与会话 cookie 不公开，认证成功/凭据一致性无法验证；不读取 token/password/key")
    if ctx is None:
        note("无有效公开 CA，TLS 网关无法验证；不跳过证书校验")
        return
    host = urllib.parse.urlsplit(URL).hostname
    for cport, path, scheme in (("9222", "/json/version", "Bearer wrong"),
                                ("6080", "/vnc.html", "Basic YWdlbnRjb21wdXRlcjp3cm9uZw==")):
        binding = bindings.get(cport)
        if not binding or not 0 < binding[1] < 65536:
            note(f"{cport} 宿主端口未知，无法验证")
            continue
        bind, hport = binding
        if bind == "127.0.0.1":
            info(f"网关 {cport} 只发布在宿主 loopback（默认），应经回环地址或 SSH 隧道访问")
        else:
            note(f"网关 {cport} 发布在 {bind}:{hport}，请确认防火墙或安全组只放行受信任来源")
        if bind == "127.0.0.1":
            # The published address is unreachable from here: request it on the host,
            # handing over the public CA on stdin without writing files there.
            if not SSH:
                note(f"无 SSH，无法验证 loopback 网关 {cport}")
                continue
            for headers in ([], ["Authorization: " + scheme]):
                command = ("printf '%s' " + shlex.quote(ca) + " | curl -s -o /dev/null -w '%{http_code}' --cacert /dev/stdin "
                           + "".join("-H " + shlex.quote(h) + " " for h in headers)
                           + shlex.quote(f"https://127.0.0.1:{hport}{path}"))
                code = ssh(command)
                check(code == "401", f"TLS 网关 {cport}（宿主 loopback）匿名/错误凭据 -> {code or '未知'}（期望 401）")
            continue
        for headers in ({}, {"Authorization": scheme}):
            conn = http.client.HTTPSConnection(host, binding[1], context=ctx, timeout=10)
            try:
                conn.request("GET", path, headers=headers)
                response = conn.getresponse()
                response.read()
                check(response.status == 401, f"TLS 网关 {cport} 匿名/错误凭据 -> {response.status}（期望 401）")
            except (OSError, http.client.HTTPException):
                check(False, f"TLS 网关 {cport} 握手或请求失败")
            finally:
                conn.close()


def measure_concurrency(n: int, facts: dict) -> None:
    def one(i):
        start = time.monotonic()
        status, body = api("POST", "/exec/shell", {"command": f"sleep 2; echo done-{i}", "timeout": 30}, timeout=45)
        parsed = jbody(body)
        return round(time.monotonic() - start, 2), status == 200 and isinstance(parsed, dict) and f"done-{i}" in parsed.get("stdout", "")
    start = time.monotonic()
    with concurrent.futures.ThreadPoolExecutor(max_workers=n) as executor:
        results = list(executor.map(one, range(n)))
    facts["concurrency"] = {"wall": round(time.monotonic() - start, 2),
                            "latencies": [r[0] for r in results], "all_ok": all(r[1] for r in results)}
    check(facts["concurrency"]["all_ok"], f"{n} 个低负载任务全部完成")
    info(f"并发: {facts['concurrency']}")


def survey(args) -> dict:
    facts = {}
    head("1. 连通性、Admin 会话与 Settings 基线")
    status, _ = req("GET", API + "/health", timeout=15)
    if not check(status == 200, f"GET /health -> {status}"):
        return facts
    status, _ = admin("POST", "/login", obj={"token": TOK})
    if not check(status == 204, f"Admin 登录 -> {status}"):
        return facts
    facts["identity_before"] = build_identity()
    effective = load_effective_settings(facts)
    management_queries(facts)
    if effective is None:
        facts["execution_probe"] = "unsupported_or_unknown"
        return facts

    head("3. 语言执行能力")
    status, body = api("GET", "/languages")
    parsed = jbody(body)
    languages = parsed.get("languages", []) if isinstance(parsed, dict) else []
    samples = {"python": 'print("probe-ok")', "javascript": 'console.log("probe-ok")'}
    facts["languages"] = [language for language in languages if language in samples or language == "golang"]
    for language in facts["languages"]:
        if language == "golang":
            note("Go 冷编译可能耗尽共享资源，仅在隔离矩阵验证")
            continue
        status, body = api("POST", "/exec/code", {"language": language, "code": samples[language], "timeout": 30}, timeout=45)
        result = jbody(body)
        check(status == 200 and isinstance(result, dict) and result.get("exit_code") == 0 and "probe-ok" in result.get("stdout", ""),
              f"{language} 最小执行探针 HTTP={status}")

    head("4. 身份与真实资源上限")
    facts["limits"] = exec_sh("id; nproc; for f in memory.max memory.current cpu.max; do "
                              "printf '%s=' \"$f\"; cat /sys/fs/cgroup/$f 2>/dev/null; done")
    info(facts["limits"])
    se = effective.get("docker_execution", {})
    info(f"effective 资源: memory={se.get('memory', '未知')} cpus={se.get('cpus', '未知')}")
    if SSH:
        info("systemd: " + ssh("systemctl show agentcomputer -p ActiveState -p Restart -p NRestarts"))
        info("宿主身份: " + ssh("ps -o user= -p $(systemctl show agentcomputer -p MainPID --value)"))

    head("5. 网络与工作区 metadata")
    network = (se.get("network") if effective["mode"] == "docker" else "share"
               if effective["mode"] == "local" else effective.get("restricted_execution", {}).get("network"))
    if network:
        output = exec_sh("timeout 5 curl -s --max-time 5 -o /dev/null https://www.aliyun.com; printf 'exit=%s' \"$?\"")
        facts["network"] = {"effective": network, "observation": output}
        if network in ("none", "unshare"):
            check("exit=0" not in output and "exit=" in output, f"network={network} 阻断出网")
        else:
            info(f"effective network={network}，观察={output}")
    else:
        note("effective 网络未知，无法验证；不猜 bridge")
    status, body = api("POST", "/file/list_allowed_directories", {})
    parsed = jbody(body)
    data = parsed.get("data", {}) if isinstance(parsed, dict) else {}
    paths = data.get("directories", []) if isinstance(data, dict) else []
    facts["allowed"] = [p for p in paths if clean_path(p)] if isinstance(paths, list) else []
    info(f"运行时允许目录: {facts['allowed']}；宿主/容器映射={VOLUMES or '未知'}")
    measure_concurrency(args.concurrency, facts)
    container_reality_check(facts)
    audit_facets()
    computer_gateway_check(facts)
    return facts


def main() -> int:
    global QUIET
    parser = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter,
                                     allow_abbrev=False)
    parser.add_argument("--concurrency", type=int, default=8, choices=range(1, 17))
    parser.add_argument("--json", action="store_true", help="输出脱敏 metadata 汇总")
    args = parser.parse_args()
    QUIET = args.json
    RESULTS.clear()
    OBSERVATIONS.clear()
    VOLUMES.clear()
    if not TOK:
        print("必须设置 AGENT_COMPUTER_TOKEN", file=sys.stderr)
        return 2
    facts = survey(args)
    if "identity_before" in facts:
        after = build_identity()
        facts["identity_after"] = after
        facts["identity_stable"] = compare_identity(facts["identity_before"], after)
    failed = [message for ok, message in RESULTS if not ok]
    passed = sum(1 for ok, _ in RESULTS if ok)
    if QUIET:
        print(safe_text(json.dumps({"url": URL, "passed": passed, "failed": failed, "facts": facts,
                                   "observations": OBSERVATIONS},
                                  indent=2, ensure_ascii=False)))
    else:
        head("汇总")
        print(f"通过 {passed} 项，失败 {len(failed)} 项；未知/未验证项不可视为通过")
    return 1 if failed else 0


if __name__ == "__main__":
    raise SystemExit(main())
