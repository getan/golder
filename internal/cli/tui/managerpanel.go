package tui

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/getan/golder/internal/manager"
	"github.com/getan/golder/internal/tuiosctl"
)

type ManagerOptions struct {
	Core         *manager.Manager
	Project      string // canonical root shared by the manager's local tools and gates
	Context      context.Context
	Review       func(context.Context, manager.ReviewInput) (string, error)
	MetadataOnly bool
}

type managerPanel struct {
	view                                  manager.WorkspaceView
	selected                              int
	focused, details, reviewing, disabled bool
	seen                                  map[string]bool
	// collapsed holds the workers rendered as one line. Expanded is the default:
	// a folded row hides exactly the goal and progress that explain the task.
	collapsed     map[string]bool
	refreshFailed bool
	lastScan      time.Time
	reviewRetryAt time.Time
	// notice is the result of the last manual action on the panel. A dismissal
	// can be refused (the task may still progress), and the refusal has to be
	// visible: silently doing nothing looks like a broken key.
	notice string
}

// managerRow is one selectable line in the panel. Most rows are live workers.
// A task whose worker is gone still needs a person and still needs to be
// reachable, so it becomes a row of its own — otherwise it is counted in "need
// attention" while being impossible to select, read, or dismiss.
type managerRow struct {
	// Worker is the live worker this row represents, or nil for an orphan task.
	Worker *manager.WorkerView
	// TaskID is the task this row acts on, when it has one.
	TaskID string
	// Task carries the record behind an orphan row, so rendering and the details
	// view need no second lookup.
	Task manager.Task
}

// managerRows builds the selectable rows: every worker in view order, then every
// attention task that no worker row already covers.
func (m Model) managerRows() []managerRow {
	p := m.managerPanel
	rows := make([]managerRow, 0, len(p.view.Workers)+len(p.view.Attention))
	covered := make(map[string]struct{}, len(p.view.Workers))
	for i := range p.view.Workers {
		worker := &p.view.Workers[i]
		rows = append(rows, managerRow{Worker: worker, TaskID: worker.TaskID})
		if worker.TaskID != "" {
			covered[worker.TaskID] = struct{}{}
		}
	}
	if m.opts.Manager == nil || m.opts.Manager.Core == nil {
		return rows
	}
	for _, id := range p.view.Attention {
		if _, ok := covered[id]; ok {
			continue
		}
		task, ok := m.opts.Manager.Core.Task(id)
		if !ok {
			continue
		}
		rows = append(rows, managerRow{TaskID: id, Task: task})
	}
	return rows
}

type managerRefreshMsg struct {
	view    manager.WorkspaceView
	err     error
	scanned bool
}

type managerReviewMsg struct {
	input manager.ReviewInput
	text  string
	err   error
	key   string
}

// managerPreviewMsg carries one worker's captured pane output back to the panel.
type managerPreviewMsg struct {
	worker string
	text   string
	err    error
}

func managerRefresh(opts *ManagerOptions, scan bool) tea.Cmd {
	return func() tea.Msg {
		ctx := opts.Context
		if ctx == nil {
			ctx = context.Background()
		}
		if !scan {
			tick := time.NewTimer(time.Second)
			defer tick.Stop()
			select {
			case <-ctx.Done():
				return nil
			case <-tick.C:
			}
		}
		ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		var err error
		if scan {
			err = opts.Core.SyncRegistry(ctx)
		}
		_, syncErr := opts.Core.SyncPending(ctx)
		return managerRefreshMsg{opts.Core.View(time.Now()), errors.Join(err, syncErr), scan}
	}
}

