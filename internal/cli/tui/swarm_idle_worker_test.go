package tui

import (
	"strings"
	"testing"

	"github.com/getan/golder/internal/manager"
)

func TestSwarmWorkerStateShowsIdleHeartbeatStale(t *testing.T) {
	for _, status := range []manager.WorkerStatus{manager.WorkerIdle, manager.WorkerReady} {
		worker := manager.WorkerView{
			Status: status, WorkerReason: manager.WorkerReasonStaleHeartbeat,
			TaskStatus: manager.TaskDone, Step: "old progress",
		}
		want := string(status) + " (heartbeat stale)"
		if got := swarmWorkerState(worker); got != want {
			t.Fatalf("%s stale heartbeat state = %q, want %q", status, got, want)
		}
		if strings.Contains(swarmWorkerState(worker), "unknown") {
			t.Fatalf("%s stale heartbeat state still says unknown: %q", status, swarmWorkerState(worker))
		}
	}
}
