# Working with Files

`agc fs` reads, writes and manages files through the [File API](/guide/api/file). `agc upload` and `agc download` transfer them, streaming, for anything binary or large.

Every remote path is an absolute path on the server's **own filesystem**, inside one of its allowed directories. `agc fs dirs` lists them:

```bash
agc fs dirs
```

The examples below use `/workspace` as a stand-in. Substitute what `agc fs dirs` reports on your server — which directories are allowed is a configuration choice, not a fixed path.

::: warning In Docker mode, host paths and container paths are different things
The file service runs on the host: `agc fs`, `upload` and `download` always read and write **host paths**. In Docker mode, `agc run` / `agc code` execute inside the container, where commands see container paths.

By default, `/home/agentcomputer/workspace` on the host is mounted at the **same path** inside the container, so one path works on both sides:

```bash
agc upload ./x.sh /home/agentcomputer/workspace/x.sh
agc run 'bash /home/agentcomputer/workspace/x.sh'
```

Keep this same-path mapping rather than changing it: with different paths on the two sides you must translate every path by hand, and a directory that is not mounted into the container makes uploaded files invisible to every command, with no warning. See [Execution Modes](/guide/config/execution).
:::

::: tip Check your own server rather than trusting a default
```bash
agc fs dirs                                # the host directories the server allows
agc fs write /workspace/.agc-probe ok
agc run 'cat /workspace/.agc-probe'        # prints ok? then nothing to translate
```

If the command cannot read it, that directory sits at a different path inside the container, or is not mounted into it — `docker_execution.volumes` in the effective server settings is what decides. In `local` and `local-restricted` modes there is only ever one path.
:::

## Which to use

The file API carries content inside a JSON request, which is why the choice matters:

| Need | Use |
| --- | --- |
| Read a text file | `agc fs cat` |
| Read a large or binary file | `agc download` |
| Write a short text file | `agc fs write` |
| Write a large or binary file | `agc upload` |
| Copy, move, delete on the server | `agc fs cp`, `mv`, `rm` |
| Look around | `agc fs ls`, `tree`, `stat`, `find`, `grep` |

`agc upload` and `agc download` stream, so their size is bounded by what the server accepts rather than by what fits in a request body.

## Reading

```bash
agc fs cat /workspace/notes.txt
agc fs cat /workspace/logo.png > logo.png
```

A text file arrives as text. A binary one arrives base64-encoded and is decoded before it is written, so redirecting the output reproduces the file byte for byte.

Several files in one round trip:

```bash
agc fs read-multi /workspace/a.txt /workspace/b.txt
```

Each file is preceded by a `==> path <==` header. A file that could not be read does not fail the others — its header carries the reason, and the command exits non-zero so a script still notices.

::: tip The inline read is capped
The server bounds how much it will return inline. For a large file use `agc download`, which streams it to disk instead.
:::

## Writing

```bash
agc fs write /workspace/notes.txt 'hello'
agc fs write /workspace/notes.txt --file ./local.txt
date | agc fs write /workspace/stamp.txt --append
```

