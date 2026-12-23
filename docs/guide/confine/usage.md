# Basic Usage

Confine is supplied alongside Agent Computer on the server, at `/usr/local/bin/confine` by default. The examples below run in **Bash on Linux**; if your server uses a custom location, set `CONFINE` to that path instead.

## Run a command

Select existing runtime directories as read-only mounts, then run a Shell command:

```bash
CONFINE=/usr/local/bin/confine
RUNTIME=()
for p in /usr /bin /lib /lib64 /sbin; do
  if [ -e "$p" ]; then RUNTIME+=(--ro-bind "$p"); fi
done

"$CONFINE" --network unshare --timeout 30 "${RUNTIME[@]}" \
  -c 'pwd; printf "hello\n"'
```

The initial directory is `/workspace`. Scripts run with `/bin/sh`; commands, libraries and interpreter symlink targets must be included in the mounts. Mount only needed paths, not `/`, your entire home directory or all of `/etc`.

In the same Bash session, you can pass command arguments or read an existing Shell script:

```bash
"$CONFINE" --network unshare --timeout 30 "${RUNTIME[@]}" \
  -- printf '%s\n' 'two words'
"$CONFINE" --network unshare --timeout 30 "${RUNTIME[@]}" -f ./hello.sh
```

Choose one of `-c`, `-f` or a trailing command. `-f` reads Shell source; it does not run a Python file with Python.

## Keep output files

The default workdir is temporary. To retain files, use an existing, dedicated host directory:

```bash
WORKDIR=$(mktemp -d "$HOME/confine-work.XXXXXX")
"$CONFINE" --network unshare --timeout 30 "${RUNTIME[@]}" \
  --workdir "$WORKDIR" -c 'printf "result\n" > result.txt'
cat "$WORKDIR/result.txt"
```

The directory is mounted read-write at the same absolute path and is not deleted by confine. Each run writes `script.sh` there; do not share a workdir between concurrent invocations or keep your own file with that name.

## Common options

| Option | Purpose |
| --- | --- |
| `--ro-bind <absolute-path>` | Mount a host file/directory read-only; repeatable |
| `--bind <absolute-path>` | Mount a host file/directory read-write; repeatable |
| `--timeout <seconds>` | Limit execution time |
| `--network unshare` | Request network namespace isolation; default mode, may degrade if unsupported |
| `--network share` | Use the host network, without domain restrictions |
| `--dry-run` | Print the execution plan without running the command |
| `--help` | Show all CLI options |

Binds use the same absolute path inside and outside the isolated environment. A mounted parent exposes its children; `--hide` does not mask them. Normal command output goes to stdout, and errors/diagnostics go to stderr.

## Domain-controlled network access

For standalone HTTP/HTTPS access, use `--network restricted` with a local JSON policy. Save the following as `policy.json`, replacing `api.example.com` with the domain you need:

```json
{
  "version": 1,
  "defaultAction": "deny",
  "allow": [{"host": "api.example.com", "ports": [443]}],
  "deny": [],
  "denyCidrs": []
}
```

Add the server's existing CA certificate directories, then run a proxy-aware client:

```bash
CA=()
for p in /etc/ssl/certs /etc/pki; do
  if [ -e "$p" ]; then CA+=(--ro-bind "$p"); fi
done
"$CONFINE" --network restricted --network-policy @policy.json --timeout 60 \
  "${RUNTIME[@]}" "${CA[@]}" -- curl --fail --show-error https://api.example.com/
```

This permits only the listed domain and port; `deny` rules take priority. `*.example.com` matches subdomains, not `example.com` itself. With `defaultAction: "allow"`, unmatched targets are allowed too; the allow list no longer limits access.

Restricted requires the bundled `confine-helper` beside confine. Clients must honor the injected HTTP/HTTPS proxy settings and keep TLS certificate verification enabled. Direct external connections, IP-literal targets and domains resolving to private, metadata or host addresses are refused; UDP and Git SSH are not supported.

Restricted defaults to a 120-second timeout; explicitly supplied timeouts must be positive. When the main command exits, remaining descendants are reclaimed; it is not for retaining background services. This mode and its policy apply to direct confine calls, not Agent Computer's `restricted_execution.network`.
