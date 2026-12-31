package manager

import (
	"testing"
	"time"
)

func TestProjectViewKeepsIdleStatusWhenHeartbeatIsStale(t *testing.T) {
	now := time.Now()
	stale := now.Add(-20 * time.Second)
	view := ProjectView([]Worker{
		{ID: "idle", Name: "idle", Status: WorkerIdle, LastSeenAt: stale, GWPSocket: "s", GWPTokenFile: "t", ProviderState: ProviderReady},
		{ID: "ready", Name: "ready", Status: WorkerReady, LastSeenAt: stale, GWPSocket: "s", GWPTokenFile: "t", ProviderState: ProviderReady},
		{ID: "busy", Name: "busy", Status: WorkerBusy, LastSeenAt: stale, GWPSocket: "s", GWPTokenFile: "t", ProviderState: ProviderReady},
		{ID: "fresh", Name: "fresh", Status: WorkerIdle, LastSeenAt: now, GWPSocket: "s", GWPTokenFile: "t", ProviderState: ProviderReady},
		{ID: "stopped", Name: "stopped", Status: WorkerStopped, LastSeenAt: stale, Reason: WorkerReasonProcessExited, GWPSocket: "s", GWPTokenFile: "t", ProviderState: ProviderReady},
	}, nil, now)
	byID := make(map[string]WorkerView, len(view.Workers))
	for _, worker := range view.Workers {
		byID[worker.ID] = worker
	}
	for _, id := range []string{"idle", "ready"} {
		if got := byID[id]; got.Status != WorkerStatus(id) || got.WorkerReason != WorkerReasonStaleHeartbeat || got.Dispatchable {
			t.Fatalf("%s stale heartbeat row = %+v", id, got)
		}
	}
	if got := byID["fresh"]; !got.Dispatchable {
		t.Fatalf("fresh idle worker not dispatchable: %+v", got)
	}
	if got := byID["busy"]; got.Status != WorkerUnknown || got.WorkerReason != WorkerReasonStaleHeartbeat || got.Dispatchable {
		t.Fatalf("busy stale heartbeat row = %+v", got)
	}
	if got := byID["stopped"]; got.Status != WorkerStopped || got.WorkerReason != WorkerReasonProcessExited {
		t.Fatalf("stopped stale heartbeat row = %+v", got)
	}
}
