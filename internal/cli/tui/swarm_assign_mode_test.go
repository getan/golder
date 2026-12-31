package tui

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/getan/golder/internal/manager"
)

func newTestSwarmAt(t *testing.T, project string, backend manager.Backend) *swarmController {
	t.Helper()
	t.Setenv("GOLDER_HOME", t.TempDir())
	t.Setenv("GOLDER_MAX_SUBAGENTS", "4")
	c, err := newSwarmController("test-session", project, backend)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

func spawnTestTask(t *testing.T, c *swarmController, name, goal, mode, workspaceMode string) manager.Task {
	t.Helper()
	req := map[string]string{"action": "spawn", "name": name, "goal": goal, "mode": mode}
	if workspaceMode != "" {
		req["workspaceMode"] = workspaceMode
	}
	raw, _ := json.Marshal(req)
	value, err := c.CallSwarm(t.Context(), raw)
	if err != nil {
		t.Fatal(err)
	}
	out, ok := value.(map[string]any)
	if !ok {
		t.Fatalf("spawn result = %#v", value)
	}
	taskID, _ := out["taskId"].(string)
	task, ok := c.core.Task(taskID)
	if !ok {
		t.Fatalf("spawned task %q not found", taskID)
	}
	return task
}

func initSwarmGitRepo(t *testing.T) string {
	t.Helper()
	repo := t.TempDir()
	run := func(args ...string) {
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
		}
	}
	run("init")
	run("config", "user.email", "swarm@example.test")
	run("config", "user.name", "Swarm Test")
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("init\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	run("add", "README.md")
	run("commit", "-m", "initial")
	return repo
}

func TestSwarmAssignInheritsWriteModeAndInitializesWriteScope(t *testing.T) {
	backend := &swarmTestBackend{}
	c := newTestSwarm(t, backend)
	c.updateLaunch(manager.WorkerLaunch{Provider: "dashscope", Model: "qwen-plus", Permissions: "auto", Sandbox: "auto"}, nil)

	first := spawnTestTask(t, c, "writer", "first write task", "write", "")
	finishScheduledOrigin(t, c, first)
	worker, ok := c.core.WorkersByID("writer")
	if !ok {
		t.Fatal("write worker not found")
	}

	raw, _ := json.Marshal(map[string]string{
		"action": "assign", "workerId": worker.ID, "instance": worker.WorkerInstance, "goal": "second write role",
	})
	value, err := c.CallSwarm(t.Context(), raw)
	if err != nil {
		t.Fatal(err)
	}
	task, ok := value.(manager.Task)
	if !ok {
		t.Fatalf("assign result = %#v", value)
	}
	if task.WriteScope.Mode != "write" || task.WriteScope.Repo != worker.Project || task.WriteScope.LeaseID == "" {
		t.Fatalf("reused write task scope = %+v, worker project %q", task.WriteScope, worker.Project)
	}
	if task.Goal != "second write role" {
		t.Fatalf("task goal = %q", task.Goal)
	}
	if renamed, _ := c.core.WorkersByID(worker.ID); renamed.Name == worker.Name {
		t.Fatalf("reused worker name did not change: %+v", renamed)
	}
	status, _ := c.core.LivePlanOverview()
	if status.CurrentTaskID != task.ID || status.CurrentGoal != task.Goal {
		t.Fatalf("overview focus = %+v, want task %s", status, task.ID)
	}

	finishScheduledOrigin(t, c, task)
	before := len(c.core.Tasks())
	rawRead, _ := json.Marshal(map[string]string{
		"action": "assign", "workerId": worker.ID, "instance": worker.WorkerInstance, "goal": "read on writer", "mode": "read",
	})
	if _, err := c.CallSwarm(t.Context(), rawRead); err == nil || !strings.Contains(err.Error(), "write-capable") {
		t.Fatalf("explicit read on write worker error = %v", err)
	}
	if got := len(c.core.Tasks()); got != before {
		t.Fatalf("rejected assign created a task: tasks %d -> %d", before, got)
	}
}

func TestSwarmAssignReadWorkerDefaultsReadAndRejectsWrite(t *testing.T) {
	backend := &swarmTestBackend{}
	c := newTestSwarm(t, backend)
	c.updateLaunch(manager.WorkerLaunch{Provider: "dashscope", Model: "qwen-plus", Permissions: "auto", Sandbox: "auto"}, nil)

	first := spawnTestTask(t, c, "reader", "first read task", "read", "")
	finishScheduledOrigin(t, c, first)
	worker, ok := c.core.WorkersByID("reader")
	if !ok {
		t.Fatal("read worker not found")
	}

	rawRead, _ := json.Marshal(map[string]string{
		"action": "assign", "workerId": worker.ID, "instance": worker.WorkerInstance, "goal": "second read task",
	})
	value, err := c.CallSwarm(t.Context(), rawRead)
	if err != nil {
		t.Fatal(err)
	}
	readTask, ok := value.(manager.Task)
	if !ok {
		t.Fatalf("assign result = %#v", value)
	}
	if readTask.WriteScope.Mode != "read" || readTask.WriteScope.Repo != "" || readTask.WriteScope.LeaseID != "" {
		t.Fatalf("read worker reused scope = %+v", readTask.WriteScope)
	}
	finishScheduledOrigin(t, c, readTask)

	before := len(c.core.Tasks())
	rawWrite, _ := json.Marshal(map[string]string{
		"action": "assign", "workerId": worker.ID, "instance": worker.WorkerInstance, "goal": "write on reader", "mode": "write",
	})
	if _, err := c.CallSwarm(t.Context(), rawWrite); err == nil || !strings.Contains(err.Error(), "read-only") {
		t.Fatalf("explicit write on read worker error = %v", err)
	}
	if got := len(c.core.Tasks()); got != before {
		t.Fatalf("rejected assign created a task: tasks %d -> %d", before, got)
	}
}

func TestSwarmAssignWorktreeReuseCapturesReviewSnapshot(t *testing.T) {
	repo := initSwarmGitRepo(t)
	backend := &swarmTestBackend{}
	c := newTestSwarmAt(t, repo, backend)
	c.updateLaunch(manager.WorkerLaunch{Provider: "dashscope", Model: "qwen-plus", Permissions: "auto", Sandbox: "auto"}, nil)

	first := spawnTestTask(t, c, "write-probe", "Write probe alpha", "write", manager.WorkspaceModeWorktree)
	finishScheduledOrigin(t, c, first)
	worker, ok := c.core.WorkersByID("write-probe")
	if !ok || worker.WorkspaceMode != manager.WorkspaceModeWorktree || worker.Project == "" {
		t.Fatalf("worktree worker = %+v ok=%v", worker, ok)
	}

	raw, _ := json.Marshal(map[string]string{
		"action": "assign", "workerId": worker.ID, "instance": worker.WorkerInstance, "goal": "Write probe beta",
	})
	value, err := c.CallSwarm(t.Context(), raw)
	if err != nil {
		t.Fatal(err)
	}
	task, ok := value.(manager.Task)
	if !ok {
		t.Fatalf("assign result = %#v", value)
	}
	if task.WriteScope.Mode != "write" || task.WriteScope.Repo != worker.Project || task.WriteScope.LeaseID == "" {
		t.Fatalf("worktree reuse scope = %+v, want write repo %q", task.WriteScope, worker.Project)
	}
	if err := os.WriteFile(filepath.Join(worker.Project, "probe.txt"), []byte("beta\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	reviewed, err := c.core.SubmitReview(t.Context(), task.ID, task.Attempt, task.WorkerInstance)
	if err != nil {
		t.Fatal(err)
	}
	if reviewed.WorktreeSnapshot.Head == "" || reviewed.WorktreeSnapshot.Commit == "" || reviewed.WorktreeSnapshot.Tree == "" {
		t.Fatalf("reused worktree task review snapshot = %+v", reviewed.WorktreeSnapshot)
	}
}

func TestSwarmAssignPaneMissingFailsBeforeProviderBinding(t *testing.T) {
	backend := &swarmTestBackend{}
	c := newTestSwarm(t, backend)
	c.updateLaunch(manager.WorkerLaunch{Provider: "dashscope", Model: "qwen-plus", Permissions: "auto", Sandbox: "auto"}, nil)
	first := spawnTestTask(t, c, "reader", "first read task", "read", "")
	finishScheduledOrigin(t, c, first)
	worker, ok := c.core.WorkersByID("reader")
	if !ok {
		t.Fatal("read worker not found")
	}
	c.updateLaunch(manager.WorkerLaunch{Provider: "openai", Model: "gpt-test", Permissions: "auto", Sandbox: "auto"}, nil)
	backend.mu.Lock()
	backend.paneMissing = true
	backend.mu.Unlock()
	before := len(c.core.Tasks())
	raw, _ := json.Marshal(map[string]string{
		"action": "assign", "workerId": worker.ID, "instance": worker.WorkerInstance, "goal": "assign closed pane",
	})
	_, err := c.CallSwarm(t.Context(), raw)
	if err == nil || !strings.Contains(err.Error(), "pane is no longer available") {
		t.Fatalf("closed-pane assign error = %v", err)
	}
	if strings.Contains(err.Error(), "provider or model changed") {
		t.Fatalf("provider binding masked pane failure: %v", err)
	}
	if got := len(c.core.Tasks()); got != before {
		t.Fatalf("rejected closed-pane assign created a task: %d -> %d", before, got)
	}
	gone, _ := c.core.WorkersByID(worker.ID)
	if gone.Status != manager.WorkerUnknown || gone.Reason != manager.WorkerReasonPaneMissing || gone.Dispatchable() || manager.WorkerCountsTowardLimit(gone) {
		t.Fatalf("closed-pane worker state = %+v", gone)
	}
}
