package manager

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestPlanUpdatedAtPersistsRestoredMarkerAndClear(t *testing.T) {
	root := filepath.Join(t.TempDir(), "manager")
	m, err := NewManager(root, newFakeBackend())
	if err != nil {
		t.Fatal(err)
	}
	plan := SwarmPlan{
		Goal:  SwarmPlanGoal{Title: "phase one", Line: "first milestone"},
		Tasks: map[string]string{"task-1": "inspect"},
	}
	if err := m.SetPlan(plan); err != nil {
		t.Fatal(err)
	}
	stored := m.Plan()
	if stored.UpdatedAt.IsZero() {
		t.Fatal("published plan did not get updatedAt")
	}
	status := m.PlanStatus()
	if !status.Set || status.Restored || status.UpdatedAt.IsZero() {
		t.Fatalf("fresh plan status = %+v", status)
	}
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}

	reopened, err := NewManager(root, newFakeBackend())
	if err != nil {
		t.Fatal(err)
	}
	restored := reopened.Plan()
	if restored.Goal.Title != plan.Goal.Title || restored.UpdatedAt.IsZero() {
		t.Fatalf("restored plan = %+v", restored)
	}
	if status := reopened.PlanStatus(); !status.Set || !status.Restored || status.Stale {
		t.Fatalf("restored plan status = %+v", status)
	}
	if err := reopened.SetPlan(restored); err != nil {
		t.Fatal(err)
	}
	if status := reopened.PlanStatus(); status.Restored {
		t.Fatalf("plan_set did not clear restored marker: %+v", status)
	}
	if err := reopened.ClearPlan(); err != nil {
		t.Fatal(err)
	}
	if reopened.Plan().Configured() {
		t.Fatalf("plan stayed configured after clear: %+v", reopened.Plan())
	}
	if status := reopened.PlanStatus(); status.Set || status.Restored {
		t.Fatalf("cleared plan status = %+v", status)
	}
	if _, err := os.Stat(filepath.Join(root, "plan.json")); !os.IsNotExist(err) {
		t.Fatalf("cleared plan.json still exists: %v", err)
	}
	if err := reopened.Close(); err != nil {
		t.Fatal(err)
	}

	afterClear, err := NewManager(root, newFakeBackend())
	if err != nil {
		t.Fatal(err)
	}
	defer afterClear.Close()
	if status := afterClear.PlanStatus(); status.Set || status.Restored {
		t.Fatalf("reopened cleared plan status = %+v", status)
	}
}

func TestOpenLegacyPlanUsesFileModTimeAndMarksRestored(t *testing.T) {
	path := filepath.Join(t.TempDir(), "plan.json")
	raw := []byte(`{"goal":{"title":"Legacy plan"},"tasks":{"t1":"old work"}}`)
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	store, err := OpenPlanStore(path)
	if err != nil {
		t.Fatal(err)
	}
	plan := store.get()
	if plan.Goal.Title != "Legacy plan" || plan.UpdatedAt.IsZero() || !store.wasRestored() {
		t.Fatalf("legacy plan = %+v restored=%v", plan, store.wasRestored())
	}
}

func TestPlanStatusForStalenessAndCurrentFocus(t *testing.T) {
	base := time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC)
	plan := SwarmPlan{Goal: SwarmPlanGoal{Title: "old phase"}, UpdatedAt: base}
	tasks := []Task{
		{ID: "old-done", Goal: "old", Status: TaskDone, CreatedAt: base.Add(-time.Hour), UpdatedAt: base.Add(-time.Hour)},
		{ID: "running", Goal: "current implementation", Status: TaskRunning, CreatedAt: base.Add(time.Hour), UpdatedAt: base.Add(2 * time.Hour)},
		{ID: "review", Goal: "awaiting review", Status: TaskReview, CreatedAt: base.Add(30 * time.Minute), UpdatedAt: base.Add(3 * time.Hour)},
		{ID: "newer-done", Goal: "later done", Status: TaskDone, CreatedAt: base.Add(4 * time.Hour), UpdatedAt: base.Add(4 * time.Hour)},
	}
	status := PlanStatusFor(plan, true, tasks)
	if !status.Set || !status.Restored || !status.Stale || status.NewerTasks != 3 {
		t.Fatalf("stale status = %+v", status)
	}
	if status.CurrentTaskID != "newer-done" || status.CurrentTaskStatus != TaskDone || status.CurrentGoal != "later done" {
		t.Fatalf("current focus = %+v", status)
	}
	fresh := PlanStatusFor(SwarmPlan{Goal: plan.Goal, UpdatedAt: base.Add(5 * time.Hour)}, false, tasks)
	if !fresh.Set || fresh.Restored || fresh.Stale || fresh.NewerTasks != 0 {
		t.Fatalf("fresh status = %+v", fresh)
	}
	noPlan := PlanStatusFor(SwarmPlan{}, false, tasks)
	if noPlan.Set || noPlan.Stale || noPlan.CurrentTaskID != "newer-done" {
		t.Fatalf("no-plan status = %+v", noPlan)
	}
	onlyDone := PlanStatusFor(SwarmPlan{}, false, []Task{tasks[0], tasks[3]})
	if onlyDone.CurrentTaskID != "newer-done" {
		t.Fatalf("latest task fallback = %+v", onlyDone)
	}
}

