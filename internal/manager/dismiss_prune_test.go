package manager

import (
	"errors"
	"path/filepath"
	"testing"
	"time"
)

// seedTask puts a task in the store in an arbitrary status. Dismiss's guards are
// about the starting state, so the test has to be able to reach states the
// assignment machinery would only produce with a live worker attached.
func seedTask(t *testing.T, m *Manager, id string, status TaskStatus, assignee string) Task {
	t.Helper()
	m.mu.Lock()
	defer m.mu.Unlock()
	task := Task{ID: id, Goal: "seed", Status: status, Assignee: assignee, CreatedAt: time.Now().UTC()}
	out, err := m.appendTaskLocked(EventTaskCreated, task)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func newTestManager(t *testing.T) *Manager {
	t.Helper()
	m, err := NewManager(t.TempDir(), newFakeBackend())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = m.Close() })
	return m
}

// TestDismissTaskMatrix pins exactly when a task may be closed. The asymmetry is
// deliberate: a failed task has no other exit, while a blocked or reviewed task
// still has one until its worker disappears.
func TestDismissTaskMatrix(t *testing.T) {
	ctx := t.Context()

	t.Run("failed is always dismissible", func(t *testing.T) {
		m := newTestManager(t)
		seedTask(t, m, "t-failed", TaskFailed, "")
		task, err := m.DismissTask(ctx, "t-failed")
		if err != nil {
			t.Fatalf("dismiss failed: %v", err)
		}
		if task.Status != TaskDismissed {
			t.Fatalf("status = %s, want %s", task.Status, TaskDismissed)
		}
	})

	t.Run("blocked with a live worker is refused", func(t *testing.T) {
		m := newTestManager(t)
		worker, err := m.CreateWorker(ctx, CreateWorkerRequest{Name: "alive", Project: t.TempDir()})
		if err != nil {
			t.Fatal(err)
		}
		seedTask(t, m, "t-blocked-live", TaskBlocked, worker.ID)
		if _, err := m.DismissTask(ctx, "t-blocked-live"); err == nil {
			t.Fatal("dismissed a blocked task whose worker still exists")
		}
	})

	t.Run("blocked with the worker gone is dismissible", func(t *testing.T) {
		m := newTestManager(t)
		seedTask(t, m, "t-blocked-gone", TaskBlocked, "nonexistent")
		task, err := m.DismissTask(ctx, "t-blocked-gone")
		if err != nil {
			t.Fatalf("dismiss blocked orphan: %v", err)
		}
		if task.Status != TaskDismissed {
			t.Fatalf("status = %s, want %s", task.Status, TaskDismissed)
		}
	})

	t.Run("review with a live worker is refused", func(t *testing.T) {
		m := newTestManager(t)
		worker, err := m.CreateWorker(ctx, CreateWorkerRequest{Name: "alive", Project: t.TempDir()})
		if err != nil {
			t.Fatal(err)
		}
		seedTask(t, m, "t-review-live", TaskReview, worker.ID)
		if _, err := m.DismissTask(ctx, "t-review-live"); err == nil {
			t.Fatal("dismissed a review task whose worker still exists")
		}
	})

	t.Run("review with the worker gone is dismissible", func(t *testing.T) {
		m := newTestManager(t)
		seedTask(t, m, "t-review-gone", TaskReview, "nonexistent")
		if _, err := m.DismissTask(ctx, "t-review-gone"); err != nil {
			t.Fatalf("dismiss review orphan: %v", err)
		}
	})

	t.Run("work that can still progress is refused", func(t *testing.T) {
		m := newTestManager(t)
		for _, status := range []TaskStatus{TaskQueued, TaskRunning, TaskChangesRequested, TaskDone} {
			id := "t-" + string(status)
			seedTask(t, m, id, status, "")
			if _, err := m.DismissTask(ctx, id); err == nil {
				t.Errorf("dismissed a %s task", status)
			}
		}
	})

	t.Run("unknown task", func(t *testing.T) {
		m := newTestManager(t)
		if _, err := m.DismissTask(ctx, "nope"); !errors.Is(err, ErrTaskNotFound) {
			t.Fatalf("error = %v, want ErrTaskNotFound", err)
		}
	})
}

