package manager

import (
	"context"
	"path/filepath"
	"testing"
	"time"
)

type automaticStopBackend struct{ *fakeBackend }

func (b *automaticStopBackend) StopOwnedWorker(ctx context.Context, worker Worker) error {
	return b.StopWorker(ctx, worker)
}

func TestOrphanReceiptReconcilesOnlyTheExactWorkerGeneration(t *testing.T) {
	ctx := context.Background()
	root := filepath.Join(t.TempDir(), "manager")
	m, err := NewManager(root, newFakeBackend())
	if err != nil {
		t.Fatal(err)
	}
	worker, err := m.CreateWorker(ctx, CreateWorkerRequest{Name: "worker", Project: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	task, err := m.CreateTask(ctx, CreateTaskRequest{Goal: "inspect", Mode: "read"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.AssignTask(ctx, task.ID, worker.ID); err != nil {
		t.Fatal(err)
	}
	m.mu.Lock()
	_, err = m.appendTaskLocked(EventTaskCreated, Task{ID: "review", Goal: "completed", Status: TaskReview,
		Assignee: worker.ID, WorkerInstance: worker.WorkerInstance, Attempt: 1,
		Evidence: []Evidence{{Kind: "test", Summary: "preserved"}}, CreatedAt: time.Now().UTC()})
	m.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	if err := RecordOrphanReceipt(root, worker.ID, "different-generation", worker.GWPSocket, true); err != nil {
		t.Fatal(err)
	}
	if err := m.ReconcileOrphanReceipts(ctx); err != nil {
		t.Fatal(err)
	}
	if got, _ := m.Task(task.ID); got.Status != TaskRunning {
		t.Fatalf("stale identity changed the task: %+v", got)
	}
	if err := RecordOrphanReceipt(root, worker.ID, worker.WorkerInstance, worker.GWPSocket, false); err != nil {
		t.Fatal(err)
	}
	if err := m.ReconcileOrphanReceipts(ctx); err != nil {
		t.Fatal(err)
	}
	if got, _ := m.Task(task.ID); got.Status != TaskBlocked || got.BlockedReason != "owner_exited" {
		t.Fatalf("cancelled orphan task = %+v", got)
	}
	if got, _ := m.WorkersByID(worker.ID); got.Status == WorkerStopped {
		t.Fatalf("unconfirmed process exit marked stopped: %+v", got)
	}
	if err := RecordOrphanReceipt(root, worker.ID, worker.WorkerInstance, worker.GWPSocket, true); err != nil {
		t.Fatal(err)
	}
	if err := m.ReconcileOrphanReceipts(ctx); err != nil {
		t.Fatal(err)
	}
	if got, _ := m.WorkersByID(worker.ID); got.Status != WorkerStopped {
		t.Fatalf("confirmed orphan worker = %+v", got)
	}
	if got, _ := m.Task("review"); got.Status != TaskReview || len(got.Evidence) != 1 || got.Evidence[0].Summary != "preserved" {
		t.Fatalf("completed review was lost: %+v", got)
	}
	if _, err := m.ReviewTask(ctx, "review", ReviewRequest{Verdict: "approve"}); err != nil {
		t.Fatal(err)
	}
	if got, _ := m.WorkersByID(worker.ID); got.Status != WorkerStopped {
		t.Fatalf("review approval resurrected a stopped worker: %+v", got)
	}
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := NewManager(root, newFakeBackend())
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if got, _ := reopened.Task(task.ID); got.Status != TaskBlocked || got.BlockedReason != "owner_exited" {
		t.Fatalf("orphan task was not durable: %+v", got)
	}
}

func TestAutomaticStopPreservesReviewAndStoppedWorker(t *testing.T) {
	ctx := context.Background()
	m, err := NewManager(t.TempDir(), &automaticStopBackend{newFakeBackend()})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	worker, err := m.CreateWorker(ctx, CreateWorkerRequest{Name: "worker", Project: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	m.mu.Lock()
	_, err = m.appendTaskLocked(EventTaskCreated, Task{ID: "review", Goal: "done", Status: TaskReview,
		Assignee: worker.ID, WorkerInstance: worker.WorkerInstance, Attempt: 1, CreatedAt: time.Now().UTC()})
	m.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	if err := m.StopOwnedWorkerInstance(ctx, worker.ID, worker.WorkerInstance); err != nil {
		t.Fatal(err)
	}
	if task, _ := m.Task("review"); task.Status != TaskReview {
		t.Fatalf("automatic stop discarded review: %+v", task)
	}
	if _, err := m.ReviewTask(ctx, "review", ReviewRequest{Verdict: "approve"}); err != nil {
		t.Fatal(err)
	}
	if got, _ := m.WorkersByID(worker.ID); got.Status != WorkerStopped {
		t.Fatalf("review approval revived worker: %+v", got)
	}
}
