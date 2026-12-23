# 基础用法

Confine 在服务器上随 Agent Computer 一同安装，默认路径为 `/usr/local/bin/confine`。以下示例在 **Linux 的 Bash** 中直接调用；若服务器使用自定义位置，将 `CONFINE` 改成实际路径即可。

## 执行命令

把已有的运行时目录按只读方式挂入，再执行 Shell 命令：

```bash
CONFINE=/usr/local/bin/confine
RUNTIME=()
for p in /usr /bin /lib /lib64 /sbin; do
  if [ -e "$p" ]; then RUNTIME+=(--ro-bind "$p"); fi
done

"$CONFINE" --network unshare --timeout 30 "${RUNTIME[@]}" \
  -c 'pwd; printf "hello\n"'
```

初始目录为 `/workspace`，脚本使用 `/bin/sh` 执行。命令、库和解释器符号链接目标需要包含在挂载中。只挂载必要路径，不要挂载 `/`、整个用户目录或全部 `/etc`。

在同一个 Bash 会话中，也可以传入命令参数，或读取已有的 Shell 脚本：

```bash
"$CONFINE" --network unshare --timeout 30 "${RUNTIME[@]}" \
  -- printf '%s\n' 'two words'
"$CONFINE" --network unshare --timeout 30 "${RUNTIME[@]}" -f ./hello.sh
```

`-c`、`-f` 和尾随命令三选一。`-f` 读取的是 Shell 源码，不会自动用 Python 执行 Python 文件。

## 保留输出文件

默认工作目录是临时目录。需要保留文件时，使用已有的专用宿主目录：

```bash
WORKDIR=$(mktemp -d "$HOME/confine-work.XXXXXX")
"$CONFINE" --network unshare --timeout 30 "${RUNTIME[@]}" \
  --workdir "$WORKDIR" -c 'printf "result\n" > result.txt'
cat "$WORKDIR/result.txt"
```

该目录按相同绝对路径读写挂入，confine 不会删除它。每次运行会写入 `script.sh`；不要并发共用工作目录，也不要在其中保留自己的同名文件。

## 常用参数

| 参数 | 用途 |
| --- | --- |
| `--ro-bind <绝对路径>` | 只读挂载宿主文件或目录，可重复指定 |
| `--bind <绝对路径>` | 读写挂载宿主文件或目录，可重复指定 |
| `--timeout <秒数>` | 限制执行时间 |
| `--network unshare` | 请求网络 namespace 隔离，默认模式；宿主不支持时可能降级 |
| `--network share` | 使用宿主网络，不限制域名 |
| `--dry-run` | 只打印执行计划，不运行命令 |
| `--help` | 查看完整命令行参数 |

挂载在沙箱内外使用相同绝对路径。挂载父目录会暴露其子目录，`--hide` 不能遮蔽这些子目录。正常命令输出写入 stdout，错误和诊断写入 stderr。

## 按域名访问网络

独立调用需要访问 HTTP/HTTPS 时，使用 `--network restricted` 和本地 JSON 策略。将以下内容保存为 `policy.json`，把 `api.example.com` 替换为需要访问的域名：

```json
{
  "version": 1,
  "defaultAction": "deny",
  "allow": [{"host": "api.example.com", "ports": [443]}],
  "deny": [],
  "denyCidrs": []
}
```

挂入服务器已有的 CA 证书目录，再运行支持代理的客户端：

```bash
CA=()
for p in /etc/ssl/certs /etc/pki; do
  if [ -e "$p" ]; then CA+=(--ro-bind "$p"); fi
done
"$CONFINE" --network restricted --network-policy @policy.json --timeout 60 \
  "${RUNTIME[@]}" "${CA[@]}" -- curl --fail --show-error https://api.example.com/
```

这份策略只允许列出的域名和端口，`deny` 规则优先。`*.example.com` 匹配子域名，不包含 `example.com` 本身。若改成 `defaultAction: "allow"`，未匹配的目标也会允许，allow 列表不再收窄访问范围。

Restricted 需要随工具提供、与 confine 同目录的 `confine-helper`。客户端须使用注入的 HTTP/HTTPS 代理设置，并保持 TLS 证书验证。外部直连、IP 地址目标及解析到私网、元数据或宿主地址的域名会被拒绝；不支持 UDP 和 Git SSH。

Restricted 默认超时为 120 秒，显式超时必须为正数。主命令退出后会回收剩余子孙进程，不用于保留后台服务。该模式及策略只适用于 confine 独立调用，不是 Agent Computer 的 `restricted_execution.network` 配置。
