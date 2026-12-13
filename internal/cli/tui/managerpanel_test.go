package tui

import (
	"strings"
	"testing"
	"time"

	"github.com/getan/golder/internal/manager"
)

func TestManagerPanelShowsAttentionAndDetails(t *testing.T) {
	now := time.Now()
	view := manager.ProjectView([]manager.Worker{
		{ID: "ws/idle", Workspace: "ws", Status: manager.WorkerIdle, LastSeenAt: now.Add(-time.Minute)},
		{ID: "ws/worker", Workspace: "ws", Status: manager.WorkerBusy, LastSeenAt: now},
	}, []manager.Task{{ID: "task-1", Assignee: "ws/worker", Goal: "Review coverage", Status: manager.TaskBlocked,
		BlockedReason: "question", Progress: manager.TaskProgress{Tokens: 42}}}, now)
	m := NewModel(Options{})
	m.height = 24
	m.managerPanel.view = view
	if len(m.managerLines(80)) != 0 {
		t.Fatal("ordinary session displays the manager panel")
	}
	m.opts.Manager = &ManagerOptions{}
	compact := strings.Join(m.managerLines(100), "\n")
	for _, want := range []string{"1 need attention", "ws/worker", "blocked", "42 tokens", "dispatchable"} {
		if !strings.Contains(compact, want) {
			t.Errorf("missing %q in compact panel %s", want, compact)
		}
	}
	if !m.managerKey("f6") || !m.managerKey("enter") {
		t.Fatal("manager panel did not accept selection")
	}
	text := strings.Join(m.managerLines(100), "\n")
	for _, want := range []string{"1 need attention", "ws/worker", "blocked", "ws/idle", "unknown", "42 tokens", "task-1"} {
		if !strings.Contains(text, want) {
			t.Errorf("missing %q in %s", want, text)
		}
	}
	if view.Workers[0].ID != "ws/worker" {
		t.Fatal("blocked worker was not ranked first")
	}
}

// TestManagerWorkerRowIsStyledLikeSubagent pins the two things the row must do
// at once: read like a sub-agent row (glyph + coloured head + parenthesised
// stats) and survive the panel's sanitiser, which strips control characters and
// would otherwise take the SGR with them.
func TestManagerWorkerRowIsStyledLikeSubagent(t *testing.T) {
	theme := DefaultTheme()
	row := manager.WorkerView{ID: "ws/scout", Name: "project-scout-2", Status: manager.WorkerIdle,
		TaskStatus: manager.TaskReview, Tokens: 17298, Dispatchable: true}

	headline := managerWorkerHeadline(theme, row)
	if !strings.Contains(headline, "\x1b[") {
		t.Fatalf("headline carries no SGR: %q", headline)
	}
	if !strings.Contains(headline, "⏺") {
		t.Fatalf("headline lacks the sub-agent glyph: %q", headline)
	}
	for _, want := range []string{"project-scout-2", "idle/managed", "review", "(17298 tokens)"} {
		if !strings.Contains(headline, want) {
			t.Errorf("headline missing %q: %q", want, headline)
		}
	}
	// The colour must differ from the sub-agent spinner, or the row stops being
	// distinguishable from this turn's own activity.
	if colorManagerWorker == colorSpinner {
		t.Fatalf("manager worker colour %q collides with the spinner colour", colorManagerWorker)
	}
}

// TestManagerLinesKeepWorkerColour is the regression guard for the sanitiser:
// managerLines runs every line through manager.Brief, and a styled row must
// still come out the other side with its escapes intact.
func TestManagerLinesKeepWorkerColour(t *testing.T) {
	now := time.Now()
	m := NewModel(Options{})
	m.height = 24
	m.opts.Manager = &ManagerOptions{}
	m.managerPanel.view = manager.ProjectView([]manager.Worker{
		{ID: "ws/scout", Workspace: "ws", Name: "project-scout-2", Status: manager.WorkerIdle,
			LastSeenAt: now, Capabilities: []string{"read"}},
	}, []manager.Task{{ID: "task-1", Assignee: "ws/scout", Goal: "survey", Status: manager.TaskReview,
		Progress: manager.TaskProgress{Tokens: 17298}}}, now)

	joined := strings.Join(m.managerLines(120), "\n")
	if !strings.Contains(joined, "\x1b[") {
		t.Fatalf("worker row lost its colour after sanitising: %q", joined)
	}
	if !strings.Contains(joined, "project-scout-2") {
		t.Fatalf("worker name disappeared: %q", joined)
	}
}

// TestManagerWorkerCostMatchesRenderedLines keeps the line budget honest: the
// panel decides what fits by counting lines, so a mismatch silently hides
// workers that would have fit or overflows the reserved space.
func TestManagerWorkerCostMatchesRenderedLines(t *testing.T) {
	theme := DefaultTheme()
	cases := []manager.WorkerView{
		{ID: "a", Status: manager.WorkerIdle},
		{ID: "b", Status: manager.WorkerIdle, Goal: "survey the project"},
		{ID: "c", Status: manager.WorkerBusy, Goal: "survey", Step: "Thinking", LastTool: "bash", Tokens: 42},
	}
	for _, row := range cases {
		var p managerPanel
		got := managerWorkerCost(p, row)
		if want := len(managerWorkerLines(theme, "  ", row)); got != want {
			t.Errorf("cost(%s) = %d, rendered %d lines", row.ID, got, want)
		}
	}
}
