# Background tasks in the terminal

The TUI shows a compact status line above the input while background work has
no dedicated view: running shell sessions and pending scheduled reminders.
Press **F8** or run **/bg** to open the list. Use the arrow keys to select,
**Enter** to inspect an item, **PgUp/PgDn** to scroll details, and **Esc** to go
back or close it. **Ctrl+C** closes the panel without quitting.

The list unifies:

- **Shell sessions** from the shared shell manager: agent `bash` commands that
  returned a `bash_id`, their `write_stdin` sessions, and local `!` commands.
  Running sessions appear first; recently exited sessions remain listed while
  the manager retains them. Details show the command, lifecycle timestamps,
  exit status or timeout, and a read-only tail of the captured output.
- **Scheduled reminders**: one-shot and repeating reminders created with
  `schedule_create`. Details show the cadence, next fire, creation time, last
  delivery (where recorded), and the complete prompt.

The panel is read-only and does not cancel or modify anything. Sub-agents and
manager workers are not duplicated here because they have their own panels.
Viewing a shell's output does not consume the bytes that `write_stdin` polling
reads.

`due · waiting` on a reminder means the scheduled time has passed and delivery
is waiting for an appropriate idle point. `delivered` means the reminder was
queued as a conversation turn, **not** that the requested work completed
successfully. Shell sessions live in memory until they exit or golder exits;
scheduled reminders are session-local and are lost when the session ends or
the process restarts.