// TestDismissReleasesLease keeps a dismissed write task from pinning the
// repository lease, which would block every later write task.
func TestDismissReleasesLease(t *testing.T) {
	m := newTestManager(t)
	m.mu.Lock()
	task := Task{ID: "t-lease", Goal: "g", Status: TaskFailed, CreatedAt: time.Now().UTC()}
	task.WriteScope = WriteScope{Repo: "/tmp/repo", Mode: "write", LeaseID: "lease-1"}
	if _, err := m.appendTaskLocked(EventTaskCreated, task); err != nil {
		m.mu.Unlock()
		t.Fatal(err)
	}
	m.mu.Unlock()

	dismissed, err := m.DismissTask(t.Context(), "t-lease")
	if err != nil {
		t.Fatal(err)
	}
	if dismissed.WriteScope.LeaseID != "" {
		t.Fatalf("lease id survived dismiss: %q", dismissed.WriteScope.LeaseID)
	}
}

// TestDismissedLeavesAttention is the whole reason the state exists: a task
// nobody must act on cannot keep asking for attention.
func TestDismissedLeavesAttention(t *testing.T) {
	if taskPriority(TaskDismissed) <= taskPriority(TaskReview) {
		t.Fatalf("dismissed priority %d is not below the attention threshold", taskPriority(TaskDismissed))
	}
	view := ProjectView(nil, []Task{
		{ID: "a-failed", Status: TaskFailed},
		{ID: "b-dismissed", Status: TaskDismissed},
	}, time.Now())
	for _, id := range view.Attention {
		if id == "b-dismissed" {
			t.Fatalf("dismissed task still in attention: %v", view.Attention)
		}
	}
	if len(view.Attention) != 1 || view.Attention[0] != "a-failed" {
		t.Fatalf("attention = %v, want just the failed task", view.Attention)
	}
}

// TestPruneKeepsRecentSettledTasks covers the count bound and, more importantly,
// that unfinished work is never dropped: a queued or reviewed task is someone's
// pending work, not history.
func TestPruneKeepsRecentSettledTasks(t *testing.T) {
	dir := t.TempDir()
	store, err := OpenTaskStore(filepath.Join(dir, "tasks.jsonl"), filepath.Join(dir, "tasks.snapshot.json"))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	seed := func(id string, status TaskStatus, age time.Duration) {
		if _, err := store.Append(EventTaskCreated, Task{ID: id, Goal: "g", Status: status, CreatedAt: now.Add(-age)}); err != nil {
			t.Fatal(err)
		}
		// Append stamps UpdatedAt with the wall clock; the policy is about age,
		// so the test sets it directly.
		store.mu.Lock()
		task := store.tasks[id]
		task.UpdatedAt = now.Add(-age)
		store.tasks[id] = task
		store.mu.Unlock()
	}
	seed("old-done", TaskDone, 3*time.Hour)
	seed("new-done", TaskDone, time.Hour)
	seed("pending-review", TaskReview, 100*time.Hour) // older, but not settled
	seed("pending-queued", TaskQueued, 200*time.Hour)

	dropped, err := store.Prune(now, PrunePolicy{Keep: 1})
	if err != nil {
		t.Fatal(err)
	}
	if dropped != 1 {
		t.Fatalf("dropped = %d, want 1", dropped)
	}
	if _, ok := store.Get("old-done"); ok {
		t.Error("oldest settled task survived the count bound")
	}
	for _, id := range []string{"new-done", "pending-review", "pending-queued"} {
		if _, ok := store.Get(id); !ok {
			t.Errorf("%s was pruned but must be kept", id)
		}
	}
}

