# 常见问题

## 如何查看当前 Token？

```bash
cat /etc/agentcomputer/token
```

Token 文件由 [`auth.token_path`](/zh/guide/config/basics#auth) 指定。若文件缺失或无效，请在启动服务前从受保护备份恢复。删除文件后重启不会生成替代 Token。

## 同一云镜像启动的实例会共享 Token 吗？

正确制作镜像就不会。制作镜像时用 `bash install.sh -- --no-init-storage --yes` 安装，并且封装镜像前不要启动服务：安装器不初始化存储，每台实例首次启动时服务生成各自独立的 Token、主密钥和数据库。

如果在构建机上正常安装并初始化后再打镜像，所有实例会共享同一个 Token（等同 root 凭据）、主密钥和数据库，属于严重安全风险，不要这样做。

## 如何启动、重启和停止服务？

```bash
systemctl start agentcomputer      # 启动
systemctl restart agentcomputer    # 重启
systemctl stop agentcomputer       # 停止
# 如需同时取消开机自启
systemctl disable --now agentcomputer
```

若重启是为了应用设置，请先确认该变更已获准在下次启动生效。重启不会应用仅保存的变更。

在 Docker 模式下，停止服务只会结束 Agent Computer 进程，**不会删除 computer 容器**。容器及其中安装的软件和文件会保留；如果停止前已经空闲冻结，停止后仍保持冻结（Docker 显示为 `paused`）。下次以相同配置启动时，Agent Computer 会接管并复用这个容器，详见[服务重启与显式销毁](/zh/guide/computer/lifecycle#restart-and-destruction)。

如需彻底清理，推荐在停止服务前通过管理控制台的[执行环境页](/zh/guide/console#computer)销毁 Computer。服务已停止时，也可以手动删除容器：

```bash
# 查看 Agent Computer 管理的 computer 容器
docker ps -a --filter label=managed-by=agentcomputer --filter label=agentcomputer.role=computer-v1

# 删除容器（对冻结状态的容器同样有效）
docker rm -f <容器 ID 或名称>
```

::: warning
删除容器会不可逆地丢失其可写层中的软件和文件，宿主机挂载目录中的数据会保留。请在 Agent Computer 服务停止后再手动删除，下次启动时会按需创建新容器。
:::

## 如何查看服务日志？

```bash
# systemd 日志（实时跟随）
journalctl -u agentcomputer -f

# 日志文件（默认目录 /var/log/agentcomputer/）
tail -f /var/log/agentcomputer/agentcomputer.log
```

也可以在管理控制台（`http://<server-ip>:8080/admin`）的**日志**页面查看。

默认日志目录 `/var/log/agentcomputer/` 下有两个文件：

| 文件 | 内容 |
| --- | --- |
| `agentcomputer.log` | [服务日志](/zh/guide/config/basics#log-file)：服务运行记录 |
| `audit.log` | [审计日志](/zh/guide/config/basics#audit-log-file)：管理与执行事件的时间、操作、结果及选定元数据，不是任意工具参数的完整记录 |

两个路径都可在控制台**设置**页修改；安装器已配置 logrotate，每日轮转、保留 7 份并压缩旧日志。

## Agent Computer 服务以什么用户运行？

Agent Computer 服务以系统账号 `agentcomputer` 运行：

| 项目 | 值 |
| --- | --- |
| 用户名 / 用户组 | `agentcomputer` / `agentcomputer` |
| UID:GID | `2000:2000` |
| HOME | `/home/agentcomputer`，默认工作区为 `/home/agentcomputer/workspace` |
| 登录 Shell | `/usr/sbin/nologin`，不能直接登录 |
| 附加组 | 存在 `docker` 组时加入，以便 Docker 模式访问 Docker |

`local` 和 `local-restricted` 模式下，命令直接以这个账号在宿主机上执行。确认方式：

```bash
systemctl show agentcomputer -p User -p Group
id agentcomputer
```

UID:GID 固定为 `2000:2000`，以便与 Computer 镜像中的用户一致。全新安装时，如果 UID 或 GID `2000` 已被其他账号占用，安装会直接报错退出；已有的 `agentcomputer` 账号不是 `2000:2000` 时，升级会打印警告和迁移命令，然后继续安装。

## Docker 模式需要什么前置条件？

Agent Computer 服务账号必须能通过本地 Unix socket 访问 Docker daemon。Agent Computer 使用 Docker SDK，拒绝远端 TCP daemon 端点，不会自动探测或回退到 Podman。若使用兼容 Docker 的替代实现，需显式配置并自行验证其本地 socket 与 API 兼容性。

首次创建 Computer（含预热）或为显式重建准备镜像时，Docker 宿主机还必须能访问[官方镜像仓库](/zh/guide/computer/image#image-selection)。安装器可以预下载默认镜像，本地已有时可跳过；服务仍需主动拉取 `:latest`。恢复或唤醒已有 Computer 无需访问仓库。

## 如何使用更新的官方镜像？

重启服务或唤醒 Computer 不会更新其镜像。当你[应用需要重建的创建设置](/zh/guide/config/execution#apply-computer-configuration)时，即使模板未变，准备阶段也会拉取该模板的 `:latest`。下载失败会保留现有 Computer 和生效设置；镜像就绪后仍需明确确认才能替换。

## Docker 模式下命令以什么用户运行？

由容器镜像决定，Agent Computer 不另行指定。默认的 Alinux 4 镜像以 `agentcomputer`（UID:GID `2000:2000`）运行，工作目录为 `/home/agentcomputer/workspace`，可以免密使用 `sudo`。容器与宿主机的用户一致，因此工作区中的文件在 Docker 模式 和 local 模式之间可以互相修改。

镜像中的预装软件、Python 包、`sudo` 的用法以及如何安装更多软件，见[默认 Computer 镜像](/zh/guide/computer/image)。

## local-restricted 模式需要什么前置条件？

主机需要 **0.6.0 及以上的 `bubblewrap`**。Agent Computer 的 `local-restricted` 模式使用 [confine](/zh/guide/confine/overview)，工具随 Agent Computer 一同安装，也可以[独立调用](/zh/guide/confine/usage)。用 `bwrap --version` 确认服务器上的版本；缺少或版本过低时，请由服务器管理员处理。执行会直接失败，不会退回无隔离模式。Agent Computer 将初始化失败报告为 `exit_code: 1`，诊断信息放在 stderr。

## 如何查看当前可执行的语言？

打开**执行环境**或使用[语言 API](/zh/guide/api/languages)读取当前环境的检测结果。`run_code` 仅支持 Python（`python`）、JavaScript（`javascript`）和 Go（`golang`）；安装其他解释器不会新增语言代码。要使用其他语言，可在已安装对应解释器的环境中通过 `run_shell_cmd` 调用它。

## 文件系统工具可以在 Docker 模式下使用吗？

可以。在控制台**设置**页启用 [`filesystem.enabled`](/zh/guide/config/integrations#filesystem) 即可。建议通过 `allowed_directories` 限制可访问的目录范围。

## 为何不能读取 Secret 原值？

[Secrets](/zh/guide/secrets)管理值只写不读，list/get 仅元数据，没有 reveal、尾号或摘要；从原始来源找回或轮换。注入后的程序能读值，stdout/stderr、异常、获准文件读取/下载不脱敏。

## 为何引用失败，或 worker 仍用旧值？

缺引用在执行前返回 secret_not_found，存储失败返回 secrets_unavailable，不是空库。env 冲突、保留变量、最终合并超限也拒绝执行。发现不固定版本；更新只影响后续解析，需要时重启旧 worker。删除不撤销供应商凭据、不回收已注入值。

## 写入超时或 5xx 怎么办？

结果可能未知，包括已提交但响应丢失。停止写入与清理，存储可读后核实元数据并由所有者决定；元数据不能证明具体值已保存。未知创建不能仅凭同名删除，不能覆盖并发修改。见 [ETag 与错误处理](/zh/guide/api/secrets)。

## 缺少库或主密钥时可以重建空库吗？

不可以，正常启动失败关闭。显式 init 仅用于确认新安装，中断初始化恢复仅用于从未投入使用的安装；已使用数据需匹配备份。见[存储恢复](/zh/guide/config/basics#storage-与-secrets)。

## 如何联系我们？

- **邮件**：os@alibabacloud.com，产品咨询与反馈。
- **GitHub Issue**：欢迎提问题和意见，见 [aliyun/AgentComputer Issues](https://github.com/aliyun/AgentComputer/issues)。
- **贡献代码**：欢迎修复 bug、新增功能等，向 [aliyun/AgentComputer](https://github.com/aliyun/AgentComputer) 提交 Pull Request。