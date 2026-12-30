package manager

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestLegacyManualPlanFileIsIgnoredAndRemoved(t *testing.T) {
	for name, raw := range map[string]string{
		"valid":   `{"goal":{"title":"Old manual goal"},"tasks":{"old-task":"old work"}}`,
		"corrupt": `{not-json`,
	} {
		t.Run(name, func(t *testing.T) {
			root := filepath.Join(t.TempDir(), "manager")
			if err := os.MkdirAll(root, 0o700); err != nil {
				t.Fatal(err)
			}
			planPath := filepath.Join(root, "plan.json")
			if err := os.WriteFile(planPath, []byte(raw), 0o600); err != nil {
				t.Fatal(err)
			}
			m, err := NewManager(root, newFakeBackend())
			if err != nil {
				t.Fatal(err)
			}
			defer m.Close()
			if _, err := os.Stat(planPath); !os.IsNotExist(err) {
				t.Fatalf("legacy plan.json was not removed: %v", err)
			}
			status, live := m.LivePlanOverview()
			if status.Source != "none" || status.CurrentTaskID != "" || live.Goal.Title != "" {
				t.Fatalf("legacy plan leaked into live overview: status=%+v live=%+v", status, live)
			}
		})
	}
}

func TestPlanStatusForCurrentFocusOnly(t *testing.T) {
	base := time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC)
	tasks := []Task{
		{ID: "old-done", Goal: "old", Status: TaskDone, CreatedAt: base.Add(-time.Hour), UpdatedAt: base.Add(-time.Hour)},
		{ID: "running", Goal: "current implementation", Status: TaskRunning, CreatedAt: base.Add(time.Hour), UpdatedAt: base.Add(2 * time.Hour)},
		{ID: "review", Goal: "awaiting review", Status: TaskReview, CreatedAt: base.Add(30 * time.Minute), UpdatedAt: base.Add(3 * time.Hour)},
		{ID: "newer-done", Goal: "later done", Status: TaskDone, CreatedAt: base.Add(4 * time.Hour), UpdatedAt: base.Add(4 * time.Hour)},
	}
	status := PlanStatusFor(tasks)
	if status.Source != "live" || status.CurrentTaskID != "newer-done" || status.CurrentTaskStatus != TaskDone || status.CurrentGoal != "later done" {
		t.Fatalf("current focus = %+v", status)
	}
	onlyDone := PlanStatusFor([]Task{tasks[0], tasks[3]})
	if onlyDone.CurrentTaskID != "newer-done" {
		t.Fatalf("latest task fallback = %+v", onlyDone)
	}
	empty := PlanStatusFor(nil)
	if empty.Source != "none" || empty.CurrentTaskID != "" || empty.CurrentGoal != "" {
		t.Fatalf("empty status = %+v", empty)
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
	status := PlanStatusFor([]Task{oldBlocked, newTask})
	if status.CurrentTaskID != "new-task" || status.CurrentTaskStatus != TaskRunning || status.CurrentGoal != "Verify live plan derivation" {
		t.Fatalf("running focus = %+v", status)
	}

	done := newTask
	done.Status = TaskDone
	done.UpdatedAt = base.Add(3 * time.Minute)
	status = PlanStatusFor([]Task{oldBlocked, done})
	if status.CurrentTaskID != "new-task" || status.CurrentTaskStatus != TaskDone || status.CurrentGoal != "Verify live plan derivation" {
		t.Fatalf("finished focus reverted to old blocked task: %+v", status)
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
	status := PlanStatusFor([]Task{orphan, realTask})
	if status.CurrentTaskID != "real-task" || status.CurrentGoal != "real work" || status.Source != "live" {
		t.Fatalf("orphan queued task became current focus: %+v", status)
	}
	onlyOrphan := PlanStatusFor([]Task{orphan})
	if onlyOrphan.CurrentTaskID != "" || onlyOrphan.CurrentGoal != "" || onlyOrphan.Source != "none" {
		t.Fatalf("orphan-only status = %+v", onlyOrphan)
	}
}

func TestPlanStatusSkipsDismissedTaskForFocus(t *testing.T) {
	base := time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC)
	realTask := Task{
		ID: "real-task", Goal: "current work", Status: TaskDone,
		CreatedAt: base.Add(-time.Hour), UpdatedAt: base.Add(-30 * time.Minute),
	}
	dismissed := Task{
		ID: "old-blocked", Goal: "old audit", Status: TaskDismissed,
		CreatedAt: base.Add(-2 * time.Hour), UpdatedAt: base.Add(time.Hour),
	}
	status := PlanStatusFor([]Task{realTask, dismissed})
	if status.CurrentTaskID != "real-task" || status.CurrentTaskStatus != TaskDone || status.CurrentGoal != "current work" {
		t.Fatalf("dismissed task became current focus: %+v", status)
	}
	onlyDismissed := PlanStatusFor([]Task{dismissed})
	if onlyDismissed.Source != "none" || onlyDismissed.CurrentTaskID != "" || onlyDismissed.CurrentGoal != "" {
		t.Fatalf("dismissed-only status = %+v", onlyDismissed)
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
	status := PlanStatusFor(tasks)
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
