# 快速开始

## 安装

仅支持使用 systemd 的 `linux/amd64` 服务器。以 root 身份下载并运行：

```bash
wget https://agent-computer.oss-cn-hangzhou.aliyuncs.com/install.sh && bash install.sh
```

在交互终端中，安装器会先说明命令与代码的执行位置，再让你选择：

- **Docker 模式（推荐）**：在容器内执行，与主机隔离。安装器按需安装 Docker，也可在本地没有镜像时预下载默认官方镜像；主机没有 swap 时创建 swap 文件并把全主机 `vm.swappiness` 设为 100。主机已有可用 Docker 时自动选择 Docker 模式；安装器不会升级或重新配置已有 Docker。
- **仅在本机执行**：不安装任何软件，也不改动 swap；随后询问是否安装 bubblewrap 0.6.0+ 以启用 `local-restricted` 受限模式。

无人值守安装用 `bash install.sh -- --yes`（事先同意所有推荐步骤）；跳过 Docker 模式 用 `bash install.sh -- --no-docker`。没有终端且未加 `--yes` 时，安装器不安装任何软件，命令仅在本机执行。

安装器创建专用 `agentcomputer` 系统用户（UID:GID `2000:2000`）并授予免密 sudo，因此请把 API Token 视为等同 root 权限的凭据。仅当安装器确认是全新安装时，`bash install.sh` 才会以服务账号初始化 SQLite 数据库和主密钥（默认路径为 `/var/lib/agentcomputer/data/agentcomputer.db` 和 `/etc/agentcomputer/secrets.key`），并创建 `/etc/agentcomputer/token`。全新安装会设置服务开机自启，并立即启动服务。可用以下命令查看服务状态：

```bash
systemctl status agentcomputer
```

服务端程序位于 `/usr/local/bin/agentcomputer`，systemd 单元位于 `/etc/systemd/system/agentcomputer.service`，默认共享工作区为 `/home/agentcomputer/workspace`。

Docker 模式下，[启动预热](/zh/guide/computer/lifecycle#creation-and-reuse)首次创建 Computer 时会主动拉取所选官方模板的 `:latest`，即使安装器已缓存该镜像。请确保 Docker 宿主机能访问官方仓库。若拉取失败，不会用缓存创建；恢复仓库访问后，可重试 Shell 或受管理浏览器 MCP 调用。

### 升级与移除

Agent Computer 不会自升级。升级或重装时，重新下载安装器并运行 `bash install.sh`。安装器会复用已有的 SQLite 数据库、主密钥和 Token；服务正在运行时会重启，已停止时会启动。重装不会重新创建缺失的存储，详见[存储备份与恢复](/zh/guide/config/basics#storage-与-secrets)。用 `agentcomputer -v` 核对实际版本；不要并行执行多个安装/升级事务。

```bash
bash install.sh -- uninstall
```

卸载停止服务、移除二进制与 sudoers 规则，但保留 token、home、`/var/lib` 下的状态数据、日志、账户和 swap 设置。卸载不会销毁 computer；卸载前请通过管理控制台显式清理 computer 及相关资源。

## 获取 Token

```bash
cat /etc/agentcomputer/token
```

## 验证服务是否正常

先探活（无需 Token）：

```bash
curl -s http://<server-ip>:8080/api/v1/health
```

返回 `status: ok` 说明服务已运行。再执行一条命令，验证 Token 与执行环境：

```bash
curl -s http://<server-ip>:8080/api/v1/exec/shell \
  -H "Authorization: <your-token>" \
  -H "Content-Type: application/json" \
  -d '{"command": "echo hello"}'
```

返回 `hello` 输出且 `exit_code` 为 0，说明服务可以正常执行命令。

## 选择执行模式

全新安装时，选定的执行模式在服务启动后生效（`--yes` 无人值守安装选择 Docker 模式）。Docker 模式下，命令和代码在容器内执行。容器内的软件、用户和工作目录见[默认 Computer 镜像](/zh/guide/computer/image)。

如需切换，在[管理控制台](/zh/guide/console)的**执行环境**页选择**切换运行模式**，检查影响后确认。可在**执行环境**或**概览**中核实实际模式；仅保存目标值不会切换模式。

三种模式的区别见[产品概述 · 三种执行模式](/zh/guide/start/introduction#execution-modes)，各模式的配置项与限制见[执行模式](/zh/guide/config/execution)。

## 下一步

- 让 Agent 连上这台服务 —— 见 [Agent 接入指南](/zh/guide/integration/overview)。
- 看看 Agent 能调用哪些能力 —— 见 [MCP 工具列表](/zh/guide/tools)。
