package manager

import (
	"strings"
	"testing"
	"time"
)

func TestWatchdogToolStallIdentifiesStuckParallelCall(t *testing.T) {
	now := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	view := WorkspaceView{
		Workers: []WorkerView{{ID: "w", Name: "w", Status: WorkerBusy, LastSeenAt: now}},
		Tasks: []Task{{
			ID: "t1", Attempt: 1, WorkerInstance: "i", Assignee: "w", Status: TaskRunning,
			Progress: TaskProgress{
				Step: "Running grep", LastTool: "grep", LastProgressAt: now.Add(-5 * time.Second),
				ActiveTools: map[string]ToolExecutionProgress{
					"read-call": {CallID: "read-call", Name: "read", StartedAt: now.Add(-WatchdogReadStall - time.Second), LastProgressAt: now.Add(-WatchdogReadStall - time.Second)},
					"grep-call": {CallID: "grep-call", Name: "grep", StartedAt: now.Add(-3 * time.Minute), LastProgressAt: now.Add(-5 * time.Second)},
				},
			},
		}},
	}
	_, alert := EvaluateWatchdog(now, view, WatchdogState{})
	if !strings.Contains(alert, "tool read") || !strings.Contains(alert, "has not completed") {
		t.Fatalf("alert = %q, want stalled read tool", alert)
	}
	if strings.Contains(alert, "tool grep") {
		t.Fatalf("healthy parallel tool was reported stalled: %q", alert)
	}
}

func TestWatchdogSequentialReadCallsUseNewCallStart(t *testing.T) {
	now := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	view := WorkspaceView{
		Workers: []WorkerView{{ID: "w", Name: "w", Status: WorkerBusy, LastSeenAt: now}},
		Tasks: []Task{{
			ID: "t1", Attempt: 1, WorkerInstance: "i", Assignee: "w", Status: TaskRunning,
			Progress: TaskProgress{
				Step: "Running read", LastTool: "read", ActiveTool: "read", ActiveToolID: "read-2",
				ToolStartedAt: now.Add(-40 * time.Second), LastProgressAt: now.Add(-40 * time.Second),
				ActiveToolsSet: true,
				ActiveTools: map[string]ToolExecutionProgress{
					"read-2": {CallID: "read-2", Name: "read", StartedAt: now.Add(-40 * time.Second), LastProgressAt: now.Add(-40 * time.Second)},
				},
			},
		}},
	}
	if stalled, _, reason := TaskStallInfo(view.Tasks[0], now); stalled {
		t.Fatalf("new read call was treated as stalled: %s", reason)
	}
	if _, alert := EvaluateWatchdog(now, view, WatchdogState{}); alert != "" {
		t.Fatalf("watchdog alerted for fresh sequential read: %q", alert)
	}
}

func TestWatchdogBashOutputProgressAvoidsFalseStall(t *testing.T) {
	now := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	view := WorkspaceView{
		Workers: []WorkerView{{ID: "w", Name: "w", Status: WorkerBusy, LastSeenAt: now}},
		Tasks: []Task{{
			ID: "t1", Attempt: 1, WorkerInstance: "i", Assignee: "w", Status: TaskRunning,
			Progress: TaskProgress{
				Step: "Running bash", LastTool: "bash", ActiveTool: "bash", ActiveToolID: "bash-1",
				ToolStartedAt: now.Add(-10 * time.Minute), LastProgressAt: now.Add(-10 * time.Second),
				ActiveToolsSet: true,
				ActiveTools: map[string]ToolExecutionProgress{
					"bash-1": {CallID: "bash-1", Name: "bash", StartedAt: now.Add(-10 * time.Minute), LastProgressAt: now.Add(-10 * time.Second)},
				},
			},
		}},
	}
	if stalled, _, reason := TaskStallInfo(view.Tasks[0], now); stalled {
		t.Fatalf("active bash output was reported stalled: %s", reason)
	}
	if _, alert := EvaluateWatchdog(now, view, WatchdogState{}); alert != "" {
		t.Fatalf("watchdog alerted while bash was producing output: %q", alert)
	}
}

func TestWatchdogTaskNoProgressAndRecovery(t *testing.T) {
	now := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	view := WorkspaceView{
		Workers: []WorkerView{{ID: "w", Name: "w", Status: WorkerBusy, LastSeenAt: now}},
		Tasks: []Task{{
			ID: "t1", Attempt: 1, WorkerInstance: "i", Assignee: "w", Status: TaskRunning,
			Progress: TaskProgress{Step: "Thinking", LastProgressAt: now.Add(-WatchdogTaskNoProgress - time.Second)},
		}},
	}
	state, alert := EvaluateWatchdog(now, view, WatchdogState{})
	if !strings.Contains(alert, "no observable progress") {
		t.Fatalf("no-progress alert = %q", alert)
	}
	recovered := view
	recovered.Tasks = []Task{{
		ID: "t1", Attempt: 1, WorkerInstance: "i", Assignee: "w", Status: TaskRunning,
		Progress: TaskProgress{Step: "Thinking", LastProgressAt: now},
	}}
	if stalled, _, reason := TaskStallInfo(recovered.Tasks[0], now); stalled {
		t.Fatalf("recovered task still stalled: %s", reason)
	}
	state, alert = EvaluateWatchdog(now, recovered, state)
	if alert != "" || state.Alerts != 0 || !state.Since.Equal(now) {
		t.Fatalf("recovery did not clear stall: state=%+v alert=%q", state, alert)
	}
}

func TestProjectViewExposesStalledToolAndElapsedTime(t *testing.T) {
	now := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	view := ProjectView(
		[]Worker{{ID: "w", Name: "w", Status: WorkerBusy, LastSeenAt: now}},
		[]Task{{
			ID: "t1", Attempt: 1, WorkerInstance: "i", Assignee: "w", Status: TaskRunning,
			Progress: TaskProgress{
				Step: "Running read", LastTool: "read", ActiveTool: "read", ActiveToolID: "read-1",
				ToolStartedAt: now.Add(-2 * time.Minute), LastProgressAt: now.Add(-2 * time.Minute),
				ActiveToolsSet: true,
				ActiveTools: map[string]ToolExecutionProgress{
					"read-1": {CallID: "read-1", Name: "read", StartedAt: now.Add(-2 * time.Minute), LastProgressAt: now.Add(-2 * time.Minute)},
				},
			},
		}},
		now,
	)
	if len(view.Workers) != 1 || !view.Workers[0].Stalled || view.Workers[0].ActiveTool != "read" ||
		view.Workers[0].ToolElapsed < time.Minute || view.Workers[0].StallFor < WatchdogReadStall {
		t.Fatalf("worker projection lost stall info: %+v", view.Workers)
	}
}
