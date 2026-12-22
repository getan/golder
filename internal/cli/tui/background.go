package tui

import (
	"fmt"
	"strings"
	"time"
	"unicode"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/getan/golder/internal/agenttool"
	"github.com/getan/golder/internal/cli/run"
	"github.com/getan/golder/internal/execsess"
)

// backgroundPanel unifies background work that has no dedicated panel: tracked
// shell sessions (agent bash/write_stdin sessions and `!` passthrough shells)
// and session-local scheduled reminders. Sub-agents and manager workers keep
// their own panels. Reminder "delivered" means queued as a conversation turn,
// not that the requested work succeeded; shell sessions come from the shared
// execsess manager and live until exit or process end.
type backgroundPanel struct {
	open, detail bool
	selected     int
	selectedKey  string
	scroll       int
}

type backgroundItemKind int

const (
	backgroundSchedule backgroundItemKind = iota
	backgroundShell
)

type backgroundItem struct {
	kind     backgroundItemKind
	key      string
	reminder agenttool.ScheduleReminder
	shell    execsess.Snapshot
}

// backgroundSnapshot caches the manager/scheduler scan for the UI loop. The
// scan is refreshed on shell/schedule events and at most once per TTL; View and
// Update read this snapshot instead of locking and copying every tracked shell
// on every keystroke or token.
const backgroundSnapshotTTL = time.Second

type backgroundSnapshot struct {
	valid           bool
	session         *runSession
	schedule        *agenttool.Schedule
	manager         *execsess.Manager
	managerRevision uint64
	scannedAt       time.Time
	items           []backgroundItem
}

func (m Model) backgroundReminders() []agenttool.ScheduleReminder {
	if m.session == nil || m.session.schedule == nil {
		return nil
	}
	return m.session.schedule.List()
}

func (m Model) backgroundShellManager() *execsess.Manager {
	if m.session != nil && m.session.shells != nil {
		return m.session.shells
	}
	return run.ExecSessionsFromTools(m.opts.Tools)
}

func (m Model) shellManager() *execsess.Manager {
	return m.backgroundShellManager()
}

func (m Model) backgroundShells() []execsess.Snapshot {
	mgr := m.backgroundShellManager()
	if mgr == nil {
		return nil
	}
	return mgr.List()
}

// backgroundItems puts running shells first, then scheduled reminders, then
// exited shell history. Keys keep the selection on the same item when live
// status changes reorder the list.
func (m Model) backgroundItems() []backgroundItem {
	mgr := m.backgroundShellManager()
	var sched *agenttool.Schedule
	if m.session != nil {
		sched = m.session.schedule
	}
	if cache := m.backgroundCache; cache.valid && cache.session == m.session &&
		cache.schedule == sched && cache.manager == mgr &&
		(mgr == nil || cache.managerRevision == mgr.Revision()) {
		return cache.items
	}
	return buildBackgroundItems(m.backgroundShells(), m.backgroundReminders())
}

func buildBackgroundItems(shells []execsess.Snapshot, reminders []agenttool.ScheduleReminder) []backgroundItem {
	items := make([]backgroundItem, 0, len(shells)+len(reminders))
	exited := make([]execsess.Snapshot, 0, len(shells))
	for _, snap := range shells {
		if snap.Status == execsess.StatusRunning {
			items = append(items, backgroundItem{kind: backgroundShell, key: "shell:" + snap.ID, shell: snap})
		} else {
			exited = append(exited, snap)
		}
	}
	for _, r := range reminders {
		items = append(items, backgroundItem{kind: backgroundSchedule, key: "schedule:" + r.ID, reminder: r})
	}
	for _, snap := range exited {
		items = append(items, backgroundItem{kind: backgroundShell, key: "shell:" + snap.ID, shell: snap})
	}
	return items
}

// refreshBackground rebuilds the cached manager/scheduler snapshot. It returns
// true when a scan ran, so Update can reconcile the reserved rows only after a
// real refresh rather than on every message.
func (m *Model) refreshBackground(force bool) bool {
	mgr := m.backgroundShellManager()
	var mgrRevision uint64
	if mgr != nil {
		mgrRevision = mgr.Revision()
	}
	var sched *agenttool.Schedule
	if m.session != nil {
		sched = m.session.schedule
	}
	if !force {
		cache := m.backgroundCache
		if cache.valid && cache.session == m.session && cache.schedule == sched &&
			cache.manager == mgr && cache.managerRevision == mgrRevision &&
			time.Since(cache.scannedAt) < backgroundSnapshotTTL {
			return false
		}
	}
	var shells []execsess.Snapshot
	if mgr != nil {
		shells = mgr.List()
	}
	m.backgroundCache = backgroundSnapshot{
		valid:           true,
		session:         m.session,
		schedule:        sched,
		manager:         mgr,
		managerRevision: mgrRevision,
		scannedAt:       time.Now(),
		items:           buildBackgroundItems(shells, m.backgroundReminders()),
	}
	return true
}