func (m Model) updateManager(msg managerRefreshMsg) (tea.Model, tea.Cmd) {
	opts := m.opts.Manager
	if opts == nil {
		return m, nil
	}
	p := &m.managerPanel
	var selected string
	if p.selected < len(p.view.Workers) {
		selected = p.view.Workers[p.selected].ID
	}
	p.view, p.refreshFailed = msg.view, msg.err != nil
	if msg.scanned {
		p.lastScan = time.Now()
	}
	p.selected = min(p.selected, max(0, len(p.view.Workers)-1))
	for i, row := range p.view.Workers {
		if row.ID == selected {
			p.selected = i
			break
		}
	}
	// Reconcile the persisted projection instead of relying on delivery of every
	// wake notification; an event lost during restart must not hide a review.
	next := managerRefresh(opts, time.Since(p.lastScan) >= 5*time.Second)
	var review tea.Cmd
	if opts.Review != nil && !p.disabled && !m.running && !m.pendingTrust && !m.approval.active && !p.reviewing && !time.Now().Before(p.reviewRetryAt) {
		if p.seen == nil {
			p.seen = make(map[string]bool)
		}
		for _, id := range msg.view.Attention {
			input, ok := opts.Core.ReviewInput(id, opts.MetadataOnly)
			if !ok {
				continue
			}
			task, ok := opts.Core.Task(id)
			if !ok {
				continue
			}
			key := fmt.Sprintf("%s/%d/%s", id, input.Attempt, manager.TaskStateKey(task))
			if p.seen[key] || task.RecommendedAttempt == input.Attempt && task.RecommendedState == manager.TaskStateKey(task) {
				continue
			}
			p.seen[key], p.reviewing = true, true
			review = func() tea.Msg {
				ctx := opts.Context
				if ctx == nil {
					ctx = context.Background()
				}
				text, err := opts.Review(ctx, input)
				return managerReviewMsg{input: input, text: manager.Brief(text, 1200), err: err, key: key}
			}
			break
		}
	}
	m.relayout()
	return m, tea.Batch(next, review)
}

// managerKey handles one key and reports whether it was consumed, plus any
// command it started. Previewing a worker's pane needs a command (the capture is
// a round trip to the workspace daemon), and it must not run inline: blocking the
// key handler would freeze the whole TUI for the duration of that call.
func (m *Model) managerKey(key string) (bool, tea.Cmd) {
	p := &m.managerPanel
	switch key {
	case "f6":
		p.focused = !p.focused
		return true, nil
	case "f7":
		if m.opts.Manager.Review != nil {
			p.disabled = !p.disabled
		}
		return true, nil
	}
	if !p.focused {
		return false, nil
	}
	switch key {
	case "up":
		p.selected = max(0, p.selected-1)
	case "down":
		p.selected = min(max(0, len(m.managerRows())-1), p.selected+1)
	case "enter":
		p.details = !p.details
	case "space":
		// Fold the selected worker to one line. With several workers the
		// expanded blocks are what makes the panel tall, so the fold is per
		// worker rather than all-or-nothing.
		if rows := m.managerRows(); len(rows) > 0 {
			p.toggleCollapsed(rows[min(p.selected, len(rows)-1)])
		}
	case "esc":
		p.focused, p.details = false, false
	case "d":
		p.dismissSelected(m)
	case "o":
		return true, m.previewSelected()
	default:
		return false, nil
	}
	return true, nil
}

// previewSelected captures the selected worker's pane so its output can be read
// without leaving the manager. It returns a command because the capture is a
// round trip to the workspace daemon: doing it inline would freeze the TUI for
// the duration of that call.
//
// Only a live worker has a pane to capture. An orphan row reports that instead
// of silently doing nothing — its evidence is what the operator wants, and that
// is on the details block (enter), not here.
func (m *Model) previewSelected() tea.Cmd {
	p := &m.managerPanel
	rows := m.managerRows()
	if len(rows) == 0 || p.selected >= len(rows) {
		p.notice = "nothing selected"
		return nil
	}
	row := rows[p.selected]
	if row.Worker == nil {
		p.notice = "no worker for this task; press enter for its evidence"
		return nil
	}
	paneID := row.Worker.PaneID
	if paneID == "" {
		p.notice = managerWorkerName(*row.Worker) + ": no pane"
		return nil
	}
	if !tuiosctl.Available() {
		p.notice = "pane preview needs a tuios workspace"
		return nil
	}
	name := managerWorkerName(*row.Worker)
	p.notice = "capturing " + name + "…"
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		client, err := tuiosctl.Dial(ctx, tuiosctl.FromEnv())
		if err != nil {
			return managerPreviewMsg{worker: name, err: err}
		}
		defer client.Close()
		capture, err := client.CapturePane(ctx, paneID, "visible", 40, false)
		if err != nil {
			return managerPreviewMsg{worker: name, err: err}
		}
		return managerPreviewMsg{worker: name, text: capture.Content}
	}
}

