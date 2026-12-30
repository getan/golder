package manager

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
)

func completeAssignedTask(t *testing.T, m *Manager, ctx context.Context, taskID string) Task {
	t.Helper()
	task, ok := m.Task(taskID)
	if !ok {
		t.Fatalf("task %s not found", taskID)
	}
	reviewed, err := m.SubmitReview(ctx, task.ID, task.Attempt, task.WorkerInstance)
	if err != nil {
		t.Fatal(err)
	}
	done, err := m.ReviewTask(ctx, reviewed.ID, ReviewRequest{
		Verdict: "approve", Attempt: reviewed.Attempt, WorkerInstance: reviewed.WorkerInstance,
		ExpectedUpdatedAt: reviewed.UpdatedAt,
	})
	if err != nil {
		t.Fatal(err)
	}
	return done
}

func TestAssignReusedWorkerAutoRenamesAndPreservesIdentity(t *testing.T) {
	ctx := t.Context()
	backend := &recordingRenameBackend{fakeBackend: newFakeBackend()}
	m, err := NewManager(filepath.Join(t.TempDir(), "manager"), backend)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = m.Close() })
	worker, err := m.CreateWorker(ctx, CreateWorkerRequest{Name: "reviewer", Project: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	first := completedTaskForWorker(t, m, ctx, worker.ID)
	kept, ok := m.WorkersByID(worker.ID)
	if !ok || kept.Name != "reviewer" || kept.NameForTask != first.ID {
		t.Fatalf("worker after first assignment = %+v ok=%v", kept, ok)
	}

	second, err := m.CreateTask(ctx, CreateTaskRequest{Goal: "second role", Mode: "read"})
	if err != nil {
		t.Fatal(err)
	}
	secondAssigned, err := m.AssignTask(ctx, second.ID, worker.ID)
	if err != nil {
		t.Fatal(err)
	}
	if secondAssigned.WorkerName != "second-role" {
		t.Fatalf("task worker name snapshot = %q", secondAssigned.WorkerName)
	}
	reused, ok := m.WorkersByID(worker.ID)
	if !ok || reused.Name != "second-role" || reused.NameForTask != second.ID ||
		reused.ID != worker.ID || reused.WorkerInstance != worker.WorkerInstance {
		t.Fatalf("worker after first reuse = %+v ok=%v", reused, ok)
	}

	completeAssignedTask(t, m, ctx, secondAssigned.ID)
	third, err := m.CreateTask(ctx, CreateTaskRequest{Goal: "third role", Mode: "read"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.AssignTask(ctx, third.ID, worker.ID); err != nil {
		t.Fatal(err)
	}
	reusedAgain, _ := m.WorkersByID(worker.ID)
	if reusedAgain.Name != "third-role" {
		t.Fatalf("worker after second reuse = %+v", reusedAgain)
	}
	backend.renameMu.Lock()
	calls := append([]renameCall(nil), backend.renamed...)
	backend.renameMu.Unlock()
	if len(calls) != 2 || calls[0].name != "second-role" || calls[1].name != "third-role" {
		t.Fatalf("backend auto rename calls = %+v", calls)
	}
	if got, ok := m.Task(first.ID); !ok || got.Assignee != worker.ID {
		t.Fatalf("task history lost after automatic rename: %+v ok=%v", got, ok)
	}
}

func TestAutomaticNameComesFromNewTaskAndSkipsCollisions(t *testing.T) {
	ctx := t.Context()
	backend := &recordingRenameBackend{fakeBackend: newFakeBackend()}
	m, err := NewManager(filepath.Join(t.TempDir(), "manager"), backend)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = m.Close() })
	worker, err := m.CreateWorker(ctx, CreateWorkerRequest{Name: "worker", Project: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.CreateWorker(ctx, CreateWorkerRequest{Name: "reuse", Project: t.TempDir()}); err != nil {
		t.Fatal(err)
	}
	completedTaskForWorker(t, m, ctx, worker.ID)
	task, err := m.CreateTask(ctx, CreateTaskRequest{Goal: "reuse", Mode: "read"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.AssignTask(ctx, task.ID, worker.ID); err != nil {
		t.Fatal(err)
	}
	renamed, _ := m.WorkersByID(worker.ID)
	if !strings.HasPrefix(renamed.Name, "reuse-") || len(renamed.Name) != len("reuse-")+8 || validateWorkerName(renamed.Name) != nil {
		t.Fatalf("colliding goal did not get a fresh hashed name: %+v", renamed)
	}
	if base := taskWorkerNameBase(Task{Goal: "Objective: Fix worker reuse\nScope: internal/manager"}); base != "fix-worker-reuse" {
		t.Fatalf("objective slug = %q", base)
	}
	if base := taskWorkerNameBase(Task{Goal: "修复 worker 复用"}); base != "worker" {
		t.Fatalf("mixed-language slug = %q", base)
	}
	if base := taskWorkerNameBase(Task{Goal: "修复缺陷"}); base != "" {
		t.Fatalf("non-ASCII goal should fall back to task hash, got %q", base)
	}
	long := nameWithSuffix(strings.Repeat("a", workerNameLimit), "abcd1234")
	if len(long) != workerNameLimit || !strings.HasSuffix(long, "-abcd1234") || validateWorkerName(long) != nil {
		t.Fatalf("generated long name = %q len=%d err=%v", long, len(long), validateWorkerName(long))
	}
}

func TestExplicitFreshRenameIsNotSuffixedThenNextReuseIsAutomatic(t *testing.T) {
	ctx := t.Context()
	backend := &recordingRenameBackend{fakeBackend: newFakeBackend()}
	m, err := NewManager(filepath.Join(t.TempDir(), "manager"), backend)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = m.Close() })
	worker, err := m.CreateWorker(ctx, CreateWorkerRequest{Name: "reviewer", Project: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	completedTaskForWorker(t, m, ctx, worker.ID)
	if _, err := m.RenameWorkerInstance(ctx, worker.ID, worker.WorkerInstance, "fixer"); err != nil {
		t.Fatal(err)
	}
	second, err := m.CreateTask(ctx, CreateTaskRequest{Goal: "second role", Mode: "read"})
	if err != nil {
		t.Fatal(err)
	}
	secondAssigned, err := m.AssignTask(ctx, second.ID, worker.ID)
	if err != nil {
		t.Fatal(err)
	}
	updated, _ := m.WorkersByID(worker.ID)
	if updated.Name != "fixer" || updated.NameFresh || updated.NameForTask != second.ID {
		t.Fatalf("explicit fresh name was suffixed or fresh flag retained: %+v", updated)
	}
	completeAssignedTask(t, m, ctx, secondAssigned.ID)
	third, err := m.CreateTask(ctx, CreateTaskRequest{Goal: "third role", Mode: "read"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.AssignTask(ctx, third.ID, worker.ID); err != nil {
		t.Fatal(err)
	}
	updated, _ = m.WorkersByID(worker.ID)
	if updated.Name != "third-role" {
		t.Fatalf("next reuse after explicit name = %+v", updated)
	}
}

func TestAutomaticRenameFailureBlocksAssignmentCleanly(t *testing.T) {
	ctx := t.Context()
	backend := &recordingRenameBackend{fakeBackend: newFakeBackend()}
	m, err := NewManager(filepath.Join(t.TempDir(), "manager"), backend)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = m.Close() })
	worker, err := m.CreateWorker(ctx, CreateWorkerRequest{Name: "reviewer", Project: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	completedTaskForWorker(t, m, ctx, worker.ID)
	backend.renameMu.Lock()
	backend.renameErr = errors.New("pane rename unavailable")
	backend.renameMu.Unlock()
	next, err := m.CreateTask(ctx, CreateTaskRequest{Goal: "must remain queued", Mode: "read"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.AssignTask(ctx, next.ID, worker.ID); err == nil {
		t.Fatal("assignment proceeded despite automatic rename failure")
	}
	task, _ := m.Task(next.ID)
	if task.Status != TaskQueued || task.Attempt != 0 || task.Assignee != "" {
		t.Fatalf("failed automatic rename mutated task: %+v", task)
	}
	stored, _ := m.WorkersByID(worker.ID)
	if stored.Name != "reviewer" || stored.Status != WorkerIdle {
		t.Fatalf("failed automatic rename mutated worker: %+v", stored)
	}
}

func TestAutomaticRenameMetadataSurvivesRestart(t *testing.T) {
	ctx := t.Context()
	root := filepath.Join(t.TempDir(), "manager")
	m, err := NewManager(root, newFakeBackend())
	if err != nil {
		t.Fatal(err)
	}
	worker, err := m.CreateWorker(ctx, CreateWorkerRequest{Name: "reviewer", Project: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	completedTaskForWorker(t, m, ctx, worker.ID)
	second, err := m.CreateTask(ctx, CreateTaskRequest{Goal: "second role", Mode: "read"})
	if err != nil {
		t.Fatal(err)
	}
	secondAssigned, err := m.AssignTask(ctx, second.ID, worker.ID)
	if err != nil {
		t.Fatal(err)
	}
	completeAssignedTask(t, m, ctx, secondAssigned.ID)
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}

	reopened, err := NewManager(root, newFakeBackend())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reopened.Close() })
	restored, ok := reopened.WorkersByID(worker.ID)
	if !ok || restored.Name != "second-role" || restored.NameForTask != second.ID {
		t.Fatalf("restored naming metadata = %+v ok=%v", restored, ok)
	}
	third, err := reopened.CreateTask(ctx, CreateTaskRequest{Goal: "third role", Mode: "read"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := reopened.AssignTask(ctx, third.ID, worker.ID); err != nil {
		t.Fatal(err)
	}
	after, _ := reopened.WorkersByID(worker.ID)
	if after.Name != "third-role" {
		t.Fatalf("reused worker after restart = %+v", after)
	}
}

func TestAutomaticNameForNonASCIIGoalUsesTaskHash(t *testing.T) {
	ctx := t.Context()
	m, err := NewManager(filepath.Join(t.TempDir(), "manager"), newFakeBackend())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = m.Close() })
	worker, err := m.CreateWorker(ctx, CreateWorkerRequest{Name: "worker", Project: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	completedTaskForWorker(t, m, ctx, worker.ID)
	task, err := m.CreateTask(ctx, CreateTaskRequest{Goal: "修复缺陷", Mode: "read"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.AssignTask(ctx, task.ID, worker.ID); err != nil {
		t.Fatal(err)
	}
	renamed, _ := m.WorkersByID(worker.ID)
	if !strings.HasPrefix(renamed.Name, "task-") || len(renamed.Name) != len("task-")+8 || validateWorkerName(renamed.Name) != nil {
		t.Fatalf("non-ASCII goal name = %+v", renamed)
	}
}