// backgroundEventAffects reports messages that can change what the background
// panel summary shows. Other messages rely on the once-per-TTL scan.
func backgroundEventAffects(msg tea.Msg) bool {
	switch msg := msg.(type) {
	case toolStartMsg:
		return msg.name == "bash" || msg.name == "write_stdin"
	case toolEndMsg:
		switch msg.name {
		case "bash", "write_stdin", "schedule_create", "schedule_delete":
			return true
		}
	case userShellDoneMsg, scheduleWakeMsg:
		return true
	}
	return false
}

// backgroundSummaryVisible reports whether the collapsed summary row has
// content, without styling or allocating the rendered line.
func (m Model) backgroundSummaryVisible() bool {
	for _, it := range m.backgroundItems() {
		switch it.kind {
		case backgroundShell:
			if it.shell.Status == execsess.StatusRunning {
				return true
			}
		case backgroundSchedule:
			if !it.reminder.NextFire().IsZero() {
				return true
			}
		}
	}
	return false
}

// backgroundReservedRows is the row budget the background area currently
// occupies. When the panel is closed it avoids rendering a styled line merely
// to measure one row.
func (m Model) backgroundReservedRows() int {
	if m.height > 0 && m.height < 8 || m.approval.active {
		return 0
	}
	if !m.background.open {
		if m.backgroundSummaryVisible() {
			return 1
		}
		return 0
	}
	return len(m.backgroundLines(m.width))
}

func (p backgroundPanel) selectedIndex(items []backgroundItem) int {
	if len(items) == 0 {
		return 0
	}
	if p.selectedKey != "" {
		for i := range items {
			if items[i].key == p.selectedKey {
				return i
			}
		}
	}
	return min(max(0, p.selected), len(items)-1)
}

