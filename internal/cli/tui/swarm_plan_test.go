package tui

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/charmbracelet/x/ansi"

	"github.com/getan/golder/internal/agenttool"
	"github.com/getan/golder/internal/manager"
)

func TestSwarmOverviewLivePlanHasNoManualPlanBranches(t *testing.T) {
	now := time.Now()
	tasks := []manager.Task{{
		ID: "task-new", Goal: "verify worker reuse", Status: manager.TaskRunning,
		CreatedAt: now.Add(-time.Hour), UpdatedAt: now.Add(-time.Minute),
	}}
	m := NewModel(Options{})
	m.width, m.height = 140, 50
	m.swarm = swarmPanel{tab: "overview", view: manager.WorkspaceView{Tasks: tasks}}
	got := ansi.Strip(m.swarmView())
	for _, want := range []string{
		"Goal · verify worker reuse",
		"Plan · live from tasks · current task task-new (running)",
		"Tasks · 1",
		"task-new · verify worker reuse · running",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("live overview missing %q:\n%s", want, got)
		}
	}
	for _, banned := range []string{
		"Manual plan stale", "Plan may be stale", "restored from previous session",
		"Old manual goal", "Old plan goal", "plan_set", "plan_clear", "old work", "old-task",
	} {
		if strings.Contains(got, banned) {
			t.Fatalf("live overview still contains removed manual-plan text %q:\n%s", banned, got)
		}
	}
}

func TestSwarmOverviewLivePlanAndThreadsUpdateFromTasks(t *testing.T) {
	now := time.Now()
	tasks := []manager.Task{
		{
			ID: "task-root", Goal: "verify parser rename", WorkerName: "verify-parser",
			Status: manager.TaskDone, Attempt: 1, Assignee: "w1",
			CreatedAt: now.Add(-2 * time.Hour), UpdatedAt: now.Add(-90 * time.Minute),
		},
		{
			ID: "task-follow", Goal: "[Swarm scheduled task s1; originating task task-root]\nOriginal task: verify parser rename\nFollow-up: check again",
			WorkerName: "check-again", Status: manager.TaskRunning, Attempt: 1, Assignee: "w1",
			CreatedAt: now.Add(-time.Hour), UpdatedAt: now,
		},
	}
	m := NewModel(Options{})
	m.width, m.height = 140, 50
	m.swarm = swarmPanel{tab: "overview", view: manager.WorkspaceView{
		Tasks: tasks, Workers: []manager.WorkerView{{ID: "w1", Name: "check-again"}},
	}}
	got := ansi.Strip(m.swarmView())
	for _, want := range []string{
		"Goal · [Swarm scheduled task s1; originating task task-root]",
		"Plan · live from tasks · current task task-follow (running)",
		"Threads · live from tasks",
		"verify parser rename",
		"2 task(s) · 1 done",
		"task-root",
		"task-follow",
		"Tasks · 2",
		"check-again",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("live plan/threads overview missing %q:\n%s", want, got)
		}
	}
}

func TestSwarmOverviewProgressIncludesQueuedCount(t *testing.T) {
	now := time.Now()
	m := NewModel(Options{})
	m.width, m.height = 140, 40
	m.swarm = swarmPanel{tab: "overview", view: manager.WorkspaceView{Tasks: []manager.Task{
		{ID: "done", Goal: "done", Status: manager.TaskDone, Attempt: 1, Assignee: "w", CreatedAt: now, UpdatedAt: now},
		{ID: "blocked", Goal: "blocked", Status: manager.TaskBlocked, Attempt: 1, Assignee: "w", CreatedAt: now, UpdatedAt: now},
		{ID: "queued", Goal: "queued", Status: manager.TaskQueued, CreatedAt: now, UpdatedAt: now},
	}}}
	got := ansi.Strip(m.swarmView())
	if !strings.Contains(got, "1 done / 3 tasks · 1 queued") || !strings.Contains(got, "1 blocked") {
		t.Fatalf("progress queued summary missing:\n%s", got)
	}
}

