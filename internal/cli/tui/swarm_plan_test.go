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

func TestSwarmOverviewShowsStalePlanAndCurrentTaskInstead(t *testing.T) {
	now := time.Now()
	plan := manager.SwarmPlan{
		Goal:      manager.SwarmPlanGoal{Title: "Old plan goal", Line: "old plan line"},
		Tasks:     map[string]string{"old-task": "old work"},
		UpdatedAt: now.Add(-2 * time.Hour),
	}
	tasks := []manager.Task{{
		ID: "task-new", Goal: "verify worker reuse", Status: manager.TaskRunning,
		CreatedAt: now.Add(-time.Hour), UpdatedAt: now.Add(-time.Minute),
	}}
	m := NewModel(Options{})
	m.width, m.height = 140, 50
	m.swarm = swarmPanel{tab: "overview", view: manager.WorkspaceView{Tasks: tasks, Plan: plan}}
	got := ansi.Strip(m.swarmView())
	for _, want := range []string{
		"Goal · verify worker reuse",
		"Plan may be stale",
		"updated 2h ago",
		"1 newer task(s) since update",
		"Showing current task task-new (running)",
		"Stale plan goal · Old plan goal",
		"Plan · stale manual plan",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("stale overview missing %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "Goal · Old plan goal") {
		t.Fatalf("stale plan goal was presented as current goal:\n%s", got)
	}
}

func TestSwarmOverviewShowsRestoredFreshPlan(t *testing.T) {
	now := time.Now()
	plan := manager.SwarmPlan{
		Goal:      manager.SwarmPlanGoal{Title: "Restored goal", Line: "coordinate the phase"},
		UpdatedAt: now.Add(-5 * time.Minute),
	}
	tasks := []manager.Task{{
		ID: "old-task", Goal: "finished work", Status: manager.TaskDone,
		CreatedAt: now.Add(-time.Hour), UpdatedAt: now.Add(-time.Hour),
	}}
	status := manager.PlanStatusFor(plan, true, tasks)
	m := NewModel(Options{})
	m.width, m.height = 140, 40
	m.swarm = swarmPanel{tab: "overview", view: manager.WorkspaceView{Tasks: tasks, Plan: plan, PlanStatus: status}}
	got := ansi.Strip(m.swarmView())
	for _, want := range []string{
		"Goal · Restored goal",
		"coordinate the phase",
		"Plan · updated 5m ago · restored from previous session",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("restored overview missing %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "Plan may be stale") {
		t.Fatalf("fresh restored plan was marked stale:\n%s", got)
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
		"Plan · No coordinator plan set · showing current task t1 (running)",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("no-plan fallback missing %q:\n%s", want, got)
		}
	}

	m.swarm.view = manager.WorkspaceView{}
	got = ansi.Strip(m.swarmView())
	for _, want := range []string{"Goal · No plan set", "No coordinator plan set · use swarm plan_set"} {
		if !strings.Contains(got, want) {
			t.Fatalf("empty overview missing %q:\n%s", want, got)
		}
	}
}

func TestSwarmPlanActionsSpawnAssignAndInvalidPlanIsPreflighted(t *testing.T) {
	c := newTestSwarm(t, &swarmTestBackend{})
	c.updateLaunch(manager.WorkerLaunch{Provider: "dashscope", Model: "qwen-plus", Permissions: "auto", Sandbox: "auto"}, nil)
	phaseOne := `{"goal":{"title":"Phase one","line":"start"},"tasks":{"note":"first note"}}`
	spawnRaw, _ := json.Marshal(map[string]string{
		"action": "spawn", "name": "worker", "goal": "first task", "mode": "read", "plan": phaseOne,
	})
	value, err := c.CallSwarm(t.Context(), spawnRaw)
	if err != nil {
		t.Fatal(err)
	}
	out, ok := value.(map[string]any)
	if !ok || out["planStatus"] == nil {
		t.Fatalf("spawn plan response = %#v", value)
	}
	if plan := c.core.Plan(); plan.Goal.Title != "Phase one" || plan.UpdatedAt.IsZero() {
		t.Fatalf("plan after spawn = %+v", plan)
	}
	if status := c.core.PlanStatus(); !status.Set || status.Stale {
		t.Fatalf("plan status after spawn = %+v", status)
	}

	phaseTwo := `{"goal":{"title":"Phase two"},"tasks":{"note":"second note"}}`
	setRaw, _ := json.Marshal(map[string]string{"action": "plan_set", "plan": phaseTwo})
	value, err = c.CallSwarm(t.Context(), setRaw)
	if err != nil {
		t.Fatal(err)
	}
	if out, ok := value.(map[string]any); !ok || out["planStatus"] == nil {
		t.Fatalf("plan_set response = %#v", value)
	}
	if c.core.Plan().Goal.Title != "Phase two" {
		t.Fatalf("plan after plan_set = %+v", c.core.Plan())
	}

	clearRaw, _ := json.Marshal(map[string]string{"action": "plan_clear"})
	if _, err := c.CallSwarm(t.Context(), clearRaw); err != nil {
		t.Fatal(err)
	}
	if c.core.Plan().Configured() || c.core.PlanStatus().Set {
		t.Fatalf("plan remained after plan_clear: plan=%+v status=%+v", c.core.Plan(), c.core.PlanStatus())
	}

	first := c.core.Tasks()[0]
	worker, ok := c.core.WorkersByID(first.Assignee)
	if !ok {
		t.Fatal("worker not found")
	}
	finishScheduledOrigin(t, c, first)
	phaseThree := `{"goal":{"title":"Phase three"}}`
	assignRaw, _ := json.Marshal(map[string]string{
		"action": "assign", "workerId": worker.ID, "instance": worker.WorkerInstance,
		"goal": "second task", "mode": "read", "plan": phaseThree,
	})
	value, err = c.CallSwarm(t.Context(), assignRaw)
	if err != nil {
		t.Fatal(err)
	}
	assigned, ok := value.(manager.Task)
	if !ok || assigned.Assignee != worker.ID {
		t.Fatalf("assign result = %#v", value)
	}
	if c.core.Plan().Goal.Title != "Phase three" || c.core.PlanStatus().Stale {
		t.Fatalf("plan after assign = %+v status=%+v", c.core.Plan(), c.core.PlanStatus())
	}

	bad := newTestSwarm(t, &swarmTestBackend{})
	bad.updateLaunch(manager.WorkerLaunch{Provider: "dashscope", Model: "qwen-plus", Permissions: "auto", Sandbox: "auto"}, nil)
	badRaw, _ := json.Marshal(map[string]string{
		"action": "spawn", "name": "bad", "goal": "must not start", "mode": "read", "plan": `{bad`,
	})
	if _, err := bad.CallSwarm(t.Context(), badRaw); err == nil {
		t.Fatal("invalid plan was accepted for spawn")
	}
	if len(bad.core.Workers()) != 0 || len(bad.core.Tasks()) != 0 {
		t.Fatalf("invalid plan mutated state: workers=%+v tasks=%+v", bad.core.Workers(), bad.core.Tasks())
	}
}

func TestSwarmToolDocumentsPlanFreshnessAndClear(t *testing.T) {
	tool := &agenttool.SwarmTool{}
	if desc := tool.Description(); !strings.Contains(desc, "plan_clear") || !strings.Contains(desc, "current task goal") || !strings.Contains(desc, "restored") {
		t.Fatalf("swarm tool description missing plan freshness guidance: %q", desc)
	}
	if schema := string(tool.Schema()); !strings.Contains(schema, `"plan_clear"`) {
		t.Fatalf("swarm tool schema missing plan_clear: %s", schema)
	}
}
