package tui

import (
	"strings"
	"testing"

	"github.com/getan/golder/internal/manager"
)

func TestSwarmWorkerStateHidesSettledStreamingStep(t *testing.T) {
	worker := manager.WorkerView{Name: "gui-panel-check", Status: manager.WorkerIdle, TaskStatus: manager.TaskDone, Step: "Streaming"}
	if got := swarmWorkerState(worker); got != "done" || strings.Contains(got, "Streaming") {
		t.Fatalf("settled worker state = %q", got)
	}
	running := manager.WorkerView{Name: "runner", Status: manager.WorkerBusy, TaskStatus: manager.TaskRunning, Step: "Running bash"}
	if got := swarmWorkerState(running); !strings.Contains(got, "Running bash") {
		t.Fatalf("running worker state = %q", got)
	}
}
