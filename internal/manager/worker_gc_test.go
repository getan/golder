package manager

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"
)

func completedTaskForWorker(t *testing.T, m *Manager, ctx context.Context, workerID string) Task {
	t.Helper()
	task, err := m.CreateTask(ctx, CreateTaskRequest{Goal: "cleanup test", Mode: "read"})
	if err != nil {
		t.Fatal(err)
	}
	assigned, err := m.AssignTask(ctx, task.ID, workerID)
	if err != nil {
		t.Fatal(err)
	}
	reviewed, err := m.SubmitReview(ctx, assigned.ID, assigned.Attempt, assigned.WorkerInstance)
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

func TestSweepWorkersKeepsReusableIdleThenReapsAfterWindow(t *testing.T) {
	ctx := t.Context()
	backend := newFakeBackend()
	m, err := NewManager(filepath.Join(t.TempDir(), "manager"), backend)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = m.Close() })
	worker, err := m.CreateWorker(ctx, CreateWorkerRequest{Name: "reuse", Project: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	done := completedTaskForWorker(t, m, ctx, worker.ID)
	opts := WorkerSweepOptions{IdleAfter: 30 * time.Minute, TerminalRetention: DefaultTerminalWorkerRetention}

	if res := m.SweepWorkers(ctx, done.UpdatedAt.Add(10*time.Minute), opts); len(res.Reaped) != 0 {
		t.Fatalf("idle worker reaped inside reuse window: %+v", res)
	}
	next, err := m.CreateTask(ctx, CreateTaskRequest{Goal: "reuse worker", Mode: "read"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.AssignTask(ctx, next.ID, worker.ID); err != nil {
		t.Fatalf("reusable idle worker was not reusable: %v", err)
	}
	// Finish the second task so it is idle again; the new task is the recent
	// activity, not the old completion timestamp.
	reviewed, err := m.SubmitReview(ctx, next.ID, 1, worker.WorkerInstance)
	if err != nil {
		t.Fatal(err)
	}
	done2, err := m.ReviewTask(ctx, reviewed.ID, ReviewRequest{
		Verdict: "approve", Attempt: reviewed.Attempt, WorkerInstance: reviewed.WorkerInstance,
		ExpectedUpdatedAt: reviewed.UpdatedAt,
	})
	if err != nil {
		t.Fatal(err)
	}
	if res := m.SweepWorkers(ctx, done2.UpdatedAt.Add(31*time.Minute), opts); len(res.Reaped) != 1 || res.Reaped[0] != worker.ID {
		t.Fatalf("expired idle worker was not reaped: %+v", res)
	}
	if _, ok := m.WorkersByID(worker.ID); ok {
		t.Fatal("reaped worker remained in registry")
	}
	if got, ok := m.Task(done.ID); !ok || got.Status != TaskDone {
		t.Fatalf("task history lost after worker reap: %+v ok=%v", got, ok)
	}
	backend.mu.Lock()
	_, backendHasWorker := backend.workers[worker.ID]
	backend.mu.Unlock()
	if backendHasWorker {
		t.Fatal("reaped worker runtime was not destroyed")
	}
}

func TestSweepWorkersProtectsActiveAndKeptWorkers(t *testing.T) {
	ctx := t.Context()
	m, err := NewManager(filepath.Join(t.TempDir(), "manager"), newFakeBackend())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = m.Close() })
	active, err := m.CreateWorker(ctx, CreateWorkerRequest{Name: "active", Project: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	task, err := m.CreateTask(ctx, CreateTaskRequest{Goal: "still running", Mode: "read"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.AssignTask(ctx, task.ID, active.ID); err != nil {
		t.Fatal(err)
	}
	scheduled, err := m.CreateWorker(ctx, CreateWorkerRequest{Name: "scheduled", Project: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	done := completedTaskForWorker(t, m, ctx, scheduled.ID)
	opts := WorkerSweepOptions{
		IdleAfter: time.Minute, TerminalRetention: time.Minute,
		Keep: func(worker Worker) bool { return worker.ID == scheduled.ID },
	}
	res := m.SweepWorkers(ctx, done.UpdatedAt.Add(48*time.Hour), opts)
	if len(res.Reaped) != 0 {
		t.Fatalf("active or protected worker was reaped: %+v", res)
	}
	if _, ok := m.WorkersByID(active.ID); !ok {
		t.Fatal("active worker was removed")
	}
	if _, ok := m.WorkersByID(scheduled.ID); !ok {
		t.Fatal("kept scheduled worker was removed")
	}
}

func TestSweepWorkersReapsTerminalAfterRetention(t *testing.T) {
	ctx := t.Context()
	m, err := NewManager(filepath.Join(t.TempDir(), "manager"), newFakeBackend())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = m.Close() })
	worker, err := m.CreateWorker(ctx, CreateWorkerRequest{Name: "stopped", Project: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	if err := m.StopWorker(ctx, worker.ID); err != nil {
		t.Fatal(err)
	}
	stopped, _ := m.WorkersByID(worker.ID)
	retention := DefaultTerminalWorkerRetention
	if retention != 4*time.Hour {
		t.Fatalf("default terminal retention = %s, want 4h", retention)
	}
	opts := WorkerSweepOptions{IdleAfter: time.Minute, TerminalRetention: retention}
	if res := m.SweepWorkers(ctx, stopped.LastSeenAt.Add(retention-time.Hour), opts); len(res.Reaped) != 0 {
		t.Fatalf("terminal worker reaped before retention: %+v", res)
	}
	if res := m.SweepWorkers(ctx, stopped.LastSeenAt.Add(retention+time.Hour), opts); len(res.Reaped) != 1 || res.Reaped[0] != worker.ID {
		t.Fatalf("expired terminal worker was not reaped: %+v", res)
	}
	if _, ok := m.WorkersByID(worker.ID); ok {
		t.Fatal("reaped terminal worker remained registered")
	}
}

func TestDefaultWorkerSweepOptionsEnv(t *testing.T) {
	t.Setenv("GOLDER_SWARM_IDLE_WORKER_REAP_SECS", "0")
	t.Setenv("GOLDER_SWARM_TERMINAL_WORKER_RETENTION_SECS", "120")
	opts := DefaultWorkerSweepOptions()
	if opts.IdleAfter != 0 || opts.TerminalRetention != 120*time.Second {
		t.Fatalf("env sweep options = %+v", opts)
	}
	t.Setenv("GOLDER_SWARM_IDLE_WORKER_REAP_SECS", "not-a-number")
	t.Setenv("GOLDER_SWARM_TERMINAL_WORKER_RETENTION_SECS", "-1")
	opts = DefaultWorkerSweepOptions()
	if opts.IdleAfter != DefaultIdleWorkerReapAfter || opts.TerminalRetention != DefaultTerminalWorkerRetention {
		t.Fatalf("invalid env fallback = %+v", opts)
	}
}

func TestSweepWorkersWarnsAndKeepsOnBackendDestroyFailure(t *testing.T) {
	ctx := t.Context()
	backend := &destroyFailBackend{fakeBackend: newFakeBackend()}
	m, err := NewManager(filepath.Join(t.TempDir(), "manager"), backend)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = m.Close() })
	worker, err := m.CreateWorker(ctx, CreateWorkerRequest{Name: "kept", Project: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	done := completedTaskForWorker(t, m, ctx, worker.ID)
	res := m.SweepWorkers(ctx, done.UpdatedAt.Add(time.Hour), WorkerSweepOptions{IdleAfter: time.Minute})
	if len(res.Reaped) != 0 || len(res.Warnings) != 1 {
		t.Fatalf("destroy failure result = %+v", res)
	}
	if _, ok := m.WorkersByID(worker.ID); !ok {
		t.Fatal("worker removed after destroy failure")
	}
}

type destroyFailBackend struct{ *fakeBackend }

func (b *destroyFailBackend) DestroyWorker(context.Context, Worker, bool) error {
	return errors.New("backend destroy failed")
}

func TestWorkerDurationEnvBoundary(t *testing.T) {
	if got := workerDurationEnv("GOLDER_UNSET_WORKER_SWEEP_TEST", 7*time.Second); got != 7*time.Second {
		t.Fatalf("default = %s", got)
	}
	t.Setenv("GOLDER_WORKER_SWEEP_TEST", "3601")
	if got := workerDurationEnv("GOLDER_WORKER_SWEEP_TEST", time.Second); got != 3601*time.Second {
		t.Fatalf("parsed = %s", got)
	}
}
