# GET /api/v1/capabilities

查询当前服务实现并启用了哪些公共 REST 能力，以及实际生效的限制。客户端用它在发送 `cwd`、`env` 等可选请求字段前确认服务会遵守它们：不支持这些字段的服务会静默忽略，并在默认目录执行命令。

响应反映实际生效的设置，不包含已保存但尚未应用的值。查询不会执行命令、扫描文件，也不会创建或唤醒 Computer。

## curl 示例

```bash
curl http://<server-ip>:8080/api/v1/capabilities \
  -H "Authorization: <your-token>"
```

## 响应

```json
{
  "api_version": "v1",
  "server_version": "dev",
  "mode": "docker",
  "features": {
    "shell": {"supported": true, "enabled": true},
    "code": {"supported": true, "enabled": true},
    "files": {"supported": true, "enabled": true},
    "shell.cwd": {"supported": true, "enabled": true},
    "shell.env": {"supported": true, "enabled": true},
    "code.cwd": {"supported": true, "enabled": true},
    "code.env": {"supported": true, "enabled": true},
    "secrets": {"supported": true, "enabled": true},
    "shell.secrets": {"supported": true, "enabled": true},
    "code.secrets": {"supported": true, "enabled": true},
    "shell.structured_result": {"supported": false, "enabled": false},
    "code.structured_result": {"supported": false, "enabled": false}
  },
  "limits": {
    "shell": {
      "default_timeout_seconds": 120,
      "max_timeout_seconds": 600,
      "stdout_max_bytes": 30000,
      "stderr_max_bytes": 30000
    },
    "code": {
      "default_timeout_seconds": 30,
      "max_timeout_seconds": 300,
      "stdout_max_bytes": 50000,
      "stderr_max_bytes": 50000
    },
    "files": {
      "text_read_max_bytes": 5242880,
      "base64_read_max_bytes": 1048576,
      "read_many_max_paths": 50,
      "grep_default_max_results": 1000,
      "grep_max_file_bytes": 10485760,
      "upload": {"unlimited": false, "max_bytes": 104857600}
    }
  }
}
```

上面基础字段始终存在；secrets、shell.secrets、code.secrets 为可选能力键，功能不支持或未启用时缺失。数值以服务实际返回为准；示例中的上传上限是 `filesystem.max_upload_size` 的默认值 100 MiB。

| 字段 | 含义 |
| --- | --- |
| `api_version` | 公共 REST 契约主版本，当前为 `v1`，不是构建号 |
| `server_version` | 构建标识，仅用于诊断；开发构建为 `dev`。不要据此推断能力 |
| `mode` | 执行模式，与 [`/languages`](/zh/guide/api/languages) 返回的值相同：`local`、`local-restricted` 或 `docker`。应容忍未来新增的值 |
| `features` | 能力名 → `{supported, enabled}` |
| `limits` | `shell`、`code`、`files` 的有效限制；未启用的能力为 `null` |

### 能力

`supported` 表示当前模式下已实现该能力的完整契约；`enabled` 表示当前实例已启用该能力，且只有 `supported` 为 true 时才可能为 true。两者都不保证某次调用成功，也不代表对特定路径或命令的授权结论。

| key | 含义 |
| --- | --- |
| `shell`、`code` | [Shell](/zh/guide/api/exec-shell) 与[代码执行](/zh/guide/api/exec-code)接口；可用语言另查 `/languages` |
| `files` | [文件 API](/zh/guide/api/file)。关闭文件访问时 `enabled` 为 false，`limits.files` 为 `null` |
| `shell.cwd`、`shell.env`、`code.cwd`、`code.env` | 对应端点会遵守请求中的 `cwd` / `env` 字段 |
| `shell.structured_result`、`code.structured_result` | 预留，当前为 `false` |
| `secrets` | 管理值只写不读，仅元数据读取 |
| `shell.secrets`、`code.secrets` | 对应执行接口完整解析并注入显式引用 |

能力按端点分别声明，`shell.cwd` 不代表 `code.cwd`。同一 `v1` 内服务可能新增 key：不认识的 key 忽略即可；需要的 key 不存在时应视为**未知**，而不是 false。

### 限制

