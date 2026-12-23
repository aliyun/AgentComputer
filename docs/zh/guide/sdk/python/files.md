# 文件操作

`computer.files` 在服务端读写、搜索和传输文件。它封装的是[文件 API](/zh/guide/api/file)，规则与限制都相同。

## 路径属于服务端主机

所有远端路径都是**服务端主机**上的绝对路径，且必须落在服务允许的目录内：

```python
print(computer.files.allowed_directories())
```

远端路径用 `str` 或 `PurePosixPath` 传入。本地的 `pathlib.Path` 只在方法明确指本地文件的位置可用，也就是 `upload` 和 `download` 的本地一侧。没有“远端当前目录”这个概念，因此相对的远端路径会被拒绝。

::: warning Docker 模式
在 Docker 模式下，`computer.files` 操作的是主机路径，而 `computer.shell`、`computer.code` 在 Computer 的容器内执行，看到的是卷映射后的容器路径。除非卷映射让两者一致，否则它们不是同一个命名空间，SDK 也不会去猜这个映射。详见[执行模式](/zh/guide/config/execution)。
:::

## 读取

```python
text = computer.files.read_text("/workspace/notes.md")
data = computer.files.read_bytes("/workspace/logo.png")
lines = computer.files.read_text("/workspace/app.log", start_line=100, end_line=200)
```

- `read_text` 严格按 UTF-8 解码，遇到非法字节会抛错而不是替换。
- `read_bytes` 以 base64 获取，受服务端读取上限约束，默认 1 MiB。更大的文件请用 [`download`](#下载)。
- `start_line` / `end_line` 从 0 开始、左闭右开；`end_line=0` 表示读到文件末尾。
- `read(path, encoding=None)` 返回完整的 `FileContent`（`content`、`encoding`、`mime_type`、`size`、`line_count`、`partial`），由服务端选择编码，可以对它调用 `.as_text()` 或 `.as_bytes()`。

一次请求读取多个文件，顺序保持不变，每一项各自带有错误信息：

```python
for entry in computer.files.read_many(["/workspace/a.txt", "/workspace/b.txt"]):
    print(entry.path, entry.content if entry.ok else entry.error_type)
```

## 写入与编辑

```python
computer.files.write("/workspace/notes.md", "hello\n")
computer.files.write("/workspace/notes.md", "more", append=True, leading_newline=True)
computer.files.write_bytes("/workspace/blob.bin", b"\x00\x01\x02")

r = computer.files.replace("/workspace/config.ini", "debug=false", "debug=true")
print(r.replacements)
```

`write` 返回 `WriteResult`，包含 `path`、`bytes_written`、`size` 与 `created`。普通写入不是原子发布。

`replace` 默认按字面文本匹配并替换所有出现之处；只替换第一处时传 `all_occurrences=False`。`regex=True` 使用的是 **Go** 的正则语法，而不是 Python 的 `re`。

## 管理

```python
computer.files.mkdir("/workspace/out")                         # 自动创建父目录
computer.files.copy("/workspace/a.txt", "/workspace/out/a.txt")
computer.files.move("/workspace/out/a.txt", "/workspace/out/b.txt")
computer.files.delete("/workspace/out", recursive=True)        # 删除任何目录都必须带上
```

`move` 在服务端是一次重命名。源与目标位于不同文件系统时会直接失败，而不会退化为复制再删除。

## 查看与搜索

```python
listing = computer.files.list("/workspace")
for e in listing.entries:
    print(e.type, e.size, e.name)

info = computer.files.stat("/workspace/notes.md")              # 大小、权限、时间戳
tree = computer.files.tree("/workspace", depth=2)              # 嵌套的 FileNode
found = computer.files.find("/workspace", "*.py")              # 对文件名做 glob 匹配
hits = computer.files.grep("/workspace", "TODO", max_results=100)
for m in hits.matches:
    print(m.path, m.line, m.text)
```

- `find` 用 glob 匹配最后一级文件名，而不是整条路径。
- `grep` 搜索字面子串。行号从 1 开始，`depth=0` 表示不限深度，`truncated` 表示服务端是否因 `max_results` 而提前停止。
- `tree` 默认 `depth=3`，除非显式要求否则不跟随符号链接，结果也不是一致性快照。

## 上传

```python
r = computer.files.upload("./dist/app.tar.gz", "/workspace/releases/")
print(r.path)       # 实际落地的位置
```

本地文件以流式上传，不会整体读进内存。远端路径是目录时沿用本地文件名，`WriteResult.path` 总会告诉你文件实际落在哪里。

要从数据流而不是文件上传，需要给它一个文件名：

```python
import io
computer.files.upload_stream(io.BytesIO(b"data"), "/workspace/in/", filename="data.bin")
```

同步客户端接受二进制文件对象，从它的当前位置开始读，SDK 不会替你关闭它；异步客户端接受产出 `bytes` 的异步可迭代对象。

## 下载

`download` 把远端文件写到一个显式指定的本地路径：

```python
r = computer.files.download("/workspace/report.pdf", "./report.pdf")
print(r.bytes_received, r.content_type)
```

数据先写入目标目录中的临时文件，校验长度后再原子发布。任何一步失败，临时文件都会被删除，已有的目标文件保持不变。默认情况下目标已存在会抛出 `FileExistsError`，传 `overwrite=True` 则替换它。服务端建议的文件名永远不会被当作本地路径。

要自己处理字节，就打开一个流。它必须用作上下文管理器，这样即使中途停止，响应也会被关闭：

```python
with computer.files.open_download("/workspace/big.log") as stream:
    print(stream.content_type, stream.content_length)
    for chunk in stream.iter_bytes():
        print(len(chunk))       # 在这里逐块处理数据
```

异步客户端写作 `async with computer.files.open_download(...) as stream`，并用 `async for chunk in stream.aiter_bytes()`。

## 超时与重试

每个文件方法都接受 `request_timeout`，它是分阶段的网络时限，而不是整次传输的截止时间。读取类请求在无法建立连接时会重试；写入、上传以及其他修改类操作永远不会被重放。见[错误处理](/zh/guide/sdk/python/errors)。
