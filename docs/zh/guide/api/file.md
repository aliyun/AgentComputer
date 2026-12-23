# 文件 API

文件端点把[文件系统 MCP 工具](/zh/guide/tools#文件系统工具)的能力以 HTTP 形式提供给非 MCP 客户端，并额外提供流式上传与下载。

请求的路径名称和符号链接解析后的目标都会按 [`filesystem.allowed_directories`](/zh/guide/config/integrations#filesystem) 校验。这是路径层面的校验，不提供抵抗并发符号链接替换的保障，也不构成硬链接的 inode 隔离边界。路径是服务端文件系统上的绝对路径 —— Docker 模式下指宿主路径（`/home/agentcomputer/workspace/out.csv`），而不是容器内路径（`/workspace/out.csv`）。

与 MCP 工具不同，这些端点不受 MCP 工具页开关（`disabled_tools`）的影响：那处开关约束的是 agent 能用什么，而 API 调用方已经凭 token 获得信任。当 `filesystem.enabled` 为 `false` 或没有配置允许目录时，通过认证的文件端点请求返回 `503`。

## 端点

| 端点 | 用途 |
| --- | --- |
| `POST /api/v1/file/read_file` | 读取文件，可整读或按行区间读 |
| `POST /api/v1/file/read_multiple_files` | 单次最多批量读取 50 个文件 |
| `POST /api/v1/file/write_file` | 创建、覆盖或追加写入文件 |
| `POST /api/v1/file/modify_file` | 查找并替换文件中的文本 |
| `POST /api/v1/file/delete_file` | 删除文件或目录 |
| `POST /api/v1/file/copy_file` | 复制文件或目录 |
| `POST /api/v1/file/move_file` | 移动或重命名文件或目录 |
| `POST /api/v1/file/list_directory` | 列出目录的直接子项 |
| `POST /api/v1/file/create_directory` | 创建目录，包含缺失的父目录 |
| `POST /api/v1/file/tree` | 以嵌套树形结构遍历目录 |
| `POST /api/v1/file/get_file_info` | 读取元数据：大小、权限、MIME 类型、时间戳 |
| `POST /api/v1/file/search_files` | 按 glob 匹配文件名查找 |
| `POST /api/v1/file/search_within_files` | 在文件内容中搜索子串 |
| `POST /api/v1/file/list_allowed_directories` | 列出允许访问的目录 |
| `POST /api/v1/file/upload` | 流式上传文件，`multipart/form-data` |
| `GET /api/v1/file/download` | 流式下载文件 |

## 响应封装

文件处理器的 JSON 响应使用以下封装；成功的 `download` 则流式返回原始字节。鉴权失败（`401`，`{"error":"unauthorized"}`）和框架路由错误不使用此封装。普通文件操作的 HTTP 状态码与 `success` 表示结果，`message` 描述失败原因。

```json
{
  "success": true,
  "message": "",
  "data": { "...": "各端点各自的载荷" }
}
```

`read_multiple_files` 的单项失败记录在 `data.files` 中，响应仍为 HTTP `200`，外层仍为 `success: true`。必须检查每项的 `error` 与 `error_type`，不能仅凭外层状态判定所有文件都读取成功。

整个操作失败时，`data` 描述原因：

```json
{
  "success": false,
  "message": "read /home/agentcomputer/workspace/missing.txt: no such file or directory",
  "data": {
    "error_type": "not_found",
    "errno_name": "ENOENT",
    "path": "/home/agentcomputer/workspace/missing.txt"
  }
}
```

`error_type` 是稳定的分类，适合用来做分支判断；`errno_name` 在底层确实是系统调用失败时给出精确原因。`retryable: true` 表示可能是暂时性失败（如磁盘写满），不保证可安全重放请求：追加等写操作可能已部分成功，重试前应先核实已产生的影响。

| `error_type` | 状态码 | 含义 |
| --- | --- | --- |
| `invalid_argument` | 400 | 参数缺失或不合法 |
| `decode_error` | 400 | 内容不是合法 base64，或文件不是合法 UTF-8 |
| `permission_denied` | 403 | 路径在允许目录之外，或系统拒绝访问 |
| `not_found` | 404 | 路径不存在 |
| `already_exists` | 409 | 路径已存在且构成冲突 |
| `is_a_directory` | 409 | 该操作需要一个文件 |
| `not_a_directory` | 409 | 该操作需要一个目录 |
| `too_large` | 413 | 超出读取或上传上限 |
| `io_error` | 500 | 文件系统报告的其他错误 |

## 读写

`read_file` 接受 `path`，以及可选的 `encoding`（`utf-8` 或 `base64`，不传则按文件类型自动选择）、`start_line`（从 0 开始）和 `end_line`（不含）。

```bash
curl -X POST http://<server-ip>:8080/api/v1/file/read_file \
  -H "Authorization: <your-token>" \
  -H "Content-Type: application/json" \
  -d '{"path": "/home/agentcomputer/workspace/notes.txt", "start_line": 0, "end_line": 20}'
```

```json
{
  "success": true,
  "message": "",
  "data": {
    "path": "/home/agentcomputer/workspace/notes.txt",
    "content": "first line\nsecond line",
    "encoding": "utf-8",
    "mime_type": "text/plain; charset=utf-8",
    "size": 4096,
    "line_count": 2,
    "partial": true
  }
}
```

整文件文本读取上限 5MB，base64 读取上限 1MB；超出时改用行区间读取或 `download`。

`write_file` 接受 `path` 与 `content`，以及可选的 `encoding`、`append`、`leading_newline`、`trailing_newline`。缺失的父目录会自动创建。

```bash
curl -X POST http://<server-ip>:8080/api/v1/file/write_file \
  -H "Authorization: <your-token>" \
  -H "Content-Type: application/json" \
  -d '{"path": "/home/agentcomputer/workspace/out/report.md", "content": "# Report\n"}'
```

```json
{
  "success": true,
  "message": "",
  "data": {
    "path": "/home/agentcomputer/workspace/out/report.md",
    "bytes_written": 9,
    "size": 9,
    "created": true
  }
}
```

## 上传

`POST /api/v1/file/upload` 接受 `multipart/form-data` 请求体，其中必须有一个 `file` part。目标路径来自 `path` 查询参数，或者来自排在 file part **之前**的 `path` 表单字段 —— 请求体是直接流式落盘而非先缓冲的，排在 file 之后的字段就来不及了。

当 `path` 指向一个已存在的目录时，上传的文件会以自身的文件名落在该目录下。

```bash
curl -X POST "http://<server-ip>:8080/api/v1/file/upload?path=/home/agentcomputer/workspace/data/input.csv" \
  -H "Authorization: <your-token>" \
  -F "file=@./input.csv"
```

```json
{
  "success": true,
  "message": "",
  "data": {
    "path": "/home/agentcomputer/workspace/data/input.csv",
    "bytes_written": 20480,
    "size": 20480,
    "created": true
  }
}
```

上传先流式写入目标目录中的临时文件，成功后才重命名到目标位置。超过 [`filesystem.max_upload_size`](/zh/guide/config/integrations#filesystem) 的上传返回 `413`。失败时清理临时文件；已有目标文件保留旧内容，不会被清空或部分覆盖。

## 下载

`GET /api/v1/file/download?path=<绝对路径>` 流式返回原始字节，`Content-Type` 来自 MIME 探测，并带上 `Content-Length` 与 `Content-Disposition: attachment`。没有大小限制 —— 全程不把文件读进内存。

```bash
curl -OJ "http://<server-ip>:8080/api/v1/file/download?path=/home/agentcomputer/workspace/out/report.pdf" \
  -H "Authorization: <your-token>"
```

首字节发出之前的失败会返回 JSON 封装；一旦开始传输就无法再改报状态。

## 搜索

`search_files` 按 glob 匹配文件名，`search_within_files` 则读取文件内容。

```bash
curl -X POST http://<server-ip>:8080/api/v1/file/search_within_files \
  -H "Authorization: <your-token>" \
  -H "Content-Type: application/json" \
  -d '{"path": "/home/agentcomputer/workspace", "substring": "TODO", "max_results": 50}'
```

```json
{
  "success": true,
  "message": "",
  "data": {
    "path": "/home/agentcomputer/workspace",
    "substring": "TODO",
    "matches": [
      { "path": "/home/agentcomputer/workspace/main.go", "line": 42, "text": "// TODO: handle retries" }
    ],
    "truncated": false
  }
}
```

二进制文件和超过 10MB 的文件会被跳过。`truncated: true` 表示结果可能不完整：达到 `max_results`（即使总共恰好只有这么多匹配）或扫描出错都可能将它置为 true，并不证明还有更多匹配。可选的 `depth` 用于限制遍历深度。