func TestPlanStatusFocusStaysOnNewTaskAfterOldBlocked(t *testing.T) {
	base := time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC)
	oldBlocked := Task{
		ID: "old-blocked", Goal: "Old manual goal", Status: TaskBlocked, Attempt: 1, Assignee: "w",
		CreatedAt: base, UpdatedAt: base.Add(time.Minute),
	}
	newTask := Task{
		ID: "new-task", Goal: "Verify live plan derivation", Status: TaskRunning, Attempt: 1, Assignee: "w",
		CreatedAt: base.Add(time.Minute), UpdatedAt: base.Add(2 * time.Minute),
	}
	status := PlanStatusFor(SwarmPlan{}, false, []Task{oldBlocked, newTask})
	if status.CurrentTaskID != "new-task" || status.CurrentTaskStatus != TaskRunning || status.CurrentGoal != "Verify live plan derivation" {
		t.Fatalf("running focus = %+v", status)
	}

	done := newTask
	done.Status = TaskDone
	done.UpdatedAt = base.Add(3 * time.Minute)
	status = PlanStatusFor(SwarmPlan{}, false, []Task{oldBlocked, done})
	if status.CurrentTaskID != "new-task" || status.CurrentTaskStatus != TaskDone || status.CurrentGoal != "Verify live plan derivation" {
		t.Fatalf("finished focus reverted to old blocked task: %+v", status)
	}
}

func TestParseSwarmPlanRejectsInvalidBeforeMutation(t *testing.T) {
	if _, err := ParseSwarmPlan([]byte(`{not-json`)); err == nil {
		t.Fatal("invalid JSON plan accepted")
	}
	threads := make([]SwarmPlanThread, 0, 13)
	for i := 0; i < 13; i++ {
		threads = append(threads, SwarmPlanThread{Title: "t"})
	}
	raw, _ := json.Marshal(SwarmPlan{Threads: threads})
	if _, err := ParseSwarmPlan(raw); err == nil {
		t.Fatal("oversized plan accepted")
	}
}

func TestPlanStatusIgnoresOrphanQueuedTask(t *testing.T) {
	base := time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC)
	orphan := Task{
		ID: "orphan", Goal: "orphan queued", Status: TaskQueued, Attempt: 0,
		CreatedAt: base.Add(2 * time.Hour), UpdatedAt: base.Add(2 * time.Hour),
	}
	realTask := Task{
		ID: "real-task", Goal: "real work", Status: TaskRunning, Attempt: 1, Assignee: "worker",
		CreatedAt: base, UpdatedAt: base.Add(-time.Hour),
	}
	status := PlanStatusFor(SwarmPlan{}, false, []Task{orphan, realTask})
	if status.CurrentTaskID != "real-task" || status.CurrentGoal != "real work" || status.Source != "live" {
		t.Fatalf("orphan queued task became current focus: %+v", status)
	}
	onlyOrphan := PlanStatusFor(SwarmPlan{}, false, []Task{orphan})
	if onlyOrphan.CurrentTaskID != "" || onlyOrphan.CurrentGoal != "" || onlyOrphan.Source != "none" {
		t.Fatalf("orphan-only status = %+v", onlyOrphan)
	}
}

