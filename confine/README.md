# confine

Confine is a Linux command-line tool that runs shell commands with local isolation
using bubblewrap (`bwrap`) and a seccomp baseline. It supports file mounts, working
directories, timeouts and network modes.

Agent Computer's `local-restricted` execution mode is implemented using confine. The
server invokes it according to `restricted_execution` configuration. Confine is
supplied alongside Agent Computer and can also be called directly from a terminal,
script or another program, without starting the Agent Computer service or using a
token or Python SDK. Confine provides host-local Linux isolation, not container
execution.

The CLI accepts `IsolationConfig` JSON via `--config`, either directly, as
`isolation:{...}`, or from `@file`. The transport fields remain `Networks`,
`ReadonlyPaths`, `WritablePaths` and `HiddenPaths`.

A script's exit code is passed through when isolation succeeds. Isolation failures
are reported on stderr as `confine: <SubCode>: ...`: timeout exits 124,
other isolation failures exit 125, and usage errors exit 2. The structured error
code is `IsolationError`; subcodes are `IsolationUnavailable`, `IsolationSetupFailed`,
`IsolationSeccompFailed`, `IsolationSeccompViolation` and `IsolationTimeout`.

Direct calls use CLI options, not Agent Computer's service configuration. Standalone
`--network restricted` provides domain-controlled HTTP/HTTPS access; Agent Computer's
`restricted_execution.network` still accepts only `unshare` and `share`.

## Help

| English | 中文 |
| --- | --- |
| [Overview](../docs/guide/confine/overview.md) | [概述](../docs/zh/guide/confine/overview.md) |
| [Basic usage](../docs/guide/confine/usage.md) | [基础用法](../docs/zh/guide/confine/usage.md) |
