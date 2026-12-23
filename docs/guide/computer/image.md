# Computer Images

In Docker mode, shell, code, and browser services share one [persistent Computer](/guide/computer/lifecycle) created from an official desktop template. This page covers template selection and the software included in the official images. For resource limits, host ports, and mounts, see [Execution Modes](/guide/config/execution#docker-execution).

## Choosing an official template {#image-selection}

Both templates are for Linux x86_64 (amd64) hosts:

| Official template | Template ID | System package manager |
| --- | --- | --- |
| Alibaba Cloud Linux 4 Desktop (default) | `alibaba_cloud_linux_4_desktop` | `dnf` / `yum` |
| Debian 13 Desktop | `debian_13_desktop` | `apt` / `apt-get` |

The official image references are:

- `ecs-guestos-registry.cn-hangzhou.cr.aliyuncs.com/agent-computer/alibaba_cloud_linux_4_desktop:latest`
- `ecs-guestos-registry.cn-hangzhou.cr.aliyuncs.com/agent-computer/debian_13_desktop:latest`

Select the template on **Execution Environment → Docker mode** (`docker_execution.template_id`). Both templates use the read-only tag `latest` (`docker_execution.template_version`); the tag is not a fixed image version. Custom images, user-selected tags, base images, and legacy app images are not supported. To change templates, follow [Apply Computer configuration](/guide/config/execution#apply-computer-configuration): pull and prepare the image first, then explicitly confirm creation or replacement.

Both templates use the `agentcomputer` user (UID:GID `2000:2000`), passwordless sudo, and `/home/agentcomputer/workspace` as the working directory. They provide host credential mounts and CA export, fixed container ports for Playwright MCP (`8931` HTTP), CDP (`9222` HTTPS), and noVNC (`6080` HTTPS), and the AT-SPI accessibility stack with `agent-desktop` for [computer use](/guide/computer/computer-use).

### Installing software on Debian 13

The Debian image is based on `debian:trixie-backports` and includes Python, Node.js, Go (from backports), Chrome, Playwright MCP, noVNC, agent-desktop, and common Python packages. Its desktop terminal and file manager are XFCE Terminal and Thunar. System and Python packages come from Debian repositories, Chrome uses Google's APT repository, and Playwright MCP defaults to build version `0.0.83`. Check other versions inside the image rather than applying the default image's version tables below.

Use APT for extra system software instead of the `dnf` examples below. Debian manages its system Python under PEP 668; use a virtual environment for additional Python packages rather than modifying system Python:

```bash
sudo apt-get update
sudo apt-get install -y rsync strace

# Keep access to the image's preinstalled Python packages and add dependencies
python3 -m venv --system-site-packages ~/.venvs/agentcomputer
~/.venvs/agentcomputer/bin/python -m pip install scikit-learn
~/.venvs/agentcomputer/bin/python -c 'import sklearn; print(sklearn.__version__)'
```

To use the virtual environment's packages in automation, invoke `~/.venvs/agentcomputer/bin/python` explicitly through `run_shell_cmd`, as in the example. The `run_code` interpreter is not configurable, and shell activation does not carry over between calls.

The following sections describe versions, system tools, and installation examples for the **default Alibaba Cloud Linux 4 image**.

## Default image overview {#overview}

| Item | Value |
| --- | --- |
| Image | `ecs-guestos-registry.cn-hangzhou.cr.aliyuncs.com/agent-computer/alibaba_cloud_linux_4_desktop:latest` |
| Base image | Alibaba Cloud Linux 4 |
| Operating system | Alibaba Cloud Linux 4; check `/etc/os-release` for the image's exact release |
| Architecture | x86_64 (amd64) |

The official registry uses the public endpoint in the Hangzhou region, not the VPC internal endpoint. The Docker host needs access to it for first creation (including startup warmup) and for explicit rebuild preparation, even if `:latest` is already cached. A pull can reuse existing layers, but a cached tag is not an offline fallback. Recovering or waking an existing Computer does not pull.

## User and working directory {#user-and-workdir}

Commands run as the user set by the image; Agent Computer does not override it:

| Item | Value |
| --- | --- |
| User / group | `agentcomputer` / `agentcomputer` |
| UID:GID | `2000:2000` |
| HOME | `/home/agentcomputer` (mode `0700`) |
| Default working directory | `/home/agentcomputer/workspace` |
| Login shell | `/bin/bash` |
| sudo | Passwordless: `agentcomputer ALL=(ALL) NOPASSWD: ALL` |

The UID:GID matches the host `agentcomputer` account that runs the Agent Computer service. The default configuration mounts the host `/home/agentcomputer/workspace` into the container at the same path, so:

- Files created in the container are owned by `agentcomputer` on the host and can be edited directly in `local` mode or through the [File API](/guide/api/file).
- Files created on the host can be edited and deleted inside the container.
- Files created in the workspace with `sudo` are owned by `root`, and the host `agentcomputer` user cannot edit them. Run `sudo chown agentcomputer:agentcomputer <path>` to hand them back.

Each request starts a new process in the working directory, so `cd` and `export` do not carry over to the next call. Files outside the workspace (other directories under `/home/agentcomputer`, installed software) persist for the container's lifetime, but are not synced to the host and are lost when the container is [destroyed](/guide/computer/lifecycle#restart-and-destruction).

### Using sudo {#sudo}

`sudo` elevates only the command that follows it. Redirections (`>`, `>>`) and pipes are handled by the current shell, which runs as `agentcomputer`. The command below therefore fails with a permission error, and the error comes from `bash`, not `sudo`:

```bash
sudo echo hello >> /etc/demo.conf
# bash: line 1: /etc/demo.conf: Permission denied
```

To write a file as root, use either of these instead:

```bash
echo hello | sudo tee -a /etc/demo.conf >/dev/null
sudo sh -c 'echo hello >> /etc/demo.conf'
```

## Preinstalled software {#preinstalled-software}

The language, CLI, and Python package versions below were measured in `v20261214`. General system and Python packages are not version-pinned at build time, so a later rebuild may differ; check the image's `--version` output and `pip3 list`. Browser and computer-use components do have pinned build defaults: Chrome `159.0.8154.58-1`, Playwright MCP `0.0.83`, noVNC `1.7.0`, websockify `0.13.0`, and agent-desktop `1.3.1`.

### Languages

| Language | Version | Notes |
| --- | --- | --- |
| Python | 3.11.6 | The command is `python3`; there is no `python` command. pip 23.3.1 |
| Node.js | 24.22.3 | Ships with npm 11.19.1 and `npx` |
| Go | 1.26.10 | `GOPATH=/home/agentcomputer/go`; build cache in `~/.cache/go-build` |
| C | gcc 12.3.0 | Installed as a Go dependency for cgo; no `g++` |
| Perl | 5.36.3 | Installed as a git dependency |

### Command-line tools

| Category | Tools |
| --- | --- |
| Files and text | `less`, `vi` (vim-minimal), `tree`, `file`, `diff`, `patch`, `find`, `jq` 1.8.2 |
| Archives | `tar`, `gzip`, `zip`, `unzip` |
| Network | `curl`, `wget`, `ip`, `ss`, `ping`, `ssh`, `scp`, `openssl` |
| Processes | `ps`, `top`, `kill`, `lsof` |
| Development | `git` 2.56.1, `make` 4.4.1 |
| Package managers | `dnf` / `yum`, `rpm`, `pip3`, `npm` |
| Computer use | `agent-desktop` 1.3.1 with its clipboard helper; see [Computer Use](/guide/computer/computer-use) |
| Other | `sudo`, `which` |

Common tools that are not preinstalled include `rsync`, `strace`, `gdb`, `netstat`, `dig`, `nslookup`, `nc`, `sqlite3`, `xz`, `bzip2`, `zstd`, `tmux`, full `vim`, and Java. You can [install them](#install-more) when needed.

## Python packages {#python-packages}

These packages are installed in the system site-packages and can be imported directly:

| Package | Version | Purpose |
| --- | --- | --- |
| numpy | 2.4.6 | Numerical computing |
| pandas | 3.1.2 | Tabular data |
| matplotlib | 3.11.2 | Plotting; uses the headless `Agg` backend by default |
| Pillow | 13.0.0 | Image processing (`import PIL`) |
| requests | 2.34.2 | Synchronous HTTP client |
| httpx | 0.29.0 | Sync / async HTTP client |
| pydantic | 2.14.4 | Data validation and models |
| PyYAML | 6.0.4 | YAML parsing (`import yaml`) |
| python-dateutil | 4.0.0 | Date parsing and arithmetic |
| rich | 15.0.0 | Formatted terminal output |
| tqdm | 4.70.1 | Progress bars |

Their dependencies (such as `urllib3`, `certifi`, `anyio`, `contourpy`, `fonttools`, `Pygments`) are installed too. To see the full list:

```bash
pip3 list
```

With matplotlib, save figures to the workspace with `savefig` instead of calling `show()`. The computer image includes Noto CJK and emoji fonts; configure matplotlib to use them when plotting Chinese, Japanese, Korean, or emoji text.

## Environment and defaults {#environment}

| Item | Value |
| --- | --- |
| `PATH` | `/usr/lib/golang/bin`, `~/go/bin` and `~/.local/bin` prepended to the system path |
| `LANG` / `LC_ALL` | `C.UTF-8` |
| `PYTHONUNBUFFERED` | `1`; Python output is unbuffered, so background job logs are written immediately |
| Time zone | UTC |
| umask | `0022` |
| pip index | `https://mirrors.aliyun.com/pypi/simple/` |
| npm registry | `https://registry.npmjs.org/`; global prefix `/usr/local` |
| dnf repositories | Official Alibaba Cloud Linux 4 repositories, internal mirror `mirrors.cloud.aliyuncs.com` first with public mirror `mirrors.aliyun.com` as fallback |
| `GOPROXY` | Not set |

`nproc` reports the host's CPU count, not the container's `cpus` quota. For parallel builds such as `make -j$(nproc)`, set a smaller job count explicitly.

## Installing more software {#install-more}

The Computer uses bridge networking. If the host and container runtime allow access to the package repositories, install dependencies from a shell in the Computer:

```bash
# System packages
sudo dnf install -y rsync strace

# Python packages: without sudo they go to ~/.local; with sudo, to the system directory
pip3 install scikit-learn

# Global Node.js packages: the global prefix /usr/local is owned by root
sudo npm install -g typescript

# Go modules and tools: installed under ~/go
go install golang.org/x/tools/cmd/goimports@latest
```

Notes:

- The dnf repositories list two mirrors: the Alibaba Cloud internal mirror `mirrors.cloud.aliyuncs.com` first, then the public mirror `mirrors.aliyun.com`. On Alibaba Cloud ECS the internal mirror is used (fast, no public traffic); elsewhere dnf automatically falls back to the public mirror, so `dnf install` works without manual changes. The first connection to the unreachable internal mirror waits for dnf's timeout before switching, which adds some delay; lower it with `--setopt=timeout=5` if needed.
- `GOPROXY` is not set, so Go modules are downloaded directly from their sources. On restricted networks set a proxy, for example `go env -w GOPROXY=https://mirrors.aliyun.com/goproxy/,direct`.
- The default `memory` is `2g`. Heavier work can still be killed for running out of memory; raise it as needed.
- Software installed in the writable layer survives [idle freezing](/guide/computer/lifecycle#automatic-freezing) and service restarts, but is lost when the Computer is destroyed or replaced. Keep dependency manifests or setup scripts in a mounted workspace so you can reinstall what you need.

## Inspecting the image {#inspect}

Run these through `run_shell_cmd` to check the actual environment in the container:

```bash
cat /etc/os-release      # OS version
id; pwd; echo $HOME      # User and working directory
sudo -n true && echo ok  # Whether passwordless sudo works
python3 --version; node --version; go version
pip3 list                # Python packages
agent-desktop status     # Computer-use readiness
```