func TestDeriveLivePlanBuildsTasksAndScheduledThreads(t *testing.T) {
	now := time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC)
	root := Task{
		ID: "task-root", Goal: "inspect parser", WorkerName: "inspect-parser",
		Status: TaskDone, Attempt: 1, Assignee: "w1",
		CreatedAt: now.Add(-2 * time.Hour), UpdatedAt: now.Add(-time.Hour),
	}
	follow := Task{
		ID: "task-follow", Goal: "[Swarm scheduled task s1; originating task task-root]\nOriginal task: inspect parser\nFollow-up: check again",
		WorkerName: "check-again", Status: TaskRunning, Attempt: 1, Assignee: "w1",
		CreatedAt: now.Add(-time.Minute), UpdatedAt: now,
	}
	orphan := Task{
		ID: "task-orphan", Goal: "orphan queued", Status: TaskQueued, Attempt: 0,
		CreatedAt: now.Add(time.Minute), UpdatedAt: now.Add(time.Minute),
	}
	tasks := []Task{root, follow, orphan}
	status := PlanStatusFor(SwarmPlan{}, false, tasks)
	live := DeriveLivePlan(status, tasks, []Worker{{ID: "w1", Name: "check-again"}})
	if live.Tasks["task-root"] != "inspect-parser · inspect parser" {
		t.Fatalf("live task description = %q", live.Tasks["task-root"])
	}
	if live.Tasks["task-follow"] != "check-again · "+Brief(follow.Goal, 200) {
		t.Fatalf("live follow-up description = %q", live.Tasks["task-follow"])
	}
	if _, ok := live.Tasks["task-orphan"]; ok {
		t.Fatalf("orphan queued task entered live plan: %+v", live.Tasks)
	}
	if len(live.Threads) != 1 || live.Threads[0].Title != "inspect parser" ||
		live.Threads[0].Goal != "2 task(s) · 1 done" ||
		len(live.Threads[0].Tasks) != 2 || live.Threads[0].Tasks[0] != "task-root" || live.Threads[0].Tasks[1] != "task-follow" {
		t.Fatalf("live threads = %+v", live.Threads)
	}
}

func TestDiscardQueuedTaskAndOrphanCleanup(t *testing.T) {
	ctx := t.Context()
	root := filepath.Join(t.TempDir(), "manager")
	m, err := NewManager(root, newFakeBackend())
	if err != nil {
		t.Fatal(err)
	}
	worker, err := m.CreateWorker(ctx, CreateWorkerRequest{Name: "worker", Project: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	running, err := m.CreateTask(ctx, CreateTaskRequest{Goal: "running", Mode: "read"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.AssignTask(ctx, running.ID, worker.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := m.DiscardQueuedTask(ctx, running.ID); err == nil {
		t.Fatal("discarded an attempted running task")
	}
	queued, err := m.CreateTask(ctx, CreateTaskRequest{Goal: "queued", Mode: "read"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.DiscardQueuedTask(ctx, queued.ID); err != nil {
		t.Fatal(err)
	}
	if _, ok := m.Task(queued.ID); ok {
		t.Fatal("discarded queued task remained")
	}
	assignedQueued, err := m.CreateTask(ctx, CreateTaskRequest{Goal: "queued with assignee", Mode: "read", Assignee: worker.ID})
	if err != nil {
		t.Fatal(err)
	}
	orphan, err := m.CreateTask(ctx, CreateTaskRequest{Goal: "orphan", Mode: "read"})
	if err != nil {
		t.Fatal(err)
	}
	removed, err := m.DiscardOrphanQueuedTasks(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(removed) != 1 || removed[0].ID != orphan.ID {
		t.Fatalf("orphan cleanup = %+v", removed)
	}
	if _, ok := m.Task(orphan.ID); ok {
		t.Fatal("orphan queued task remained")
	}
	if _, ok := m.Task(assignedQueued.ID); !ok {
		t.Fatal("orphan cleanup removed a queued task with an assignee")
	}
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := NewManager(root, newFakeBackend())
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if _, ok := reopened.Task(queued.ID); ok {
		t.Fatal("discarded queued task reappeared after restart")
	}
}
