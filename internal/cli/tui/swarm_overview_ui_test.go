package tui

import (
	"fmt"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/getan/golder/internal/manager"
)

func TestSwarmMainStripShowsAllWorkers(t *testing.T) {
	m := NewModel(Options{})
	m.width, m.height = 120, 30
	m.session = &runSession{swarm: &swarmController{}, swarmMode: true}
	workers := make([]manager.WorkerView, 5)
	for i := range workers {
		workers[i] = manager.WorkerView{ID: fmt.Sprintf("w%d", i+1), Name: fmt.Sprintf("worker-%d", i+1), Status: manager.WorkerReady}
	}
	m.swarm = swarmPanel{view: manager.WorkspaceView{Workers: workers}}
	got := ansi.Strip(strings.Join(m.swarmLines(120), "\n"))
	for i := 1; i <= 5; i++ {
		if !strings.Contains(got, fmt.Sprintf("worker-%d", i)) {
			t.Fatalf("main strip hid worker-%d:\n%s", i, got)
		}
	}
	if strings.Contains(got, "more") {
		t.Fatalf("main strip still collapses workers:\n%s", got)
	}
}

func TestSwarmOverviewTasksPrioritizeRecentAndClickExpand(t *testing.T) {
	base := time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC)
	tasks := make([]manager.Task, 15)
	for i := range tasks {
		tasks[i] = manager.Task{
			ID: fmt.Sprintf("task-%02d", i), Goal: fmt.Sprintf("task goal %02d", i), Status: manager.TaskDone,
			CreatedAt: base.Add(time.Duration(i) * time.Minute), UpdatedAt: base.Add(time.Duration(i) * time.Minute),
		}
	}
	m := NewModel(Options{})
	m.width, m.height = 120, 120
	m.session = &runSession{swarm: &swarmController{}, swarmMode: true}
	m.swarm = swarmPanel{open: true, tab: "overview", view: manager.WorkspaceView{Tasks: tasks}}

	collapsed := ansi.Strip(m.swarmView())
	if !strings.Contains(collapsed, "3 more task(s) · click to view") {
		t.Fatalf("collapsed overview missing older-task toggle:\n%s", collapsed)
	}
	for _, want := range []string{"task-14", "task-03"} {
		if !strings.Contains(collapsed, want) {
			t.Fatalf("collapsed overview hid recent task %s:\n%s", want, collapsed)
		}
	}
	if strings.Contains(collapsed, "task-02") {
		t.Fatalf("collapsed overview showed an older task:\n%s", collapsed)
	}

	row := m.swarmOverviewTaskToggleRow(120)
	if row < 0 {
		t.Fatal("task toggle row not found")
	}
	next, _ := m.Update(tea.MouseClickMsg{X: 3, Y: row, Button: tea.MouseLeft})
	expandedModel, ok := next.(Model)
	if !ok || !expandedModel.swarm.overviewTasksExpanded {
		t.Fatalf("click did not expand task list: %+v", next)
	}
	expanded := ansi.Strip(expandedModel.swarmView())
	for _, want := range []string{"task-00", "task-01", "task-02", "collapse earlier task(s) · click to collapse"} {
		if !strings.Contains(expanded, want) {
			t.Fatalf("expanded overview missing %q:\n%s", want, expanded)
		}
	}

	row = expandedModel.swarmOverviewTaskToggleRow(120)
	if row < 0 {
		t.Fatal("collapse task row not found")
	}
	next, _ = expandedModel.Update(tea.MouseClickMsg{X: 3, Y: row, Button: tea.MouseLeft})
	collapsedModel, ok := next.(Model)
	if !ok || collapsedModel.swarm.overviewTasksExpanded {
		t.Fatalf("click did not collapse task list")
	}
	if got := ansi.Strip(collapsedModel.swarmView()); strings.Contains(got, "task-02") {
		t.Fatalf("collapsed overview still shows older task:\n%s", got)
	}
}
