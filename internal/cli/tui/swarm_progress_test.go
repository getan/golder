package tui

import (
	"strings"
	"testing"
	"time"

	"github.com/getan/golder/internal/manager"
)

func TestSwarmWaitSnapshotReportsStalledRead(t *testing.T) {
	now := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	task := manager.Task{
		ID: "t1", Attempt: 1, WorkerInstance: "i", Assignee: "w", Status: manager.TaskRunning,
		Progress: manager.TaskProgress{
			Step: "Running read", LastTool: "read", ActiveTool: "read", ActiveToolID: "read-1",
			ToolStartedAt: now.Add(-2 * time.Minute), LastProgressAt: now.Add(-2 * time.Minute),
			ActiveToolsSet: true,
			ActiveTools: map[string]manager.ToolExecutionProgress{
				"read-1": {CallID: "read-1", Name: "read", StartedAt: now.Add(-2 * time.Minute), LastProgressAt: now.Add(-2 * time.Minute)},
			},
		},
	}
	worker := manager.Worker{ID: "w", Status: manager.WorkerBusy, LastSeenAt: now.Add(-time.Second)}
	snap := swarmWaitSnapshot(task, worker, true, now)
	if snap["waiting"] != true || snap["stalled"] != true || snap["activeTool"] != "read" || snap["workerStatus"] != manager.WorkerBusy {
		t.Fatalf("wait snapshot = %#v", snap)
	}
	if warning, _ := snap["warning"].(string); !strings.Contains(warning, "has not completed") {
		t.Fatalf("wait warning = %q", warning)
	}
	if elapsed, _ := snap["toolElapsedSeconds"].(int); elapsed != 120 {
		t.Fatalf("toolElapsedSeconds = %v, want 120", snap["toolElapsedSeconds"])
	}
}

func TestSwarmWorkerStateShowsElapsedAndStalledAlert(t *testing.T) {
	running := manager.WorkerView{
		ID: "w", Name: "w", Status: manager.WorkerBusy, TaskStatus: manager.TaskRunning,
		Step: "Running read", ActiveTool: "read", ToolElapsed: 8 * time.Second,
	}
	if got := swarmWorkerState(running); !strings.Contains(got, "Running read · 8s") {
		t.Fatalf("running state = %q", got)
	}
	stalled := manager.WorkerView{
		ID: "w", Name: "w", Status: manager.WorkerBusy, TaskStatus: manager.TaskRunning,
		ActiveTool: "read", Stalled: true, StallFor: 3*time.Minute + 24*time.Second,
		LastProgressAt: time.Now().Add(-3 * time.Minute),
	}
	got := swarmWorkerState(stalled)
	if !strings.Contains(got, "stalled") || !strings.Contains(got, "read") || !strings.Contains(got, "3m 24s") {
		t.Fatalf("stalled state = %q", got)
	}
	m := NewModel(Options{})
	m.width, m.height = 100, 24
	m.swarm = swarmPanel{tab: "overview", view: manager.WorkspaceView{
		Workers: []manager.WorkerView{stalled},
		Tasks:   []manager.Task{{ID: "t1", Status: manager.TaskRunning, Goal: "test"}},
	}}
	overview := m.swarmView()
	if !strings.Contains(overview, "1 stalled") {
		t.Fatalf("overview missing stalled count: %q", overview)
	}
}

func TestSwarmWorkerStateShowsWorkerExitReasonOnce(t *testing.T) {
	blocked := manager.WorkerView{
		Status: manager.WorkerStopped, WorkerReason: manager.WorkerReasonProcessExited,
		TaskStatus: manager.TaskBlocked, Reason: "worker_stopped",
	}
	if got, want := swarmWorkerState(blocked), "blocked · worker stopped (process_exited)"; got != want {
		t.Fatalf("blocked stopped state = %q, want %q", got, want)
	}
	if got := swarmWorkerState(blocked); strings.Contains(got, "worker_stopped") {
		t.Fatalf("blocked state repeated the stop reason: %q", got)
	}

	done := manager.WorkerView{
		Status: manager.WorkerStopped, WorkerReason: manager.WorkerReasonProcessExited,
		TaskStatus: manager.TaskDone,
	}
	if got, want := swarmWorkerState(done), "done · worker stopped (process_exited)"; got != want {
		t.Fatalf("done stopped state = %q, want %q", got, want)
	}

	unknown := manager.WorkerView{
		Status: manager.WorkerUnknown, WorkerReason: manager.WorkerReasonStaleHeartbeat,
		TaskStatus: manager.TaskRunning, Step: "Running read",
	}
	if got, want := swarmWorkerState(unknown), "running · worker unknown (stale_heartbeat)"; got != want {
		t.Fatalf("unknown worker state = %q, want %q", got, want)
	}
	if strings.Contains(swarmWorkerState(unknown), "Running read") {
		t.Fatalf("unknown worker still presented an old progress step: %q", swarmWorkerState(unknown))
	}

	distinct := blocked
	distinct.Reason = "operator_required"
	if got, want := swarmWorkerState(distinct), "blocked · worker stopped (process_exited) · operator_required"; got != want {
		t.Fatalf("distinct blocked reason = %q, want %q", got, want)
	}
}