func TestSwarmOverviewGoalWrapsWithoutEllipsis(t *testing.T) {
	now := time.Now()
	goal := "Verify that a long goal wraps across multiple Overview lines without being abbreviated " +
		strings.Repeat("segment ", 30) + "goal-endmarker"
	task := manager.Task{
		ID: "long-goal-task", Goal: goal, Status: manager.TaskRunning,
		Attempt: 1, Assignee: "w", CreatedAt: now, UpdatedAt: now,
	}
	m := NewModel(Options{})
	m.width, m.height = 46, 160
	m.swarm = swarmPanel{tab: "overview", view: manager.WorkspaceView{Tasks: []manager.Task{task}}}
	got := ansi.Strip(m.swarmView())
	lines := strings.Split(got, "\n")
	start, end := -1, len(lines)
	for i, line := range lines {
		if start < 0 && strings.HasPrefix(line, "  Goal · ") {
			start = i
			continue
		}
		if start >= 0 && strings.HasPrefix(line, "  Plan · ") {
			end = i
			break
		}
	}
	if start < 0 {
		t.Fatalf("Goal line not found:\n%s", got)
	}
	if end-start < 3 {
		t.Fatalf("Goal was not wrapped into multiple lines:\n%s", got)
	}
	goalBlock := strings.Join(lines[start:end], "\n")
	if !strings.Contains(goalBlock, "goal-endmarker") {
		t.Fatalf("wrapped Goal omitted its tail:\n%s", goalBlock)
	}
	var parts []string
	for i := start; i < end; i++ {
		line := lines[i]
		if i == start {
			line = strings.TrimPrefix(line, "  Goal · ")
		} else {
			line = strings.TrimLeft(line, " ")
		}
		parts = append(parts, line)
	}
	if rebuilt := strings.Join(parts, " "); rebuilt != goal {
		t.Fatalf("wrapped Goal changed its text:\n got: %q\nwant: %q", rebuilt, goal)
	}
	if strings.Contains(goalBlock, "…") {
		t.Fatalf("wrapped Goal contains an ellipsis:\n%s", goalBlock)
	}
	for _, line := range lines[start:end] {
		if width := ansi.StringWidth(line); width > 46 {
			t.Fatalf("Goal line exceeds width 46 (%d): %q", width, line)
		}
	}
}

func TestSwarmOverviewFallsBackToCurrentTaskWhenNoPlan(t *testing.T) {
	now := time.Now()
	m := NewModel(Options{})
	m.width, m.height = 140, 40
	m.swarm = swarmPanel{tab: "overview", view: manager.WorkspaceView{Tasks: []manager.Task{{
		ID: "t1", Goal: "current task goal", Status: manager.TaskRunning,
		CreatedAt: now.Add(-time.Minute), UpdatedAt: now,
	}}}}
	got := ansi.Strip(m.swarmView())
	for _, want := range []string{
		"Goal · current task goal",
		"Plan · live from tasks · current task t1 (running)",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("no-plan fallback missing %q:\n%s", want, got)
		}
	}

	m.swarm.view = manager.WorkspaceView{}
	got = ansi.Strip(m.swarmView())
	for _, want := range []string{"Goal · No plan set", "Plan · live from tasks · no tasks yet"} {
		if !strings.Contains(got, want) {
			t.Fatalf("empty overview missing %q:\n%s", want, got)
		}
	}
}

