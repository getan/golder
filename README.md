# golder

> **Star Golder for a Command Code GOAT trial key:** Star [Golder on GitHub](https://github.com/getan/golder) and email both a screenshot showing your star and a screenshot of Golder doing real work for you to [getanhkhappy@163.com](mailto:getanhkhappy@163.com). Tell me your GitHub username and one line about what you built or tested.
>
> If approved, I’ll reply with a Command Code GOAT trial key. Limited to 50 approved users; manual review; approval isn’t guaranteed. The trial quota is shared, so please use it only to try Golder. I can’t guarantee a smooth experience for heavy users. Not affiliated with Command Code.

**English** | [简体中文](README.zh-CN.md) | [Website](https://golder-cli.pages.dev/en/) | [Plugin ecosystem](https://github.com/getan/golder-extras)

[![CI](https://github.com/getan/golder/actions/workflows/ci.yml/badge.svg)](https://github.com/getan/golder/actions/workflows/ci.yml)
[![Build](https://github.com/getan/golder/actions/workflows/build.yml/badge.svg)](https://github.com/getan/golder/actions/workflows/build.yml)
[![Release](https://github.com/getan/golder/actions/workflows/release.yml/badge.svg)](https://github.com/getan/golder/actions/workflows/release.yml)

Golder is an open-source AI coding agent in Go. This page focuses on what other coding agents do not ship together: a native desktop workspace and a native Android app, an agent + shell + browser terminal workspace, session-scoped Swarm coordination, and an app ecosystem you can plug in. Standard capabilities (file edits, shell, sessions, providers, approvals, OS sandboxing, credential redaction) are built in; see `golder --help` for the full list.

- Website (screenshots, demo, installers): <https://golder-cli.pages.dev/en/>
- Plugin ecosystem and extra apps: [`golder-extras`](https://github.com/getan/golder-extras)

## Quick start: the common path

This is the shortest path on macOS or Linux. For the desktop app, Windows, Homebrew, source builds and the full dependency list, see [Install](#install).

### 1. Install Ghostty

Ghostty is the terminal used below. Install it from the official download page: <https://ghostty.org/download/>. On macOS, Homebrew works too:

```bash
brew install --cask ghostty
```

On Linux, use your distribution's package or the download page.

### 2. Install golder

Open Ghostty and run this installer in its terminal:

```bash
curl -fsSL https://golder-cli.pages.dev/install.sh | sh
```

### 3. Configure a model key

Choose one provider.

**OpenCode Go (the default gateway).** OpenCode Go only needs one key:

```bash
# macOS (zsh)
echo 'export OPENCODE_API_KEY="<your-key>"' >> ~/.zshrc
source ~/.zshrc

# Linux (bash)
echo 'export OPENCODE_API_KEY="<your-key>"' >> ~/.bashrc
source ~/.bashrc
```

On Linux with zsh, use `~/.zshrc` instead of `~/.bashrc`. No config file change is needed.

**DashScope (Qwen).** Set the key with the same macOS / Linux commands, replacing the variable name:

```bash
# macOS (zsh)
echo 'export DASHSCOPE_API_KEY="<your-key>"' >> ~/.zshrc
source ~/.zshrc

# Linux (bash)
echo 'export DASHSCOPE_API_KEY="<your-key>"' >> ~/.bashrc
source ~/.bashrc
```

Then make DashScope the default provider once, in `~/.golder/config.toml`:

```toml
provider = "dashscope"
model = "qwen3.7-plus"
```

Alternatively, run `golder`, then use `/provider dashscope` and `/model qwen3.7-plus`; `/provider default dashscope` makes it the default for new sessions.

### 4. Open a project in the workspace

```bash
cd ~/src/my-project
golder workspace
```

`Ctrl+b d` detaches; run `golder workspace` in the project again to reattach. Each named session has its own daemon and panes.

## Product tour

<table>
  <tr>
    <td width="33%" valign="top">
      <a href="https://golder-cli.pages.dev/en/?utm_source=github&utm_medium=readme#demo"><img src="docs/assets/browser-backend-preview.gif" width="100%" alt="A real golder workspace session with an agent, a backend shell and a browser side by side"></a>
    </td>
    <td width="33%" valign="top">
      <img src="docs/assets/golder-gui.png" width="100%" alt="Golder GUI with project and chat navigation, a conversation and an architecture diagram preview">
    </td>
    <td width="33%" valign="top" align="center">
      <img src="docs/assets/golder-android.png" width="60%" alt="Golder Android main session showing an Android build result, the Install APK action and context usage">
    </td>
  </tr>
  <tr>
    <td><sub><b>TUI workspace</b><br>The agent, a backend shell and a browser in one terminal workspace. <a href="https://golder-cli.pages.dev/en/?utm_source=github&utm_medium=readme#demo">Watch the full recording</a>.</sub></td>
    <td><sub><b>Desktop GUI</b><br>Project and session navigation, an Agent conversation and an in-app SVG preview.</sub></td>
    <td><sub><b>Android</b><br>GitHub Actions build result, the host <b>Install APK</b> action and live context usage.</sub></td>
  </tr>
</table>

## What sets golder apart

- **Native desktop workspace, not a terminal wrapper.** Golder GUI brings projects, sessions, streamed conversations, diff cards, approvals, file and change views, a browser surface and an optional terminal into one app, plus **Desktop Computer Use** on a user-selected window. See the [GUI guide](gui/README.md).
- **Native Android app.** Kotlin/Compose runs the shared Go Agent in-process over JNI. Projects, file and Git tools, sessions and approvals stay on the phone; it adds Keystore credentials, background keep-alive, structured Git, GitHub Actions APK build/download, an **Install APK** action and `android_use` app control. See [Android JNI](docs/android-jni.md) and [AndroidUse](docs/android-use.md).
- **Terminal workspace with agent, shell and browser in one panel.** `golder workspace` keeps the agent, a shell and a browser side by side, with focus-as-input, presets (`debug-fullstack`, `data-analysis`, `review`), `snapshot` for all-pane context, and detached daemons (`Ctrl+b d`) per named session. It also runs as a first-class agent inside [tuios](https://github.com/Gaurav-Gosain/tuios) / [herdr](https://github.com/herdrdev/herdr) with rail/Inbox reporting via `golder host-compat install`.
- **Swarm in the current session.** Open `/swarm` in the terminal UI and ask the current agent to delegate independent work. The coordinator and workers share the project tree; a compact activity strip and a dedicated view show worker progress and review state.
- **Extensions and a ready app ecosystem.** `/extensions` manages declarative CLI tools, MCP services, legacy RPC plugins and Skills behind the same approval gate. First-party helpers cover Feishu/Lark + Meegle and Word documents; the third-party [`golder-extras`](https://github.com/getan/golder-extras) repo ships Telegram, NetEase Cloud Music, Bilibili, Weibo and Xueqiu clients.

## Swarm

<p align="center">
  <a href="https://golder-cli.pages.dev/en/#swarm"><img src="docs/assets/swarm-demo-preview.gif" width="100%" alt="Swarm demo: enable /swarm, spawn a real tester worker and inspect the worker tree and review state"></a>
</p>

<p><b>▶ <a href="https://golder-cli.pages.dev/en/#swarm">Watch the short Swarm demo on the site</a></b> · <a href="docs/assets/swarm-demo.mp4">MP4</a> · <a href="docs/assets/swarm-demo.webm">WebM</a></p>

Start `golder` and enter `/swarm` to enable it, then ask the existing agent to delegate the independent parts of your task. Enter `/swarm` again or press F7 to open the worker tree; Esc, Ctrl+C or F7 returns to the conversation without interrupting the run. Select a worker with the arrow keys. The coordinator reviews each worker result itself and records the verdict, for read and write tasks alike; the user is involved only for permission or security decisions. The worker tree keeps `a` (approve) / `x` (reject) as a manual override for a pending result.

Workers inherit the session's selected provider, model, endpoint and effective credential through a private control channel. They share the project tree, so assign non-overlapping file scopes and review their changes: concurrent writes are **not** conflict-free. A task verdict is not a runtime tool approval, and unattended workers stop when a person is required. Swarm is currently available in the terminal UI; closing its view does not stop its workers. See [the Swarm guide](docs/swarm.md) for lifecycle and security boundaries.

## Install

### Desktop app

Download **Golder GUI** from [Releases](https://github.com/getan/golder/releases): a macOS Apple Silicon `.dmg`, Windows installer, or Linux package/archive. New official GUI releases do not include a macOS Intel build; the separate CLI still supports macOS Intel. GUI and CLI install separately. The macOS GUI is Developer ID signed and notarized; macOS may still ask you to confirm the first launch. See [GUI packaging](docs/gui-packaging.md).

### CLI

```bash
curl -fsSL https://golder-cli.pages.dev/install.sh | sh
# or
brew install getan/tap/golder
```

The one-line script is the recommended install on macOS and Linux: no Node/Python, installs ripgrep when missing and checks bubblewrap on Linux. On Windows the script cannot run: download the CLI `.zip` from Releases and put `golder.exe` on `PATH`, or use the desktop package (which bundles ripgrep). Mirrors and sha256 verification are in [install.sh](install.sh). Build from source with Go 1.27+:

```bash
git clone https://github.com/getan/golder.git && cd golder
go build ./cmd/golder
```

### Dependencies

| Dependency | Needed for | Notes |
|---|---|---|
| ripgrep (`rg`) | `grep`, code and file search | soft dependency; installed by the script when missing; bundled with the Windows GUI |
| bubblewrap (`bwrap`) | default sandbox on Linux | hard dependency on Linux; installed by the script; macOS uses built-in `sandbox-exec` |
| Git | Changes panel, diffs, project status | install yourself (Git Bash is the preferred Windows shell) |
| Chromium / Chrome | browser tool and browser pane | optional; drives an already-installed browser, never downloaded automatically |

See **Settings → About → Dependencies** in the GUI for what this machine has.

## Quickstart: golder workspace

```bash
golder workspace                         # open global default; start it if not running
golder workspace -s coding               # open another named session
golder workspace new trading -C ~/trade  # strict create; an existing name is an error
golder workspace attach coding          # connect only; never create a session
golder workspace list                    # global list, independent of cwd
golder workspace status coding
golder workspace stop coding            # end its daemon/panes, retain the record
golder workspace rm coding              # remove a stopped session's record/default state
golder workspace --shell                 # start with a shell as the first pane
```

- `Ctrl+b c` adds a shell pane; `Ctrl+b d` detaches the client while the daemon and panes keep running, and `golder workspace` attaches again. `--headless` starts the daemon without a client.
- Names select sessions; directories only choose where processes start. Each named session has its own daemon, config, state and log under `$GOLDER_HOME/workspace/sessions/<name>/`. See [named sessions](docs/workspace-sessions.md).
- On macOS/Linux neither `tuios` nor `kitty-browse` needs installing. Chromium is still required for browser panes, and the terminal must support its graphics protocol.
- Already using tuios / herdr / tmux / zellij / screen? Run plain single-agent `golder` in that pane or window instead of nesting a workspace (nesting is refused unless `--nested`).

## Configuration

| Purpose | Environment variable |
|---|---|
| Default gateway (`opencode-go`) | `OPENCODE_API_KEY` |
| Zen gateway (`opencode-zen`) | `OPENCODE_ZEN_API_KEY` |
| Web search (auto order Tavily > Exa > DuckDuckGo) | `TAVILY_API_KEY` / `EXA_API_KEY` |
| Other gateways | `<PROVIDER>_API_KEY`, e.g. `DEEPSEEK_API_KEY`, `XAI_API_KEY` |
| Shared proxy address for selected routes | `GOLDER_PROXY` (or `/proxy`) |

Global config lives at `~/.golder/config.toml` (keys mirror CLI flags; see [config.toml.example](config.toml.example)):

```toml
provider = "opencode-go"
model = "deepseek-v4.1-flash"
thinking_level = "max"
```

- `/provider` switches gateway, `/provider default <name>` sets it for new sessions, `/model` picks model and reasoning level (saved per provider+model in `[thinking_defaults]`). Any OpenAI-compatible endpoint or local Ollama works.
- `/proxy` selects providers independently and routes Chromium panes with `browser on`; unselected provider and browser routes connect directly. For `webfetch` and `websearch`, `/proxy web on` uses the shared address, `/proxy web off` forces direct access, and `/proxy web env` restores the default Go environment route (`HTTP_PROXY`, `HTTPS_PROXY`, `NO_PROXY`). The initial, unconfigured web route is `env`. Web and provider changes apply to the next request; browser changes apply on the next launch. A selected but unavailable web proxy never falls back to direct access.
- Only `muse-spark-*` and `grok-*` require a US egress IP through the default gateway; other models connect directly. Muse Contributor models also require enabling the “allow data sharing to improve the model” opt-in on the OpenCode workspace Go page.
- Environment variables override the file (`GOLDER_MODEL`, `GOLDER_PROVIDER`, `GOLDER_THINKING_LEVEL`, `GOLDER_PERMISSIONS`); CLI flags win over both. A project `.golder/config.json` can override `model`/`provider`/`thinkingLevel`/`hooks` when the directory is trusted.
- Approvals, path grants and sandboxing: [sandboxing](docs/sandboxing.md), [permissions](docs/permissions.md). In the GUI, **Settings → Providers** stores Base URLs and encrypted credential references separately per provider. Recommended terminal: Ghostty (most tested); SSH / low-bandwidth terminals reduce animations and coalesce streaming automatically.

## Usage

```bash
# Terminal workspace (recommended): agent / shell / browser; Ctrl+b d detaches
golder workspace
# Single agent in an existing tuios / herdr / tmux / zellij / screen pane
golder

# Headless output / line-delimited JSON events for scripts and CI
golder -p "read the README and summarize this repo"
golder -p "list all Go files" --output-format stream-json

# Sessions
golder --continue             # resume this project's most recent session
golder --resume <session-id>
golder -l                     # list sessions across all projects

golder session export <session-id> --format md --output talk.md
golder update
golder host-compat status     # which host was found and what is missing
```

`golder update` resolves the latest tag via the site endpoint with GitHub API fallback; release downloads use the same direct → mirror chain as the installer and verify `checksums.txt`. Full tool and slash-command lists: `/help` and `golder --help`.

## Extensions, apps and plugin ecosystem

<table>
  <tr>
    <td width="100%" valign="top">
      <img src="docs/assets/golder-workspace-masked.png" width="100%" alt="Four golder-extras apps side by side in one golder workspace: X feed, NetEase Cloud Music, Xueqiu and Bilibili">
    </td>
  </tr>
  <tr>
    <td><sub><b>golder-extras apps in one workspace</b><br>X feed, NetEase Cloud Music, Xueqiu and Bilibili as ordinary MCP sources in <code>golder workspace</code>.</sub></td>
  </tr>
</table>

**First-party helpers** (MCP stdio executables, checksum-verified and shipped with Golder):

| Helper | What it does |
|---|---|
| [`golder-lark`](https://github.com/getan/golder-extras/tree/main/lark) | Feishu/Lark documents, chats, Sheets, Base and Meegle Project requirements/tasks, wrapping the official `lark-cli` and `meegle` CLIs. Install it from the plugin market; see [Lark MCP setup](docs/lark-mcp-setup.md). |
| [`golder-docx`](https://github.com/getan/golder-extras/tree/main/docx) | Read, create and edit `.docx` files inside the current workspace, with workspace-confined paths and atomic output. Install it from the generic plugin market. |

**Extras plugins and apps** live in [`golder-extras`](https://github.com/getan/golder-extras). Each remains a normal terminal application first — with its own daemon, TUI and MCP adapter — but the Golder plugin market can now download, verify, install, enable and completely uninstall its MCP package. Source trust and approval still apply; background discovery never executes plugin code.

| App | What it is |
|---|---|
| [`golder-bili`](https://github.com/getan/golder-extras/tree/main/bilibili) | Terminal Bilibili (哔哩哔哩) viewer: popular feed, search and in-terminal playback |
| [`golder-netease`](https://github.com/getan/golder-extras/tree/main/netease) | NetEase Cloud Music player: liked songs, personal FM/漫游, search, playlists and play queue |
| [`golder-telegram`](https://github.com/getan/golder-extras/tree/main/telegram) | Telegram client: chats, contacts, search, photos/voice/files, and approval-gated sending |
| [`golder-weibo`](https://github.com/getan/golder-extras/tree/main/weibo) | Weibo reader: home feed, hot search, visitor session or QR login |
| [`golder-xueqiu`](https://github.com/getan/golder-extras/tree/main/xueqiu) | Xueqiu (雪球) client: quotes, feed and QR login |

More on extensions: [extension guide](docs/extensions-usage.md), [plugin market design](docs/design/plugin-market.md) and the [`golder-extras` catalog](https://github.com/getan/golder-extras).

## Architecture

![Golder architecture: desktop GUI, Android app, terminal and CLI connect to the Agent runtime, providers, tools, session state and security boundaries](docs/assets/golder-architecture-zh.svg)

1. **Interfaces and runtime:** the native MyGo GUI, Android app, terminal TUI/REPL and CLI share the Agent runtime. Android connects over JNI (`mobilebridge`); the GUI is not a terminal wrapper; a workspace has its own daemon and separate agent processes.
2. **Agent capabilities:** context assembly, model calls, tool execution and conversation continuation, with file, Git, shell, browser, web, Android control/build/install and extension tools alongside sessions, compaction and memory.
3. **Boundaries and targets:** approvals, path grants and OS sandboxing mediate calls before they reach files, commands, browsers, desktop windows or Android packages; Android Keystore, foreground service and package installer are host services, with APKs built by GitHub Actions.

See the [GUI guide](gui/README.md), [sandbox documentation](docs/sandboxing.md) and [Computer Use status](docs/computer-use.md).

## Directories and environment

| Path / variable | Purpose |
|---|---|
| `~/.golder/config.toml` | Global configuration |
| `~/.golder/proxy.toml` | Proxy address and independent provider, web and browser routes saved by `/proxy` |
| `~/.golder/grants.json` | Trust decisions and path read/write grants |
| `~/.golder/sessions` | Session storage (JSONL) |
| `~/.golder/.credentials.yaml` | AES-256-GCM encrypted named API keys and extension credentials |
| `~/.agents/skills` | Skills directory (each skill registers as a `/command`) |
| `GOLDER_HOME` | Override the `~/.golder` base directory |
| `GOLDER_SKILLS_DIR` | Override skills discovery (default `~/.agents/skills`) |
| `GOLDER_PROXY` | Shared proxy address for selected routes; takes precedence over the `/proxy`-saved address |
| `GOLDER_SANDBOX` | `off` / `auto` (default) / `enforce` |
| `GOLDER_SANDBOX_READABLE` | Extra sandbox read roots (colon/comma-separated absolute paths) |
| `GOLDER_READABLE_ROOTS` | Directories read-only tools may reach without asking; same as `/boundary readable add` |
| `GOLDER_MIRROR` | Download mirror prefixes for self-update / installer, or `off` |
| `GOLDER_HOST_REPORT` | Host reporting: `off`, or force `tuios` / `herdr` |
| `GOLDER_NO_ANIMATIONS` | Disable decorative TUI animations (also automatic on SSH) |

Full flag list: `golder --help`.

## Community

- Found a bug? [Open a bug report](https://github.com/getan/golder/issues/new?template=bug_report.yml).
- Have a feature idea? [Start a feature request](https://github.com/getan/golder/issues/new?template=feature_request.yml).
- Want to contribute? See [CONTRIBUTING.md](CONTRIBUTING.md) and [good first issues](https://github.com/getan/golder/labels/good%20first%20issue).
- Questions or usage ideas? Join [GitHub Discussions](https://github.com/getan/golder/discussions).
- Want to discuss Golder in Chinese? Visit the [LINUX DO community](https://linux.do/).

## License

[MIT](LICENSE)