// TestPruneByAgeDropsOnlySettledWork pins the age bound.
func TestPruneByAgeDropsOnlySettledWork(t *testing.T) {
	dir := t.TempDir()
	store, err := OpenTaskStore(filepath.Join(dir, "tasks.jsonl"), filepath.Join(dir, "tasks.snapshot.json"))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	stale := Task{ID: "stale", Goal: "g", Status: TaskDismissed, UpdatedAt: now.Add(-30 * 24 * time.Hour)}
	fresh := Task{ID: "fresh", Goal: "g", Status: TaskDone, UpdatedAt: now}
	stuck := Task{ID: "stuck", Goal: "g", Status: TaskBlocked, UpdatedAt: now.Add(-30 * 24 * time.Hour)}
	for _, task := range []Task{stale, fresh, stuck} {
		store.mu.Lock()
		store.tasks[task.ID] = task
		store.mu.Unlock()
	}

	dropped, err := store.Prune(now, PrunePolicy{MaxAge: 7 * 24 * time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	if dropped != 1 {
		t.Fatalf("dropped = %d, want 1", dropped)
	}
	if _, ok := store.Get("stale"); ok {
		t.Error("stale dismissed task survived the age bound")
	}
	if _, ok := store.Get("stuck"); !ok {
		t.Error("an old but unfinished task was pruned")
	}
	if _, ok := store.Get("fresh"); !ok {
		t.Error("recent task was pruned")
	}
}

// TestPruneIsPersistent is the subtle one: replay skips records at or below the
// snapshot sequence, so a pruned task must not come back when the store reopens.
func TestPruneIsPersistent(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "tasks.jsonl")
	snapPath := filepath.Join(dir, "tasks.snapshot.json")
	store, err := OpenTaskStore(logPath, snapPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Append(EventTaskCreated, Task{ID: "gone", Goal: "g", Status: TaskDone}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Append(EventTaskCreated, Task{ID: "kept", Goal: "g", Status: TaskDone}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Prune(time.Now().UTC(), PrunePolicy{Keep: 1}); err != nil {
		t.Fatal(err)
	}
	if _, ok := store.Get("gone"); ok {
		t.Fatal("prune did not drop the task")
	}

	reopened, err := OpenTaskStore(logPath, snapPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := reopened.Get("gone"); ok {
		t.Error("a pruned task returned after replaying the log")
	}
	if _, ok := reopened.Get("kept"); !ok {
		t.Error("the kept task was lost across reopen")
	}
}

// TestPruneDisabledIsNoOp guards the escape hatch: a zero policy must not
// silently empty the history.
func TestPruneDisabledIsNoOp(t *testing.T) {
	dir := t.TempDir()
	store, err := OpenTaskStore(filepath.Join(dir, "tasks.jsonl"), filepath.Join(dir, "tasks.snapshot.json"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Append(EventTaskCreated, Task{ID: "a", Goal: "g", Status: TaskDone}); err != nil {
		t.Fatal(err)
	}
	dropped, err := store.Prune(time.Now().UTC(), PrunePolicy{})
	if err != nil {
		t.Fatal(err)
	}
	if dropped != 0 {
		t.Fatalf("dropped = %d, want 0", dropped)
	}
	if _, ok := store.Get("a"); !ok {
		t.Error("zero policy dropped a task")
	}
}

// TestDismissOrphansOnlyTakesDeadWork is the safety property that matters: a
// sweep must close exactly the tasks nothing can advance, and touch nothing else.
func TestDismissOrphansOnlyTakesDeadWork(t *testing.T) {
	ctx := t.Context()
	m := newTestManager(t)
	live, err := m.CreateWorker(ctx, CreateWorkerRequest{Name: "live", Project: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	seedTask(t, m, "orphan-failed", TaskFailed, "gone")
	seedTask(t, m, "orphan-blocked", TaskBlocked, "gone")
	seedTask(t, m, "orphan-review", TaskReview, "gone")
	seedTask(t, m, "live-blocked", TaskBlocked, live.ID)
	seedTask(t, m, "live-review", TaskReview, live.ID)
	seedTask(t, m, "still-queued", TaskQueued, "")
	seedTask(t, m, "still-running", TaskRunning, "")

	closed, err := m.DismissOrphans(ctx, DismissOrphansRequest{})
	if err != nil {
		t.Fatal(err)
	}
	got := make(map[string]TaskStatus, len(closed))
	for _, task := range closed {
		got[task.ID] = task.Status
	}
	want := []string{"orphan-failed", "orphan-blocked"}
	if len(got) != len(want) {
		t.Fatalf("swept %d tasks (%v), want %v", len(got), got, want)
	}
	for _, id := range want {
		if got[id] != TaskDismissed {
			t.Errorf("%s not dismissed (closed=%v)", id, got)
		}
	}
	// A review stays put without an operator: it is a deliverable, not litter.
	if status := mustTask(t, m, "orphan-review").Status; status != TaskReview {
		t.Errorf("orphaned review was swept to %s", status)
	}
	for _, id := range []string{"live-blocked", "live-review", "still-queued", "still-running"} {
		if status := mustTask(t, m, id).Status; status == TaskDismissed {
			t.Errorf("%s was swept but can still progress", id)
		}
	}
}

// TestDismissOrphansIncludeReviewGatesTheDeliverable pins the opt-in: swept
// reviews need both the flag and a dead worker.
func TestDismissOrphansIncludeReviewGatesTheDeliverable(t *testing.T) {
	ctx := t.Context()
	m := newTestManager(t)
	live, err := m.CreateWorker(ctx, CreateWorkerRequest{Name: "live", Project: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	seedTask(t, m, "orphan-review", TaskReview, "gone")
	seedTask(t, m, "live-review", TaskReview, live.ID)

	if _, err := m.DismissOrphans(ctx, DismissOrphansRequest{IncludeReview: true}); err != nil {
		t.Fatal(err)
	}
	if status := mustTask(t, m, "orphan-review").Status; status != TaskDismissed {
		t.Errorf("orphaned review status = %s, want dismissed", status)
	}
	if status := mustTask(t, m, "live-review").Status; status != TaskReview {
		t.Errorf("review with a live worker was swept to %s", status)
	}
}

// TestDismissOrphansMinAgeSkipsFreshTasks keeps the automatic sweep from racing
// a worker that is still shutting down.
func TestDismissOrphansMinAgeSkipsFreshTasks(t *testing.T) {
	ctx := t.Context()
	m := newTestManager(t)
	seedTask(t, m, "fresh", TaskFailed, "gone")
	// seedTask stamps UpdatedAt via appendTaskLocked, so the task is brand new.
	closed, err := m.DismissOrphans(ctx, DismissOrphansRequest{MinAge: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	if len(closed) != 0 {
		t.Fatalf("swept %d fresh tasks, want 0", len(closed))
	}
	if status := mustTask(t, m, "fresh").Status; status != TaskFailed {
		t.Errorf("fresh task status = %s, want failed", status)
	}
}

// TestDismissOrphansIdempotent: a second sweep has nothing left to do.
func TestDismissOrphansIdempotent(t *testing.T) {
	ctx := t.Context()
	m := newTestManager(t)
	seedTask(t, m, "orphan", TaskFailed, "gone")
	if _, err := m.DismissOrphans(ctx, DismissOrphansRequest{}); err != nil {
		t.Fatal(err)
	}
	closed, err := m.DismissOrphans(ctx, DismissOrphansRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if len(closed) != 0 {
		t.Fatalf("second sweep closed %d tasks, want 0", len(closed))
	}
}

func mustTask(t *testing.T, m *Manager, id string) Task {
	t.Helper()
	task, ok := m.Task(id)
	if !ok {
		t.Fatalf("task %s not found", id)
	}
	return task
}
