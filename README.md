# golder

> **Get a free one-month OpenCode Go key:** Star [Golder on GitHub](https://github.com/getan/golder) and send a screenshot showing your star to [getanhkhappy@163.com](mailto:getanhkhappy@163.com). I’ll email you the key in return.
>
> **Shared usage quota:** The keys draw from a shared quota and are mainly for supporters to try OpenCode Go. As a solo developer, I can’t guarantee a smooth experience for heavy users. Thanks for understanding.

**English** | [简体中文](README.zh-CN.md) | [Website](https://golder-cli.pages.dev/en/)

[![CI](https://github.com/getan/golder/actions/workflows/ci.yml/badge.svg)](https://github.com/getan/golder/actions/workflows/ci.yml)
[![Build](https://github.com/getan/golder/actions/workflows/build.yml/badge.svg)](https://github.com/getan/golder/actions/workflows/build.yml)
[![Release](https://github.com/getan/golder/actions/workflows/release.yml/badge.svg)](https://github.com/getan/golder/actions/workflows/release.yml)

Golder is an open-source AI coding agent in Go, available as a native desktop app, an Android app and a terminal/CLI. It can inspect a codebase, edit files, run commands and tests, and work with a browser while you follow the conversation and approve sensitive actions.

Choose the interface that fits your work: **Golder GUI** for a graphical project and session workspace; **Golder Android** for a native mobile workspace with on-device tools and GitHub Actions APK builds; **`golder workspace`** for agent, shell and browser panes in a terminal; or the TUI, REPL and headless CLI for your own multiplexer, scripts and CI. The desktop and Android apps and the CLI are separate clients built on shared Agent capabilities.

Approvals, credential redaction and OS sandboxing provide configurable safeguards; their availability and behavior depend on the tool, permission mode and platform.

## Architecture

![Golder architecture: desktop GUI, Android app, terminal and CLI connect to the Agent runtime, providers, tools, session state and security boundaries](docs/assets/golder-architecture-zh.svg)

The diagram's labels are in Chinese; its layers are:

1. **Interfaces and runtime:** the native MyGo GUI, Android app, terminal TUI/REPL and CLI share Agent runtime capabilities. Android connects through an in-process JNI bridge (`mobilebridge`); the GUI is not a terminal wrapper, and a terminal workspace has its own daemon and separate agent processes.
2. **Agent capabilities:** the runtime assembles context, calls a configured model provider, executes tools and continues the conversation. File, Git, shell, browser, web, Android app control, Android build/download/install and extension tools sit alongside session history, compaction and memory.
3. **Boundaries and targets:** approvals, path grants and OS sandboxing mediate applicable calls before they reach project files, commands, browsers, desktop windows or Android packages. On Android, Keystore, a foreground service and the system package installer are host services; GitHub Actions produces APKs. Controls vary by platform and permission mode, and are not an unconditional guarantee for every operation.

The browser surface needs an installed Chromium; desktop Computer Use is available, with macOS as the primary supported platform, and requires platform permissions and a user-selected target. See the [GUI guide](gui/README.md), [sandbox documentation](docs/sandboxing.md) and [Computer Use status](docs/computer-use.md) for details.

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

### Android app

The native Android client uses Kotlin and Jetpack Compose, and runs the shared Go Agent in-process over JNI. Projects, file and Git tools, sessions and approvals stay on the phone; model inference can use a remote API. The Android host adds Keystore-backed credentials, a foreground service for background tasks, an **Install APK** action, and structured `android_build` / `android_download` / `android_install` tools. The build pipeline runs GitHub Actions and returns an APK; existing artifacts can be reinstalled without rebuilding. It also adds **Android app control** through `android_use`: a user-enabled AccessibilityService reads and operates the visible screen, and a user-consented shell helper runs other apps on a background virtual display so the phone stays free; launching happens there by default, and the person's own main-screen tasks are never moved. The Android client is built from source in [`mobile/android`](mobile/android/); see [Android JNI](docs/android-jni.md) and [AndroidUse](docs/android-use.md).

GitHub authentication supports a fine-grained PAT (least privilege, per repository) or GitHub device login (one-time code, like `gh auth login`; broader access to repositories the account can reach, with eight-hour access tokens refreshed automatically). OAuth tokens stay in Android Keystore. **Sign out** removes local tokens; **Revoke access on GitHub** invalidates the authorization itself.

CI builds a debug APK named `golder-android.apk` on pushes and pull requests, and attaches it to every tagged [Release](https://github.com/getan/golder/releases/latest).

## Install

### Desktop app

Download the **Golder GUI** package for your system from [Releases](https://github.com/getan/golder/releases): a macOS Apple Silicon `.dmg`, Windows installer, or Linux package/archive. New official GUI releases do not include a macOS Intel build; the separate CLI continues to support macOS Intel. The GUI is installed separately from the CLI. See [GUI packaging and platform requirements](docs/gui-packaging.md).

**macOS Gatekeeper notice:** newer GUI releases are Developer ID signed and Apple-notarized. macOS may still ask you to confirm opening an app downloaded from the internet the first time. Accessibility, Screen Recording and other permission or security prompts may also appear. Older releases may not be notarized. Download only from the official Releases page. See [macOS installation details](docs/gui-packaging.md#macos-what-makes-it-double-clickable-elsewhere).

### CLI

```bash
curl -fsSL https://golder-cli.pages.dev/install.sh | sh
# or
brew install getan/tap/golder
```

**The one-line script is the recommended install on macOS and Linux:** one command, no Node or Python, and it installs ripgrep (plus bubblewrap on Linux) when they are missing. Homebrew is the alternative. **On Windows the script cannot run** (it is a POSIX `sh` script): download the CLI `.zip` from [Releases](https://github.com/getan/golder/releases), unpack it, and put `golder.exe` on your `PATH` — or use the desktop installer, whose package already bundles ripgrep. Mirrors, sha256 verification and building from source are in [Install details](#install-details).

### Dependencies

golder itself is a single binary, but a few external tools make individual features work. The installer installs only the ones it can do safely, and prints what it is installing and why:

| Dependency | What golder needs it for | macOS | Linux | Windows |
|---|---|---|---|---|
| [ripgrep](https://github.com/BurntSushi/ripgrep) (`rg`) | the `grep` tool, code search and file search | installed by `install.sh` when missing (otherwise `brew install ripgrep`) | installed by `install.sh` through the distribution's package manager | **bundled with the GUI package**; CLI `.zip` users install it (`winget install BurntSushi.ripgrep.MSVC`) |
| [bubblewrap](https://github.com/containers/bubblewrap) (`bwrap`) | the sandbox every approved `bash` call runs in — a hard requirement | not used (the built-in `sandbox-exec` instead) | installed by `install.sh`; without privileges or a supported package manager the install stops with manual instructions | not used |
| [Git](https://git-scm.com/) | the Changes panel, diffs, and project status | install it yourself (`xcode-select --install`, or `brew install git`) | install it yourself (`sudo apt install git`, or your package manager) | install it yourself ([Git for Windows](https://git-scm.com/download/win)) |
| Git Bash | the GUI terminal and the Agent's `bash`; the preferred Windows shell | — | — | comes with Git for Windows; without it the terminal falls back to PowerShell, then `cmd` |
| Chromium / Chrome | the browser tool drives a browser that is already running; none is packaged | optional | optional | optional |

Only the two automatic rows can be installed by the script, and only when the tool is missing: an existing `bwrap` or `rg` is always reused. **ripgrep is a soft dependency** — golder still runs without it, with search degraded — so a failed ripgrep install only warns. **bubblewrap is a hard dependency on Linux**, so a failed install stops there rather than leaving a sandbox that does not work. A missing Git or Git Bash costs the Changes panel or the preferred terminal shell, never the app.

To see what this machine actually has, open **Settings → About → Dependencies**: it lists each tool with the path found or the command that installs it, using the same lookup the features use.

**Linux requires bubblewrap (`bwrap`) for the default sandbox**; macOS uses the built-in `sandbox-exec`. If `bwrap` is missing on Linux, the installer uses root or `sudo` with the system package manager: Debian/Ubuntu (apt), Fedora/RHEL/Rocky/AlmaLinux (dnf/yum, with a repository providing the package), Arch/Manjaro (pacman), openSUSE (zypper), or Alpine (apk). An existing `bwrap` is reused. Missing privileges, unavailable packages, or unsupported package managers stop installation with manual instructions rather than silently skipping the dependency. Binary downloads and source builds also require installing it yourself, e.g. `sudo apt-get install bubblewrap`.

The package alone is not enough: Linux must permit the required namespaces. Container restrictions or host policies such as AppArmor can block them. golder probes sandbox availability at runtime; the installer never relaxes host security policies.

## Recommended terminal

We recommend running golder in [Ghostty](https://github.com/ghostty-org/ghostty), where the TUI is mainly tested — that's the closest to the setup it is developed against. Other modern terminals work too, but Ghostty gets the most coverage; the built-in browser pane still needs a terminal that supports its graphics protocol.

**SSH / low-bandwidth terminals:** the ordinary agent TUI automatically uses a static logo and disables status-bar scrolling and working-indicator animation when `SSH_TTY` or `SSH_CONNECTION` is set (elapsed stats still update once per second). Locally, use `golder --no-animations` or `GOLDER_NO_ANIMATIONS=1 golder`. When animations are enabled, the first key press or paste immediately settles the logo without discarding that input.

Streaming token counts and elapsed time are published only on spinner ticks, not on every token. SSH/reduced-motion mode coalesces body deltas every 150ms (50ms in ordinary local mode), reducing terminal writes without delaying input, approvals, or final results. The real cursor remains available for IME positioning. See [TUI latency and refresh diagnostics](docs/tui-latency.md).

`golder workspace --no-animations` controls the outer workspace UI. To disable the first agent's animations as well, start with `GOLDER_NO_ANIMATIONS=1 golder workspace --no-animations` or `golder workspace --no-animations -- --no-animations`. Re-attaching does not change an already-running agent's settings.

When mouse/color and other terminal replies arrive in fragments over a slow link, the input decoder retains their protocol frames instead of turning tails such as `65;59M` or `rgb:…` into typing after a short timeout. Re-attach the workspace client after upgrading; an already-running inner golder must also be restarted/resumed to load its new decoder. Intentionally typed or pasted lookalike text is not filtered. See [terminal input and recovery limits](docs/terminal-input.md).

## Quickstart: golder workspace

For a terminal-first workflow, `golder workspace` opens a split-pane terminal with the agent in the first pane; `Ctrl+b c` adds a shell, and the browser is one keystroke away. `Ctrl+b d` detaches the client while the daemon and its panes keep running.

```bash
golder workspace                         # open global default; start it if not running
golder workspace -s coding               # open another named session
golder workspace new trading -C ~/trade  # strict create; an existing name is an error
golder workspace attach coding          # connect only; never create a session
golder workspace list                    # global list, independent of cwd
golder workspace list --json
golder workspace status coding
golder workspace stop coding            # end its daemon/panes, retain the record
golder workspace rm coding              # remove a stopped session's record/default state
golder workspace --shell                 # start with a shell as the first pane
golder workspace -- --model NAME         # startup agent argv, not shell text
```

On macOS / Linux, neither `tuios` nor `kitty-browse` needs to be installed. The default `Ctrl+b d` detaches the client while its daemon and panes keep running; run `golder workspace` again to attach. Ordinary golder inside external tuios/herdr is unchanged. Nesting is refused unless `--nested` is explicit.

**Names select sessions; directories only select where processes start.** For the same user and `GOLDER_HOME`, `golder workspace` opens `default` from any directory. `coding` and `trading` each have their own daemon, config, state and log. First creation uses the invocation cwd or `-C/--cwd`; restarting a stopped session uses its saved directory, which `-C` can explicitly update. On a running session, `-C`, `--shell` and agent arguments are rejected rather than silently ignored. Attach/status/stop do not require the original directory to exist. Names use lowercase letters, digits, `-` and `_`, start with a letter or digit, and are at most 64 bytes.

The agent, shell launcher and browser entry point use one golder binary, with an independent daemon **per named session**. Browsing still requires installed Chromium and a terminal supporting its graphics protocol; Chromium is never downloaded automatically. `--headless` emits one readiness JSON line: a newly started daemon stays alive, while a call finding an existing daemon reports readiness and exits. State and the owned harness live under `$GOLDER_HOME/workspace/sessions/<name>/`, never the person's tuios config. Stopping ends processes; restarting does not resurrect old PTYs or in-flight tasks. `rm` deletes only the named directory, not external `--state-dir`/`--config` overrides, project files or chat history. Agent project/permission boundaries still follow each pane's own cwd, and sessions do not provide git/worktree isolation. See [named sessions and compatibility](docs/workspace-sessions.md).

Old project-scoped sessions are never moved or silently adopted as `default`. `list` labels them `legacy` with a `<project-id>/<session>` selector; use `golder workspace attach --legacy <project-id>/<session>` (or `status`/`stop`). A legacy session without an owner record has an unknown endpoint and is reported as `unreachable`, never guessed or restarted.

### Already used to a terminal multiplexer (tuios / herdr / tmux / zellij / screen)

Those multiplexers already provide their own server/client and detach/reattach, **and that is when plain, single-agent `golder` is the right call**: run it in their pane or window and let the host own keep-alive and re-attach — no extra workspace layer.

```bash
# In a tuios / herdr pane, or a tmux / zellij / screen window
golder
```

Inside those hosts `golder workspace` refuses to nest by default (unless `--nested` is explicit, which is usually unnecessary). tuios/herdr rail/Inbox reporting comes from host-compat, separate from the workspace daemon/client; configure it as needed.

### Processes and connections

`golder workspace` does not run the agent inside the client. It has three layers:

```text
terminal client (`golder workspace`)
        │ Unix socket
workspace daemon (persistent, owns the panes)
        ├─ agent pane: an ordinary `golder` process
        ├─ shell pane
        └─ browser pane
```

- `golder workspace` starts the daemon and attaches one foreground client. `Ctrl+b d` detaches only the client; the daemon and panes keep running. Running `golder workspace` again re-attaches to the same daemon; it does not start a second agent. `golder workspace stop` ends the daemon and all its panes; `--headless` starts the daemon without attaching a client.
- One daemon can serve multiple clients. For example, with `coding` running on a Mac, an iPad SSH session to the same Mac, user and `GOLDER_HOME` can run `golder workspace attach coding` to see and operate the same panes. No project path or socket override needs repeating: the endpoint is recorded. The Unix socket is local: another machine or user cannot reach it.
- The `golder` in the agent pane is an ordinary agent process: it owns model calls, tool execution and session persistence. The daemon owns pane lifetime and terminal I/O; the client owns rendering and input.
- Plain `golder`, without workspace, starts no daemon or client: it is one agent process in the current terminal. Without an outer multiplexer, if that terminal goes away, the process goes with it.

## Highlights

- **A native desktop workspace.** Golder GUI brings project and session navigation, streamed conversations, diff cards, approvals, file and change views, a browser surface and an optional terminal together in one app. Desktop Computer Use is available and operates on a user-selected window with platform-specific restrictions.
- **A native Android client.** Kotlin/Compose runs the shared Go Agent over JNI. Android adds Keystore credentials, background task keep-alive, structured Git, GitHub Actions APK build/download, and an Install APK action that opens the system installer without rebuilding.
- **A built-in terminal workspace.** `golder workspace` runs the agent, shell and browser in one panel — the agent patches while the shell runs tests, and focus is input. The agent can open its browser pane itself; presets (`debug-fullstack`, `data-analysis`, `review`) start a full-stack setup, and `snapshot` gives the model context from every pane. On macOS/Linux, no separate tuios or kitty-browse install is required.
- **Hot-switch providers; the session outlives them.** `/provider` switches gateways at any time and `/resume` continues the same context on the new provider; 19 built-in conversation gateways cover OpenAI Chat / Responses, Anthropic Messages and Gemini, plus any compatible endpoint.
- **Lightweight like pi, with a real security boundary.** The same single-binary class, plus a per-call approval gate and an OS sandbox (`sandbox-exec` / `bubblewrap`): reads stay in the workspace, writes in the project and temp dirs, the network is off by default, and credentials are unreadable.
- **Easier to customize than codex-cli.** Pure Go: one language, one binary, no Node/Python runtime. A new tool, provider or approval rule is one `go build` away.
- **~50–100 MB resident.** Top tier for this class of agent, so it can stay open all day.
- **Extensible without changing the core.** `/extensions` manages declarative CLI tools, standard MCP services, legacy RPC plugins and Skills. Sources are explicitly trusted, and tool calls still pass through the same approval gate. See [the extension guide](docs/extensions-usage.md).
- **Third-party clients live in their own repository.** [`golder-extras`](https://github.com/getan/golder-extras) holds optional programs that register as ordinary MCP sources: `golder-netease` (a full-screen NetEase Cloud Music player with liked songs, personal FM/漫游, search and the play queue) and `golder-telegram`. Neither ships with Golder, appears in its first-party extension list, or is installed by it; `golder-netease connect` registers the player in one command.

<table>
<tr>
<td width="50%"><img src="docs/assets/browser-backend-agent.jpg" alt="The agent works alongside a backend shell and browser in the same workspace"></td>
<td width="50%"><img src="docs/assets/browser-backend-browser.jpg" alt="The agent inspects a browser page while the backend shell shows the build output"></td>
</tr>
</table>

## More features

- **Desktop, terminal or headless**: use Golder GUI for a native graphical workspace, `golder workspace` for split panes, or plain `golder` in an existing terminal multiplexer. `--no-tui` falls back to the line-based REPL, and `golder -p "..."` runs headless for scripts and CI.
- **Built-in toolset**: file reading, patch editing, ripgrep code search, shell sessions, todo lists, web fetch, web search, and more (see [Built-in tools](#built-in-tools)).
- **Credential redaction**: tool output, prompts, assistant text, compaction summaries, memory and session files are scanned before they reach the provider; AWS/GCP/Azure/GitHub/GitLab/Slack/Stripe/OpenAI/Anthropic/JWT/PEM/DB URL rules, four modes (`off | observe | redact | block`), and an audit log that records rule names and hashes only.
- **Many providers**: defaults to the OpenCode gateway, with 19 built-in gateways (OpenAI / Anthropic / OpenRouter / DeepSeek, …) and any OpenAI-compatible endpoint.
- **Sessions and branches**: `/resume` switches sessions (this project by default, `--all` for every project), `/fork` branches from any historical message, `/clone` duplicates the current session, `/tree` navigates the branch tree, `/export` `/import` round-trip session archives, and `/rewind` rolls back files and conversation together.
- **Approvals and sandboxing**: four permission modes (read-only / ask / auto / full-access); sandbox-tier calls run isolated automatically — `sandbox-exec` on macOS, `bubblewrap` (bwrap) on Linux (must be installed). The sandbox is a whitelist: reads are limited to the workspace, the system runtime and two git config files (`~/.gitconfig`, `~/.config/git/*`), so everything else under `$HOME` (shell rc files, SSH/GPG keys, `~/.config/*`, credentials, history) is unreadable; writes default to the workspace, the temp dir, and explicitly granted write roots; the network is off by default. **A path grant can be remembered from the dialog**: reads answer to `a` (this session) / `s` (remembered); the write question raised by a patch outside the workspace answers to `y`/`a`/`s`; the write rows of the escalation and re-admission dialogs are `w` (this session) / `s` (remembered); the remembered form writes `~/.golder/grants.json`. The same file is inspected and maintained with `/boundary readable|writable list|add|rm`, and a machine that cannot edit a file (a script, a container) uses the `GOLDER_READABLE_ROOTS` environment variable instead. A toolchain living under `$HOME` is re-admitted with `GOLDER_SANDBOX_READABLE`. When a denial blocks a legitimate command the model can request escalation (`require_escalated`) with a justification. That is one more capability question inside the *same* review, not a second approval round: **under auto the level is the whole answer** — `allow`/`confirm` runs the call outside the sandbox and says so, `contain` keeps it isolated, `deny` blocks; under ask the dialog lists `run outside the sandbox` with the other needs and `y`/`a`/`s` grants it; `enforce` always contains. A command the sandbox denies outright is offered its path once per path per run: auto lets the reviewer decide (no popup), ask asks you, and a yes re-runs the command contained.
- **Long-task support**: `/compact` context compaction, context-budget tools, autonomous `/goal` runs, `/btw` side questions, explicitly requested sub-agent dispatch, persistent memory and `/dream` consolidation.
- **Out-of-workspace reads need your answer**: the read-only tools (`read` / `grep` / `find` / `ls` / `view_image`, plus the file operands a `bash` command exposes) read the workspace and nothing else until you say so — the dialog offers "just this read", "allow reading this directory (this session)" or "remembered" (written to `grants.json`), and a sub-agent in the TUI or REPL asks through the same dialog, titled with its origin (`(from task)`) — the person is right there watching the batch, so the only runs with nobody to ask are headless ones and process-isolated children, which fail closed with the path and the setting that would allow it. No permission mode waives the question (full-access turns off review, not consent). Pre-grant a directory with the `GOLDER_READABLE_ROOTS` environment variable, or with `/boundary readable add <path>` (written to `grants.json`, so it survives a restart; both also widen the sandbox read whitelist); credential paths (`~/.ssh`, `~/.zshrc`, …) can never be granted.
- **Selective proxy routing**: `/proxy` selects providers independently and can route Chromium panes with `browser on`; unselected providers and browsers connect directly and never inherit the shell's `HTTP_PROXY` / `HTTPS_PROXY`.
- **Skills and templates**: skills under `~/.agents/skills` are registered as `/commands` (none ship built-in; an absent directory means zero extra commands); prompt templates and project `AGENTS.md` load automatically.
- **A first-class agent inside tuios / herdr**: run golder in a [tuios](https://github.com/Gaurav-Gosain/tuios) window or a [herdr](https://github.com/herdrdev/herdr) pane and it reports its own state, so it appears on the rail/sidebar (working / waiting on you / idle / done), its approvals and questions land in the Inbox, and a daemon restart brings the conversation back with `golder --resume <session>`. **Neither host has to change, and only one has to be told anything**: tuios needs a harness manifest, which `golder host-compat install` writes into `~/.config/tuios/harnesses/`; herdr needs nothing installed, because the report itself names the agent. tuios can also answer a prompt from the Inbox for you — that path reads the manifest's screen rules, so **a reworded approval dialog has to be matched by an edit to that manifest** (see `internal/hostcompat/README.md`). `golder host-compat status` says which host it found and what is missing; `GOLDER_HOST_REPORT=off` disables reporting.

## Install details

### One-liner (Linux / macOS)

```bash
# 1) Site mirror (more reliable on many mainland-China networks)
curl -fsSL https://golder-cli.pages.dev/install.sh | sh

# 2) Raw GitHub URL (use when pages.dev is unreachable — e.g. Alibaba Cloud ECS)
curl -fsSL https://raw.githubusercontent.com/getan/golder/master/install.sh | sh
```

Both fetch the same script (the site mirrors it from the main repo at deploy time); pick whichever your network reaches. If neither works, prefix the raw URL with a mirror, e.g. `curl -fsSL https://ghfast.top/https://raw.githubusercontent.com/getan/golder/master/install.sh | sh`.

The script verifies the archive's sha256; downloads try GitHub directly first and then fall back to community mirrors (`ghfast.top`, `ghproxy.net`, `gh-proxy.com`, `gh.zwy.one`); an attempt that connects but delivers no data for 15s, or that keeps averaging below 50 KB/s across a 15s window, is abandoned for the next source. `checksums.txt` follows a trust ladder: GitHub direct first, and when only mirrors answer, every responding source must agree on the digest for this archive — a disagreement aborts as possible tampering, so a single mirror cannot vouch for an archive it poisoned (a lone reachable mirror still installs, with an explicit warning). `GOLDER_MIRROR` overrides the list (whitespace-separated URL prefixes, prepended to the original URL) or disables mirroring with `off`.

`GOLDER_VERSION` picks a version and `GOLDER_INSTALL_DIR` sets the install directory (default `/usr/local/bin`, falling back to `~/.local/bin` when not writable). On Windows, download the `.zip` from [Releases](https://github.com/getan/golder/releases).

### Homebrew (macOS / Linux)

```bash
brew install getan/tap/golder
```

Interactive CLI startup offers a newer release with **Update now**, **Skip this
time**, and **Skip this version**. A skipped version stays skipped until a newer
release; `golder update` remains available explicitly. Checks use a 24-hour
cache and wait at most 800 ms on a cache miss; a slower check is saved for the
next launch. Scripts, CI and non-terminal input/output never receive a prompt.
Set `update_check = false` in `config.toml`, `GOLDER_NO_UPDATE_CHECK=1`, or
pass `--no-update-check` to disable startup checks. Homebrew installs use
`brew upgrade golder`; unknown or package-managed locations and Windows require
updating by their original installation method. A custom standalone location
can be identified by setting `GOLDER_INSTALL_DIR` to its absolute directory.
Successful updates never restart Golder automatically: rerun the command.

Long-running TUI sessions also check once per hour without interrupting input or
tasks. A newer release adds a small `/update` hint near the composer, not a popup.
Run `/update` for upgrade instructions, **Do not remind again this session**, or
**Skip this version**; `/update check` explicitly refreshes metadata. Automatic
hourly checks honor the same opt-outs above. No background download or install
is performed. GUI and TUI share the hourly scheduler and version comparison.

### Build from source

Requires Go 1.27 or newer:

```bash
git clone https://github.com/getan/golder.git
cd golder
go build ./cmd/golder      # produces ./golder
go install ./cmd/golder    # installs to $GOPATH/bin
```

## Configuration

### API keys at a glance (important)

| Purpose | Environment variable | Notes |
|---------|----------------------|-------|
| Default gateway | `OPENCODE_API_KEY` | The `opencode-go` subscription gateway (default provider) |
| Zen gateway | `OPENCODE_ZEN_API_KEY` | `opencode-zen`, billed separately with its own key |
| Web search (first) | `TAVILY_API_KEY` | Tavily, LLM-optimized results |
| Web search (second) | `EXA_API_KEY` | Exa, returns highlight snippets |
| Other gateways | `<PROVIDER>_API_KEY` | e.g. `DEEPSEEK_API_KEY`, `XAI_API_KEY`; full list in `golder --help` |

Web search picks a backend automatically in the order **Tavily > Exa > DuckDuckGo**: when neither key is set it falls back to keyless DuckDuckGo (which needs a proxy from mainland China).

### OpenCode (default)

golder defaults to the `opencode-go` gateway with model `deepseek-v4.1-flash` and thinking level `max`. Set the key and go:

```bash
export OPENCODE_API_KEY=...
golder
```

If your network cannot reach `opencode.ai` directly, point golder at a proxy; **the proxy exit does not have to be in the US** — any working route is fine:

```bash
export GOLDER_PROXY=http://127.0.0.1:7897
```

#### Muse / Grok regional and opt-in requirements (important)

- **Only `muse-spark-*` and `grok-*` require a US egress IP**; other models served through the gateway (DeepSeek, Qwen, MiniMax, GLM, Kimi, …) connect directly with no proxy needed.
- **Muse Contributor models require the "allow data sharing to improve the model" opt-in**, otherwise calls fail with `This model collects data used to improve its quality and requires explicit opt in`. The toggle lives on your OpenCode workspace's Go page:

  ```text
  https://opencode.ai/auth                                       # sign in
  https://opencode.ai/workspace/<your-workspace-id>/go           # enable the data-sharing toggle
  https://opencode.ai/docs/go/                                   # Go plan models and pricing
  https://dev.meta.ai/docs/pricing-rate-limits#contributor-tier  # Meta contributor-tier terms
  ```

- golder automatically uses the Responses protocol for Muse models; no manual setting needed.

Calling Muse through a US-exit proxy:

```bash
export GOLDER_PROXY=http://127.0.0.1:7897    # node must be a US exit
golder -m muse-spark-1.3-contributor
```

### Proxy routing (/proxy)

`/proxy` opens an interactive picker: arrow keys select a provider or `browser`, Enter toggles and saves, Esc exits. Or type it directly:

```text
/proxy url http://127.0.0.1:7897
/proxy browser on
/proxy openai on
/proxy anthropic on
/proxy deepseek off
```

The proxy address, browser switch and provider selection are independent. `GOLDER_PROXY` overrides the saved address but does not proxy every provider or browser automatically; unchecked routes connect directly and never inherit `HTTP_PROXY` / `HTTPS_PROXY`. Provider changes apply to the next request. Browser changes apply when a browser pane is next opened, so close and reopen an existing pane after toggling it. Browser proxy URLs are passed explicitly to Chromium, never through ambient environment; credentials and URL paths are refused. Until the first explicit provider selection is saved, OpenCode's historical default holds: a configured address routes the OpenCode gateways.

The selection is saved in `~/.golder/proxy.toml` and survives restarts. Provider changes apply to the next request; the browser switch applies the next time a browser pane opens:

```toml
url = "http://127.0.0.1:7897"
browser = true
providers = ["openai", "anthropic"]
```

### OpenAI relays

Set the relay address via `OPENAI_BASE_URL`; whether it goes through the proxy is controlled separately by `/proxy`:

```bash
export OPENAI_BASE_URL=https://relay.example.com/v1
golder --provider openai
```

Chat uses that address, model discovery requests `/models` under the same base, and the cache is keyed by the effective address. `/provider` and `--help` list each provider's API-key and `*_BASE_URL` variable names; the picker's detail pane shows the effective address, its config source, and proxy status. `BASE_URL` is optional — unset means the provider's official default.

### Config file

The global config lives at `~/.golder/config.toml`, with keys mirroring the CLI flags (flags win when both are set):

```toml
provider = "opencode-go"
model = "deepseek-v4.1-flash"
thinking_level = "max"            # global fallback; per-model defaults live in [thinking_defaults]
# base_url = "https://..."        # override the provider's default endpoint
# api_key = "..."                 # prefer an env var or a credential reference
# credential = "my-key"           # references an AES-256-GCM encrypted named credential
```

In the desktop GUI, **Settings → Providers** saves the Base URL and encrypted credential reference separately for each provider. All its models share that connection. A blank reference name for a new key uses `<provider>-default`, such as `opencode-go-default`. The **Default model protocol** setting applies only to that model; leave it on **Auto** to use the same provider/model selection as the TUI. Other models use Auto. `openai/chat` is the display name for Chat Completions; the existing `openai` config value still works.

Environment variables override file values: `GOLDER_MODEL`, `GOLDER_PROVIDER`, `GOLDER_THINKING_LEVEL`, `GOLDER_PERMISSIONS`; CLI flags take highest precedence. A project can also carry `.golder/config.json` overriding `model` / `provider` / `thinkingLevel` / `hooks` — loaded only when the directory is trusted.

### tuios shell integration (zsh / bash, recommended)

We recommend running golder inside a tuios pane. To use tuios's window and command management to the full extent — especially `tuios run`, `wait-for command-finished`, and `capture-pane --last-command` — the pane's shell must emit OSC 133 command marks. Without them those operations fail with `no_shell_integration`, and golder's built-in `tuios run` can only use its fallback path. The marks are not needed for `list`, `capture`, or `wait` conditions such as `window-output` / `window-idle`.

Append the matching block to the end of your shell rc file, after prompt initialization such as Starship, Powerlevel10k, or oh-my-zsh.

#### zsh

```zsh
# ~/.zshrc: mark commands for tuios run (OSC 133)
autoload -Uz add-zsh-hook
_tuios_osc133_precmd()  { local s=$?; print -n "\e]133;D;$s\a\e]133;A\a"; }
_tuios_osc133_preexec() { print -n "\e]133;C\a"; }
add-zsh-hook precmd _tuios_osc133_precmd
add-zsh-hook preexec _tuios_osc133_preexec
PS1+=$'%{\e]133;B\a%}'
```

#### bash

```bash
# ~/.bashrc: mark commands for tuios run (OSC 133)
# Needs bash 4.4 or newer. Older bash, such as macOS /bin/bash 3.2, ignores
# PS0, so it marks prompts and never commands, and run refuses the pane.
PROMPT_COMMAND='printf "\e]133;D;%s\a\e]133;A\a" "$?"'${PROMPT_COMMAND:+";$PROMPT_COMMAND"}
PS0='\e]133;C\a'
PS1+='\[\e]133;B\a\]'
```

macOS's `/bin/bash` is 3.2 and ignores `PS0`; install bash 4.4+ (for example `brew install bash`) and use it as your login shell, or use zsh.

New tuios panes pick this up automatically. An already-open pane must be reloaded:

```bash
source ~/.zshrc      # zsh; or exec zsh
source ~/.bashrc     # bash
```

Then verify with:

```bash
tuios doctor shell
```

The current pane's `marks_commands` should be `true`; old panes remain `false` until reloaded.

This shell integration is separate from `golder host-compat install`: the former lets tuios see command boundaries, while the latter writes golder's state, approvals, and questions into tuios's harness manifest for the rail and Inbox. Configure both for the best experience.

### Other providers

Switch to any conversation gateway with `--provider <name> -m <model>`; API keys are read from the `<PROVIDER>_API_KEY` convention (e.g. `DEEPSEEK_API_KEY`, `ZAI_API_KEY`). The full list is in `golder --help`, which marks the one exception: `typesafe` is the reviewer's decision model, it does not carry a conversation, and it is routed with `/proxy` alone. For custom endpoints, specify protocol and address directly:

```bash
golder --provider deepseek -m deepseek-v4-flash -p "explain this code"
golder -P openai -u https://my-gateway.example.com/v1 -m my-model -k "$MY_KEY" -p "..."
golder -m ollama/qwen2.5-coder -u http://localhost:11434/v1 -p "..."   # local Ollama
```

### Models and reasoning levels

`/model` lists the current gateway's models and annotates the reasoning levels each supports; in the TUI, picking a model flows into a level picker (Esc cancels the whole switch), and `/model <n|id> <level>` does both in one step. To change only the level, use `/model think <level>` (bare, it reports the current one) — the level belongs to the model, so `/model` owns both.

**Default levels are saved per provider + model**: `/model default <id|n> [level]` (and `d` on a level row in the TUI picker) writes `[thinking_defaults]` in `config.toml`, keyed by `provider/model`. A default set for one gateway's model therefore leaves its sibling models and every other provider alone; `/provider` adopts only the new gateway's default model's saved level (with none saved it keeps the current session's level), and the picker's `(default)` tag is scoped to the current provider+model.

```toml
[thinking_defaults]
"opencode-go/deepseek-v4.1-flash" = "max"
"commandcode/deepseek/deepseek-v4.1-flash" = "high"
```

The top-level `thinking_level` is still the global fallback when no per-model level is saved. The first per-model save migrates the old global value to every provider/model in `[model_defaults]`, then removes the top-level key. `--thinking-level` / `GOLDER_THINKING_LEVEL` still take precedence over configured defaults.

`/provider` lists every built-in gateway with the environment variables it needs and whether one is already configured (ready ones first); `/provider <name>` switches to it using the gateway's default model. The reviewer's decision model (`typesafe`) is listed in its own final section and refuses the switch: it answers the reviewer's typed questions rather than carrying a conversation, and is routed with `/proxy`. In the TUI, `/provider` is an arrow-key picker that leaves the decision model out.

**Default provider (which gateway a new session opens with)**: `/provider default <name>` writes it into the `provider` line of `~/.golder/config.toml` (`/provider default` shows it, `/provider default off` clears it). When the file already pins a `model`, that line is rewritten to the new gateway's own default model — a model id belongs to the gateway that serves it. Rows carry `(default)` for it and `(current)` for this session's gateway; the two can differ. In the TUI picker, `d` sets the highlighted row as the default without leaving the list. The edit touches only those lines: comments and every other setting survive.

Level metadata comes from models.dev (a gateway's own `/models` only lists ids). Both the model list and the level table are cached on disk in `~/.golder` for 24 hours, so each gateway is queried about once a day rather than once per session.

## Built-in tools

Tools are rooted at the working directory; `--no-tools` disables them all, and `--allowed-tools` / `--disallowed-tools` provide tool-level admission (deny wins, sub-agents inherit, `--approve` cannot widen it).

| Tool | Description |
|------|-------------|
| `read` | Read a text file by path, with offset/limit, line numbers in the output |
| `view_image` | Attach a local image (PNG/JPEG/GIF/WebP, ≤8MiB) to the model as an image block |
| `apply_patch` | Add/update/move/delete multiple files in one patch call, returning a per-file diff |
| `grep` / `find` | ripgrep-backed content search / filename lookup; `path` takes one directory or a list, `exclude` drops and `glob`/`type` keep files, `limit` caps results (default 1000); skips `.gitignore`d and binary files |
| `bash` | Run shell commands with streaming output; a command that outlives the wait window becomes a session with a `bash_id`; `tty=true` for interactive programs |
| `write_stdin` | Poll a bash session, write input, or send an interrupt (`\u0003`) |
| `todo` | Structured task list (pending / in_progress / completed) |
| `webfetch` / `websearch` | Fetch a page as Markdown / search the web (backend auto-selected: Tavily / Exa / DuckDuckGo) |
| `task` | Dispatch a sub-agent; `context=fresh` (default: project rules and git status, no parent conversation) or `context=fork` (inherits the parent conversation and system prompt); the tool boundary still comes from the parent |
| `android_use` | Operate another Android app on the phone (Android client): `background_open_app` / `background_observe` / `background_tap` run it on a background virtual display through a user-consented shell helper, while `observe` / `tap` / `type` act on the visible screen after a handoff; launching is background-only once that control is enabled, and the person's existing main-screen tasks are left alone |
| `memory_search` | Search persistent memory (BM25 full-text index) |
| `get_context_remaining` / `new_context` | Check the remaining context budget / request a fresh context window |
| `schedule_create` / `schedule_list` / `schedule_delete` | Session-local reminders that return to the conversation when due (not persisted) |

The agent chooses `task`'s `context`: `fresh` for independent fan-out, `fork` to continue work already discussed in the parent. Both share the cwd, file tree and parent authorization boundary and preserve the complete system instructions, including a custom `--system-prompt`. A fresh child gets no parent conversation; its optional git brief reads at most 40 lines/8KiB and is skipped on timeout or cancellation. A fork uses the live model/provider, effort and compaction settings at dispatch, with an independent budget and no parent-history writes. It compacts inherited history before the first request when already at the threshold, and still returns only its final report.

Delegation needs an explicit request: spawn only when the user or applicable `AGENTS.md` or loaded skill instructions explicitly ask for sub-agents, delegation, or parallel agent work. Requests for depth, thoroughness, research, investigation, or detailed analysis do not count as permission; if in doubt, do the work yourself. Once authorized, plan locally first: keep the immediate blocking step, and delegate only concrete, bounded sidecar work that materially advances the task and can run alongside your own; a whole job you could finish yourself is not one. Do not duplicate work or issue another task call on the same unresolved thread unless the new ask is genuinely different. Give parallel editors non-overlapping file ownership, and keep the parent out of those files while they run. Serialize overlapping edits, or explicitly set up separate worktrees and integrate afterward. While a child runs, do meaningful non-overlapping work instead of waiting by reflex, and do not redo its task. The parent reviews results, integrates changes and checks tests. This guidance does not change tool access, approvals or sandbox permissions.

**Per-turn memory recall (off by default)**: besides the `memory_search` tool there is an automatic channel — the latest user message is used as a BM25 query, and a hit is injected as a `<system-reminder>` into that turn's request (request only: never history, never the transcript). It ships **off**, because an injection is a context cost paid on every turn: `/memory recall on|off` toggles it (writes `[memory] recall` in `config.toml`, effective immediately). When it is on, guards apply: the query needs at least 2 units (latin words / CJK bigrams — "继续" and "ok" do not count), a hit must share at least 2 of them, and the index reconcile runs at most every 30 seconds (`recall_reconcile_seconds`; `0` = every turn, negative = never), because that step walks every memory file. The `/memory` report shows the policy and the last decision (injected or skipped, the query, the matched files), so a sudden recall can be explained.

During a `/goal` run, two extra goal-control tools (`goal_complete` / `goal_blocked`) are mounted, visible only inside the autonomous loop.

## Slash commands

Typing `/` in the TUI opens a categorised menu (arrow keys to pick); `/help` prints the same grouped list. The TUI and the REPL expose exactly the same commands.

| Category | Commands |
|----------|----------|
| General | `/help` `/status` `/exit` |
| Session | `/resume` `/compact` `/fork` `/clone` `/tree` `/rewind` `/export` `/import` |
| Model | `/model` `/provider` `/proxy` |
| Memory | `/memory` `/dream` |
| Permissions | `/permissions` `/trust` `/boundary` `/grants` |
| Modes | `/goal` `/btw` `/remote-control` |
| Extensions | Skills, plugins and prompt templates, tagged by source |

Notes:

- `/compact` immediately summarizes the context once; `/status` includes the session id, message count, creation time, and context usage (the former `/session` is folded in).
- **Ctrl+C behaves the same everywhere**: while a run is in flight one press requests the interrupt (it prints `(interrupting…)` and settles on the single line `Interrupted.`); pressing again during the same run neither repeats the notice nor quits early. Idle, the first press discards a draft (and says so) or, on an empty composer, only arms the quit (`Press Ctrl+C again to quit.`) — matching codex, there is no "double-press to force-quit mid-run", so a stray press cannot drop an unsaved turn. Esc interrupts exactly like Ctrl+C.
- **Ctrl+Z suspends**: pressing Ctrl+Z in any state hands the terminal back to its own job control (bubbletea releases the terminal and raises SIGTSTP), and `fg` resumes with the layout re-laid out for the current size — matching codex and every other terminal UI.
- **`!command` passthrough**: a composer line starting with `!` runs locally — no model call, no approval, no sandbox — and joins the conversation as codex's user-role `<user_shell_command>` record (command, exit code, duration, and head+tail bounded output), so the model sees exactly what you ran and what came back. The TUI announces a live `• Running …` card that streams the command's output and settles as `• You ran …`; a record that lands mid-run is parked and merged once the run drains, so it never races the loop that owns the context. Works in both the TUI and the REPL, ↑ recalls the raw `!` line, and a bare `!` prints the usage hint.
- One subject per command: `/trust` answers only whether side-effect tools may run in this directory, `/boundary` only which paths outside the workspace may be read or written, `/permissions` only the approval mode, and `/grants` is the table itself. `/grants list` shows **every** row, not just the ones in force here: each saved decision sorted by path with the current directory marked, the session-only grants that are not on disk at all, the refusals it remembers, and the file it read. `/boundary list` prints both path-grant kinds with their provenance and the file they come from, and how to change them. `/trust status` still answers only the narrower "what applies to this directory".
- **Resuming rebuilds the system prompt from the current binary**: the tool guide, environment block (working directory, date, whether ripgrep is installed), AGENTS.md and the skill list are regenerated as of NOW instead of reusing the copy frozen in the session file — a session written days ago otherwise carries its creation date and ignores AGENTS.md edits. Your own words are kept: the `--system-prompt` base and `--append-system-prompt` blocks recorded with the session are carried over, and flags given on this launch win. The session file still records the prompt the session was created with, which is what `/export --include-system-prompt` shows.
- `/resume`, `/fork`, `/tree` and `/rewind` are arrow-key pickers in the TUI and numbered selections in the REPL. A bare `/resume` lists **this project** only (a project is the repository containing the launch directory, so a repo root and its subdirectories share one history) and every row carries the directory it ran in; `/resume --all` lists every project, and a filtered or out-of-range list names `--all` instead of hiding sessions silently. `--resume <id>` and `/resume <id>` always resolve across the whole store.
- Every skill directory under `~/.agents/skills` adds one `/command`; a fresh machine without that directory shows an empty Extensions group. Use `GOLDER_SKILLS_DIR` to relocate it or `--no-skills` to disable it entirely.

## Usage

```bash
# Recommended: the built-in split-pane workspace (agent / shell / browser; Ctrl+b d detaches)
golder workspace

# Already used to a terminal multiplexer (tuios / herdr / tmux / zellij / screen):
# run the single agent in its pane instead of nesting a workspace
golder

# Headless: print only the final answer text
golder -p "read the README and summarize this repo"

# Line-delimited JSON events (the first event carries session_id) for scripts
golder -p "list all Go files" --output-format stream-json

# Resume this project's most recent session (falls back to the newest of any
# project and says which directory it came from)
golder --continue
golder --resume <session-id>
golder -l                     # list every project's sessions, with their directories

# Session export / self-update
golder session export <session-id> --format md --output talk.md
golder update

# Be recognised inside tuios / herdr (see Features)
golder host-compat status      # which host, and what is missing
golder host-compat install     # write tuios's harness manifest (herdr needs none)
golder host-compat uninstall   # remove only what golder wrote
```

`golder update` resolves the latest tag via the site endpoint (reachable from mainland China, no rate limit), falling back to the GitHub API. Release downloads use the same direct → mirror chain as the installer: the archive is still verified against the release's `checksums.txt` (a corrupt copy fails over to the next source), and `checksums.txt` itself prefers GitHub direct — mirror-served copies are accepted only when all responding sources agree on the digest (a lone reachable mirror is accepted with a warning on blocked networks). `GOLDER_MIRROR=off` disables mirroring.

### The approval envelope

The four modes decide *whether* a call may run; the envelope decides *where*. This revises the "sandbox-tier" line above:

- An approved command whose whole effect is enumerable (`git push`, `go test`, `ls`, `cargo build`, …) runs on the host, marked `·unconfined`, with `details.envelope: bare`.
- Variables, substitutions, interpreters or wrappers (`bash`/`python`/`make`/`docker`/`env`, …), and credential paths stay contained (`sandbox`).
- Native file tools (`read`/`grep`/`find`/`ls`/`view_image`/`apply_patch`) executed by the one-shot `toolworker` sandbox carry `·sandbox` too; the in-process fallback (`full-access`/direct/no runner) carries `·unconfined`. Tools outside the OS sandbox (`todo`/`websearch`/`webfetch`) carry no marker.
- `GOLDER_SANDBOX=enforce` still contains every call, ahead of the envelope; `full-access` is unchanged.

Network is a separate dimension, decided **per call**: there is no persisted network allowlist and no `/network` command. A command that needs egress declares `network:"on`, and that capability joins the external-path and sandbox-escape needs in one consent decision. Under `auto`, a reviewed allow/confirm carries the declared network, and contain keeps it only when the reviewer granted it; `ask` puts it in the same dialog; `read-only` denies it; `full-access` does not ask. The envelope only chooses where an approved call runs; it neither grants nor withholds network.

### Permission modes

Approval for mutating tools (`bash` / `apply_patch`) is governed by four modes, starting at `auto`; switch at runtime with `/permissions`, or set `--permissions <mode>` / `GOLDER_PERMISSIONS`:

| Mode | Behavior |
|------|----------|
| `read-only` | Read-only; mutating calls are refused |
| `ask` | The current model reviews each mutating call: low risk passes, contain-tier calls are contained, the rest asks you (denied when there is no input) |
| `auto` (default) | The model reviews every mutating call: low risk passes, contain-tier calls are isolated, high risk is denied — each with a one-line reason |
| `full-access` | No review, no sandbox; only the static hard-deny list (`sudo`, `rm -rf /`, …) remains |

The first launch in a directory asks whether to trust it; `--approve` grants one run up front. An untrusted directory can also allow reads alone for the session (`read` / `grep` / `find` / `ls` / `view_image`): pick `Allow reads in this folder (this session)` in the TUI dialog, or press `a` in the REPL — commands and network reads still ask, and `/trust off` revokes the reads grant with the rest. **The first-run trust dialog** answers to `s` (remembered), `p` (this session), `n` (remembered refusal) and Esc (cancel); **the mid-run trust question** has its own keys — `y` for once, `a` for reads in this folder this session, `p` for all tools here this session — and it never writes to disk: persisting a directory is the launch picker's job. For OS-level isolation see [docs/sandboxing.md](docs/sandboxing.md).

### Common flags

| Flag | Description |
|------|-------------|
| `-p, --print` | The prompt for headless mode (positional args work too) |
| `-m, --model` / `--provider` | Choose model and gateway |
| `-a, --approve` | Trust the working directory for this run, skipping per-call confirmation |
| `--thinking-level` | Reasoning level: `off` / `minimal` / `low` / `medium` / `high` / `xhigh` / `max` |
| `--no-tools`, `--allowed-tools`, `--disallowed-tools` | Tool-level admission control |
| `--no-skills`, `--no-prompt-templates` | Disable skill / prompt-template discovery |
| `--no-tui` | Use the line-based REPL instead of the full-screen TUI |
| `--no-animations` | Disable decorative agent-TUI animations; automatic over SSH |

See `golder --help` for the complete list.

## Directories and environment variables

| Path / variable | Purpose |
|-----------------|---------|
| `~/.golder/config.toml` | Global configuration |
| `~/.golder/proxy.toml` | Proxy address, provider selection and browser switch saved by `/proxy` |
| `~/.golder/sessions` | Session storage (JSONL) |
| `~/.golder/.credentials.yaml` | AES-256-GCM encrypted named API-key and extension credentials |
| `~/.golder/.credential-key` | Automatically generated local encryption key (0600) |
| `~/.agents/skills` | Skills directory (registered as `/commands`; absent means no extension commands) |
| `GOLDER_HOME` | Override the `~/.golder` base directory |
| `GOLDER_SKILLS_DIR` | Override the skills discovery directory (default `~/.agents/skills`) |
| `GOLDER_PROXY` | Proxy address for selected providers; takes precedence over the `/proxy`-saved address |
| `GOLDER_SANDBOX` | Execution isolation: `off` / `auto` (default: approved bash calls are contained; a fully enumerable envelope runs bare) / `enforce` (all calls contained, and a runner is required) |
| `GOLDER_STREAM_MAX_RETRIES` | Default `4` retries (`5` attempts total), shared by connection failures, idle/EOF cuts, text continuations and unexecuted local tool calls; `0` disables retrying |
| `GOLDER_STREAM_RESUME` | `0`/`false`/`off`: disable continuation of already-shown text; on by default. Unfinished local tool calls may be regenerated and execute only after a complete response; provider-executed server tools are never automatically replayed |
| `GOLDER_STREAM_FIRST_CONTENT_TIMEOUT` | budget for the first content frame (Go duration, default `2m`); a timeout re-issues the request and no longer widens per attempt |
| `GOLDER_STREAM_IDLE_TIMEOUT` | window with no bytes at all (Go duration, default `90s`); SSE keep-alives do not count as content progress |
| `GOLDER_SANDBOX_READABLE` | Extra sandbox read roots (colon/comma-separated absolute paths), e.g. `/Volumes/External:$HOME/miniconda3` |
| `GOLDER_READABLE_ROOTS` | Directories the read-only tools (read/grep/find/ls/view_image) may reach without asking (colon/comma-separated); same as `/boundary readable add`, and also widens the sandbox read whitelist |
| `GOLDER_MIRROR` | Download mirrors for self-update / the installer: whitespace-separated URL prefixes, or `off` to disable (default falls back to community mirrors when GitHub is unreachable) |
| `GOLDER_HOST_REPORT` | Host reporting: `off` disables it; `tuios` / `herdr` forces one (default detects the pane's environment; outside a host nothing is reported) |
| `GOLDER_TUI_TRACE` / `GOLDER_STARTUP_TRACE` | Opt-in diagnostic trace path. Covers process start and the TUI on one clock, mode 0600, recording stages/counts/durations only — never input, paths or credentials. See [TUI latency diagnostics](docs/tui-latency.md#startup-trace) |
| `GOLDER_NO_ANIMATIONS` | `1`/`true`/`yes`/`on`: disable decorative agent-TUI animations; also enabled automatically by `SSH_TTY` or `SSH_CONNECTION` |
| `OPENAI_BASE_URL` and other `<PROVIDER>_BASE_URL` | Override a provider's chat and model-listing endpoint |
| `TAVILY_API_KEY` / `EXA_API_KEY` | Web-search backend credentials (Tavily / Exa) |
| `~/.golder/model-catalog.json`, `reasoning-catalog.json` | 24h caches of the model list / reasoning levels |
| `OPENCODE_API_KEY`, `OPENCODE_ZEN_API_KEY` and other `<PROVIDER>_API_KEY` | Provider API keys (`opencode-go` uses `OPENCODE_API_KEY`; `opencode-zen` only `OPENCODE_ZEN_API_KEY`) |

## Community

- Found a bug? [Open a bug report](https://github.com/getan/golder/issues/new?template=bug_report.yml).
- Have a feature idea? [Start a feature request](https://github.com/getan/golder/issues/new?template=feature_request.yml).
- Want to contribute? See [CONTRIBUTING.md](CONTRIBUTING.md) and the current [good first issues](https://github.com/getan/golder/labels/good%20first%20issue).
- Have a question or want to share how you use golder? Join [GitHub Discussions](https://github.com/getan/golder/discussions).

## License

[MIT](LICENSE)
