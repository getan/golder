# Human and agent browser sharing

The owner-lease lifecycle described below requires **kitty-browse v0.2.22**
or later; normal builds use the version pinned in `go.mod`.

Named-profile sharing was introduced in **Golder v1.5.41** with
**kitty-browse v0.2.7**. The project-shared default and bounded component-cache
behavior below shipped in **Golder v1.5.42** with **kitty-browse v0.2.8**. A
normal release build uses the version pinned in `go.mod`; restart the Golder
workspace after upgrading so new panes use the updated browser implementation.

## Remembering a login

The default is a persistent **project-shared profile**. A browser opened without
`profile` always uses `$GOLDER_HOME/browser-profiles/<project-key>/default.profile`,
outside the checkout. Its cookies, storage, history and downloads survive
restarts. A single profile-owning broker shares its login state while each
conversation uses an independent browser view. The default is available
without the separate named-profile consent prompt.

For a separate identity, ask the agent to open a named profile, for example:

```json
{"action":"open","profile":"publishing","url":"https://juejin.cn/"}
```

Named profiles live beside `default.profile` and are still project-scoped.
Names are not filesystem paths, and personal Chrome profiles are never imported.
Chromium's own profile lock prevents two processes from opening the same profile
concurrently. GUI sessions, TUI sessions and separate Golder processes connect
to the same profile broker, not to each other's browser views. Each view has a
different control socket, browser identity, tab collection and selection.

Each browser tool session pins the tab opened or explicitly selected by that
session. Screenshot, snapshot and other actions use that tab even if Chromium
later activates a restored internal page. If the pinned tab closes, the tool
fails rather than silently choosing another; select a tab from `browser.list`.
An explicitly identified `chrome://` tab may be closed only in an owned
browser, without granting navigation or inspection access to internal pages.

Use `tab_select` when starting or returning to the primary working tab so the
visible browser pane follows it. A `tab` argument on a screenshot, snapshot or
other individual action targets that page in the background and does not switch
the visible view. A successful `tab_select` follows only within its conversation;
it cannot change another GUI or TUI conversation's display. The host's
`explicitSelection` revision signal is local to the view. No operating-system
window focus is stolen.

### Session isolation and lifecycle

The browser owner is a detached, credential-scrubbed Golder helper. A private
management socket opens a view derived from the trusted runtime's conversation
ID and instance name. The model cannot choose a socket or conversation ID.
`browser list`, `open` reuse and GUI discovery are restricted to that
conversation. `KITTY_BROWSE_SOCKET` and the former process-global selection no
longer override an interactive conversation's browser selection.

Switching or resuming conversations clears the frontend's previous binding;
reopening the same live view reuses its stable socket without navigating it.
An explicit `open` URL can then navigate that conversation's own page. A closed
tab or replaced browser identity fails closed instead of falling back to another
conversation. Popup reconciliation adopts only descendants of the view's own
live pages, never arbitrary restored or other-view pages.

Opening a view acquires a private **owner lease** for that frontend; reconnecting
only attaches a surface and does not become an owner. Switching conversations or
closing the GUI preview detaches the old surface without terminating its
background browser. The explicit **Close browser** control closes the selected,
identity-checked view. Session or application shutdown releases only the owners
it created, not another session's owners or adopted browsers.

Closing a shared TUI pane asks its own owner to leave without quitting a view
still held by the GUI or another pane. The broker fences new mutations and
takeovers during this short handoff and confirms the exact pane's exit before
the reservation is acknowledged. If the final owner leaves an idle, unpaused
view, the broker closes that view. After the final view closes, it exits after a
30-second idle grace period and releases Chromium's persistent profile. Browser
tabs are ephemeral; cookies and site storage survive a restart. No cookies are
copied, exported or merged.

Trusted owners renew their individual leases. A crashed owner expires after
two minutes without a heartbeat, but a paused, operator-held, busy or ambiguous
view is preserved for inspection instead of being automatically quit. A lost
close response is reported as unknown and is not retried or force-closed.
`browser list` performs bounded, identity-checked metadata reconciliation;
its cleanup counters distinguish removed records from protected or unknown
cases. Legacy or incomplete records do not grant authority to close a browser.

