package tui

import (
	"fmt"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/getan/golder/internal/cli/ui"
	"github.com/getan/golder/internal/manager"
)

func TestSwarmLatestOutputWrapsToFiveLines(t *testing.T) {
	m := NewModel(Options{})
	output := "first line\nsecond line\n" + strings.Repeat("长输出", 40)
	lines := m.swarmOutputLines(output, 60)
	if len(lines) < 2 || len(lines) > 5 {
		t.Fatalf("latest output rows = %d, want 2..5: %q", len(lines), lines)
	}
	plain := ansi.Strip(strings.Join(lines, "\n"))
	for _, want := range []string{"Latest output", "first line", "second line"} {
		if !strings.Contains(plain, want) {
			t.Fatalf("latest output missing %q: %q", want, plain)
		}
	}
	for _, line := range lines {
		if got := ansi.StringWidth(line); got > 60 {
			t.Fatalf("latest output line width=%d exceeds 60: %q", got, line)
		}
	}

	long := m.swarmOutputLines(strings.Repeat("超长输出", 80), 40)
	if len(long) != 5 || !strings.HasSuffix(ansi.Strip(long[4]), "…") {
		t.Fatalf("long output was not capped at five lines: %q", long)
	}

	m.width, m.height = 72, 30
	m.swarm = swarmPanel{selected: "w", view: manager.WorkspaceView{Workers: []manager.WorkerView{{
		ID: "w", Name: "worker", TaskStatus: manager.TaskRunning, Step: "Thinking", OutputTail: output,
	}}}}
	got := ansi.Strip(m.swarmView())
	if !strings.Contains(got, "first line") || !strings.Contains(got, "second line") {
		t.Fatalf("worker tree hid multiline output: %q", got)
	}
}

func TestSwarmPanelMouseSelectionCopies(t *testing.T) {
	c := newTestSwarm(t, &swarmTestBackend{})
	m := NewModel(Options{})
	m.width, m.height = 100, 32
	m.session = &runSession{swarm: c}
	output := "alpha output\nbeta output"
	m.swarm = swarmPanel{open: true, selected: "w", view: manager.WorkspaceView{Workers: []manager.WorkerView{{
		ID: "w", Name: "worker", TaskStatus: manager.TaskRunning, Step: "Running bash", OutputTail: output,
	}}}}

	rows := strings.Split(ansi.Strip(m.swarmView()), "\n")
	y1, y2 := -1, -1
	for i, row := range rows {
		if strings.Contains(row, "alpha output") {
			y1 = i
		}
		if strings.Contains(row, "beta output") {
			y2 = i
		}
	}
	if y1 < 0 || y2 <= y1 {
		t.Fatalf("rendered output rows not found: alpha=%d beta=%d\n%s", y1, y2, strings.Join(rows, "\n"))
	}

	m = apply(t, m, tea.MouseClickMsg{X: 2, Y: y1, Button: tea.MouseLeft})
	m = apply(t, m, tea.MouseMotionMsg{X: 60, Y: y2, Button: tea.MouseLeft})
	m = apply(t, m, tea.MouseReleaseMsg{X: 60, Y: y2, Button: tea.MouseLeft})
	if m.sel.empty() || !m.sel.below {
		t.Fatalf("swarm drag did not create a screen-row selection: %+v", m.sel)
	}
	selected := m.selectedText()
	if !strings.Contains(selected, "alpha output") || !strings.Contains(selected, "beta output") {
		t.Fatalf("swarm selection text = %q", selected)
	}

	next, cmd := m.Update(keyPress("ctrl+c"))
	m = next.(Model)
	if cmd == nil {
		t.Fatal("ctrl+c in swarm panel with a selection did not copy")
	}
	if !m.swarm.open {
		t.Fatal("copying a swarm selection closed the panel")
	}
	if !m.sel.empty() {
		t.Fatal("selection should clear after copying")
	}
	if m.swarm.issue != ui.SelectionCopiedNotice {
		t.Fatalf("copy notice = %q, want %q", m.swarm.issue, ui.SelectionCopiedNotice)
	}
	if got := fmt.Sprintf("%s", cmd()); !strings.Contains(got, "alpha output") || !strings.Contains(got, "beta output") {
		t.Fatalf("clipboard payload = %q", got)
	}

	// Cmd+C follows the same copy path without closing the panel.
	m.sel = selection{active: true, anchor: point{2, y1}, cursor: point{60, y2}, below: true}
	next, cmd = m.Update(keyPress("super+c"))
	m = next.(Model)
	if cmd == nil || !m.swarm.open {
		t.Fatal("super+c did not copy the swarm selection")
	}

	// With no selection, Ctrl+C keeps its existing close behavior.
	next, _ = m.Update(keyPress("ctrl+c"))
	if next.(Model).swarm.open {
		t.Fatal("ctrl+c without a selection did not close the swarm panel")
	}
}