// dismissSelected closes the selected row's task.
//
// This runs inline because a dismissal is one local append with no network: the
// cost is a single short write, and the result can be shown immediately. A
// refusal is surfaced in notice — a key that silently does nothing when a task
// cannot be closed reads as broken.
func (p *managerPanel) dismissSelected(m *Model) {
	rows := m.managerRows()
	if len(rows) == 0 || p.selected >= len(rows) {
		p.notice = "nothing selected"
		return
	}
	row := rows[p.selected]
	// Report the row's own state before the core guard: a worker with no task is
	// a no-op whatever the manager's state is, and "no task" is the actionable
	// message. Mentioning an unrelated problem first would send the operator
	// looking in the wrong place.
	if row.TaskID == "" {
		name := "worker"
		if row.Worker != nil {
			name = managerWorkerName(*row.Worker)
		}
		p.notice = name + ": no task"
		return
	}
	if m.opts.Manager == nil || m.opts.Manager.Core == nil {
		p.notice = "manager core unavailable"
		return
	}
	task, err := m.opts.Manager.Core.DismissTask(context.Background(), row.TaskID)
	if err != nil {
		p.notice = manager.Brief(err.Error(), 120)
		return
	}
	p.notice = "dismissed " + task.ID
	// Refresh immediately so the row does not keep claiming a status the store
	// no longer holds until the next tick.
	p.view = m.opts.Manager.Core.View(time.Now())
	p.selected = min(p.selected, max(0, len(p.view.Workers)-1))
}

// toggleCollapsed flips the selected row's fold state. The map is created on
// first use so an untouched panel needs no initialization and every worker
// starts expanded, which is the state that shows what it is doing.
//
// It takes the row rather than indexing the worker slice: the selection can now
// land on an orphan task row, whose index is past the end of that slice.
func (p *managerPanel) toggleCollapsed(row managerRow) {
	if row.Worker == nil {
		// An orphan row has no process to fold away; folding would hide the only
		// thing it exists to show.
		return
	}
	id := row.Worker.ID
	if p.collapsed[id] {
		delete(p.collapsed, id)
		return
	}
	if p.collapsed == nil {
		p.collapsed = make(map[string]bool)
	}
	p.collapsed[id] = true
}

// managerHeaderLine builds the panel's title line. The dismiss hint is offered
// only when the selected row actually has a task that can be closed: an action
// advertised while it cannot run is worse than one never mentioned, because the
// operator tries it and reads the refusal as a fault.
func managerHeaderLine(p managerPanel, mode string, canDismiss bool) string {
	line := fmt.Sprintf("Manager · %d workers · %d need attention · %s · F6 overview / F7 auto / space fold",
		len(p.view.Workers), len(p.view.Attention), mode)
	if canDismiss {
		line += " / d dismiss"
	}
	return line
}

func (m Model) managerLines(width int) []string {
	if m.opts.Manager == nil || m.height < 12 {
		return nil
	}
	p := m.managerPanel
	mode := "auto off"
	if m.opts.Manager.Review != nil && !p.disabled {
		mode = "auto on"
	}
	if p.reviewing {
		mode = "reviewing"
	}
	if p.refreshFailed {
		mode += " · partial refresh"
	}
	// Only quote the dismiss key while it would do something. CanDismissTask is
	// the same predicate the action applies, so the hint cannot promise an action
	// the action itself would refuse.
	rows := m.managerRows()
	canDismiss := false
	if p.focused && len(rows) > 0 && m.opts.Manager.Core != nil {
		selected := min(p.selected, len(rows)-1)
		if id := rows[selected].TaskID; id != "" {
			canDismiss = m.opts.Manager.Core.CanDismissTask(id)
		}
	}
	lines := []string{managerHeaderLine(p, mode, canDismiss)}
	// The result of the last manual action goes above the rows: a refused
	// dismissal has to be visible, or the key looks broken.
	if p.notice != "" {
		lines = append(lines, "· "+p.notice)
	}
	if len(rows) == 0 {
		lines = append(lines, "No workers discovered")
		return lines
	}
	if !p.focused {
		selected := min(p.selected, len(rows)-1)
		lines = append(lines, m.managerRowLines("> ", rows[selected])...)
	} else {
		// An expanded worker costs up to three lines and a folded one a single
		// line, so the visible window is measured in lines rather than workers:
		// folding a neighbour is what lets the selection show more of them.
		const expandedLines = 3
		budget := max(expandedLines, m.height/3)
		// The selection can outlive the worker it pointed at: a refresh may drop
		// entries while the panel keeps its index.
		selected := min(p.selected, len(rows)-1)
		start := selected
		for start > 0 && budget-m.managerRowCost(rows[start-1]) >= expandedLines {
			start--
			budget -= m.managerRowCost(rows[start])
		}
		for i := start; i < len(rows); i++ {
			cost := m.managerRowCost(rows[i])
			if i > start && cost > budget {
				break
			}
			budget -= cost
			marker := "  "
			if i == selected {
				marker = "> "
			}
			lines = append(lines, m.managerRowLines(marker, rows[i])...)
		}
	}
	if p.details && p.selected < len(rows) {
		lines = append(lines, m.managerRowDetails(rows[p.selected])...)
	}
	for i := range lines {
		// A line that already carries SGR was sanitised field by field by its own
		// renderer. Brief would strip the escapes along with any control
		// character, so those lines are only truncated.
		if !strings.Contains(lines[i], "\x1b[") {
			lines[i] = manager.Brief(lines[i], 400)
		}
		lines[i] = ansi.Truncate(lines[i], max(1, width), "…")
	}
	return lines
}

