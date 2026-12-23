# 文件操作

`agc fs` 通过[文件 API](/zh/guide/api/file) 读写与管理文件。`agc upload` 和 `agc download` 以流式方式传输文件，适合二进制或大文件。

所有远端路径都是服务端**自己文件系统**上的绝对路径，且必须落在它允许的目录内。`agc fs dirs` 会列出这些目录：

```bash
agc fs dirs
```

下文示例里的 `/workspace` 只是个占位，请替换成你的服务端上 `agc fs dirs` 报出的目录 —— 允许哪些目录是配置决定的，不是固定路径。

::: warning Docker 模式下分清宿主机路径与容器路径
文件服务运行在宿主机上：`agc fs`、`upload`、`download` 读写的始终是**宿主机路径**。Docker 模式下 `agc run` / `agc code` 在容器内执行，命令看到的是容器里的路径。

默认把宿主机 `/home/agentcomputer/workspace` 挂载到容器内的**相同路径**，因此同一个路径两边通用：

```bash
agc upload ./x.sh /home/agentcomputer/workspace/x.sh
agc run 'bash /home/agentcomputer/workspace/x.sh'
```

建议保持这种同路径映射，不要随意改动：两边路径不一致时，每个路径都得自己换算；目录没挂进容器时，上传的文件对所有命令都不可见，而且不会有任何警告。详见[执行模式](/zh/guide/config/execution)。
:::

::: tip 与其相信某个默认值，不如查一下你自己的服务端
```bash
agc fs dirs                                # 服务端允许的宿主机目录
agc fs write /workspace/.agc-probe ok
agc run 'cat /workspace/.agc-probe'        # 打印出 ok？那就不需要换算
```

如果命令读不到，说明这个目录在容器内是另一个路径，或者压根没挂进去 —— 由服务端实际生效的 `docker_execution.volumes` 决定。而在 `local` 与 `local-restricted` 模式下，从头到尾只有一个路径。
:::

## 该用哪一个

文件 API 把内容装在 JSON 请求里，所以这个选择很关键：

| 需求 | 用 |
| --- | --- |
| 读文本文件 | `agc fs cat` |
| 读大文件或二进制文件 | `agc download` |
| 写短文本文件 | `agc fs write` |
| 写大文件或二进制文件 | `agc upload` |
| 在服务端复制、移动、删除 | `agc fs cp`、`mv`、`rm` |
| 查看情况 | `agc fs ls`、`tree`、`stat`、`find`、`grep` |

`agc upload` 与 `agc download` 是流式的，其体积上限取决于服务端接受多大，而不是请求体能装多少。

## 读取

```bash
agc fs cat /workspace/notes.txt
agc fs cat /workspace/logo.png > logo.png
```

文本文件按文本返回。二进制文件以 base64 返回，写出前会先解码，因此重定向输出得到的是逐字节一致的文件。

一次往返读多个文件：

```bash
agc fs read-multi /workspace/a.txt /workspace/b.txt
```

每个文件前会有一行 `==> path <==` 头。某个文件读不了不会影响其他文件 —— 它的头部会带上原因，同时命令以非零码退出，脚本仍然能发现问题。

::: tip 内联读取有上限
服务端限制内联返回的体积。大文件请用 `agc download`，它会流式写到磁盘。
:::

## 写入

```bash
agc fs write /workspace/notes.txt 'hello'
agc fs write /workspace/notes.txt --file ./local.txt
date | agc fs write /workspace/stamp.txt --append
```

