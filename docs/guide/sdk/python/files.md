# Files

`computer.files` reads, writes, searches and transfers files on the server. It wraps the [File API](/guide/api/file), with the same rules and limits.

## Paths belong to the server host

Every remote path is an absolute path **on the server host** and must fall inside the server's allow-list:

```python
print(computer.files.allowed_directories())
```

Pass remote paths as `str` or `PurePosixPath`. A local `pathlib.Path` is accepted only where a method names a local file: the local side of `upload` and `download`. There is no remote current directory, so relative remote paths are refused.

::: warning Docker mode
In Docker mode, `computer.files` works on host paths, while `computer.shell` and `computer.code` run inside the Computer's container and see volume-mapped container paths. They are only the same namespace where a volume mapping makes them so. The SDK never guesses the mapping. See [Execution Modes](/guide/config/execution).
:::

## Read

```python
text = computer.files.read_text("/workspace/notes.md")
data = computer.files.read_bytes("/workspace/logo.png")
lines = computer.files.read_text("/workspace/app.log", start_line=100, end_line=200)
```

- `read_text` decodes strictly as UTF-8 and raises rather than replacing bad bytes.
- `read_bytes` fetches base64 and is subject to the server's read limit, 1 MiB by default. Use [`download`](#download) for larger files.
- `start_line` / `end_line` are 0-based and the end is exclusive; `end_line=0` reads to the end.
- `read(path, encoding=None)` returns the full `FileContent` (`content`, `encoding`, `mime_type`, `size`, `line_count`, `partial`) and lets the server pick the encoding. Call `.as_text()` or `.as_bytes()` on it.

Read several files in one request. Order is preserved and each entry carries its own error:

```python
for entry in computer.files.read_many(["/workspace/a.txt", "/workspace/b.txt"]):
    print(entry.path, entry.content if entry.ok else entry.error_type)
```

## Write and edit

```python
computer.files.write("/workspace/notes.md", "hello\n")
computer.files.write("/workspace/notes.md", "more", append=True, leading_newline=True)
computer.files.write_bytes("/workspace/blob.bin", b"\x00\x01\x02")

r = computer.files.replace("/workspace/config.ini", "debug=false", "debug=true")
print(r.replacements)
```

`write` returns a `WriteResult` with `path`, `bytes_written`, `size` and `created`. An ordinary write is not an atomic publish.

`replace` matches literal text by default and replaces every occurrence. Pass `all_occurrences=False` for the first only. `regex=True` uses **Go** regular-expression syntax, not Python's `re`.

## Manage

```python
computer.files.mkdir("/workspace/out")                         # creates parents
computer.files.copy("/workspace/a.txt", "/workspace/out/a.txt")
computer.files.move("/workspace/out/a.txt", "/workspace/out/b.txt")
computer.files.delete("/workspace/out", recursive=True)        # required for any directory
```

`move` is a rename on the server. When source and destination are on different filesystems it fails instead of falling back to copy and delete.

## Inspect and search

```python
listing = computer.files.list("/workspace")
for e in listing.entries:
    print(e.type, e.size, e.name)

info = computer.files.stat("/workspace/notes.md")              # size, permissions, timestamps
tree = computer.files.tree("/workspace", depth=2)              # nested FileNode
found = computer.files.find("/workspace", "*.py")              # glob on the file name
hits = computer.files.grep("/workspace", "TODO", max_results=100)
for m in hits.matches:
    print(m.path, m.line, m.text)
```

- `find` matches a glob against the final file name, not the whole path.
- `grep` searches a literal substring. Line numbers are 1-based, `depth=0` means unlimited, and `truncated` tells you whether the server stopped at `max_results`.
- `tree` defaults to `depth=3`, does not follow symlinks unless asked, and is not a consistent snapshot.

## Upload

```python
r = computer.files.upload("./dist/app.tar.gz", "/workspace/releases/")
print(r.path)       # the actual destination
```

The local file is streamed, never loaded into memory. When the remote path is a directory, the local file name is kept. `WriteResult.path` always tells you where the file landed.

To upload from a stream instead of a file, give it a name:

```python
import io
computer.files.upload_stream(io.BytesIO(b"data"), "/workspace/in/", filename="data.bin")
```

The sync client takes a binary file object, read from its current position and never closed for you. The async client takes an async iterable of `bytes`.

## Download

`download` writes a remote file to an explicit local path:

```python
r = computer.files.download("/workspace/report.pdf", "./report.pdf")
print(r.bytes_received, r.content_type)
```

Data goes to a temporary file in the destination directory, the length is verified, and then the file is published atomically. If anything fails the temporary file is removed and an existing destination is untouched. By default an existing destination raises `FileExistsError`; pass `overwrite=True` to replace it. The server's suggested file name is never used as a local path.

To process the bytes yourself, open a stream. It must be used as a context manager, which closes the response even if you stop early:

```python
with computer.files.open_download("/workspace/big.log") as stream:
    print(stream.content_type, stream.content_length)
    for chunk in stream.iter_bytes():
        print(len(chunk))       # process each chunk here
```

With the async client, use `async with computer.files.open_download(...) as stream` and `async for chunk in stream.aiter_bytes()`.

## Timeouts and retries

Every file method accepts `request_timeout`, a per-phase network limit rather than a deadline for a whole transfer. Reads are retried when the connection cannot be established. Writes, uploads and other changes are never replayed. See [Errors](/guide/sdk/python/errors).
