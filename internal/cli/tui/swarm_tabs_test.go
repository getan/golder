package tui

import (
	"strings"
	"testing"

	"github.com/charmbracelet/x/ansi"
)

func TestSwarmTabsUseTabKeyAndHighlightCurrentTab(t *testing.T) {
	c := newTestSwarm(t, &swarmTestBackend{})
	m := NewModel(Options{})
	m.width, m.height = 100, 30
	m.session = &runSession{swarm: c, swarmMode: true}
	m.swarm = swarmPanel{open: true, tab: "overview", view: c.scheduleView()}

	for _, key := range []string{"1", "2", "3"} {
		m.swarmKey(key)
		if m.swarm.tab != "overview" {
			t.Fatalf("number key %q switched F7 tab to %q", key, m.swarm.tab)
		}
	}
	for _, want := range []string{"board", "overview"} {
		if handled, _ := m.swarmKey("tab"); !handled || m.swarm.tab != want {
			t.Fatalf("Tab switch = handled=%v tab=%q, want %q", handled, m.swarm.tab, want)
		}
	}

	overview := ansi.Strip(m.swarmView())
	for _, want := range []string{"Overview", "Workers", "Board", "Tab switch", "Esc/F7 close"} {
		if !strings.Contains(overview, want) {
			t.Fatalf("overview tab bar missing %q:\n%s", want, overview)
		}
	}
	bar := ansi.Strip(m.swarmTabBar(""))
	if strings.Contains(bar, "Workers") {
		t.Fatalf("Workers is still a separate tab:\n%s", bar)
	}
	if strings.Index(bar, "Overview") > strings.Index(bar, "Board") {
		t.Fatalf("Overview tab should precede Board:\n%s", bar)
	}
	m.swarm.tab = "board"
	bar = m.swarmTabBar("")
	if !strings.Contains(bar, m.theme.Accent.Bold(true).Render("Board")) {
		t.Fatalf("selected Board tab is not Accent-colored: %q", bar)
	}
	if strings.Contains(bar, m.theme.Accent.Bold(true).Render("Overview")) {
		t.Fatalf("unselected Overview tab was highlighted: %q", bar)
	}
	board := ansi.Strip(m.swarmBoardView(100))
	for _, want := range []string{"Overview", "Board", "Tab switch", "p post as you"} {
		if !strings.Contains(board, want) {
			t.Fatalf("board tab bar missing %q:\n%s", want, board)
		}
	}
}