func managerWorkerName(row manager.WorkerView) string {
	if row.Name != "" {
		return row.Name
	}
	return row.ID
}

func managerWorkerState(row manager.WorkerView) string {
	state := string(row.Status)
	switch {
	case row.ReadOnly:
		state += "/read-only"
	case !row.Dispatchable:
		state += "/unavailable"
	default:
		state += "/managed"
	}
	if row.TaskStatus != "" {
		state += " · " + string(row.TaskStatus)
	}
	return state
}

// managerWorkerLines renders one worker as a small block: identity and state,
// the goal on its own line, then live progress. Cramming the goal onto the
// identity line truncated exactly the part that explains what the worker is
// doing, which made the panel useless for a long task.
//
// The identity line borrows the sub-agent row's shape — glyph, coloured head,
// parenthesised stats — so a managed worker is recognisable at a glance as a
// peer process rather than as a line of this conversation.
func managerWorkerLines(theme Theme, marker string, row manager.WorkerView) []string {
	lines := []string{marker + managerWorkerHeadline(theme, row)}
	if row.Goal != "" {
		lines = append(lines, "    "+row.Goal)
	}
	if progress := managerWorkerProgress(row); progress != "" {
		lines = append(lines, "    "+progress)
	}
	return lines
}

// managerWorkerHeadline is the styled identity line: "⏺ name  state  (tokens)".
// The head is rendered here, not by the caller, because the panel's sanitiser
// strips control characters and would take the escape sequences with them.
//
// Each field is sanitised before it is styled: this line skips the panel's
// Brief pass once it carries escapes, so it is the last chance to strip a
// control character out of a worker name.
func managerWorkerHeadline(theme Theme, row manager.WorkerView) string {
	stats := managerWorkerStats(row)
	head := "⏺ " + manager.Brief(managerWorkerName(row), 80) + "  " + manager.Brief(managerWorkerState(row), 80)
	if stats != "" {
		head += "  " + stats
	}
	return theme.ManagerWorker.Render(head)
}

// managerWorkerStats is the parenthesised tail, mirroring a sub-agent row: only
// the numbers that are actually present, so an idle worker keeps a short line.
func managerWorkerStats(row manager.WorkerView) string {
	parts := make([]string, 0, 2)
	if row.Tokens > 0 {
		parts = append(parts, fmt.Sprintf("%d tokens", row.Tokens))
	}
	if row.Files > 0 {
		parts = append(parts, fmt.Sprintf("%d files", row.Files))
	}
	if len(parts) == 0 {
		return ""
	}
	return "(" + strings.Join(parts, " · ") + ")"
}

func managerWorkerProgress(row manager.WorkerView) string {
	parts := make([]string, 0, 8)
	for _, value := range []string{row.Step, row.LastTool} {
		if value != "" {
			parts = append(parts, value)
		}
	}
	if row.Files > 0 {
		parts = append(parts, fmt.Sprintf("%d files", row.Files))
	}
	if row.Tokens > 0 {
		parts = append(parts, fmt.Sprintf("%d tokens", row.Tokens))
	}
	if row.Tests != "" {
		parts = append(parts, row.Tests)
	}
	parts = append(parts, fmt.Sprintf("dispatchable=%t", row.Dispatchable))
	if row.Reason != "" {
		parts = append(parts, "reason="+row.Reason)
	}
	return strings.Join(parts, " · ")
}

