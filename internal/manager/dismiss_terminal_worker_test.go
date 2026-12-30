package manager

import "testing"

func TestDismissOrphansTreatsStoppedWorkerAsDead(t *testing.T) {
	ctx := t.Context()
	m := newTestManager(t)
	worker, err := m.CreateWorker(ctx, CreateWorkerRequest{Name: "stopped", Project: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	if err := m.registry.setStatus(ctx, worker.ID, WorkerStopped); err != nil {
		t.Fatal(err)
	}
	seedTask(t, m, "stopped-blocked", TaskBlocked, worker.ID)
	closed, err := m.DismissOrphans(ctx, DismissOrphansRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if len(closed) != 1 || closed[0].ID != "stopped-blocked" || closed[0].Status != TaskDismissed {
		t.Fatalf("dismissed tasks = %+v", closed)
	}
}
