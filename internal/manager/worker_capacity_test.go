package manager

import (
	"path/filepath"
	"testing"
	"time"
)

func TestWorkerCountsTowardLimit(t *testing.T) {
	cases := []struct {
		name   string
		worker Worker
		want   bool
	}{
		{"starting", Worker{Status: WorkerStarting}, true},
		{"ready", Worker{Status: WorkerReady}, true},
		{"idle", Worker{Status: WorkerIdle}, true},
		{"busy", Worker{Status: WorkerBusy}, true},
		{"stopping", Worker{Status: WorkerStopping}, true},
		{"unknown inconclusive", Worker{Status: WorkerUnknown}, true},
		{"unknown hello pending", Worker{Status: WorkerUnknown, Reason: WorkerReasonHelloPending}, true},
		{"unknown gwp unreachable", Worker{Status: WorkerUnknown, Reason: WorkerReasonGWPUnreachable}, true},
		{"unknown stale heartbeat", Worker{Status: WorkerUnknown, Reason: WorkerReasonStaleHeartbeat}, true},
		{"unknown process exited", Worker{Status: WorkerUnknown, Reason: WorkerReasonProcessExited}, false},
		{"unknown pane missing", Worker{Status: WorkerUnknown, Reason: WorkerReasonPaneMissing}, false},
		{"stopped", Worker{Status: WorkerStopped}, false},
		{"failed", Worker{Status: WorkerFailed}, false},
		{"destroyed", Worker{Status: WorkerDestroyed}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := WorkerCountsTowardLimit(tc.worker); got != tc.want {
				t.Fatalf("WorkerCountsTowardLimit = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestSweepWorkersReapsPaneMissingAfterRetention(t *testing.T) {
	ctx := t.Context()
	m, err := NewManager(filepath.Join(t.TempDir(), "manager"), newFakeBackend())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = m.Close() })
	worker, err := m.CreateWorker(ctx, CreateWorkerRequest{Name: "closed-pane", Project: t.TempDir(), Template: "read-only"})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	worker.Status, worker.Reason = WorkerUnknown, WorkerReasonPaneMissing
	worker.StartedAt, worker.LastSeenAt = now.Add(-5*time.Hour), now.Add(-5*time.Hour)
	m.registry.mu.Lock()
	m.registry.workers[worker.ID] = worker
	m.registry.mu.Unlock()
	res := m.SweepWorkers(ctx, now, WorkerSweepOptions{IdleAfter: time.Minute, TerminalRetention: DefaultTerminalWorkerRetention})
	if len(res.Reaped) != 1 || res.Reaped[0] != worker.ID {
		t.Fatalf("verified pane-missing reaped = %+v, want %s", res.Reaped, worker.ID)
	}
}

func TestSweepWorkersReapsUnknownExitedAfterRetentionAndProtectsActiveTask(t *testing.T) {
	ctx := t.Context()
	m, err := NewManager(filepath.Join(t.TempDir(), "manager"), newFakeBackend())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = m.Close() })

	gone, err := m.CreateWorker(ctx, CreateWorkerRequest{Name: "gone", Project: t.TempDir(), Template: "read-only"})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	gone.Status, gone.Reason = WorkerUnknown, WorkerReasonProcessExited
	gone.StartedAt = now.Add(-time.Hour)
	gone.LastSeenAt = now.Add(-time.Hour)
	m.registry.mu.Lock()
	m.registry.workers[gone.ID] = gone
	m.registry.mu.Unlock()

	active, err := m.CreateWorker(ctx, CreateWorkerRequest{Name: "active", Project: t.TempDir(), Template: "read-only"})
	if err != nil {
		t.Fatal(err)
	}
	task, err := m.CreateTask(ctx, CreateTaskRequest{Goal: "still protected", Mode: "read"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.AssignTask(ctx, task.ID, active.ID); err != nil {
		t.Fatal(err)
	}
	active, _ = m.WorkersByID(active.ID)
	active.Status, active.Reason = WorkerUnknown, WorkerReasonProcessExited
	active.StartedAt = now.Add(-5 * time.Hour)
	active.LastSeenAt = now.Add(-5 * time.Hour)
	m.registry.mu.Lock()
	m.registry.workers[active.ID] = active
	m.registry.mu.Unlock()

	opts := WorkerSweepOptions{IdleAfter: time.Minute, TerminalRetention: DefaultTerminalWorkerRetention}
	if res := m.SweepWorkers(ctx, now, opts); len(res.Reaped) != 0 {
		t.Fatalf("unknown exited worker reaped before retention: %+v", res)
	}

	gone.LastSeenAt = now.Add(-5 * time.Hour)
	gone.StartedAt = now.Add(-5 * time.Hour)
	m.registry.mu.Lock()
	m.registry.workers[gone.ID] = gone
	m.registry.mu.Unlock()
	res := m.SweepWorkers(ctx, now, opts)
	if len(res.Reaped) != 1 || res.Reaped[0] != gone.ID {
		t.Fatalf("reaped = %+v, want only %s", res.Reaped, gone.ID)
	}
	if _, ok := m.WorkersByID(gone.ID); ok {
		t.Fatal("expired unknown-exited worker remained registered")
	}
	if _, ok := m.WorkersByID(active.ID); !ok {
		t.Fatal("worker with active task was reaped")
	}
	if got, ok := m.Task(task.ID); !ok || got.Assignee != active.ID {
		t.Fatalf("active task lost after sweep: %+v ok=%v", got, ok)
	}
}
