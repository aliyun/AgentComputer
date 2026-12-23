# Qoder Cloud Agent × Agent Computer BYOC

[English](README.md) · 简体中文

将运行 Agent Computer 服务的 ECS 实例接入 [Qoder Cloud Agents](https://docs.qoder.com/zh/cloud-agents/overview)（QCA），作为 BYOC（Bring Your Own Cloud）执行环境。

示例只创建一个 Cloud Agent，并向它发送一条任务。Agent 通过 Agent Computer 在 ECS 实例上执行命令、读写文件。示例不包含可视化面板、多轮流程或技能上传。

## 架构

```text
Qoder Cloud Agents（托管 Agent Loop）
        ↕ 工作队列与会话事件
本地 worker（运行在 ECS 之外）
        ↕ Agent Computer SDK
ECS 上的 Agent Computer 服务 → Shell 命令与文件操作
```

- QCA 托管 Agent Loop，负责模型决策和工具编排。worker 只执行工具调用并回传结果，不运行第二个 Agent Loop。
- worker 在 ECS 之外运行，仅通过 Agent Computer API 访问该实例。
- QCA Environment 使用 `self_hosted` 配置。worker 轮询并确认领取工作，通过心跳续约，结束时请求停止工作。

## 前置条件

- 一台运行正常的 Agent Computer 服务的 ECS 实例，已启用 Shell 执行和文件 API（`filesystem.enabled = true`）。
- ECS 宿主机上有一个已存在的绝对路径作为工作目录，且位于 `filesystem.allowed_directories` 允许的范围内（示例默认 `/home/agentcomputer/workspace`）。Bash 也使用同一路径作为工作目录。Docker 模式下，请将工作目录挂载到执行容器内的同一路径。
- 一个用于调用 QCA API 的 Qoder 个人访问令牌（PAT）。
- 运行 worker 的机器已安装 [uv](https://docs.astral.sh/uv/) 和 Python 3.11 或更高版本。

> 文件 API 未启用时，预检会失败。如需在不重启服务的情况下启用，请在 Agent Computer 管理控制台的**设置**页开启文件访问，并选择**保存并应用**。应用前，请先创建要加入允许列表的目录。

## 配置

从仓库根目录进入示例目录，将 `.env.example` 复制为 `.env`：

```bash
cd examples/qoder_cloud_agent_byoc
cp .env.example .env
```

| 变量 | 说明 |
| --- | --- |
| `AGENT_COMPUTER_URL` | 必填。Agent Computer 服务地址，例如受信测试网络中的 `http://<your-ecs-host>:8080`。 |
| `AGENT_COMPUTER_TOKEN` | 必填。Agent Computer 连接令牌。 |
| `AGENT_COMPUTER_WORKSPACE` | 可选。ECS 上工作目录的绝对路径，默认 `/home/agentcomputer/workspace`。 |
| `QODER_ACCESS_TOKEN` | Qoder PAT。可直接填写，也可留空并改用 `QODER_PAT_FILE`。 |
| `QODER_PAT_FILE` | 存放 PAT 的本地文件路径。仅在 `QODER_ACCESS_TOKEN` 未设置或为空白时读取。 |
| `QCA_BASE_URL` | 可选。QCA API 基址，默认 `https://api.qoder.com/api/v1/cloud`。 |

已设置的环境变量优先于 `.env` 中的值。Git 会忽略 `.env`；请勿提交令牌或 PAT 文件。

## 运行

在示例目录中执行：

```bash
uv sync
uv run main.py
```

脚本对 Agent Computer 执行预检，创建一个 Environment、一个 Agent 和一个 Session，启动本地 worker，再发送一条任务。工具请求和 Agent 回复会打印到终端。

任务要求 Agent 依次执行 `uname -a`、`df -h /` 和 `free -m`，将输出整理到工作目录下的 `ecs-report.md`，用 `Read` 读回核对，最后总结内核版本和根文件系统使用率。报告保留在 ECS 上。

worker 启动后，脚本在任务退出时（包括任务报错）会尝试停止已领取的工作，并归档本次运行创建的 Session、Agent 和 Environment。清理不保证成功。如果在 worker 启动前初始化失败、进程被强制终止，或出现清理告警，请在 QCA 中检查是否有残留资源。脚本不会删除 `ecs-report.md` 或本地 `var/<run-id>/` 下的结果缓存。

## 代码结构

| 文件 | 职责 |
| --- | --- |
| `main.py` | 预检、创建云端资源、发送任务、打印进度并发起清理。 |
| `qca.py` | 极简 QCA HTTP 客户端，以及资源创建和清理的辅助函数。 |
| `worker.py` | 领取工作、续约、执行工具调用，并用幂等键回传结果。 |
| `tools.py` | 将 `Bash`、`Read`、`Write` 和 `Edit` 映射到 Agent Computer SDK。 |

## 安全注意事项

- worker 仅用 Agent Computer 令牌连接 Agent Computer，不会将其发送给 QCA。示例地址使用明文 HTTP，令牌在传输中可能泄露。请仅在受信测试网络中使用 HTTP；生产环境请使用 HTTPS 或 SSH 回环隧道。
- 工具结果（包括命令输出和 `Read` 返回的文件内容）会发送给 Qoder，同时缓存在本地 `var/<run-id>/`。请使用不含敏感数据的工作目录，不要执行会输出机密信息的命令。
- 示例中的四个工具无需逐次确认即可调用。`Read`、`Write` 和 `Edit` 将路径限制在工作目录内，但 Bash 只是以该目录为起点；文件 API 的允许列表不隔离 Shell 命令。请使用权限受限的专用测试环境。
- 遇到可重试的投递错误时，worker 使用由 `tool_id` 派生的同一幂等键重发缓存结果，不会因重试投递而重新执行工具。
