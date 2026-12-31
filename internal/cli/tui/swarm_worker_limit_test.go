package tui

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/getan/golder/internal/manager"
)

func TestSwarmUnknownExitedWorkerDoesNotConsumeSlot(t *testing.T) {
	backend := &swarmTestBackend{}
	c := newTestSwarm(t, backend)
	launch := manager.WorkerLaunch{Provider: "dashscope", Model: "qwen-plus", Permissions: "auto", Sandbox: "auto"}
	c.updateLaunch(launch, nil)
	for i := 1; i <= 4; i++ {
		if _, err := c.core.CreateWorker(t.Context(), manager.CreateWorkerRequest{
			Name: fmt.Sprintf("w%d", i), Project: c.project, Template: "read-only", Launch: &launch,
		}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := c.CallSwarm(t.Context(), json.RawMessage(`{"action":"spawn","name":"over-limit","goal":"blocked by limit"}`)); err == nil || !strings.Contains(err.Error(), "worker limit reached") {
		t.Fatalf("fifth worker error = %v", err)
	}

	// SyncRegistry skips the control probe for a worker seen within three
	// seconds; wait for the freshness window, then simulate its pane and process
	// disappearing and make the liveness probe fail.
	time.Sleep(3100 * time.Millisecond)
	backend.mu.Lock()
	kept := backend.workers[:0]
	for _, worker := range backend.workers {
		if worker.ID != "w1" {
			kept = append(kept, worker)
		}
	}
	backend.workers = kept
	backend.paneMissing = true
	backend.pingErr = errors.New("process exited")
	backend.mu.Unlock()
	if err := c.core.SyncRegistry(t.Context()); err != nil {
		t.Fatal(err)
	}
	gone, ok := c.core.WorkersByID("w1")
	if !ok || gone.Status != manager.WorkerUnknown || gone.Reason != manager.WorkerReasonPaneMissing || gone.Dispatchable() || manager.WorkerCountsTowardLimit(gone) {
		t.Fatalf("unreachable worker = %+v ok=%v", gone, ok)
	}

	if _, err := c.CallSwarm(t.Context(), json.RawMessage(`{"action":"spawn","name":"replacement","goal":"replacement work"}`)); err != nil {
		t.Fatalf("spawn after worker became unreachable: %v", err)
	}
	if worker, ok := c.core.WorkersByID("replacement"); !ok || worker.Status != manager.WorkerBusy {
		t.Fatalf("replacement worker = %+v ok=%v", worker, ok)
	}
}