// backgroundText strips terminal control sequences before painting untrusted
// reminder or shell text. Newlines are retained in the detail view.
func backgroundText(s string) string {
	s = ansi.Strip(s)
	return strings.Map(func(r rune) rune {
		if r == '\n' {
			return r
		}
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, s)
}

func backgroundTime(t time.Time) string {
	if t.IsZero() {
		return "—"
	}
	return t.Local().Format("2006-01-02 15:04:05 MST")
}

func backgroundShellStatus(s execsess.Snapshot) string {
	switch {
	case s.Status == execsess.StatusRunning:
		return "running"
	case s.TimedOut:
		return "timed out after " + s.Timeout.String()
	case s.ExitCode < 0 && s.Err != "":
		return "exited: " + s.Err
	case s.ExitCode != 0:
		return fmt.Sprintf("exited %d", s.ExitCode)
	default:
		return "exited 0"
	}
}

func backgroundReminderStatus(r agenttool.ScheduleReminder, now time.Time) string {
	status := r.Status(now)
	if !r.NextFire().IsZero() && !r.NextFire().After(now) {
		status = "due · waiting"
	}
	return status
}

func backgroundReminderDetail(r agenttool.ScheduleReminder, now time.Time, width int) []string {
	cadence := "one-shot"
	if !r.OneShot {
		cadence = "every " + r.Interval.String()
	}
	body := []string{
		fmt.Sprintf("%s · %s", r.ID, backgroundReminderStatus(r, now)),
		cadence + " · next " + backgroundTime(r.NextFire()),
		"created " + backgroundTime(r.CreatedAt),
		"last delivered " + backgroundTime(r.LastFired),
		"prompt:",
	}
	for _, part := range strings.Split(backgroundText(r.Prompt), "\n") {
		body = append(body, wrapToWidth(part, max(1, width-2))...)
	}
	return body
}

func (m Model) backgroundShellDetail(snap execsess.Snapshot, width int) []string {
	body := []string{
		fmt.Sprintf("%s · %s", snap.ID, backgroundShellStatus(snap)),
		"started " + backgroundTime(snap.StartedAt),
		"finished " + backgroundTime(snap.FinishedAt),
	}
	if snap.Timeout > 0 {
		body = append(body, "timeout "+snap.Timeout.String())
	}
	body = append(body, "command:")
	for _, part := range strings.Split(backgroundText(snap.Command), "\n") {
		body = append(body, wrapToWidth(part, max(1, width-2))...)
	}
	if mgr := m.backgroundShellManager(); mgr != nil {
		if sess, ok := mgr.Get(snap.ID); ok {
			body = appendBackgroundShellOutput(body, sess, width)
		}
	}
	return body
}

func appendBackgroundShellOutput(body []string, sess *execsess.Session, width int) []string {
	const maxPreviewBytes = 4096
	const maxPreviewLines = 80
	out := strings.TrimRight(backgroundText(sess.TailOutput(maxPreviewBytes)), "\n")
	if strings.TrimSpace(out) == "" {
		return body
	}
	lines := strings.Split(out, "\n")
	if len(lines) > maxPreviewLines {
		lines = lines[len(lines)-maxPreviewLines:]
	}
	body = append(body, "output:")
	for _, part := range lines {
		body = append(body, wrapToWidth(part, max(1, width-2))...)
	}
	return body
}

func (m Model) backgroundLines(width int) []string {
	if m.height > 0 && m.height < 8 || m.approval.active {
		return nil
	}
	now := m.scheduleNow()
	line := func(s string) string { return m.theme.System.Render(TruncateToWidth(s, max(1, width))) }
	items := m.backgroundItems()
	if !m.background.open {
		running := 0
		for _, it := range items {
			if it.kind == backgroundShell && it.shell.Status == execsess.StatusRunning {
				running++
			}
		}
		active, overdue := 0, 0
		for _, it := range items {
			if it.kind != backgroundSchedule || it.reminder.NextFire().IsZero() {
				continue
			}
			active++
			if !it.reminder.NextFire().After(now) {
				overdue++
			}
		}
		if active == 0 && running == 0 {
			return nil
		}
		parts := make([]string, 0, 4)
		if active > 0 {
			parts = append(parts, fmt.Sprintf("◷ %d scheduled", active))
			if overdue > 0 {
				parts = append(parts, fmt.Sprintf("%d due, waiting", overdue))
			}
		}
		if running > 0 {
			if running == 1 {
				parts = append(parts, "▶ 1 shell running")
			} else {
				parts = append(parts, fmt.Sprintf("▶ %d shells running", running))
			}
		}
		parts = append(parts, "F8 / /bg details")
		return []string{line(strings.Join(parts, " · "))}
	}
	budget := 8
	if m.height > 0 {
		budget = max(3, min(8, m.height/3))
	}
	lines := []string{line("Background · shells and scheduled reminders")}
	if len(items) == 0 {
		return append(lines, line("  No background tasks · Esc close"))
	}
	idx := m.background.selectedIndex(items)
	item := items[idx]
	if m.background.detail {
		var body []string
		switch item.kind {
		case backgroundSchedule:
			body = backgroundReminderDetail(item.reminder, now, width)
		case backgroundShell:
			body = m.backgroundShellDetail(item.shell, width)
		}
		available := max(0, budget-len(lines)-1)
		start := min(max(0, m.background.scroll), max(0, len(body)-available))
		for _, part := range body[start:min(len(body), start+available)] {
			lines = append(lines, line("  "+part))
		}
		hint := "  ↑/↓ scroll · Esc back"
		if item.kind == backgroundSchedule {
			hint += " · delivered ≠ completed"
		}
		return append(lines, line(hint))
	}
	available := max(0, budget-2)
	start := max(0, idx-available+1)
	for i := start; i < len(items) && i < start+available; i++ {
		it := items[i]
		mark := "  "
		if i == idx {
			mark = "› "
		}
		switch it.kind {
		case backgroundSchedule:
			prompt := strings.ReplaceAll(backgroundText(it.reminder.Prompt), "\n", " ")
			status := backgroundReminderStatus(it.reminder, now)
			lines = append(lines, line(fmt.Sprintf("%s%s · %s · %s", mark, it.reminder.ID, status, prompt)))
		case backgroundShell:
			cmd := strings.ReplaceAll(backgroundText(it.shell.Command), "\n", " ")
			status := backgroundShellStatus(it.shell)
			lines = append(lines, line(fmt.Sprintf("%s%s · %s · %s", mark, it.shell.ID, status, cmd)))
		}
	}
	return append(lines, line("  ↑/↓ select · Enter details · Esc close"))
}

func (m Model) backgroundKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	// Selection and detail actions are deliberate user interactions: reconcile
	// against a fresh snapshot before deciding which item Enter or arrow targets.
	m.refreshBackground(true)
	items := m.backgroundItems()
	idx := m.background.selectedIndex(items)
	switch msg.String() {
	case "esc", "f8", "ctrl+c":
		if m.background.detail && msg.String() == "esc" {
			m.background.detail = false
			m.background.scroll = 0
		} else {
			m.background = backgroundPanel{}
		}
	case "up", "down", "pgup", "pgdown":
		delta := 1
		if msg.String() == "up" || msg.String() == "pgup" {
			delta = -1
		}
		if m.background.detail {
			if msg.String() == "pgup" || msg.String() == "pgdown" {
				delta *= 4
			}
			m.background.scroll = max(0, m.background.scroll+delta)
		} else if len(items) > 0 {
			idx = max(0, min(len(items)-1, idx+delta))
			m.background.selected = idx
			m.background.selectedKey = items[idx].key
		}
	case "enter":
		if len(items) > 0 {
			m.background.selected = idx
			m.background.selectedKey = items[idx].key
			m.background.detail = !m.background.detail
			m.background.scroll = 0
		}
	}
	m.relayout()
	return m, nil
}