Logins and site storage are deliberately shared: signing out, clearing website
data, or changing an account in one view may affect the others. This is display
and control isolation, not separate website identities. The running profile's
proxy route is immutable; a differently configured launch is refused rather
than silently changing other sessions' network route.

Normal default-profile opens add no new human-consent prompt. Existing tool
review, network and macOS browser-runtime gates remain in force. Named-profile
consent and explicit continuation after a verification pause are unchanged.

### Development and validation status

Golder v1.5.67 pins the shared-host implementation in `kitty-browse v0.2.11`.
Normal builds resolve the published dependency and need no sibling checkout or
local `go.work`. Older kitty-browse releases do not contain the shared-host API.
On upgrade, close browsers started by the old standalone host before opening
shared views: the new broker will not take over an old process's profile lock
or silently kill it. This is a one-time runtime transition, not a new consent
step for each conversation.
Unit/race tests exercise session identity, operator capability separation,
concurrent view registration and shutdown; a real helper-process test exercises
management-socket readiness and idle cleanup without launching Chromium.
Real Chromium GUI/TUI end-to-end validation remains deferred, not claimed as
passing.

Chromium component auto-updates are disabled for these automation profiles, so
speech packs and on-device optimization models cannot silently add gigabytes.
On each profile open, kitty-browse removes only regenerable component,
HTTP/code/GPU/shader caches. Cookies, Local Storage, IndexedDB, history and
downloads are retained.

First use of a non-default named profile requires an **exact human confirmation**,
using `/permissions ask`.
Automatic review and full-access mode do not manufacture that confirmation.
After approval, this agent session may reopen the same profile without asking
again; the person may return to `/permissions auto` after the initial consent.
A different agent session must receive its own confirmation, even if it
runs in another pane of the same workspace. Discovering a browser is not such an
approval. Unapproved agents cannot use the browser tool to read its DOM or take
screenshots either. An approved agent gets its own view on the already-running
project/profile broker, rather than taking over another agent's selection.

The person and an approved agent interact with the same browser, so a manual
login in the controlled pane applies to later agent navigation. A fallback GUI
Chromium must use the same project profile, basic password store, mock macOS
keychain and browser proxy, and the controlled browser must fully exit first.
Opening the same profile directory with ordinary macOS Chromium defaults is not
equivalent: cookies may be present on disk but encrypted for the system Keychain
and unreadable to the controlled runtime. Close the GUI browser completely before
reopening the pane; never overlap two Chromium processes on one profile or import
a personal Chrome profile. `browser status` reports the authorized profile path,
runtime/cookie-store mode and actual versus configured proxy mode without opening
the cookie database. The actual route is `direct` or `proxy` when the current
session launched the browser, and honestly remains `unknown` after adopting an
endpoint whose launch route cannot be attested; the configured route is what the
next launch will use. Cookies stay in Chromium; their names and values are not
exported as tool output or put into the model context.

## Footer and input

The bottom line distinguishes:

- `Manual input ready`: no automatic action is running.
- `Agent observing: snapshot · manual input ready`: read-only observation does
  not lock out the keyboard.
- `Agent operating: click · please wait`: a mutating action has the existing
  short input exclusion. Conflicting input produces a visible footer notice.
- `Agent finished: ... · manual input ready`: a short completion label prevents
  quick actions from becoming an invisible flash.
- `[Resume automation] [Keep paused] · Automation paused: ...`: a verification,
  rate limit or explicit pause requires the person to finish handling the page.

The Golder TUI shared pane labels its idle state
`Automation idle · manual page input available` and supports `Ctrl+O` to hand
the current http(s) URL to the system browser; `Ctrl+L` edits the address and
`Ctrl+Q` closes only that view.

The footer's manual-input wording describes browser automation state; it does
not by itself grant agent terminal input. Golder adds one explicit operator
takeover for an agent-created browser pane (below). A pause stops **future**
automatic mutations; an action already in flight may finish. Its busy indicator
remains visible until it does. Manual page input does not implicitly resume
automation. The footer includes action names only, never the text being typed or
credentials.

### Operator takeover in a browser pane

