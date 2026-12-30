package tui

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/getan/golder/internal/agenttool"
	"github.com/getan/golder/internal/manager"
)

func TestSwarmRenameAndAssignCanGiveReusedWorkerFreshName(t *testing.T) {
	c := newTestSwarm(t, &swarmTestBackend{})
	c.updateLaunch(manager.WorkerLaunch{Provider: "dashscope", Model: "qwen-plus", Permissions: "auto", Sandbox: "auto"}, nil)
	if _, err := c.CallSwarm(t.Context(), json.RawMessage(`{"action":"spawn","name":"reviewer","goal":"inspect the parser","mode":"read"}`)); err != nil {
		t.Fatal(err)
	}
	first := c.core.Tasks()[0]
	worker, ok := c.core.WorkersByID(first.Assignee)
	if !ok || worker.Name != "reviewer" {
		t.Fatalf("spawned worker = %+v ok=%v", worker, ok)
	}

	renameRaw, _ := json.Marshal(map[string]string{
		"action": "rename", "workerId": worker.ID, "instance": worker.WorkerInstance, "name": "tester",
	})
	value, err := c.CallSwarm(t.Context(), renameRaw)
	if err != nil {
		t.Fatal(err)
	}
	out, ok := value.(map[string]any)
	if !ok || out["name"] != "tester" || out["workerId"] != worker.ID {
		t.Fatalf("rename result = %#v", value)
	}
	renamed, ok := c.core.WorkersByID(worker.ID)
	if !ok || renamed.Name != "tester" || renamed.WorkerInstance != worker.WorkerInstance {
		t.Fatalf("worker after rename = %+v ok=%v", renamed, ok)
	}
	finishScheduledOrigin(t, c, first)

	assignRaw, _ := json.Marshal(map[string]string{
		"action": "assign", "workerId": worker.ID, "instance": worker.WorkerInstance,
		"goal": "review the next change", "mode": "read", "name": "fixer",
	})
	value, err = c.CallSwarm(t.Context(), assignRaw)
	if err != nil {
		t.Fatal(err)
	}
	second, ok := value.(manager.Task)
	if !ok || second.Assignee != worker.ID || second.Status != manager.TaskRunning {
		t.Fatalf("reused task = %#v ok=%v", value, ok)
	}
	updated, ok := c.core.WorkersByID(worker.ID)
	if !ok || updated.Name != "fixer" || updated.WorkerInstance != worker.WorkerInstance {
		t.Fatalf("worker after assign-rename = %+v ok=%v", updated, ok)
	}
	tasks := c.core.Tasks()
	if len(tasks) != 2 || tasks[0].Assignee != worker.ID || tasks[1].Assignee != worker.ID {
		t.Fatalf("task history after reuse = %+v", tasks)
	}
	finishScheduledOrigin(t, c, second)
	autoRaw, _ := json.Marshal(map[string]string{
		"action": "assign", "workerId": worker.ID, "instance": worker.WorkerInstance,
		"goal": "automatic next role", "mode": "read",
	})
	value, err = c.CallSwarm(t.Context(), autoRaw)
	if err != nil {
		t.Fatal(err)
	}
	if third, ok := value.(manager.Task); !ok || third.Assignee != worker.ID {
		t.Fatalf("auto-named reuse task = %#v", value)
	}
	updated, ok = c.core.WorkersByID(worker.ID)
	if !ok || updated.Name != "automatic-next-role" || updated.WorkerInstance != worker.WorkerInstance {
		t.Fatalf("worker after automatic reuse rename = %+v ok=%v", updated, ok)
	}
	if _, err := c.CallSwarm(t.Context(), json.RawMessage(`{"action":"rename","workerId":"reviewer","instance":"wrong","name":"bad"}`)); err == nil {
		t.Fatal("rename accepted a mismatched worker instance")
	}
}

func TestSwarmToolDocumentsRenameAndAutomaticCleanup(t *testing.T) {
	tool := &agenttool.SwarmTool{}
	if desc := tool.Description(); !strings.Contains(desc, "rename needs workerId") || !strings.Contains(desc, "automatically gives it a fresh") || !strings.Contains(desc, "cleaned up automatically") {
		t.Fatalf("swarm tool description missing rename/cleanup guidance: %q", desc)
	}
	if schema := string(tool.Schema()); !strings.Contains(schema, `"rename"`) || !strings.Contains(schema, `"assign"`) {
		t.Fatalf("swarm tool schema missing rename action: %s", schema)
	}
}
