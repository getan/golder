package manager

import (
	"testing"
	"time"
)

func TestResourceBlockedAttemptRetainsLeaseUntilCleanupIsConfirmed(t *testing.T) {
	root := t.TempDir()
	m, err := NewManager(root, newFakeBackend())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = m.Close() }()
	worker := Worker{ID: "worker", WorkerInstance: "instance", Status: WorkerBusy, GWPSocket: "socket", GWPTokenFile: "token"}
	if err := m.registry.Upsert(t.Context(), worker); err != nil {
		t.Fatal(err)
	}
	lease, err := m.leases.acquire(root, "task", worker.ID, worker.WorkerInstance, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	task := Task{ID: "task", Goal: "goal", Status: TaskRunning, Assignee: worker.ID, Attempt: 1, WorkerInstance: worker.WorkerInstance,
		WriteScope: WriteScope{Repo: root, Mode: "write", LeaseID: lease.ID, LeaseExpiresAt: lease.ExpiresAt}, CreatedAt: time.Now().UTC()}
	m.mu.Lock()
	_, err = m.appendTaskLocked(EventTaskCreated, task)
	m.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	blocked, err := m.BlockTask(t.Context(), task.ID, task.Attempt, task.WorkerInstance, "resource_exceeded: cleanup unconfirmed")
	if err != nil || !blocked.CleanupPending || blocked.WriteScope.LeaseID != lease.ID || !blocked.WriteScope.LeaseExpiresAt.IsZero() {
		t.Fatalf("blocked=%+v err=%v", blocked, err)
	}
	m.mu.Lock()
	err = m.sweepLeasesLocked(time.Now().Add(24 * time.Hour))
	if err == nil {
		err = m.blockWorkerTasksLocked(worker.ID, "worker_stopped", EventTaskBlocked, TaskBlocked)
	}
	m.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	m.leases.ReleaseWorker(worker.ID)
	m.leases.Release(lease.ID)
	if got := m.leases.List(); len(got) != 1 || got[0].ID != lease.ID || !got[0].CleanupHold {
		t.Fatalf("lease was released: %+v", got)
	}
	if _, err := m.FailTask(t.Context(), task.ID, task.Attempt, task.WorkerInstance, "timeout"); err == nil {
		t.Fatal("failure released an unconfirmed lease")
	}
	if _, err := m.SubmitReview(t.Context(), task.ID, task.Attempt, task.WorkerInstance); err == nil {
		t.Fatal("unconfirmed cleanup entered review")
	}
	if _, err := m.DismissTask(t.Context(), task.ID); err == nil {
		t.Fatal("unconfirmed cleanup was dismissed")
	}
	// Reconstruct from the durable task log, as the next manager process does.
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}
	restarted, err := NewManager(root, newFakeBackend())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = restarted.Close() }()
	if got := restarted.leases.List(); len(got) != 1 || got[0].ID != lease.ID || !got[0].CleanupHold {
		t.Fatalf("cleanup hold was lost after restore: %+v", got)
	}
}
