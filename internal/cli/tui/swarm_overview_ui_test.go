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

func TestSwarmMainStripCollapsesInactiveWorkersAndClickExpand(t *testing.T) {
	m := NewModel(Options{})
	m.width, m.height = 120, 40
	m.session = &runSession{swarm: &swarmController{}, swarmMode: true}
	workers := []manager.WorkerView{
		{ID: "stopped-1", Name: "stopped-1", Status: manager.WorkerStopped},
		{ID: "active-z", Name: "active-live", Status: manager.WorkerReady},
		{ID: "active-a", Name: "active-idle", Status: manager.WorkerIdle},
		{ID: "unknown-1", Name: "unknown-1", Status: manager.WorkerUnknown, WorkerReason: manager.WorkerReasonPaneMissing},
		{ID: "stopped-2", Name: "stopped-2", Status: manager.WorkerStopped},
		{ID: "unknown-2", Name: "unknown-2", Status: manager.WorkerUnknown},
		{ID: "stopped-3", Name: "stopped-3", Status: manager.WorkerStopped},
	}
	m.swarm = swarmPanel{view: manager.WorkspaceView{Workers: workers}}
	m.relayout()

	got := ansi.Strip(strings.Join(m.swarmLines(120), "\n"))
	if strings.Index(got, "active-live") > strings.Index(got, "active-idle") ||
		strings.Index(got, "active-idle") > strings.Index(got, "stopped-1") ||
		strings.Index(got, "stopped-1") > strings.Index(got, "unknown-1") ||
		strings.Index(got, "unknown-1") > strings.Index(got, "stopped-2") {
		t.Fatalf("active/inactive worker order = %q\n%s", got, got)
	}
	for _, want := range []string{"active-live", "active-idle", "stopped-1", "unknown-1", "stopped-2", "2 more worker(s) · click to view"} {
		if !strings.Contains(got, want) {
			t.Fatalf("collapsed main strip missing %q:\n%s", want, got)
		}
	}
	for _, hidden := range []string{"unknown-2", "stopped-3"} {
		if strings.Contains(got, hidden) {
			t.Fatalf("collapsed main strip showed %q:\n%s", hidden, got)
		}
	}

	row := m.swarmMainWorkersToggleRow(120)
	if row < 0 {
		t.Fatal("main worker toggle row not found")
	}
	next, _ := m.Update(tea.MouseClickMsg{X: 3, Y: row, Button: tea.MouseLeft})
	expanded, ok := next.(Model)
	if !ok || !expanded.swarm.mainWorkersExpanded {
		t.Fatalf("click did not expand inactive workers: %+v", next)
	}
	expandedGot := ansi.Strip(strings.Join(expanded.swarmLines(120), "\n"))
	for _, want := range []string{"unknown-2", "stopped-3", "collapse inactive worker(s) · click to collapse"} {
		if !strings.Contains(expandedGot, want) {
			t.Fatalf("expanded main strip missing %q:\n%s", want, expandedGot)
		}
	}

	row = expanded.swarmMainWorkersToggleRow(120)
	if row < 0 {
		t.Fatal("main worker collapse row not found")
	}
	next, _ = expanded.Update(tea.MouseClickMsg{X: 3, Y: row, Button: tea.MouseLeft})
	collapsed, ok := next.(Model)
	if !ok || collapsed.swarm.mainWorkersExpanded {
		t.Fatalf("click did not collapse inactive workers")
	}
	collapsedGot := ansi.Strip(strings.Join(collapsed.swarmLines(120), "\n"))
	if strings.Contains(collapsedGot, "unknown-2") || strings.Contains(collapsedGot, "stopped-3") {
		t.Fatalf("collapsed main strip still shows hidden workers:\n%s", collapsedGot)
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