The content comes from the same three sources as [`agc run`](/guide/cli/exec#three-ways-to-supply-input): inline, `--file`, or stdin. Missing parent directories are created. `--append` adds to the file instead of replacing it.

Editing in place:

```bash
agc fs modify /workspace/app.conf --find 'debug=true' --replace 'debug=false'
agc fs modify /workspace/app.py --find 'v[0-9]+' --replace 'v2' --regex
agc fs modify /workspace/notes.txt --find 'TODO ' --replace '' --first
```

Every occurrence is replaced unless `--first` is given. With `--regex` the pattern is a Go regular expression; capture references such as `$1` in `--replace` expand only when replacing all occurrences (the default). With `--first`, the replacement is inserted literally, including `$1`. An empty `--replace` deletes the matched text. When nothing matched, `agc` says so — that almost always means the pattern was wrong rather than the file already being correct:

```plain
warning: /workspace/app.conf: nothing matched "debug=true"
```

## Looking around

```bash
agc fs ls /workspace
agc fs stat /workspace/data.csv
agc fs tree /workspace --depth 10
agc fs find /workspace '*.log'
agc fs grep /workspace 'TODO'
```

- **`ls`** lists one directory: type, size and name, one entry per line.
- **`stat`** reports type, size, permissions, MIME type and timestamps for one path.
- **`tree`** walks a directory and prints what is under it, indented by depth, directories marked with a trailing slash.
- **`find`** matches entry *names* against a glob pattern.
- **`grep`** searches *inside* files for a literal substring and prints `path:line:text`.

```bash
agc fs grep /workspace 'panic(' --depth 3 --max-results 50
```

`grep` walks the whole tree unless `--depth` says otherwise, skips files too large to scan, and returns at most 1000 matches unless `--max-results` says otherwise.

::: warning tree is for looking, not for inventory
The server walks three levels when `--depth` is not given, and leaves out symlinks unless `--follow-symlinks` is. Neither is reported in the output, so a deep tree can look complete when it is not. For copying, `agc download -r` walks a directory at a time without the `tree` depth cap, but its symlink policy, transfer errors, and changes during traversal can still leave files out; it is not a guaranteed complete inventory.
:::

## Managing

```bash
agc fs mkdir /workspace/build
agc fs cp /workspace/a.txt /workspace/b.txt
agc fs mv /workspace/draft.md /workspace/final.md
agc fs rm /workspace/old.log
agc fs rm /workspace/build --recursive
```

`cp` and `mv` operate within the server's own filesystem — the bytes never travel to this machine and back. `mkdir` creates missing parents, and an existing directory is not an error.

`rm` deletes a file without `--recursive`. Every directory, including an empty one, requires `--recursive`; the server will not infer permission to delete a directory tree.

## agc upload

```bash
agc upload <local> <remote> [flags]
```

`<remote>` is an absolute path on the server's own filesystem — in Docker mode the host path, not the container path.

```bash
agc upload ./data.csv /workspace/data.csv
agc upload ./data.csv /workspace/          # uploads as /workspace/data.csv
agc upload ./x.sh /workspace/x.sh          # docker: the host side of the volume, not the container path
tar cf - ./src | agc upload - /workspace/src.tar
```

The file is streamed, which is what makes this the way to transfer a binary file or anything large enough that `agc fs write` would refuse it.

If the remote path names an existing directory, the file is uploaded into it under its local name. A local path of `-` reads stdin, in which case the remote path must name the file to create.

### Directories

```bash
agc upload -r ./src /workspace           # /workspace must already exist
```

The server has no archive endpoint, so a recursive upload is one request per file. Run it with `--verbose` to watch the progress. Empty directories are created explicitly; anything else is created as a side effect of the files inside it.

The destination follows the same rule as a single file: an existing remote directory receives the local directory *under its own name*, and an absent one becomes the directory itself.

```bash
agc upload -r ./src /workspace/src        # /workspace/src absent  -> /workspace/src/...
agc upload -r ./src /workspace            # /workspace exists      -> /workspace/src/...
```

For repeat calls, use a fixed, existing parent such as `/workspace`. Repeating the first line once `/workspace/src` exists instead writes into `/workspace/src/src`. Every call copies files again and may overwrite existing files; it is not a resume or sync operation.

## agc download

```bash
agc download <remote> <local> [flags]
```

`<remote>` is an absolute path on the server's own filesystem — in Docker mode the host path, so a file a container wrote is fetched by the host path its volume maps back to.

```bash
agc download /workspace/report.pdf ./report.pdf
agc download /workspace/report.pdf .
agc download /workspace/out/build.log .      # docker: the host side, even for a file the container wrote
agc download /workspace/log.txt - | tail -20
```

The file is streamed to disk, never held in memory, so this is how to retrieve output too large for `agc fs cat`. It is written to a temporary file in the destination directory and renamed into place, so an interrupted download cannot leave a half-written file where the real one should be.

If the local path names an existing directory, the file is written inside it under its remote name. A local path of `-` writes to stdout.

### Directories

```bash
agc download -r /workspace/results .
agc download -r /workspace/results . --follow-symlinks
```

An existing local destination directory receives the remote directory under its basename; an absent destination becomes the directory itself. A fixed, existing parent such as `.` keeps repeat calls targeting `./results`, rather than nesting `results/results` once `./results` exists. Each call copies files again and may overwrite existing files; it does not resume or sync.

A recursive download walks one directory at a time rather than using the depth-bounded `tree` endpoint. It is not a completeness guarantee: symlink policy, errors, or changes during traversal can still leave files out.

By default, all symlink entries are skipped. With `--follow-symlinks`, file and directory targets are dereferenced and copied, not recreated as links; directory targets already visited are skipped and reported to avoid loops and duplicate traversal. Special files such as sockets, devices, or FIFOs are attempted through the ordinary download path and may fail or block; they are not guaranteed to be skipped.

When a transfer fails partway, `agc` reports completed transfer counts and bytes only. These statistics do not provide a checkpoint or automatic resume; retrying copies files again:

```plain
warning: transferred 12 file(s) and 3 directory(ies), 481920 bytes, before stopping
```

## Recipes

Run something on the server and bring the result back:

```bash
agc run 'cd /workspace && ./analyse.py > report.csv'
agc download /workspace/report.csv ./report.csv
```

Ship a project, build it, fetch the artefact (with `/workspace` already present):

```bash
agc upload -r ./src /workspace
agc run 'cd /workspace/src && make'
agc download /workspace/src/build/app .
```

This keeps the same destination on repeat calls, but copies again and may overwrite files; it is not incremental sync or resume.

Watch a log without downloading it:

```bash
agc download /workspace/service.log - | tail -50
```

Find every configuration file that still mentions the old host:

```bash
agc fs grep /workspace 'old-host.internal'
```