| 字段 | 单位 | 含义 |
| --- | --- | --- |
| `default_timeout_seconds` | 秒 | 请求省略 `timeout` 或传非正数时的执行预算 |
| `max_timeout_seconds` | 秒 | 请求的 timeout 超过它时按它执行 |
| `stdout_max_bytes`、`stderr_max_bytes` | 字节 | 每路输出截断前保留的字节数，不含截断提示 |
| `text_read_max_bytes` | 字节 | 整文件文本读取上限 |
| `base64_read_max_bytes` | 字节 | base64 读取的原文件大小上限 |
| `read_many_max_paths` | 条 | 一次 `read_multiple_files` 最多的路径数 |
| `grep_default_max_results` | 条 | 内容搜索未指定 `max_results` 时的默认条数，不是硬上限 |
| `grep_max_file_bytes` | 字节 | 超过该大小的文件在内容搜索中被跳过 |
| `upload` | — | `{"unlimited": false, "max_bytes": N}`；上传不限大小时为 `{"unlimited": true, "max_bytes": null}` |

这些是 Agent Computer 自身的规则，不包含前置代理的限制、剩余磁盘或内存。

## 缓存

成功响应带 `Cache-Control: private, max-age=60` 与 `Vary: Authorization`，错误响应带 `Cache-Control: no-store`。客户端最多可复用快照 60 秒，不应缓存失败结果。

## 错误

错误正文与执行接口相同，为 `{"error": "..."}`。

| 状态码 | 含义 |
| --- | --- |
| 401 | 缺少 token 或 token 无效 |
| 404 | 服务不提供该接口，或代理未转发该路径。应将可选能力视为未知，不发送 `cwd` / `env` |
| 503 | 服务无法生成一致的快照，其他接口不受影响 |

## Secrets 能力协商

secrets 确认[管理能力](/zh/guide/api/secrets)，shell.secrets / code.secrets 确认对应完整解析/注入链路；这是 **v1 可选键**，报告缺失不使整体无效。缺失/未知/不支持/禁用不能发送引用，CLI/SDK 拒绝非空引用，assume_exec_options 不能绕过。无选项的普通执行不受影响。

快照不是实时存储健康，实际调用仍可能 503，直接 HTTP 也需确认支持。发现与执行非原子，见[发现与执行不是原子的](#发现与执行不是原子的)。

## 发现与执行不是原子的

快照只描述服务应答那一刻的状态。发现与下一次调用之间，服务可能被升级或替换，负载均衡也可能把两次请求转给不同实例。不要在同一地址后混用会忽略 `cwd` / `env` 的实例和会遵守它们的实例。

## GET /api/v2/exec/capabilities {#execution-capabilities}

独立发现[请求级 Spec 执行](/zh/guide/api/exec-shell#request-level-environment)能力。需要 Bearer 认证，响应为 `Cache-Control: no-store`，不创建环境。Python 对应 `client.execution_capabilities()` 或 `await client.execution_capabilities()`。

响应使用 `apiVersion: 2`，`specTypes["local-restricted"]` 包含：

- `specVersion`、`supported`、`enabled`、`available`、`unavailableReason`、`managedProtocolVersion`；
- `operations.shell` / `code` 的支持/启用、期限及输出上限，Shell 声明 `/bin/sh`；
- 宿主检测到的 `languages`，以及分别探测的 `networkModes.unshare`、`share`、`restricted`；
- 完整有效 `defaults`、不透明 `defaultsRevision`、缺失默认路径 diagnostics；
- `envPolicy`、单次执行 `lifecycle`，请求/启动/清理/容量 `limits`。

SDK 属性将 camelCase 映射为 snake_case，例如 `caps.spec_types["local-restricted"].defaults`。默认值描述省略时继承什么，不是路径授权上限；SDK 不自动展开到请求。

每次显式 Spec 调用先本地校验，再读取新能力，检查后端/操作/语言/网络模式/期限后才发 v2 POST。404、不可用或未启用时不发送执行 POST，即使使用 `assume_exec_options` 也不能绕过，更不能降级。restricted 网络探测失败不必禁用 share/unshare；服务在准入时再次检查，因此发现既不是预留，也不是原子执行许可。

能力可附加未知 `specTypes` 条目，但不使它们成为合法 SDK 输入。DockerSpec 未实现、不声明支持；旧 v1 能力和语言发现仍描述原全局执行环境。
