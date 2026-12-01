# Golder's retained terminal patches

This is an unmodified module snapshot of `github.com/charmbracelet/ultraviolet`
at `v0.0.0-20260812204455-68fa937c71be` (MIT), with the narrowly scoped terminal
changes listed below. The upstream LICENSE, sources and tests are retained.
The root `go.mod` replaces the module so the workspace client, ordinary agent
TUI, and embedded browser all use **the same** corrected decoder. There is no
second stdin reader and no text-pattern filter in a composer or PTY daemon.

Local changes:

- `input_frame.go`: frame CSI/SS3/X10/OSC/DCS/APC/PM/SOS before event decoding;
  keep incomplete frames across reads and the ordinary Esc timeout; bound
  oversized reports and recover at terminators, new ESC, or interrupt keys.
  A valid UTF-8 lead byte (0xC2-0xF4) ends a CSI/SS3 frame: those frames are
  ASCII, so without this a split `ESC [` swallowed every following CJK or emoji
  character typed through an IME until an ASCII final byte arrived. Invalid
  bytes (e.g. 0xff) still stay inside the malformed frame and are never typed.
- `terminal_reader.go`: apply framing, preserve opaque bracketed paste and
  incomplete UTF-8, stop idle retry timers for protocol continuations, deliver
  bytes returned alongside EOF, and respect cancellation while sending events.
  Win32 normalization now runs per complete record and counts source bytes,
  rather than mixing normalized lengths into the original input offsets.
  A lone ESC is held for `BareEscTimeout` so a report split after its ESC can
  join the introducer instead of becoming text; a tail that still arrives
  later is decoded inside `EscTailWindow`, never typed. Any input that does
  not identify a report releases the pending Escape immediately, in order.
  A recognized report cut short by a new ESC emits a neutral
  `UnknownEvent` instead of disappearing; the host uses it to clear a pending
  quit arm before handling that Escape.
- `decoder.go`: accept the shorter eight-bit CSI X10 mouse prefix rather than
  indexing it as a six-byte seven-bit report (a fuzz-reproduced panic).
- Regression tests exercise all split positions, delayed reads, malformed and
  oversized reports, literal mouse-looking text, paste, real workspace input,
  and CJK/emoji typed immediately after a split CSI or SS3 introducer.
- `input_observer.go`, `cancelreader_other.go`, `terminal_reader.go`: opt-in,
  metadata-only `SetInputObserver` seam for reader construction, Unix poll/read,
  decode and queue-delivery timing. The default path leaves the original reader
  intact and reads no diagnostic clock; observations expose counts/types only,
  never input bytes, key text, errors or file identity. No framing or timeout
  policy changes are part of this diagnostic addition.

- `terminal_screen.go`: hide the painting cursor inside DEC 2026 transactions,
  defer queued ShowCursor sequences until painting and the final MoveTo are
  complete, and restore visibility only for a non-nil visible final cursor.
  This defends against multiplexers that sample intermediate cursor positions
  while holding cells. `terminal_screen_sync_cursor_test.go` covers visible,
  hidden and nil final cursors. CJK/wide-cell repaint correctness is unchanged.
- `terminal_screen.go`: append the final cursor position to the frame buffer
  instead of queueing `TerminalRenderer.MoveTo` after `Render` has already
  flushed the renderer. The old path lost every final cursor move, leaving the
  cursor on the last painted cell (for example the status-bar row). The inline
  hidden-cursor wrap guard uses the same direct buffer write. The cursor
  regression test is `TestTerminalScreenFlushMovesCursor`.

A lone Esc waits 300ms for a possible report introducer; any following
non-introducer input releases it at once, so typing after Esc is not delayed.
The seven-bit two-byte introducers also encode Alt+[ / Alt+] / Alt+O etc.; they
get a separate one-second ambiguity window. Once a payload byte identifies a
report it is retained until completion or explicit recovery, rather than
reinterpreted as typing after a timer.
Report bodies are bounded at 4KiB (CSI/SS3) or 4MiB (control strings), bracketed
pastes at 16MiB. An oversized frame/paste is discarded as a whole, never emitted
as truncated input. A missing string terminator may require Esc or Ctrl+C to
recover: without a protocol boundary, distinguishing payload from typing is not
possible without risking user-data loss.

Run from the repository root (also uses the root dependency versions):

```sh
GOWORK=off go test github.com/charmbracelet/ultraviolet/...
GOWORK=off go test ./internal/workspace ./internal/cli/tui
```

When upstream provides equivalent framing and sync-cursor protection, remove
the root replacement and this snapshot only after the split-input, sync-cursor
and workspace regressions pass against the new version. Do not edit unrelated
rendering/layout code when updating it.
