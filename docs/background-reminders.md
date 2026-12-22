# Scheduled reminders in the terminal

While a session has pending scheduled reminders, the TUI shows a compact count
above the input. Press **F8** or run **/bg** to open the list; use the arrow keys
and **Enter** to inspect an item, and **Esc** to go back or close it. The detail
view shows its ID, cadence, next fire, creation time, last delivery (where
recorded), and the complete prompt; use the arrow or page keys to scroll.

`due · waiting` means the scheduled time has passed and delivery is waiting
for an appropriate idle point. `delivered` means the reminder was queued as a
conversation turn, **not** that the requested work completed successfully.
One-shot delivery does not currently record its delivery timestamp. Repeating
reminders show their last delivery. The panel is read-only; ask the agent to
cancel a reminder by its ID using `schedule_delete`.

Reminders are in memory and session-local: they are lost when the session ends
or the process restarts, and do not run while it is closed. This first panel
covers the schedule store; background shell processes and subagents have
different lifecycles and are not included in its count.