An operator-approved `tuios claim` (`scope=session`, `host_control:true`) on an
agent-created browser pane pauses browser automation and records the pane as
`operator-claimed`. Manual page input stays on the pane's existing operator
surface; page mutations from the agent return the existing non-retryable
`browser_paused` result. `tuios revoke` releases the takeover. Revoke leaves
automation paused, so the local **Resume automation** control remains the
explicit handback; manual input never implicitly resumes automation. The local
footer and `tuios list` then agree: `input_allowed=true` means the operator has
the pane, not that the agent may bypass the browser tool.

## Pause and explicit continuation

The browser latches a pause for recognized visible challenge components,
explicit verification/rate-limit text in visible dialogs or alerts, or HTTP 429
on the current document. An ordinary login form, hidden challenge, technical
article or unrelated image/analytics error is not by itself evidence of a block.
This is deliberately not a universal anti-bot detector.

While paused, observation and manual input still work. Native automatic page
mutations, including repeated clicks, reload and new-tab requests, return the
non-retryable `browser_paused` error **without being sent to the page**. The
browser remains open. A model must not create another browser or change network
routes to bypass the pause. Already-running website scripts (including a site's
own QR polling) are not suspended; closing that tab stops them.

```json
{"action":"status"}
{"action":"pause"}
{"action":"resume"}
```

The primary recovery control is the local **Resume automation** button: in the
GUI browser drawer (or composer when it is hidden), the main TUI's persistent
browser card, and the browser pane's footer. **Keep paused** leaves it stopped.
No global `/permissions` mode change or second model-generated resume call is
needed in either auto or ask. Tab focuses TUI/pane buttons; Enter/Space activates
them. Auxiliary pane **Ctrl+G** uses the same checked recovery operation.

The main TUI also accepts `/browser continue [request-id]` and
`/browser keep-paused [request-id]`. One displayed request may omit the ID;
multiple requests require an exact selection. A complete local reply `继续`,
`已授权`, `已授权，继续` or `continue` confirms only a single previously displayed,
valid request. Page/tool text, quotes, compound messages and remote-phone input
do not create operator consent. Expired requests must be explicitly refreshed;
unknown results are queried without resending the recovery.

The compatibility `browser resume` tool call cannot manufacture that decision.
In auto it returns `browser_continuation_required` before generic approval; in
ask an exact local approval is pinned to the existing request/epoch/generation.
An already-running browser becomes a read-only status call. Missing checked
host support disables recovery with an upgrade notice, never an unchecked
public resume or simulated hotkey.

Recovery is exact-view and exact-pause-generation, waits at most five seconds
for mutations to drain, and replays no earlier action. If the original task is
still waiting, the frontend schedules one fresh observation/continuation turn
under current permissions. Cancelled, completed or replaced tasks are not
restarted. If a challenge remains, the next automatic mutation pauses again.
Challenge disappearance alone never resumes; server Retry-After is not cleared.

## Local verification

In addition to both modules' normal unit/race checks:

```sh
GOWORK=off \
  GOLDER_TEST_BROWSER_PROFILE=1 \
  GOLDER_TEST_CHROMIUM_EXECUTABLE=/absolute/path/to/chrome-headless-shell \
  go test -race ./internal/agenttool -run 'Browser.*Profile|ExecutorDynamicOperator' -count=1
```

This uses a dummy persistent HTTP-only login cookie on a local fixture, fully
shuts Chromium down and restarts it before checking the logged-in page. Separate
real-browser tests cover visible/hidden verification UI, primary-document 429,
blocked submissions, explicit continuation, and the existing PTY manual-input
regression. No real website account or cookie is used.

### Remaining integration-test observation

With all opt-in Chromium integration tests enabled, the existing
`TestSessionSyncAndChromeHistoryIntegration` intermittently reports CDP
`Not attached to an active page (-32000)` on Back/Forward. The navigation code
and that test were not changed here. The unmodified v0.2.6 comparison passed
three runs, which is not enough to establish the cause of the intermittency.
This remains an unresolved validation item, not a claim that the entire
Chromium-enabled suite is green. No test was removed or timeout inflated to
hide it; the sharing/profile/intervention and real PTY acceptance tests pass.
