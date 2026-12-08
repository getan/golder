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