内容来源与 [`agc run`](/zh/guide/cli/exec#三种输入方式) 相同：内联、`--file`、stdin。缺失的父目录会被创建。`--append` 表示追加而不是覆盖。

原地修改：

```bash
agc fs modify /workspace/app.conf --find 'debug=true' --replace 'debug=false'
agc fs modify /workspace/app.py --find 'v[0-9]+' --replace 'v2' --regex
agc fs modify /workspace/notes.txt --find 'TODO ' --replace '' --first
```

默认替换所有出现，`--first` 只替换第一处。加 `--regex` 时，模式是 Go 正则表达式；`--replace` 中的 `$1` 等捕获组引用仅在全部替换（默认）时展开。使用 `--first` 时替换内容按字面插入，`$1` 也不例外。`--replace` 为空表示删除匹配到的文本。一次都没匹配上时 `agc` 会说出来 —— 这几乎总是意味着模式写错了，而不是文件本来就已经是对的：

```plain
warning: /workspace/app.conf: nothing matched "debug=true"
```

## 查看

```bash
agc fs ls /workspace
agc fs stat /workspace/data.csv
agc fs tree /workspace --depth 10
agc fs find /workspace '*.log'
agc fs grep /workspace 'TODO'
```

- **`ls`** 列出一个目录：每行是类型、大小、名称。
- **`stat`** 给出某个路径的类型、大小、权限、MIME 类型与时间戳。
- **`tree`** 遍历目录并按深度缩进打印其内容，目录带尾部斜杠。
- **`find`** 用 glob 模式匹配条目*名称*。
- **`grep`** 在文件*内容*里搜索字面子串，按 `path:line:text` 打印。

```bash
agc fs grep /workspace 'panic(' --depth 3 --max-results 50
```

`grep` 默认遍历整棵树，除非用 `--depth` 限制；它会跳过大到无法扫描的文件，并且默认最多返回 1000 条匹配，除非用 `--max-results` 调整。

::: warning tree 用来查看，不适合做清单
不给 `--depth` 时服务端只走三层，不给 `--follow-symlinks` 时会略过符号链接。两者都不会在输出里说明，所以很深的树可能看起来是完整的，其实不是。复制目录时，`agc download -r` 一个目录一个目录地走，不受 `tree` 的深度上限限制，但符号链接策略、传输错误和遍历期间的文件变化仍可能造成遗漏；它不保证提供完整清单。
:::

## 管理

```bash
agc fs mkdir /workspace/build
agc fs cp /workspace/a.txt /workspace/b.txt
agc fs mv /workspace/draft.md /workspace/final.md
agc fs rm /workspace/old.log
agc fs rm /workspace/build --recursive
```

`cp` 与 `mv` 在服务端自己的文件系统内完成 —— 数据不会先到本机再回去。`mkdir` 会创建缺失的父目录，目录已存在也不算错误。

`rm` 删除文件时不需要 `--recursive`。所有目录（包括空目录）都必须显式给出 `--recursive`，服务端不会替你推断删除目录树的意图。

## agc upload

```bash
agc upload <local> <remote> [flags]
```

`<remote>` 是服务端自己文件系统上的绝对路径 —— Docker 模式下指宿主机路径，而不是容器内路径。

```bash
agc upload ./data.csv /workspace/data.csv
agc upload ./data.csv /workspace/          # 上传为 /workspace/data.csv
agc upload ./x.sh /workspace/x.sh          # docker：卷映射的宿主机一侧，不是容器内路径
tar cf - ./src | agc upload - /workspace/src.tar
```

文件是流式上传的，所以这是传输二进制文件、或者传输大到 `agc fs write` 会拒绝的内容的方式。

如果远端路径是一个已存在的目录，文件会以本地名字上传到该目录内。本地路径为 `-` 表示读 stdin，此时远端路径必须写明要创建的文件名。

### 目录

```bash
agc upload -r ./src /workspace           # /workspace 必须已存在
```

服务端没有归档端点，因此递归上传是一个文件一次请求。加 `--verbose` 可以看到进度。空目录会被显式创建；其余目录都是里面的文件上传时顺带建出来的。

目标路径的规则与单文件一致：已存在的远端目录会*以本地目录名*接收它，不存在的远端路径本身成为该目录。

```bash
agc upload -r ./src /workspace/src        # /workspace/src 不存在 -> /workspace/src/...
agc upload -r ./src /workspace            # /workspace 已存在     -> /workspace/src/...
```

重复调用时，推荐固定使用 `/workspace` 这类已存在的父目录。第一行在 `/workspace/src` 已存在后再次执行，会写入 `/workspace/src/src`。每次调用都会重新复制文件，可能覆盖已有文件，不是断点续传或同步操作。

## agc download

```bash
agc download <remote> <local> [flags]
```

`<remote>` 是服务端自己文件系统上的绝对路径 —— Docker 模式下指宿主机路径，因此容器写下的文件，要用卷映射回去的那个宿主机路径来取。

```bash
agc download /workspace/report.pdf ./report.pdf
agc download /workspace/report.pdf .
agc download /workspace/out/build.log .      # docker：宿主机一侧，即使文件是容器写的
agc download /workspace/log.txt - | tail -20
```

文件是流式写到磁盘的，从不整体驻留内存，因此它是取回大到 `agc fs cat` 装不下的输出的方式。下载先写到目标目录里的临时文件，再改名到位，所以中断的下载不会在正式位置留下一个半截文件。

如果本地路径是一个已存在的目录，文件会以远端名字写进该目录。本地路径为 `-` 表示写到 stdout。

### 目录

```bash
agc download -r /workspace/results .
agc download -r /workspace/results . --follow-symlinks
```

本地目标目录已存在时，会在其下追加远端目录的 basename；目标不存在时，目标路径本身成为该目录。固定使用 `.` 这类已存在的父目录，可让重复调用始终写入 `./results`，避免 `./results` 已存在后再嵌套出 `results/results`。每次调用都重新复制文件，可能覆盖已有文件，不会断点续传或同步。

递归下载一个目录一个目录地走，不使用有深度上限的 `tree` 端点。但这不保证完整性：符号链接策略、错误或遍历期间的文件变化仍可能造成遗漏。

默认跳过所有符号链接条目。只有给出 `--follow-symlinks` 才会解引用并复制文件或目录目标，而不是重建链接；已遍历的目录目标会被跳过并报告，以避免循环和重复遍历。套接字、设备、FIFO 等特殊文件会尝试走普通下载路径，可能失败或阻塞，不能保证总会跳过。

传输中途失败时，`agc` 只报告已完成传输的数量和字节数。这些统计不提供检查点或自动续传；重试仍会重新复制文件：

```plain
warning: transferred 12 file(s) and 3 directory(ies), 481920 bytes, before stopping
```

## 常见组合

在服务端跑一件事，再把结果取回来：

```bash
agc run 'cd /workspace && ./analyse.py > report.csv'
agc download /workspace/report.csv ./report.csv
```

送上项目、构建、取回产物（`/workspace` 须已存在）：

```bash
agc upload -r ./src /workspace
agc run 'cd /workspace/src && make'
agc download /workspace/src/build/app .
```

重复调用仍使用同一目标，但会重新复制、可能覆盖文件，不是增量同步或断点续传。

不下载整份日志也能看：

```bash
agc download /workspace/service.log - | tail -50
```

找出所有还写着旧主机名的配置文件：

```bash
agc fs grep /workspace 'old-host.internal'
```
