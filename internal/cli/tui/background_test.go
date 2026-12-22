package tui

import (
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/getan/golder/internal/agenttool"
)

func TestBackgroundPanelReminders(t *testing.T) {
	now := time.Date(2026, 1, 2, 3, 0, 0, 0, time.UTC)
	s := agenttool.NewSchedule()
	s.Now = func() time.Time { return now }
	at := now.Add(time.Hour)
	if _, err := s.Create("first task\nsecond line", &at, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Create("repeat", nil, 5*time.Minute); err != nil {
		t.Fatal(err)
	}
	m := apply(t, NewModel(Options{NoAnimations: true, NoPromptTemplates: true}), tea.WindowSizeMsg{Width: 80, Height: 24})
	m.session = &runSession{schedule: s}
	m.relayout()
	if text := ansi.Strip(strings.Join(m.backgroundLines(80), "\n")); !strings.Contains(text, "2 scheduled") {
		t.Fatal(text)
	}
	m = apply(t, m, tea.KeyPressMsg{Code: tea.KeyF8})
	if !m.background.open {
		t.Fatal("F8 did not open panel")
	}
	m = apply(t, m, tea.KeyPressMsg{Code: tea.KeyEnter})
	if !m.background.detail {
		t.Fatal("Enter did not open details")
	}
	text := ansi.Strip(strings.Join(m.backgroundLines(80), "\n"))
	if !strings.Contains(text, "sched-1") || !strings.Contains(text, "one-shot") {
		t.Fatal(text)
	}
	for i := 0; i < 5; i++ {
		m = apply(t, m, tea.KeyPressMsg{Code: tea.KeyDown})
	}
	text = ansi.Strip(strings.Join(m.backgroundLines(80), "\n"))
	if !strings.Contains(text, "first task") || !strings.Contains(text, "second line") {
		t.Fatal(text)
	}
	m = apply(t, m, tea.KeyPressMsg{Code: tea.KeyEscape})
	if m.background.detail || !m.background.open {
		t.Fatal("Esc should return to list")
	}
	m = apply(t, m, tea.KeyPressMsg{Code: tea.KeyDown})
	m = apply(t, m, tea.KeyPressMsg{Code: tea.KeyEnter})
	text = ansi.Strip(strings.Join(m.backgroundLines(80), "\n"))
	if !strings.Contains(text, "sched-2") || !strings.Contains(text, "every 5m") {
		t.Fatal(text)
	}
	m = apply(t, m, tea.KeyPressMsg{Code: 'c', Mod: tea.ModCtrl})
	if m.background.open || m.quitting {
		t.Fatal("Ctrl+C should close panel without quitting")
	}
	if len(s.List()) != 2 {
		t.Fatal("viewing panel changed scheduler")
	}
}

func TestBackgroundPanelDueAndDelivered(t *testing.T) {
	now := time.Now()
	s := agenttool.NewSchedule()
	s.Now = func() time.Time { return now }
	at := now.Add(-time.Second)
	if _, err := s.Create("due", &at, 0); err != nil {
		t.Fatal(err)
	}
	m := apply(t, NewModel(Options{NoAnimations: true, NoPromptTemplates: true}), tea.WindowSizeMsg{Width: 60, Height: 12})
	m.session = &runSession{schedule: s}
	if text := ansi.Strip(strings.Join(m.backgroundLines(60), "\n")); !strings.Contains(text, "due, waiting") {
		t.Fatal(text)
	}
	s.TakeDue(now)
	if len(m.backgroundLines(60)) != 0 {
		t.Fatal("delivered reminder still counted as pending")
	}
	m.background.open = true
	if text := ansi.Strip(strings.Join(m.backgroundLines(60), "\n")); !strings.Contains(text, "delivered") {
		t.Fatal(text)
	}
	m.background.detail = true
	if lines := m.backgroundLines(60); len(lines) > 4 {
		t.Fatalf("panel exceeded height budget: %v", lines)
	}
}

func TestBackgroundTextStripsTerminalControls(t *testing.T) {
	if got := backgroundText("ok\x1b[31mred\x1b[0m\x07\nnext"); strings.ContainsAny(got, "\x1b\x07") || !strings.Contains(got, "\nnext") {
		t.Fatal(got)
	}
}

func TestBackgroundPanelSlashAndResize(t *testing.T) {
	m := apply(t, NewModel(Options{NoAnimations: true, NoPromptTemplates: true}), tea.WindowSizeMsg{Width: 40, Height: 12})
	s := agenttool.NewSchedule()
	at := time.Now().Add(time.Hour)
	if _, err := s.Create("reminder", &at, 0); err != nil {
		t.Fatal(err)
	}
	m.session = &runSession{schedule: s}
	next, _ := m.runSlash("/bg")
	m = next.(Model)
	if !m.background.open || !strings.Contains(ansi.Strip(m.View().Content), "sched-1") {
		t.Fatal("/bg did not render the reminder")
	}
	m = apply(t, m, tea.WindowSizeMsg{Width: 40, Height: 7})
	if m.background.open {
		t.Fatal("an invisible panel must not retain keyboard focus")
	}
}

func TestBackgroundPanelRelayoutAfterDelivery(t *testing.T) {
	now := time.Now()
	s := agenttool.NewSchedule()
	s.Now = func() time.Time { return now }
	at := now.Add(-time.Second)
	if _, err := s.Create("due", &at, 0); err != nil {
		t.Fatal(err)
	}
	m := apply(t, NewModel(Options{NoAnimations: true, NoPromptTemplates: true}), tea.WindowSizeMsg{Width: 80, Height: 24})
	m.session = &runSession{schedule: s}
	m.relayout()
	if m.backgroundRows != 1 {
		t.Fatal("pending reminder did not reserve one row")
	}
	s.TakeDue(now)
	m = apply(t, m, struct{}{})
	if m.backgroundRows != 0 {
		t.Fatal("delivery did not reclaim the summary row")
	}
}
