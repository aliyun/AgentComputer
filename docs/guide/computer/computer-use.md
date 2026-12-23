# Computer Use with agent-desktop

The [computer images](/guide/computer/image) ship [agent-desktop](https://github.com/vercel-labs/agent-desktop), a CLI that gives agents **computer use**: it reads the operating system's accessibility tree and lets the agent observe and operate native desktop apps — the file manager, the terminal, Chrome's own UI, dialogs — not just web page content.

Where the [browser tools](/guide/computer/browser) drive web pages through Playwright/CDP, agent-desktop drives the whole desktop through the OS accessibility API (AT-SPI on Linux). The two are complementary: use Playwright for page content, agent-desktop for everything outside the page.

agent-desktop has no model inside. It returns structured JSON with a `ref` for every actionable element; the observe → act → verify loop lives in your agent. You call it through `run_shell_cmd` like any other command in the computer.

To watch agent-desktop's real actions or take over manually, prefer [Admin Desktop](/guide/computer/browser#admin-desktop): open **Execution Environment → Docker mode → Desktop**, click **Wake** first if it is `frozen`, then click **Connect** manually. Wake resumes the same container; it neither creates one nor connects automatically. If no Computer exists, first use shell/code or managed browser MCP. You and the agent share the same desktop, so coordinate keyboard and mouse input before taking over.

## What is preinstalled {#preinstalled}

Both [official Computer templates](/guide/computer/image#image-selection) (Alibaba Cloud Linux 4 Desktop and Debian 13 Desktop) include:

- `agent-desktop` and its clipboard helper `agent-desktop-linux-clipboard-owner` on `PATH` (`/usr/local/bin`).
- The AT-SPI accessibility stack (`at-spi2-core`), with the accessibility bridge enabled for desktop apps and Chrome.

No setup is required. Verify with:

```bash
agent-desktop version
agent-desktop status        # platform, permissions, supported surfaces
```

A healthy `status` reports `accessibility: granted` and a non-empty `supported_surfaces` list. An empty list means the accessibility bus did not answer, not an empty desktop.

## The observe–act–verify loop {#loop}

Every command prints one JSON envelope. The basic cycle:

```bash
# 1. Observe: list running apps, then snapshot one with interactive refs
agent-desktop list-apps
agent-desktop snapshot --app thunar -i --compact

# 2. Act on a ref from that snapshot
agent-desktop click @s1vbtfyu5bz7lw:e5

# 3. Verify by observing again (title, value, or a fresh snapshot)
agent-desktop list-windows --app thunar
```

- **Refs are snapshot-qualified** (`@<snapshot_id>:eN`). A bare `@e5` is rejected. When the UI changes, an action returns `STALE_REF` or `AMBIGUOUS_TARGET`; take a fresh snapshot and use its refs.
- **Headless by default.** Ref actions use the accessibility API without moving the pointer or stealing focus. Add `--headed` to allow physical input (X11/XTEST). Some targets — a terminal's text area, Chromium input boxes — only accept input under `--headed`.
- **Retry only when safe.** A failed command carries `error.disposition.retry`; retry only when it is `safe`.

## Worked examples {#examples}

These run through `run_shell_cmd` in the computer.

Launch and read the file manager (Thunar on Debian, Nautilus on Alinux):

```bash
agent-desktop launch thunar
agent-desktop snapshot --app thunar -i --compact
```

Type into a terminal and run a command (headed, because a terminal receives keys only under `--headed`):

```bash
agent-desktop snapshot --app xfce4-terminal -i --compact   # find the Terminal textfield ref
agent-desktop type --headed @<snap>:e27 "echo hello && date"
agent-desktop press return --headed --app xfce4-terminal
```

On Alibaba Cloud Linux 4 the terminal is GNOME Terminal. Its client hands off to a server process, so address the server: `--app gnome-terminal-server` (and `agent-desktop launch gnome-terminal` may report the client exiting — snapshot `gnome-terminal-server` instead).

Read and write the clipboard, capture the screen:

```bash
agent-desktop clipboard-set "some text"
agent-desktop clipboard-get
agent-desktop screenshot /home/agentcomputer/workspace/shot.png --screen 0
```

Batch several commands in one call:

```bash
agent-desktop batch '[{"command":"list-windows"},{"command":"clipboard-get"}]'
```

## Chrome: page vs. browser UI {#chrome}

Chrome is launched with renderer accessibility enabled, so agent-desktop can read both the page's accessibility tree and Chrome's own controls (address bar, tabs, menus):

```bash
agent-desktop snapshot --app chrome -i --compact
agent-desktop click @<snap>:eN          # semantic click on a browser control
```

For page content and anything keyboard-driven — typing a URL, shortcuts, form submission — prefer the [Playwright tools](/guide/computer/browser) or CDP. They drive the same Chrome without touching the desktop input path.

> **Known issue: `press --headed` can crash Chrome.** On the bundled Chrome (158, accessibility enabled), `agent-desktop press <key> --headed --app chrome` can segfault the browser — any key, including `return`. The crash is timing-sensitive and specific to agent-desktop's key-press delivery; observation, semantic clicks and `type --headed` are unaffected, and human typing through noVNC is safe. Until this is fixed upstream, do not use `press --headed` against Chrome; use Playwright/CDP for keyboard interaction instead. If Chrome does crash, relaunch it with `box-chrome <url>`.

## Guidance for agents {#skills}

agent-desktop ships version-matched guides inside the binary. Read them before first use:

```bash
agent-desktop skills get desktop      # the loop, refs, verification and retry rules
agent-desktop skills get platform     # Linux specifics: X11, headed input, toolkit limits
agent-desktop <command> --help
```

Upstream references:

- Repository and README: <https://github.com/vercel-labs/agent-desktop>
- Documentation: <https://agent-browser.dev/desktop>
- Skills: <https://agent-browser.dev/desktop/skills>

## Linux limits in the computer {#limits}

The computer runs a headless X11 desktop (Xvnc + xfwm4), not GNOME. Measured behavior:

- Observation, semantic clicks, window control, clipboard, screenshots and headed keyboard/mouse all work — except `press --headed` against Chrome, which can crash the browser (see [Chrome](#chrome)).
- There is no GNOME Shell, so notification and tray surfaces are unavailable; `sandbox` commands are not available (execution is already container-isolated).
- Held input (`key-down`, `key-up`, `mouse-down`, `mouse-up`) fails closed on every platform.
- A window screenshot refuses when another window covers the target; raise it with `focus-window` first.
- Snapshots, screenshots and clipboard reads can contain private desktop content. Keep them out of public logs.

See the [Linux platform skill](https://github.com/vercel-labs/agent-desktop/blob/main/skills/agent-desktop-linux/SKILL.md) for the full capability table.