// managerCollapsedWorkerLine is the folded form: one line that keeps identity,
// state and whichever progress still answers "is it moving". The goal stays
// last because it is the longest part and the least time-sensitive, so it is
// the field that should lose the race for width.
//
// The head keeps the expanded row's violet so a folded worker stays
// recognisable; only the goal is left unstyled, because it is prose.
func managerCollapsedWorkerLine(theme Theme, marker string, row manager.WorkerView) string {
	head := "▸ " + manager.Brief(managerWorkerName(row), 80) + "  " + manager.Brief(managerWorkerState(row), 80)
	parts := []string{theme.ManagerWorker.Render(head)}
	if row.Tokens > 0 {
		parts = append(parts, fmt.Sprintf("%d tokens", row.Tokens))
	}
	if row.Goal != "" {
		parts = append(parts, row.Goal)
	}
	return marker + strings.Join(parts, "  ")
}

// managerWorkerCost is how many lines a worker occupies in the panel. It has to
// match what managerWorkerLines actually emits, because the visible window is
// measured in lines: counting a folded row as three would hide workers that do
// fit, and counting an expanded row as one would overflow the reserved space.
func managerWorkerCost(p managerPanel, row manager.WorkerView) int {
	if p.collapsed[row.ID] {
		return 1
	}
	cost := 1 // identity and state
	if row.Goal != "" {
		cost++
	}
	if managerWorkerProgress(row) != "" {
		cost++
	}
	return cost
}

// managerRowLines renders one row, live worker or orphan task.
func (m Model) managerRowLines(marker string, row managerRow) []string {
	if row.Worker != nil {
		if m.managerPanel.collapsed[row.Worker.ID] {
			return []string{managerCollapsedWorkerLine(m.theme, marker, *row.Worker)}
		}
		return managerWorkerLines(m.theme, marker, *row.Worker)
	}
	lines := []string{marker + managerOrphanHeadline(m.theme, row.Task)}
	if row.Task.Goal != "" {
		lines = append(lines, "    "+manager.Brief(row.Task.Goal, 200))
	}
	if row.Task.BlockedReason != "" {
		lines = append(lines, "    reason: "+manager.Brief(row.Task.BlockedReason, 120))
	}
	return lines
}

// managerOrphanHeadline is the identity line for a task with no worker.
//
// It is deliberately not the worker's glyph or colour: a worker row means "a
// process you can talk to", and this row means "a record nothing can advance".
// Using the same marker for both would invite the operator to press keys that
// only make sense on a live one.
func managerOrphanHeadline(theme Theme, task manager.Task) string {
	head := "◇ " + manager.Brief(task.ID, 80) + "  " + manager.Brief(string(task.Status), 40) + "  (no worker)"
	return theme.System.Render(head)
}

// managerRowCost is how many lines a row occupies. It must match what
// managerRowLines emits: the visible window is measured in lines, so a mismatch
// either hides rows that would fit or overflows the reserved space.
func (m Model) managerRowCost(row managerRow) int {
	if row.Worker != nil {
		return managerWorkerCost(m.managerPanel, *row.Worker)
	}
	cost := 1
	if row.Task.Goal != "" {
		cost++
	}
	if row.Task.BlockedReason != "" {
		cost++
	}
	return cost
}

// managerRowDetails is the expanded detail block for the selected row.
func (m Model) managerRowDetails(row managerRow) []string {
	if row.Worker != nil {
		r := row.Worker
		lines := []string{fmt.Sprintf("%s · %s · %d files · %d tokens · %s · dispatchable=%t", r.Step, r.LastTool, r.Files, r.Tokens, r.Tests, r.Dispatchable)}
		lines = append(lines, strings.Join([]string{r.TaskID, r.Reason, r.QuestionID, r.Question, r.Verdict}, " "))
		if r.Recommendation != "" && m.height >= 20 {
			lines = append(lines, "Advisory: "+r.Recommendation)
		}
		return lines
	}
	// An orphan row has no worker to describe, so its detail block is the record
	// itself: this is the only place the operator can read what the task produced
	// after the process that produced it is gone.
	task := row.Task
	lines := []string{fmt.Sprintf("%s · %s · %d tokens", task.ID, task.Status, task.Progress.Tokens)}
	if len(task.Evidence) == 0 {
		lines = append(lines, "no evidence recorded")
		return lines
	}
	for _, evidence := range task.Evidence {
		lines = append(lines, "["+manager.Brief(evidence.Source, 32)+"] "+manager.Brief(evidence.Summary, 600))
	}
	return lines
}
