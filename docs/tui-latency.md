# TUI latency diagnostics

When keys are delayed, separate **terminal input → decoder → Update → View →
terminal write → terminal display**. A splash animation finishing at the same
time is not proof that it blocked the keyboard.

For model latency, see [Provider timing and transport options](provider-latency.md).
`first_sized_view_ms` is process start to first sized View construction, not
terminal paint or time to first model output.

## Capture a timing trace

With a build containing this diagnostic, run on the affected machine:

```sh
trace_file=$(mktemp /tmp/golder-tui-timing.XXXXXX)
GOLDER_TUI_TRACE="$trace_file" golder
printf 'Timing log: %s\n' "$trace_file"
```

`GOLDER_STARTUP_TRACE` is an alias for the same file. One file now covers both
process start and the full-screen TUI (see [Startup trace](#startup-trace)); it
is appended, created (or tightened) to mode `0600`, and opened at most once per
process.

During the first few seconds, move the trust selection with ↑/↓, answer it, and
type a short dummy string in the composer. Click a status-bar segment to pin and
unpin it. Quit without submitting. Note roughly when each action happened.

The trace is opt-in and appends to a file created with mode `0600`. It records
relative and UTC timestamps, terminal environment/capabilities, input byte
counts, event **types**, phase stages, counts, and timings for startup, Update,
View and terminal writes. It does **not** record keys, paste contents, prompts,
responses, session IDs, working-directory paths or credentials. Use a local path
such as `/tmp`; a slow network filesystem can itself distort the measurement.
An existing trace file's permissions are tightened to `0600`. Remove the file
when finished.

Tracing adds formatting and file-I/O overhead even though operation durations
exclude the diagnostic's begin/end writes; compare with an untraced run too.
Typing rhythm and byte counts are still metadata. The variable is a **path**,
not a boolean. Child processes inherit it, so each line includes the process ID
to distinguish nested TUI runs.

Do not confuse this with upstream `TEA_TRACE`, which records the **raw input and
output**, including everything typed. Do not share a `TEA_TRACE` file without
inspecting it for private content.

### Read the trace

- Long `session begin` → `session end`: session assembly before the UI starts.
- `program begin` → first `input read`/frame: Bubble Tea initialization, including
  color detection. Its default detector can run `tmux info` when `TMUX` is set.
- Input bytes arrive promptly but `KeyPressMsg` arrives late: input decoding or
  queued events. A stream of `MouseMotionMsg` is worth checking.
- Long `update begin` → `update end`: work on the UI goroutine. In particular,
  answering the first-run trust dialog currently wires/dispatches SessionStart
  hooks synchronously; a slow hook can block this particular key.
- Long `view begin` → `view end`: building the screen content is expensive.
- Long `output begin` → `output end`: stdout/PTY back-pressure. Bubble Tea holds
  its renderer mutex during output, so this can also block the event loop.
- All stages quick but the screen changes late: investigate the terminal,
  multiplexer/SSH transport and synchronized-update handling. A successful
  write only means the OS accepted bytes, not that the terminal displayed them.

## Startup trace

The trace's clock starts in `internal/diagtrace` at package initialization, not
at `tui.Run`. Every line therefore shares one timeline and carries a stage tag
after the elapsed milliseconds:

| Stage | What it covers |
| --- | --- |
| `diag` | process capabilities; terminal environment whitelist |
| `main` | argument count, flag/config/redaction/grant phases, dispatch, exit code |
| `setup` | provider resolution, tool set, memory, extension catalog, skills, prompt build; the one-time sandbox runner probe (bwrap on Linux) |
| `hooks` | dispatcher size and synchronous `SessionStart` duration |
| `session` | session store open, resumed message count, trust store, host reporting, hook wiring |
| `tui` | session/model/program phases, input/output, Update/View, git probe |

The file is opt-in; with no path every stage is a no-op. Privacy rules are
enforced by convention at each call site: stages, counts, booleans and
durations only. No prompts, keystrokes, clipboard contents, file paths,
environment values, session IDs or credentials. Plugin discovery records an
executable's basename, because that is the only way to identify which handshake
stalled; it never records the plugin directory.

### Locating a slow SSH/Linux start

1. Find the last event before the long gap. A gap between `main dispatch begin`
   and `setup begin` is command-line/config work; one after `setup begin` is
   assembly.
2. `plugin load name=... duration=...` uses the handshake's 10s ceiling. A
   single line near that ceiling names the plugin without exposing its path.
3. `hooks SessionStart source=... duration=...` is synchronous by design; a
   slow hook delays the first frame. The per-hook timeout is 60s.
4. `setup sandbox runner=... duration=...` includes the one-time bwrap namespace
   probe. A 5s value on Linux means the sandbox probe, not rendering.
5. `session resume loaded messages=... duration=...` separates session replay
   from network/model setup.
6. The first `program begin` → `window` → `view end` isolates the terminal
   handshake from Update/View cost.

`tui end` is written when the TUI returns; `diag trace end` when the process
exits. A trace ending without `diag trace end` was killed or crashed. The
existing TUI input/output/Update/View timings are unchanged, except that their
`+Nms` values are now process-relative rather than relative to `tui.Run`.

The clock starts at package initialization, so CLI configuration, tool/sandbox
setup and skill discovery are inside the window; the `tui` stage begins at
`tui.Run`. When stdin is redirected, Bubble Tea retains its own `/dev/tty`
fallback. The `io` line identifies the direct-file wrapper; the additional
metadata-only Ultraviolet observer also covers the fallback reader.

With tracing enabled, the `input` stage now separates
`cancel_reader.init.begin/end`, `reader.init.begin/end`, `stream.begin/end`,
`poll.begin/end` (the Unix epoll/kqueue/read wait), `decode.begin/end`, and
`deliver.begin/end` (queue delivery). Existing `tui input begin/read` lines
measure the underlying file read, not the preceding poll. `first view`,
`first window`, `first input read` and `first key event` mark the early timeline.
None of these contains input bytes or key text. A long `poll` span by itself is
normal while idle, not proof of a slow network or reader; correlate it with the
user's action times, decode/delivery spans and Update timestamps.

Interrupt actions log only booleans: running, approval, selection, nonempty
draft, session operation and menu state. `interrupt cancel requested`,
`run cancel invoked`, `run end received` and approval open/close events separate
key routing from cancellation settlement. `reflow`, `context_estimate`,
`initial_context_estimate`, `replay_blocks` and `persist` have begin/end spans;
the persist span includes waiting for its serialization lock. Existing
selection-copy/draft-clear/cancel ordering is unchanged. A cancelled run's
approval still settles with its real run-end event, not a speculative reset.

## Color differences are capability differences

The status bar uses filled segments at ANSI256/TrueColor, and colored text below
256 colors **locally**. SSH intentionally uses ASCII decorations and colored
text at every profile to avoid font-dependent filled blocks. This is not a
Linux/macOS switch. Common local examples:

| Terminal environment | Typical detection | Status bar |
| --- | --- | --- |
| `TERM=xterm`, no `COLORTERM` | ANSI (16 colors) | Colored text |
| `TERM=xterm-256color` | ANSI256 | Filled ribbon |
| `COLORTERM=truecolor` with a normal color terminal | TrueColor | Filled ribbon |
| `TERM=linux` (Linux console) | ANSI | Colored text |

SSH and container launchers can lose `COLORTERM` or substitute `TERM=xterm`.
Check the trace's environment and `color profile=` before changing styling.
Only advertise `xterm-256color`/truecolor if the actual terminal and every
intermediary support it; do not force truecolor merely because the OS is Linux.

## Investigation so far

On the local arm64 Linux container, driving the real executable through a
120×40 PTY showed key-to-output latency around 7–23ms while the logo ran. The
trust question also accepted its answer without a multi-second wait. Adding
simulated replies for background color, modes 2026/2027 and Kitty keyboard
negotiation did not reproduce a multi-second startup freeze. This does not
exercise a real terminal emulator or the affected user's host configuration.

A synthetic burst of 3000 mouse-motion events delayed a following key by about
440ms on that container under the former all-motion reporting, because Bubble
Tea builds View after every dispatched event. That mode was requested only to
expand a status segment on hover. The TUI now requests cell-motion reporting
(xterm 1002) on every platform: click, release, wheel and motion while a button
is held, but no motion without a button. A click pins a status segment open, so
the hover state and its repaint filter were removed. This reduces event volume
at the source; it is **not confirmation that mouse motion caused the reported
startup stall**.

### Visible tuios and real SSH follow-up

The same workspace's right-hand pane was used for a real terminal test, not just
a headless PTY. Path: tuios → Apple container interactive PTY → Linux executable.
This reproduced an additional launch race: an early Down reached Update at
7.7ms, before the asynchronous `trustPromptMsg` at 8.4ms. The key went to the
composer and the dialog then opened on its first row, appearing to ignore it.
The dialog is now armed synchronously in `withSession`, with no deferred Init
message to reopen/reset it. A deterministic test delivers keys before executing
any Init commands. The same visible test then selected session trust correctly.

A real OpenSSH loopback server was also started **inside** the Linux test
container, bound only to `127.0.0.1:22222`, using isolated test keys. The visible
path became tuios → container PTY → OpenSSH client/server → Linux executable.
The trace confirmed `SSH_TTY_set=true` and `SSH_CONNECTION_set=true`.

- With `TERM=xterm`, SSH kept the ANSI profile and colored-text status bar.
- Bubble Tea skipped its modes 2026/2027 queries on this SSH path, unlike the
  direct container PTY. Background-color and Kitty-keyboard queries remained.
- Early input during the logo reached the model at about 7.5ms after the timing
  trace started; it did not wait for the approximately 2.9-second animation.
- The fixed trust dialog accepted an early Down at about 6.6ms, before its first
  terminal frame was written at about 22.7ms. `/status` also worked through SSH.
- Those SSH traces still came from the all-motion build. Cell-motion reporting
  is the follow-up change; its event-count reduction over the same SSH path has
  not yet been measured.

These are process-relative timings, **not network-latency measurements**. The
SSH handshake is before `tui.Run`. No multi-second freeze was reproduced over
this local SSH connection. Different remote CPU load, shell/hooks, tmux, actual
terminal replies and SSH client settings remain untested. Codex working on the
same connection does not rule out terminal-protocol or event-queue differences.

The affected environment still needs a timing capture. The cell-motion change
reduces event volume at the source but has not been shown to fix the reported
stall; no logo or color-profile change is claimed as a fix.

### Query-free SSH startup and bounded resume

The later affected-host capture separated startup assembly, expensive resume
layout, delayed protocol replies and a still-unexplained first-read gap. The
ordinary agent TUI now suppresses automatic startup color/Kitty/device/mode
queries on SSH, or with `GOLDER_NO_TERMINAL_QUERIES=1`. Local negotiation is
unchanged, including local `--no-animations`. An output-only allowlisted shim
is necessary for Bubble Tea v2.0.8's unconditional Kitty query: it preserves
split-write boundaries, tty identity, output modes and explicit clipboard
requests. It never filters or reads stdin, and adds no input timeout.

SSH omits the splash and uses a plain ASCII-decorated status bar. A resumed
transcript retains all source blocks but does no Markdown rendering before the
first real geometry. Its first layout renders the newest block; existing
budgeted seed messages fill a short screen and materialize older history when
scrolled. Initial context usage is cached during session assembly. Individual
oversized blocks are not preempted or truncated. Persistence is still serialized
for durability; its new spans distinguish real disk/lock stalls before any
asynchronous-save redesign.

Regression probes use the real Bubble Tea renderer plus an OS input pipe, and
392 synthetic messages. They verify no automatic queries reach output, early
input is accepted, and all older history remains scrollable. They are **not** a
retest of the affected SSH client or its original session. The new reader/queue
and interrupt stages are needed to locate any remaining first-read/cancel gap;
no forced run-reset watchdog or changed Ctrl+C semantics is claimed as a fix.
The query switch applies to the ordinary agent, not the outer workspace client.

## Streaming repaint reduction

The token-refresh issue was reproduced independently of network latency. Before
the fix, 100 `textDeltaMsg` or accounting-only `tokenDeltaMsg` messages changed
the frame 100 times, even without a spinner or body-render tick. Updating a
spinner's accounting state was enough: Bubble Tea calls View after every
message, and View read the new count immediately. Reading the wall clock in
View could also change elapsed stats between ticks.

The display is now a timer-published snapshot:

- Deltas accumulate `pendingChars`; spinner ticks publish the count and elapsed
  time. The sub-agent panel uses the same sampled clock. Ordinary animation
  remains at 120ms; SSH / `--no-animations` keeps a static glyph and publishes
  stats once per second. No per-token count changes leak through other frames.
- Body reflow stays coalesced at 50ms locally. Reduced-motion mode (automatic
  when `SSH_TTY` or `SSH_CONNECTION` is set) uses 150ms, about 7 body updates/s
  instead of 20. This is display batching, not a delay in reading provider
  events or handling keys. Tool/turn completion still renders immediately.
- An approval closes a hidden slash menu and reserves only the overlay that is
  actually drawn. Queued previews and approval shortcut tags fit the terminal
  width, preventing an implicit terminal wrap from creating extra frame rows.

Regression checks cover identical frames throughout token bursts, correct tick
accounting (including reduced motion), immediate typing/completion, and narrow
layout. A real Bubble Tea renderer probe also feeds 16 accounting deltas spaced
beyond its frame interval: **zero terminal bytes** are emitted between ticks;
one explicit stats tick publishes the accumulated count with at most one
cursor hide/show pair. No provider is called by this probe.

The real terminal cursor is intentionally retained for IME candidate anchoring.
Bubble Tea v2 wraps changed frames with hide/show on terminals without confirmed
synchronized output; unchanged frames do not need those writes. This change
reduces the number of changed frames rather than hiding the caret permanently,
forcing an unsupported terminal capability, or forking Bubble Tea's renderer.
Font-missing glyph boxes and the moving scrollbar thumb are separate from this
repaint problem. The checks above are local model/renderer tests, not a claim
that the affected remote SSH link's end-to-end latency has been measured.
