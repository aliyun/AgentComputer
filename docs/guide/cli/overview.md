# CLI Overview

`agc` is the command line client for a remote Agent Computer server. It runs shell commands and code, and manages files in the directories the server allows — everything the [REST API](/guide/api/overview) exposes, without writing a single `curl`.

```bash
agc run 'ls -la /workspace'
agc code -l python 'print(sum(range(10)))'
agc upload ./data.csv /workspace/data.csv
```

The client is a single static binary with no runtime dependencies. It talks to the server over HTTP, so it runs anywhere — your laptop, a CI job, a container.

## Secrets

Use [agc secrets](/guide/cli/secrets) to create/list/get/update/delete instance credentials. Values are write-only; metadata reads never reveal them. [Execution](/guide/cli/exec#secret-references) uses repeatable `--secret ENV_NAME=stored-name`, not `--env NAME` (which reads a local value). The CLI requires the corresponding Secrets capability before sending references. Writes and executions are not automatically retried; write 5xx/timeouts may be outcome-unknown. Injected programs can read values and output/files are not scrubbed. See [best practices](/guide/secrets#best-practices).

## Install

There is one binary per platform. Pick your tab and copy the lines — nothing to fill in:

::: code-group

```bash [macOS · Apple silicon]
curl -fLO https://agent-computer.oss-cn-hangzhou.aliyuncs.com/cli/agc-darwin-arm64
sudo install -m 755 agc-darwin-arm64 /usr/local/bin/agc
agc version
```

```bash [macOS · Intel]
curl -fLO https://agent-computer.oss-cn-hangzhou.aliyuncs.com/cli/agc-darwin-amd64
sudo install -m 755 agc-darwin-amd64 /usr/local/bin/agc
agc version
```

```bash [Linux · x86_64]
curl -fLO https://agent-computer.oss-cn-hangzhou.aliyuncs.com/cli/agc-linux-amd64
sudo install -m 755 agc-linux-amd64 /usr/local/bin/agc
agc version
```

```bash [Linux · arm64]
curl -fLO https://agent-computer.oss-cn-hangzhou.aliyuncs.com/cli/agc-linux-arm64
sudo install -m 755 agc-linux-arm64 /usr/local/bin/agc
agc version
```

```powershell [Windows · x64]
New-Item -ItemType Directory -Force "$env:LOCALAPPDATA\agc" | Out-Null
Invoke-WebRequest https://agent-computer.oss-cn-hangzhou.aliyuncs.com/cli/agc-windows-amd64.exe -OutFile "$env:LOCALAPPDATA\agc\agc.exe"
& "$env:LOCALAPPDATA\agc\agc.exe" version
```

```powershell [Windows · arm64]
New-Item -ItemType Directory -Force "$env:LOCALAPPDATA\agc" | Out-Null
Invoke-WebRequest https://agent-computer.oss-cn-hangzhou.aliyuncs.com/cli/agc-windows-arm64.exe -OutFile "$env:LOCALAPPDATA\agc\agc.exe"
& "$env:LOCALAPPDATA\agc\agc.exe" version
```

:::

`uname -m` names your architecture if you are unsure: `arm64` on Apple silicon, `x86_64` on Intel and on most Linux servers. The Windows lines install into `%LOCALAPPDATA%\agc`; add that directory to your `PATH` to call the client as plain `agc`.

Or download a build straight from the browser:

| OS | amd64 | arm64 |
| --- | --- | --- |
| macOS | [`agc-darwin-amd64`](https://agent-computer.oss-cn-hangzhou.aliyuncs.com/cli/agc-darwin-amd64) | [`agc-darwin-arm64`](https://agent-computer.oss-cn-hangzhou.aliyuncs.com/cli/agc-darwin-arm64) |
| Linux | [`agc-linux-amd64`](https://agent-computer.oss-cn-hangzhou.aliyuncs.com/cli/agc-linux-amd64) | [`agc-linux-arm64`](https://agent-computer.oss-cn-hangzhou.aliyuncs.com/cli/agc-linux-arm64) |
| Windows | [`agc-windows-amd64.exe`](https://agent-computer.oss-cn-hangzhou.aliyuncs.com/cli/agc-windows-amd64.exe) | [`agc-windows-arm64.exe`](https://agent-computer.oss-cn-hangzhou.aliyuncs.com/cli/agc-windows-arm64.exe) |

## Connect

A server address and a token are all `agc` needs. Pass them on the call:

```bash
agc --server http://computer.example:8080 --token-file /etc/agentcomputer/token health
```

Or export them once, which is what most people want:

```bash
export AGENT_COMPUTER_URL=http://computer.example:8080
export AGENT_COMPUTER_TOKEN=$(cat ./agentcomputer.token)
agc health
```

`agc` writes nothing to disk — there is no configuration file and no saved token. Put the two exports in your shell profile to keep them across sessions, or leave the token in a file and point `--token-file` at it. Prefer either over `--token`, whose value is visible to anyone who can run `ps` and lands in your shell history.

::: tip Where the token comes from
The server writes it to the path named by `auth.token_path`, `/etc/agentcomputer/token` by default. Read it there with `cat /etc/agentcomputer/token`.
:::

::: warning The connection is plain HTTP
The server speaks HTTP, not HTTPS, so the token is sent unencrypted and anyone on the path can read it. Reach the server over a network you trust — a private network, a VPN, or an SSH tunnel — rather than across the public internet.
:::

### Precedence

Each call resolves the server and token from the first source that has one:

1. `--server` / `--token` / `--token-file`
2. `AGENT_COMPUTER_URL` / `AGENT_COMPUTER_TOKEN`

So a one-off call against a second server overrides the exported default without unsetting it:

```bash
agc --server http://staging:8080 --token-file ./staging.token health
```

And a CI job hands the token over as a mounted file, so it never appears in the environment of every child process:

```bash
export AGENT_COMPUTER_URL=http://computer.example:8080
agc --token-file /run/secrets/agentcomputer run './ci/build.sh'
```

### Check the connection

```bash
agc health
```

It probes twice: an unauthenticated request that says whether the server is reachable at all, then an authenticated one that says whether the token is accepted and which execution mode the server runs in. It exits non-zero when either fails, so a script can use it as a gate.

```bash
agc health || { echo 'Agent Computer is not available' >&2; exit 1; }
```

## Commands

| Command | Purpose |
| --- | --- |
| [`agc run`](/guide/cli/exec#agc-run) | Run a shell command |
| [`agc code`](/guide/cli/exec#agc-code) | Run source code in a supported language |
| [`agc fs`](/guide/cli/files#reading) | Read, write, search and manage files |
| [`agc upload`](/guide/cli/files#agc-upload) / [`agc download`](/guide/cli/files#agc-download) | Transfer files and directories |
| [`agc languages`](/guide/api/languages) | Read the current environment’s language detection result |
| `agc health` | Check reachability and the token |
| [`agc completion`](#shell-completion) | Install or print the shell completion script |
| `agc version` | Print the version |

Every command takes `--help`, and the help is the authoritative reference for its flags.

## Global flags

| Flag | Effect |
| --- | --- |
| `-s, --server` | Server address (env `AGENT_COMPUTER_URL`) |
| `-t, --token` | Bearer token (env `AGENT_COMPUTER_TOKEN`) |
| `--token-file` | Read the token from a file |
| `-o, --output` | `text` (default) or `json` |
| `--request-timeout` | Deadline for a single request |
| `-q, --quiet` | Suppress warnings and notices |
| `-v, --verbose` | Report what `agc` is doing on stderr |
| `--no-color` | Disable coloured output |

### Text and JSON

The default output is meant for a person: bare values, no envelope. `-o json` returns the server's own response shape instead, for a script:

```bash
agc fs stat /workspace/data.csv -o json | jq .size
agc run 'df -h' -o json | jq -r .stdout
```

### Streams

Results go to stdout. Warnings, notices and a remote command's own stderr go to stderr, so a redirect captures the result and nothing else:

```bash
agc fs cat /workspace/logo.png > logo.png     # the file, and only the file
```

`--verbose` writes to stderr as well, which makes it safe to leave on in a pipeline.

## Exit codes

| Code | Meaning |
| --- | --- |
| `0` | Success |
| _n_ | A remote command exited _n_ — `agc run 'exit 3'` exits 3 |
| `255` | `agc` itself failed: unreachable server, rejected token, bad arguments |

A remote command that exits 255 cannot be told apart from an `agc` failure by its code alone; the message on stderr distinguishes them. Passing the remote code through is what makes `agc` usable in a script:

```bash
if agc run 'test -f /workspace/build/app'; then
  echo 'already built'
fi
```

## Shell completion

Completion covers subcommands, flags, language names, and **remote paths** — `agc` asks the server what is in a directory as you type it.

Ask which shell to set up, then install it:

```bash
agc completion                 # lists the shells, marking the one recommended here
agc completion --install       # installs for that shell
agc completion zsh --install   # or name one yourself
```

The recommendation comes from `$SHELL` where that is set, and from the platform otherwise, and `agc` says which of the two it used so you can disagree with it.

| Shell | Installed to | Loaded by |
| --- | --- | --- |
| bash | `~/.local/share/bash-completion/completions/agc` | bash-completion 2.8 and newer, on its own |
| zsh | `~/.zsh/completions/_agc` | an `fpath` line in `~/.zshrc` |
| fish | `~/.config/fish/completions/agc.fish` | fish, on its own |
| powershell | `~/Documents/PowerShell/Completions/agc.ps1` | a `.` line in `$PROFILE` |

`--install` writes only under your home directory, so it never needs `sudo`, and it never edits `.bashrc`, `.zshrc` or your PowerShell profile. Where a line is needed in one of those, `agc` prints it for you to paste. `XDG_DATA_HOME` and `XDG_CONFIG_HOME` are honoured; on macOS and Linux, `pwsh` keeps its profile under `~/.config/powershell`, and the script goes there instead.

Without `--install` the script goes to stdout, which is what a system-wide install or a one-session try-out needs:

```bash
agc completion bash | sudo tee /etc/bash_completion.d/agc
source <(agc completion zsh)
```

Remote path completion needs a reachable server and a valid token, and gives up after two seconds so a slow link cannot hang the line you are editing.

## Paths are the server's

Every remote path is an absolute path **on the server**, inside one of its allowed directories:

```bash
agc fs dirs
```

File commands have no remote working-directory context, so a relative path is refused rather than resolved against something you cannot see.

::: warning Docker mode
In Docker mode the file commands operate on the host paths the server sees, while `agc run` and `agc code` execute inside a container and see the paths its volumes map to. The two are not the same namespace unless the volume mapping makes them so. See [Execution Modes](/guide/config/execution).
:::
