"""Execute QCA tool calls on the remote ECS through the Agent Computer SDK.

Bash -> computer.shell.run; Read/Write/Edit -> computer.files.*. All paths are confined
to the workspace. The Agent Computer service is the only door into the ECS.
"""

from __future__ import annotations

from pathlib import PurePosixPath

MAX_OUTPUT = 24000


class Tools:
    def __init__(self, computer, workspace):
        self.computer = computer
        self.root = PurePosixPath(workspace)

    def path(self, raw):
        p = PurePosixPath(raw)
        p = (self.root / p) if not p.is_absolute() else p
        # Normalize without touching the host: reject escapes from the workspace.
        parts = []
        for part in p.parts:
            if part == "..":
                if not parts:
                    raise ValueError("File tools accept paths inside the workspace only")
                parts.pop()
            elif part not in (".", "/"):
                parts.append(part)
        resolved = PurePosixPath("/", *parts)
        if not resolved.is_relative_to(self.root):
            raise ValueError("File tools accept paths inside the workspace only")
        return str(resolved)

    def execute(self, name, args):
        method = getattr(self, "tool_" + name.lower(), None)
        if method is None:
            return f"Unsupported tool: {name}", True
        try:
            return method(args)
        except Exception as exc:
            return f"{type(exc).__name__}: {exc}", True

    def tool_bash(self, args):
        command = args.get("command")
        if not isinstance(command, str) or not command:
            raise ValueError("Bash requires command")
        # QCA's Bash timeout is milliseconds; Agent Computer execution_timeout is seconds.
        seconds = min(max(int(args.get("timeout", 60000)) // 1000, 1), 90)
        result = self.computer.shell.run(command, cwd=str(self.root), execution_timeout=seconds)
        text = (result.stdout or "") + (result.stderr or "")
        return f"exit_code={result.exit_code}\n{text[:MAX_OUTPUT]}", result.exit_code != 0

    def tool_read(self, args):
        path = self.path(args["file_path"])
        offset = max(1, int(args.get("offset", 1))) - 1
        limit = min(2000, max(1, int(args.get("limit", 2000))))
        text = self.computer.files.read_text(path)
        lines = text.splitlines()
        return "\n".join(
            f"{i + 1}: {s}" for i, s in enumerate(lines) if offset <= i < offset + limit
        )[:MAX_OUTPUT], False

    def tool_write(self, args):
        path = self.path(args["file_path"])
        self.computer.files.write(path, args["content"])
        return f"Wrote {path}", False

    def tool_edit(self, args):
        path = self.path(args["file_path"])
        old, new = args["old_string"], args["new_string"]
        text = self.computer.files.read_text(path)
        if not old or old not in text:
            raise ValueError("old_string must be non-empty and present in file")
        if not args.get("replace_all") and text.count(old) != 1:
            raise ValueError("old_string is ambiguous; provide more context")
        self.computer.files.write(path, text.replace(old, new, -1 if args.get("replace_all") else 1))
        return f"Edited {path}", False