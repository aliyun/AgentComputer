"""One-shot demo: a Qoder Cloud Agent operates a remote ECS through Agent Computer.

Worker runs locally; the ECS is reached only via the Agent Computer API. Creates a
self-hosted Environment + Agent + Session, sends one task, prints tool calls and
the reply, then archives the cloud resources. No panel, no skill upload.

Run: uv run main.py   (configure .env first)
"""

from __future__ import annotations

import os
import sys
import threading
import time
import uuid
from pathlib import Path

from agentcomputer import AgentComputer
from dotenv import load_dotenv

from qca import API, create_agent, create_environment, create_session, cleanup
from tools import Tools
from worker import Worker

SYSTEM = """你是运行在用户自有 ECS 上的运维助手。所有命令和文件操作都通过 Agent Computer 在远端 ECS 执行，
工作目录是 {workspace}。用 Bash 执行命令，用 Read/Write/Edit 操作文件，文件路径限制在工作目录内。
根据用户消息自主完成任务，报告实际核验的结果，不要把旧结果说成本轮新执行。"""

TASK = (
    "查看这台机器的系统信息：依次执行 uname -a、df -h /、free -m。"
    "把这三条命令的输出整理写入工作目录下的 ecs-report.md（带小标题），"
    "然后用 Read 读回该文件，核对内容是否完整。最后用一句话总结这台机器的内核版本和根分区使用率。"
)


def fail(msg):
    print(f"错误：{msg}", file=sys.stderr)
    raise SystemExit(1)


def configuration():
    load_dotenv(Path(__file__).with_name(".env"), override=False)
    url = os.environ.get("AGENT_COMPUTER_URL", "").strip()
    token = os.environ.get("AGENT_COMPUTER_TOKEN", "").strip()
    workspace = os.environ.get("AGENT_COMPUTER_WORKSPACE", "/home/agentcomputer/workspace").strip()
    pat = os.environ.get("QODER_ACCESS_TOKEN", "").strip()
    if not pat:
        pat_file = os.environ.get("QODER_PAT_FILE", "").strip()
        if pat_file and Path(pat_file).is_file():
            pat = Path(pat_file).read_text().strip()
    base = os.environ.get("QCA_BASE_URL", "https://api.qoder.com/api/v1/cloud").strip()
    if not url or not token:
        fail("请先在 .env 配置 AGENT_COMPUTER_URL 和 AGENT_COMPUTER_TOKEN")
    if not pat:
        fail("请配置 QODER_ACCESS_TOKEN，或 QODER_PAT_FILE 指向 PAT 文件")
    return url, token, workspace, pat, base


def preflight(computer, workspace):
    if computer.health().status != "ok":
        fail("Agent Computer 健康检查未通过")
    features = computer.capabilities().features
    shell = features.get("shell")
    files = features.get("files")
    if not (shell and shell.enabled):
        fail("Agent Computer 未启用 shell 执行")
    if not (files and files.enabled):
        fail("Agent Computer 的 files API 未启用；请在服务端开启 filesystem 后重试")
    dirs = computer.files.allowed_directories()
    if not any(str(workspace).startswith(str(d)) for d in dirs):
        fail(f"工作目录 {workspace} 不在 files 白名单内：{dirs}")
    print(f"预检通过：shell+files 已启用，工作目录 {workspace}")


def main():
    url, token, workspace, pat, base = configuration()
    run_id = uuid.uuid4().hex[:12]
    state = {"run_id": run_id}
    client = API(base, pat)

    with AgentComputer(url, token=token) as computer:
        preflight(computer, workspace)
        tools = Tools(computer, workspace)

        env = create_environment(client, f"agentcomputer-byoc-{run_id}", run_id)
        state["environment_id"] = env["id"]
        agent = create_agent(client, f"agentcomputer-byoc-{run_id}", run_id, SYSTEM.format(workspace=workspace),
                             ["Bash", "Read", "Write", "Edit"])
        state["agent_id"] = agent["id"]
        session = create_session(client, agent, env, run_id, "Agent Computer BYOC 演示")
        state["session_id"] = session["id"]
        print(f"已创建云端资源：env={env['id']} agent={agent['id']} session={session['id']}")

        state_dir = Path(__file__).with_name("var") / run_id
        worker = Worker(client, env["id"], session["id"], f"worker-{run_id}", tools, state_dir)
        thread = threading.Thread(target=worker.run, args=(300,), daemon=True)
        thread.start()

        try:
            receipt = client.send(
                session["id"],
                [{"type": "user.message", "content": [{"type": "text", "text": TASK}]}],
                f"{run_id}-task",
            )
            print(f"已发送任务消息：{receipt['data'][0]['id']}\n等待云端 Agent 通过 Agent Computer 在 ECS 执行…\n")

            seen = 0
            deadline = time.monotonic() + 240
            while time.monotonic() < deadline:
                while seen < len(worker.tool_log):
                    call = worker.tool_log[seen]
                    detail = call["input"].get("command") or call["input"].get("file_path") or ""
                    print(f"  ↳ 工具请求：{call['tool']}  {str(detail)[:80]}")
                    seen += 1
                if worker.error:
                    fail(f"Worker 失败：{worker.error}")
                if worker.done.is_set():
                    break
                if worker.stopping.is_set() and not worker.done.is_set():
                    fail("会话提前终止")
                time.sleep(0.5)
            else:
                fail("任务超时；请检查云端会话")

            time.sleep(0.5)
            print("\n=== Agent 回复 ===")
            print("\n".join(worker.replies) or "(无文本回复)")
            print(f"\n执行了 {len(worker.tool_log)} 次工具调用。产物留在 ECS 的 {workspace}/ecs-report.md")
        finally:
            worker.stopping.set()
            thread.join(timeout=25)
            state["work_id"] = worker.work_id
            errors = cleanup(client, state)
            if errors:
                print("清理告警：" + "; ".join(errors), file=sys.stderr)
            else:
                print("云端资源已归档。")


if __name__ == "__main__":
    main()