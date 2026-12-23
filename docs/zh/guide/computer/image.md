# Computer 镜像

在 Docker 模式下，Shell、代码和浏览器服务共享一个由官方桌面模板创建的[持久 Computer](/zh/guide/computer/lifecycle)。本章介绍模板选择和官方镜像中的软件。资源额度、宿主机端口和挂载见[执行模式配置](/zh/guide/config/execution#docker-execution)。

## 选择官方模板 {#image-selection}

两款模板均用于 Linux x86_64（amd64）宿主机：

| 官方模板 | 模板 ID | 系统包管理器 |
| --- | --- | --- |
| Alibaba Cloud Linux 4 Desktop（默认） | `alibaba_cloud_linux_4_desktop` | `dnf` / `yum` |
| Debian 13 Desktop | `debian_13_desktop` | `apt` / `apt-get` |

官方镜像地址：

- `ecs-guestos-registry.cn-hangzhou.cr.aliyuncs.com/agent-computer/alibaba_cloud_linux_4_desktop:latest`
- `ecs-guestos-registry.cn-hangzhou.cr.aliyuncs.com/agent-computer/debian_13_desktop:latest`

在**执行环境 → Docker 模式**选择模板（`docker_execution.template_id`）。两款模板都使用只读标签 `latest`（`docker_execution.template_version`），不绑定固定镜像版本。不支持自定义镜像、自选标签、Base 镜像或旧 app 镜像。切换模板时，请按[应用 Computer 配置](/zh/guide/config/execution#apply-computer-configuration)中的步骤先拉取并准备镜像，再明确确认创建或替换。

两款模板均使用 `agentcomputer` 用户（UID:GID `2000:2000`）、免密 sudo 和工作目录 `/home/agentcomputer/workspace`，提供宿主机凭据挂载与 CA 导出；容器内部端口固定为 Playwright MCP（`8931` HTTP）、CDP（`9222` HTTPS）和 noVNC（`6080` HTTPS）。两者也都提供 AT-SPI 无障碍栈和用于 [Computer Use](/zh/guide/computer/computer-use) 的 `agent-desktop`。

### Debian 13 的软件安装

Debian 镜像基于 `debian:trixie-backports`，预装 Python、Node.js、Go（来自 backports）、Chrome、Playwright MCP、noVNC、agent-desktop 和常用 Python 包；桌面终端和文件管理器分别为 XFCE Terminal、Thunar。系统包与 Python 包通过 Debian 软件源安装，Chrome 使用 Google APT 源，Playwright MCP 的默认构建版本为 `0.0.83`；其他组件版本以镜像内查询结果为准，不沿用下文默认镜像的版本表。

安装更多系统软件时使用 APT，而不是下文示例中的 `dnf`。Debian 的系统 Python 受 PEP 668 管理，需要额外 Python 包时建议使用虚拟环境，不要直接修改系统 Python：

```bash
sudo apt-get update
sudo apt-get install -y rsync strace

# 保留镜像预装的 Python 包，再安装额外依赖
python3 -m venv --system-site-packages ~/.venvs/agentcomputer
~/.venvs/agentcomputer/bin/python -m pip install scikit-learn
~/.venvs/agentcomputer/bin/python -c 'import sklearn; print(sklearn.__version__)'
```

自动化任务需要使用虚拟环境中的包时，请像示例那样，通过 `run_shell_cmd` 显式调用 `~/.venvs/agentcomputer/bin/python`。`run_code` 的解释器不可配置，Shell 中激活的虚拟环境也不会跨调用保留。

以下各节的版本、系统工具和安装示例以**默认 Alibaba Cloud Linux 4 镜像**为准。

## 默认镜像概览 {#overview}

| 项目 | 值 |
| --- | --- |
| 镜像地址 | `ecs-guestos-registry.cn-hangzhou.cr.aliyuncs.com/agent-computer/alibaba_cloud_linux_4_desktop:latest` |
| 基础镜像 | Alibaba Cloud Linux 4 |
| 操作系统 | Alibaba Cloud Linux 4；具体发行版本以镜像内 `/etc/os-release` 为准 |
| 架构 | x86_64（amd64） |

官方镜像仓库使用杭州地域的公网端点，而非 VPC 内网端点。首次创建（含启动预热）和显式重建的准备阶段，即使本地已有 `:latest`，Docker 宿主机也需要能访问该端点。拉取可复用本地已有的镜像层，但拉取失败不会回退到缓存。恢复或唤醒已有 Computer 不拉取镜像。

## 用户与工作目录 {#user-and-workdir}

容器内的命令以镜像设定的用户运行，Agent Computer 不会另外指定用户：

| 项目 | 值 |
| --- | --- |
| 用户名 / 用户组 | `agentcomputer` / `agentcomputer` |
| UID:GID | `2000:2000` |
| HOME | `/home/agentcomputer`（权限 `0700`） |
| 默认工作目录 | `/home/agentcomputer/workspace` |
| 登录 Shell | `/bin/bash` |
| sudo | 免密，`agentcomputer ALL=(ALL) NOPASSWD: ALL` |

UID:GID 与宿主机上运行 Agent Computer 服务的 `agentcomputer` 账号相同。默认配置把宿主机的 `/home/agentcomputer/workspace` 以相同路径挂载进容器，所以：

- 容器里创建的文件，在宿主机上的属主也是 `agentcomputer`，切换到 `local` 模式或通过[文件 API](/zh/guide/api/file) 都能直接修改。
- 宿主机上创建的文件，容器里同样可以修改和删除。
- 用 `sudo` 在工作区创建的文件属主是 `root`，宿主机上的 `agentcomputer` 将无法修改，需要时用 `sudo chown agentcomputer:agentcomputer <路径>` 改回。

每次请求都从工作目录启动一个新进程，`cd`、`export` 不会保留到下一次调用。工作区以外的容器内文件（如 `/home/agentcomputer` 下的其他目录、已安装的软件）在容器生命周期内保留，但不会同步到宿主机，[销毁容器](/zh/guide/computer/lifecycle#restart-and-destruction)后会丢失。

### 使用 sudo {#sudo}

`sudo` 只提升它后面那条命令的权限。重定向（`>`、`>>`）和管道由当前 Shell，也就是以 `agentcomputer` 身份执行，因此下面的命令会因权限不足失败，并且报错来自 `bash` 而不是 `sudo`：

```bash
sudo echo hello >> /etc/demo.conf
# bash: line 1: /etc/demo.conf: Permission denied
```

需要以 root 写文件时，改用以下任一写法：

```bash
echo hello | sudo tee -a /etc/demo.conf >/dev/null
sudo sh -c 'echo hello >> /etc/demo.conf'
```

## 预装软件 {#preinstalled-software}

下列语言、命令行工具和 Python 包版本来自对 `v20261214` 的实测。通用系统软件和 Python 包在构建时不锁定版本，后续重建可能不同，请以镜像内 `--version` 与 `pip3 list` 的输出为准。浏览器与 computer use 组件有固定的构建默认版本：Chrome `159.0.8154.58-1`、Playwright MCP `0.0.83`、noVNC `1.7.0`、websockify `0.13.0`、agent-desktop `1.3.1`。

### 编程语言

| 语言 | 版本 | 说明 |
| --- | --- | --- |
| Python | 3.11.6 | 命令为 `python3`，镜像中没有 `python` 命令；pip 23.3.1 |
| Node.js | 24.22.3 | 附带 npm 11.19.1 和 `npx` |
| Go | 1.26.10 | `GOPATH=/home/agentcomputer/go`，构建缓存位于 `~/.cache/go-build` |
| C | gcc 12.3.0 | 作为 Go 的依赖安装，用于 cgo；没有 `g++` |
| Perl | 5.36.3 | 作为 git 的依赖安装 |

### 命令行工具

| 类别 | 工具 |
| --- | --- |
| 文件与文本 | `less`、`vi`（vim-minimal）、`tree`、`file`、`diff`、`patch`、`find`、`jq` 1.8.2 |
| 压缩归档 | `tar`、`gzip`、`zip`、`unzip` |
| 网络 | `curl`、`wget`、`ip`、`ss`、`ping`、`ssh`、`scp`、`openssl` |
| 进程 | `ps`、`top`、`kill`、`lsof` |
| 开发 | `git` 2.56.1、`make` 4.4.1 |
| 包管理 | `dnf` / `yum`、`rpm`、`pip3`、`npm` |
| Computer Use | `agent-desktop` 1.3.1 及其剪贴板助手；见 [Computer Use](/zh/guide/computer/computer-use) |
| 其他 | `sudo`、`which` |

没有预装的常见工具有 `rsync`、`strace`、`gdb`、`netstat`、`dig`、`nslookup`、`nc`、`sqlite3`、`xz`、`bzip2`、`zstd`、`tmux`、完整版 `vim` 和 Java。需要时可以[自行安装](#install-more)。

## Python 包 {#python-packages}

以下包安装在系统 site-packages 中，可直接 `import`：

| 包 | 版本 | 用途 |
| --- | --- | --- |
| numpy | 2.4.6 | 数值计算 |
| pandas | 3.1.2 | 表格数据处理 |
| matplotlib | 3.11.2 | 绘图，默认使用无界面的 `Agg` 后端 |
| Pillow | 13.0.0 | 图像处理（`import PIL`） |
| requests | 2.34.2 | 同步 HTTP 客户端 |
| httpx | 0.29.0 | 同步 / 异步 HTTP 客户端 |
| pydantic | 2.14.4 | 数据校验与模型 |
| PyYAML | 6.0.4 | YAML 解析（`import yaml`） |
| python-dateutil | 4.0.0 | 日期解析与计算 |
| rich | 15.0.0 | 终端格式化输出 |
| tqdm | 4.70.1 | 进度条 |

它们的依赖（如 `urllib3`、`certifi`、`anyio`、`contourpy`、`fonttools`、`Pygments`）也已安装。查看完整列表：

```bash
pip3 list
```

matplotlib 绘图时请用 `savefig` 保存到工作区，而不是 `show()`。computer 镜像已包含 Noto CJK 和 emoji 字体；绘制中文、日文、韩文或 emoji 时，请配置 matplotlib 使用这些字体。

## 环境变量与默认设置 {#environment}

| 项目 | 值 |
| --- | --- |
| `PATH` | 在系统路径前加入 `/usr/lib/golang/bin`、`~/go/bin`、`~/.local/bin` |
| `LANG` / `LC_ALL` | `C.UTF-8` |
| `PYTHONUNBUFFERED` | `1`，Python 输出不缓冲，后台任务日志实时写入 |
| 时区 | UTC |
| umask | `0022` |
| pip 源 | `https://mirrors.aliyun.com/pypi/simple/` |
| npm 源 | `https://registry.npmjs.org/`，全局安装目录为 `/usr/local` |
| dnf 源 | Alibaba Cloud Linux 4 官方源，内网镜像 `mirrors.cloud.aliyuncs.com` 优先，公网镜像 `mirrors.aliyun.com` 兜底 |
| `GOPROXY` | 未设置 |

`nproc` 显示的是宿主机的 CPU 数，不反映容器的 `cpus` 额度。用 `make -j$(nproc)` 等并行构建时，建议显式指定较小的并发数。

## 安装更多软件 {#install-more}

Computer 使用 bridge 网络。如果宿主机和容器运行时允许访问软件源，可以在 Computer 中通过 Shell 安装依赖：

```bash
# 系统软件包
sudo dnf install -y rsync strace

# Python 包：不加 sudo 时自动安装到 ~/.local；加 sudo 安装到系统目录
pip3 install scikit-learn

# Node.js 全局包：全局目录 /usr/local 属于 root
sudo npm install -g typescript

# Go 模块与工具：安装到 ~/go
go install golang.org/x/tools/cmd/goimports@latest
```

几点说明：

- `dnf` 源配置了两个镜像：阿里云内网镜像 `mirrors.cloud.aliyuncs.com` 优先，公网镜像 `mirrors.aliyun.com` 兜底。在阿里云 ECS 上走内网（速度快、不占公网流量）；在其他环境中 dnf 会自动切换到公网镜像，`dnf install` 无需手工改源。首次连接不可达的内网镜像会等待 dnf 超时后才切换，略有延迟；需要时可用 `--setopt=timeout=5` 缩短。
- 镜像未设置 `GOPROXY`，Go 模块直接从源站下载。网络受限时可以设置代理，例如 `go env -w GOPROXY=https://mirrors.aliyun.com/goproxy/,direct`。
- 默认 `memory` 为 `2g`，更重的任务仍可能因内存不足被终止，可按需调大。
- 容器可写层中安装的软件会在[空闲冻结](/zh/guide/computer/lifecycle#automatic-freezing)和服务重启后保留，但销毁或替换 Computer 后会丢失。请把依赖清单或安装脚本存放在挂载的工作区，以便按需重新安装。

## 查看镜像信息 {#inspect}

以下命令可以通过 `run_shell_cmd` 在容器内执行，用来确认实际环境：

```bash
cat /etc/os-release      # 操作系统版本
id; pwd; echo $HOME      # 运行用户与工作目录
sudo -n true && echo ok  # 免密 sudo 是否可用
python3 --version; node --version; go version
pip3 list                # Python 包
agent-desktop status     # Computer Use 就绪状态
```
