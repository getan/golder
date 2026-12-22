package tui

import (
	"fmt"
	"strings"
	"time"
	"unicode"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/getan/golder/internal/agenttool"
)

// backgroundPanel deliberately describes scheduler delivery, not execution:
// Schedule marks a reminder delivered when it is queued, not when its work has
// succeeded. Shells and subagents have different lifecycles and aren't guessed
// from their transcript cards.
type backgroundPanel struct {
	open, detail bool
	selected     int
	scroll       int
}

func (m Model) backgroundReminders() []agenttool.ScheduleReminder {
	if m.session == nil || m.session.schedule == nil {
		return nil
	}
	return m.session.schedule.List()
}

// backgroundText strips terminal control sequences before painting untrusted
// reminder text. Newlines are retained in the detail view.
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

func (m Model) backgroundLines(width int) []string {
	if m.height > 0 && m.height < 8 || m.approval.active {
		return nil
	}
	reminders := m.backgroundReminders()
	now := m.scheduleNow()
	active, overdue := 0, 0
	for _, r := range reminders {
		if !r.NextFire().IsZero() {
			active++
			if !r.NextFire().After(now) {
				overdue++
			}
		}
	}
	line := func(s string) string { return m.theme.System.Render(TruncateToWidth(s, max(1, width))) }
	if !m.background.open {
		if active == 0 {
			return nil
		}
		status := fmt.Sprintf("◷ %d scheduled · F8 / /bg details", active)
		if overdue > 0 {
			status = fmt.Sprintf("◷ %d scheduled · %d due, waiting · F8 / /bg", active, overdue)
		}
		return []string{line(status)}
	}
	budget := 8
	if m.height > 0 {
		budget = max(3, min(8, m.height/3))
	}
	lines := []string{line("Background · scheduled reminders · session only")}
	if len(reminders) == 0 {
		return append(lines, line("  No reminders · Esc close"))
	}
	idx := min(max(0, m.background.selected), len(reminders)-1)
	r := reminders[idx]
	if m.background.detail {
		cadence := "one-shot"
		if !r.OneShot {
			cadence = "every " + r.Interval.String()
		}
		status := r.Status(now)
		if !r.NextFire().IsZero() && !r.NextFire().After(now) {
			status = "due · waiting"
		}
		body := []string{
			fmt.Sprintf("%s · %s", r.ID, status),
			cadence + " · next " + backgroundTime(r.NextFire()),
			"created " + backgroundTime(r.CreatedAt),
			"last delivered " + backgroundTime(r.LastFired),
			"prompt:",
		}
		for _, part := range strings.Split(backgroundText(r.Prompt), "\n") {
			body = append(body, wrapToWidth(part, max(1, width-2))...)
		}
		available := max(0, budget-len(lines)-1)
		start := min(max(0, m.background.scroll), max(0, len(body)-available))
		for _, part := range body[start:min(len(body), start+available)] {
			lines = append(lines, line("  "+part))
		}
		return append(lines, line("  ↑/↓ scroll · Esc back · delivered ≠ completed"))
	}
	available := max(0, budget-2)
	start := max(0, idx-available+1)
	for i := start; i < len(reminders) && i < start+available; i++ {
		r := reminders[i]
		mark := "  "
		if i == idx {
			mark = "› "
		}
		prompt := strings.ReplaceAll(backgroundText(r.Prompt), "\n", " ")
		status := r.Status(now)
		if !r.NextFire().IsZero() && !r.NextFire().After(now) {
			status = "due · waiting"
		}
		lines = append(lines, line(fmt.Sprintf("%s%s · %s · %s", mark, r.ID, status, prompt)))
	}
	return append(lines, line("  ↑/↓ select · Enter details · Esc close"))
}

func (m Model) backgroundKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	items := m.backgroundReminders()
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
			m.background.selected = max(0, min(len(items)-1, m.background.selected+delta))
		}
	case "enter":
		if len(items) > 0 {
			m.background.detail = !m.background.detail
			m.background.scroll = 0
		}
	}
	m.relayout()
	return m, nil
}
