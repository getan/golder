package tui

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/getan/golder/internal/manager"
)

func TestFrontendSwarmWakeRemainsUntilAcknowledged(t *testing.T) {
	c := newTestSwarm(t, &swarmTestBackend{})
	c.updateLaunch(manager.WorkerLaunch{Provider: "dashscope", Model: "qwen-plus", Permissions: "auto", Sandbox: "auto"}, nil)
	if _, err := c.CallSwarm(t.Context(), json.RawMessage(`{"action":"spawn","name":"worker","goal":"inspect","mode":"read"}`)); err != nil {
		t.Fatal(err)
	}
	task := c.core.Tasks()[0]
	if _, err := c.core.SubmitReview(t.Context(), task.ID, task.Attempt, task.WorkerInstance); err != nil {
		t.Fatal(err)
	}
	frontend := &FrontendSwarm{controller: c}
	wake, ok := frontend.PendingWake()
	if !ok || wake.ID != task.ID || wake.Status != manager.TaskReview {
		t.Fatalf("pending wake = %+v, %v", wake, ok)
	}
	if again, ok := frontend.PendingWake(); !ok || again.ID != task.ID {
		t.Fatalf("unacknowledged wake lost: %+v, %v", again, ok)
	}
	frontend.AcknowledgeWake(wake)
	if _, ok := frontend.PendingWake(); ok {
		t.Fatal("acknowledged wake delivered twice")
	}
}

func TestFrontendSwarmUsesIsolatedWorkspaceInsidePane(t *testing.T) {
	t.Setenv("GOLDER_WORKSPACE", "1")
	backend := &swarmTestBackend{entered: make(chan manager.CreateWorkerRequest, 1)}
	c := newTestSwarm(t, backend)
	c.standalone = true
	c.updateLaunch(manager.WorkerLaunch{Provider: "dashscope", Model: "qwen-plus", Permissions: "auto", Sandbox: "auto"}, nil)
	if _, err := c.CallSwarm(t.Context(), json.RawMessage(`{"action":"spawn","name":"worker","goal":"inspect","mode":"read"}`)); err != nil {
		t.Fatal(err)
	}
	req := <-backend.entered
	if !req.RequireNewWorkspace || !strings.HasPrefix(req.Workspace, "sw-") {
		t.Fatalf("GUI inherited outer workspace: %+v", req)
	}
}
