# File API

The file endpoints expose the same operations as the [filesystem MCP tools](/guide/tools#filesystem-tools), for clients that speak HTTP rather than MCP, plus streaming upload and download.

Requested path names and resolved symlink targets are checked against [`filesystem.allowed_directories`](/guide/config/integrations#filesystem). These path-based checks do not provide race-resistant handling of concurrent symlink replacement or inode isolation for hardlinks. Paths are absolute paths on the server's filesystem — in Docker mode that is the host path (`/home/agentcomputer/workspace/out.csv`), not the container path (`/workspace/out.csv`).

Unlike the MCP tools, these endpoints are not affected by the MCP Tools page switches (`disabled_tools`): those shape what an agent may reach for, while an API client is already trusted by its token. When `filesystem.enabled` is `false` or no directory is allowed, authenticated requests to the file endpoints return `503`.

## Endpoints

| Endpoint | Purpose |
| --- | --- |
| `POST /api/v1/file/read_file` | Read a file, whole or by line range |
| `POST /api/v1/file/read_multiple_files` | Read up to 50 files in one call |
| `POST /api/v1/file/write_file` | Create, overwrite or append to a file |
| `POST /api/v1/file/modify_file` | Find and replace text in a file |
| `POST /api/v1/file/delete_file` | Delete a file or directory |
| `POST /api/v1/file/copy_file` | Copy a file or directory |
| `POST /api/v1/file/move_file` | Move or rename a file or directory |
| `POST /api/v1/file/list_directory` | List the immediate children of a directory |
| `POST /api/v1/file/create_directory` | Create a directory, parents included |
| `POST /api/v1/file/tree` | Walk a directory into a nested tree |
| `POST /api/v1/file/get_file_info` | Read metadata: size, permissions, MIME type, timestamps |
| `POST /api/v1/file/search_files` | Find files whose name matches a glob |
| `POST /api/v1/file/search_within_files` | Search file contents for a substring |
| `POST /api/v1/file/list_allowed_directories` | List the directories access is confined to |
| `POST /api/v1/file/upload` | Stream a file in, `multipart/form-data` |
| `GET /api/v1/file/download` | Stream a file out |

## Response envelope

File handlers use the following envelope for JSON responses; a successful `download` streams raw bytes instead. Authentication failures (`401`, `{"error":"unauthorized"}`) and framework routing errors do not use this envelope. For ordinary file operations, the HTTP status and `success` indicate the outcome, with `message` describing a failure.

```json
{
  "success": true,
  "message": "",
  "data": { "...": "per-endpoint payload" }
}
```

`read_multiple_files` reports per-file failures within `data.files`: the response still has HTTP `200` and outer `success: true`. Check each entry's `error` and `error_type` rather than treating the outer status as proof that every file was read.

When the whole operation fails, `data` describes the cause instead:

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

`error_type` is the stable value to branch on; `errno_name` narrows it to the exact syscall cause when there was one. A `retryable: true` field marks a potentially transient failure, such as a full disk. It does not guarantee safe replay: writes such as append may already have partially succeeded, so check their effects before retrying.

| `error_type` | Status | Meaning |
| --- | --- | --- |
| `invalid_argument` | 400 | A missing or malformed argument |
| `decode_error` | 400 | Content is not valid base64, or a file is not valid UTF-8 |
| `permission_denied` | 403 | The path is outside the allowed directories, or the OS refused |
| `not_found` | 404 | The path does not exist |
| `already_exists` | 409 | The path exists and is in the way |
| `is_a_directory` | 409 | The operation needs a file |
| `not_a_directory` | 409 | The operation needs a directory |
| `too_large` | 413 | Over the read or upload limit |
| `io_error` | 500 | Anything else the filesystem reported |

## Reading and writing

`read_file` takes `path`, and optionally `encoding` (`utf-8` or `base64`; omitted picks by file type), `start_line` (0-based) and `end_line` (exclusive).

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

A whole-file text read is capped at 5MB and a base64 read at 1MB; past that, read a line range or use `download`.

`write_file` takes `path` and `content`, plus optional `encoding`, `append`, `leading_newline` and `trailing_newline`. Parent directories are created as needed.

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

## Upload

`POST /api/v1/file/upload` takes a `multipart/form-data` body with a `file` part. The destination comes from the `path` query parameter, or from a `path` form field sent **before** the file part — the body is streamed straight to disk rather than buffered, so a field that arrives after the file is too late.

When `path` names an existing directory, the uploaded file keeps its own name inside it.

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

Uploads stream to a temporary file in the destination directory and are renamed into place only after success. An upload over [`filesystem.max_upload_size`](/guide/config/integrations#filesystem) is rejected with `413`. On failure the temporary file is cleaned up, and any existing destination retains its old contents rather than being truncated or partially overwritten.

## Download

`GET /api/v1/file/download?path=<absolute-path>` streams the raw bytes, with `Content-Type` from MIME sniffing, `Content-Length`, and `Content-Disposition: attachment`. There is no size limit — it never holds the file in memory.

```bash
curl -OJ "http://<server-ip>:8080/api/v1/file/download?path=/home/agentcomputer/workspace/out/report.pdf" \
  -H "Authorization: <your-token>"
```

Failures before the first byte return the JSON envelope; nothing can be reported once the stream has started.

## Searching

`search_files` matches a glob against file names, `search_within_files` reads the files themselves.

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

Binary files and files over 10MB are skipped. `truncated: true` means the result may be incomplete: reaching `max_results` (even with exactly that many matches) or a scanning error can set it. It does not prove that more matches exist. Optional `depth` bounds how deep the walk goes.
