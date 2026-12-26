# Browser pane manual input regression

## Scope and release status

Manual typing and the `browser fill` action use different paths. A successful
`fill` does not prove terminal keyboard input reaches the page.

These fixes shipped in kitty-browse v0.2.7 and Golder v1.5.41. A local sibling
checkout and repository-local Go workspace are no longer required.

## Reproduced failures

1. Clicking the page after editing the address bar left `Model.Editing` true.
   The page received the mouse click, but the toolbar retained keyboard input.
   A successful page mouse-down now cancels the address edit.
2. The keyboard gate inspected only `document.activeElement`. An input inside
   an open shadow root or same-origin iframe appeared as its non-editable host,
   so typed characters never reached the input. Focus detection and Escape's
   blur now follow the same nested active-element chain.
3. Any native action set `Bridge.Active`, including read-only `get` and `wait`.
   The pane discarded manual events while that flag was set. The real PTY
   test reproduced missing characters and lost clicks merely while observing
   the page. Input exclusion now counts mutating actions separately; the
   existing active-action indicator still includes read-only observation.

Mutating automation still excludes simultaneous manual input. This is not an
exclusive human-takeover mode. Cross-origin frames and closed shadow roots
are not covered by the nested-focus change.

## Verification

The dependency tests first failed on ordinary address-bar/page focus transfer
and on nested shadow-root/same-origin-frame inputs. After the fixes, the real
Chromium tests verify pointer focus, ASCII/CJK insertion, Backspace and blur.

Golder's `TestBrowserManualInputPTY` launches the actual `runBrowse` entry point
under a PTY against a local HTTP fixture. It writes terminal Ctrl+L, SGR mouse
press/release and UTF-8 input; the control API only reads results and requests
normal shutdown. It never uses `fill` to make the test pass. This also checks
typing while read-only observation is active.

```sh
# Set this to the locally installed test Chromium, not a downloaded-on-demand
# runtime. The verified local run used chrome-headless-shell.
export GOLDER_TEST_CHROMIUM_EXECUTABLE=/absolute/path/to/chrome-headless-shell

GOWORK=off \
  GOLDER_TEST_BROWSER_INPUT=1 \
  go test -race ./cmd/golder -run '^TestBrowserManualInputPTY$' -count=5 -timeout 60s

cd ../kitty-browse
GOWORK=off KITTY_BROWSE_CHROME="$GOLDER_TEST_CHROMIUM_EXECUTABLE" \
  go test -race ./internal/browser \
  -run 'TestEditableFocusNestedInputsIntegration|TestSessionDragAndTypingIntegration' \
  -count=1 -timeout 45s
GOWORK=off go test -race ./... -count=1 -timeout 2m
```

Without the opt-in variables the browser/PTY integration test explicitly skips;
an ordinary green unit suite is not evidence that manual pane input was tested.

## Shared browser pane

The standalone PTY test does not cover the shared broker used by the TUI's
browser tool. `TestSharedPaneManualInputPTY` drives the shared pane and a real
broker over a PTY against a local Chromium fixture. It checks that clicking a
page field exits address editing, that ASCII/CJK and Backspace reach the field,
and that page Tab and typing work without clearing an automation pause. It does
not use automation to focus or fill the page.

```sh
GOLDER_TEST_BROWSER_INPUT=1 \
  GOLDER_TEST_CHROMIUM_EXECUTABLE=/absolute/path/to/chromium \
  go test -race ./internal/browserpool -run '^TestSharedPaneManualInputPTY$' -count=1
```

Golder v1.5.184 includes the shared-pane fixes from kitty-browse v0.2.19.
The test needs a real PTY and local sockets; a run blocked at setup does not
verify the browser input path.

## Operator-input status and cancellation

Golder uses `kitty-browse v0.2.24` to distinguish an active or completed
`operator.input` from an Agent action in the terminal footer. Manual pointer,
text and key events also carry the caller's cancellation to their CDP operation,
with a three-second upper bound. Once dispatched, an input whose outcome is
unknown must not be automatically retried; it may already have reached the page.
The operator gate and busy state are released when the canceled operation returns,
without clearing an existing automation pause.

This fix does not add raw keyboard support for VNC or other canvas-based
applications. A running Golder process must be rebuilt and restarted to use the
updated dependency.