func TestSwarmOverviewFocusStaysOnNewTaskAfterOldBlocked(t *testing.T) {
	now := time.Now()
	oldBlocked := manager.Task{
		ID: "old-blocked", Goal: "Old manual goal", Status: manager.TaskBlocked, Attempt: 1, Assignee: "w",
		CreatedAt: now.Add(-time.Hour), UpdatedAt: now.Add(-time.Minute),
	}
	newTask := manager.Task{
		ID: "new-task", Goal: "Verify live plan derivation", Status: manager.TaskRunning, Attempt: 1, Assignee: "w",
		CreatedAt: now.Add(-time.Minute), UpdatedAt: now,
	}
	view := manager.WorkspaceView{
		Tasks:      []manager.Task{oldBlocked, newTask},
		Workers:    []manager.WorkerView{{ID: "w", Name: "worker", TaskID: newTask.ID, Goal: newTask.Goal, TaskStatus: manager.TaskRunning}},
		PlanStatus: manager.PlanStatusFor([]manager.Task{oldBlocked, newTask}),
	}
	m := NewModel(Options{})
	m.width, m.height = 140, 50
	m.swarm = swarmPanel{tab: "overview", selected: "w", view: view}
	got := ansi.Strip(m.swarmView())
	for _, want := range []string{
		"Goal · Verify live plan derivation",
		"Tasks · 2",
		"new-task · Verify live plan derivation · running",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("running overview missing %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "Goal · Old manual goal") {
		t.Fatalf("old blocked task reclaimed the running goal:\n%s", got)
	}

	done := newTask
	done.Status = manager.TaskDone
	done.UpdatedAt = now.Add(time.Minute)
	view.Tasks = []manager.Task{oldBlocked, done}
	view.Workers[0].TaskStatus = manager.TaskDone
	view.PlanStatus = manager.PlanStatusFor(view.Tasks)
	m.swarm.view = view
	got = ansi.Strip(m.swarmView())
	for _, want := range []string{
		"Goal · Verify live plan derivation",
		"new-task · Verify live plan derivation · done",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("finished overview missing %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "Goal · Old manual goal") {
		t.Fatalf("old blocked task reclaimed the goal after completion:\n%s", got)
	}
}

func TestSwarmManualPlanActionsAreRemovedAndGoalDrivesLivePlan(t *testing.T) {
	c := newTestSwarm(t, &swarmTestBackend{})
	c.updateLaunch(manager.WorkerLaunch{Provider: "dashscope", Model: "qwen-plus", Permissions: "auto", Sandbox: "auto"}, nil)
	for _, raw := range []json.RawMessage{
		json.RawMessage(`{"action":"plan_set","plan":"{\"goal\":{\"title\":\"old\"}}"}`),
		json.RawMessage(`{"action":"plan_clear"}`),
	} {
		if _, err := c.CallSwarm(t.Context(), raw); err == nil {
			t.Fatalf("removed manual plan action was accepted: %s", raw)
		}
	}

	spawnRaw, _ := json.Marshal(map[string]string{
		"action": "spawn", "name": "worker", "goal": "first task", "mode": "read",
	})
	value, err := c.CallSwarm(t.Context(), spawnRaw)
	if err != nil {
		t.Fatal(err)
	}
	out, ok := value.(map[string]any)
	if !ok {
		t.Fatalf("spawn response = %#v", value)
	}
	for _, banned := range []string{"plan", "planStatus", "livePlan"} {
		if _, ok := out[banned]; ok {
			t.Fatalf("spawn response still carries manual plan field %q: %#v", banned, out)
		}
	}
	first := c.core.Tasks()[0]
	if first.Goal != "first task" {
		t.Fatalf("spawn goal = %q", first.Goal)
	}
	status, live := c.core.LivePlanOverview()
	if status.CurrentTaskID != first.ID || status.CurrentGoal != "first task" || live.Goal.Title != "first task" {
		t.Fatalf("live plan after spawn = status %+v plan %+v", status, live)
	}
	worker, ok := c.core.WorkersByID(first.Assignee)
	if !ok {
		t.Fatal("worker not found")
	}
	finishScheduledOrigin(t, c, first)
	assignRaw, _ := json.Marshal(map[string]string{
		"action": "assign", "workerId": worker.ID, "instance": worker.WorkerInstance,
		"goal": "second task", "mode": "read",
	})
	value, err = c.CallSwarm(t.Context(), assignRaw)
	if err != nil {
		t.Fatal(err)
	}
	assigned, ok := value.(manager.Task)
	if !ok || assigned.Assignee != worker.ID {
		t.Fatalf("assign result = %#v", value)
	}
	status, live = c.core.LivePlanOverview()
	if status.CurrentTaskID != assigned.ID || status.CurrentGoal != "second task" || live.Goal.Title != "second task" {
		t.Fatalf("live plan after assign = status %+v plan %+v", status, live)
	}
}

func TestSwarmAssignFailureDiscardsQueuedTaskAndDiscardAction(t *testing.T) {
	c := newTestSwarm(t, &swarmTestBackend{})
	c.updateLaunch(manager.WorkerLaunch{Provider: "dashscope", Model: "qwen-plus", Permissions: "auto", Sandbox: "auto"}, nil)
	if _, err := c.CallSwarm(t.Context(), json.RawMessage(`{"action":"spawn","name":"worker","goal":"first task","mode":"read"}`)); err != nil {
		t.Fatal(err)
	}
	first := c.core.Tasks()[0]
	worker, ok := c.core.WorkersByID(first.Assignee)
	if !ok {
		t.Fatal("worker missing")
	}
	// The worker is busy, so this assign fails after task creation; the new
	// queued task must not be left behind.
	failRaw, _ := json.Marshal(map[string]string{
		"action": "assign", "workerId": worker.ID, "instance": worker.WorkerInstance,
		"goal": "must not leave a queued task", "mode": "read",
	})
	if _, err := c.CallSwarm(t.Context(), failRaw); err == nil {
		t.Fatal("assign to a busy worker succeeded")
	}
	if tasks := c.core.Tasks(); len(tasks) != 1 || tasks[0].ID != first.ID || tasks[0].Status != manager.TaskRunning {
		t.Fatalf("failed assign left queued task behind: %+v", tasks)
	}

	orphan1, err := c.core.CreateTask(t.Context(), manager.CreateTaskRequest{Goal: "orphan one", Mode: "read"})
	if err != nil {
		t.Fatal(err)
	}
	orphan2, err := c.core.CreateTask(t.Context(), manager.CreateTaskRequest{Goal: "orphan two", Mode: "read"})
	if err != nil {
		t.Fatal(err)
	}
	oneRaw, _ := json.Marshal(map[string]string{"action": "discard_queued", "taskId": orphan1.ID})
	if _, err := c.CallSwarm(t.Context(), oneRaw); err != nil {
		t.Fatal(err)
	}
	if _, ok := c.core.Task(orphan1.ID); ok {
		t.Fatal("discard_queued did not remove the named queued task")
	}
	if _, ok := c.core.Task(orphan2.ID); !ok {
		t.Fatal("discard_queued with taskId removed another task")
	}
	if _, err := c.CallSwarm(t.Context(), json.RawMessage(`{"action":"discard_queued"}`)); err != nil {
		t.Fatal(err)
	}
	if _, ok := c.core.Task(orphan2.ID); ok {
		t.Fatal("discard_queued without taskId left an orphan queued task")
	}
	if _, ok := c.core.Task(first.ID); !ok {
		t.Fatal("orphan cleanup removed an attempted task")
	}
}

func TestSwarmToolDoesNotAdvertiseManualPlan(t *testing.T) {
	tool := &agenttool.SwarmTool{}
	desc := tool.Description()
	if !strings.Contains(desc, "live Goal, Plan and Threads") || !strings.Contains(desc, "discard_queued") ||
		!strings.Contains(desc, "no manual plan") {
		t.Fatalf("swarm tool description missing live plan guidance: %q", desc)
	}
	for _, banned := range []string{"plan_set", "plan_clear", "restored from previous session", "manual plan stale"} {
		if strings.Contains(desc, banned) {
			t.Fatalf("swarm tool description still advertises %q: %q", banned, desc)
		}
	}
	schema := string(tool.Schema())
	for _, banned := range []string{`"plan_set"`, `"plan_clear"`, `"plan":`} {
		if strings.Contains(schema, banned) {
			t.Fatalf("swarm tool schema still contains %q: %s", banned, schema)
		}
	}
	if !strings.Contains(schema, `"discard_queued"`) || !strings.Contains(schema, `"board_read"`) {
		t.Fatalf("swarm tool schema missing expected actions: %s", schema)
	}
}
