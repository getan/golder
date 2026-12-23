# Swarm

Swarm is a terminal-UI feature of the current Golder conversation, not a separate manager process or a second chat. Run `golder` and enter `/swarm` to enable it; the compact strip stays visible in the conversation. Enter `/swarm` again or press F7 to open the worker tree, and close the view with Esc, Ctrl+C or F7 without interrupting the run. Arrow keys select a worker, and `a` / `x` propose an approve / reject verdict that the person must confirm.

The coordinator can create, assign, wait for and message workers, answer worker questions, request revisions and record a review. When a previously unobserved task settles or needs attention, an idle coordinator receives a bounded event notification; progress alone does not start another model turn. A worker is created only on request, and a review verdict never approves a tool call, merge or other high-risk operation. Unattended workers cannot confirm an operator-only action: they report a blocker instead.

## Isolation and credentials

- Each conversation owns its worker registry and task history under `$GOLDER_HOME/swarm/<session-id>`. Opening another conversation does not adopt its workers. The project must be separate from Golder's private state directory.
- A new worker uses the coordinator's selected provider, model, endpoint, proxy address and effective credential. The credential travels over an authenticated private worker channel, not in command arguments or the worker shell environment. The owner refreshes the selected credential before later assignments when its credential source supports refresh.
- Workers receive a snapshot of the session's tool allowlist, permission mode and sandbox setting when created; their own task scope and normal gates may restrict them further. Before each tool call a worker checks the owner's live permission mode. If it becomes stricter, or the owner connection is unavailable, the worker pauses instead of continuing with stale authority. New assignments are refused if the worker's saved mode differs from the current session. A worker reports provider readiness separately from process liveness. An unready worker is not assigned a task.
- The default `read` task does not admit `apply_patch`; it is **not** an OS-enforced read-only guarantee for shell commands or external tools. Use the normal permission and sandbox controls for those calls. A `write` task requires an attempt-scoped write authorization.
- Workers and the coordinator share the same project tree. Multiple writers may run concurrently; authorizations bound lifetime and repository scope, not individual files. Delegate non-overlapping files, re-read before editing and inspect the combined diff. Concurrent edits can conflict.
- The compact activity view shows bounded, redacted completed assistant text and tool activity. It does not display private reasoning or raw streaming fragments.

## Lifetime and recovery

The default limit is four workers per conversation, configurable with `GOLDER_MAX_SUBAGENTS`. Closing the view leaves workers running; stopping a worker is an explicit operation bound to its displayed instance. Exiting or switching the conversation detaches its control connection rather than stopping unrelated processes; a worker pauses before its next tool call if it can no longer verify the owner's permissions. Reopening a conversation revalidates saved worker identities before showing them as ready. A new assignment after the owner process exits requires a newly created worker because its original credential binding was held only in the former owner process.

The Swarm UI currently runs in the terminal interface, not the desktop GUI or the plain REPL. The old standalone `golder manager` command and desktop Manager dashboard are removed.
