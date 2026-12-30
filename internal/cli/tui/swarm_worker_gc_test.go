package tui

import (
	"testing"
	"time"

	"github.com/getan/golder/internal/manager"
)

func TestSwarmSweepProtectsScheduledWorkerThenCleansCreatedMap(t *testing.T) {
	t.Setenv("GOLDER_SWARM_IDLE_WORKER_REAP_SECS", "1800")
	t.Setenv("GOLDER_SWARM_TERMINAL_WORKER_RETENTION_SECS", "86400")
	c, worker, task := scheduledWorker(t, "read")
	createWorkerSchedule(t, c, worker, task, time.Now().Add(time.Hour).UTC())
	finishScheduledOrigin(t, c, task)
	done, ok := c.core.Task(task.ID)
	if !ok || done.Status != manager.TaskDone {
		t.Fatalf("origin task = %+v ok=%v", done, ok)
	}
	afterWindow := done.UpdatedAt.Add(time.Hour)

	if res := c.sweepExpiredWorkersAt(t.Context(), afterWindow); len(res.Reaped) != 0 {
		t.Fatalf("scheduled worker was reaped: %+v", res)
	}
	if _, ok := c.core.WorkersByID(worker.ID); !ok {
		t.Fatal("scheduled worker disappeared")
	}
	c.mu.Lock()
	_, created := c.created[worker.ID]
	c.mu.Unlock()
	if !created {
		t.Fatal("scheduled worker was removed from controller ownership map")
	}

	items := c.schedules.snapshot(worker.ID)
	if len(items) != 1 || !c.schedules.delete(worker.ID, items[0].ID) {
		t.Fatalf("schedule could not be deleted: %+v", items)
	}
	if res := c.sweepExpiredWorkersAt(t.Context(), afterWindow); len(res.Reaped) != 1 || res.Reaped[0] != worker.ID {
		t.Fatalf("unscheduled idle worker was not reaped: %+v", res)
	}
	if _, ok := c.core.WorkersByID(worker.ID); ok {
		t.Fatal("reaped worker remained registered")
	}
	c.mu.Lock()
	_, created = c.created[worker.ID]
	c.mu.Unlock()
	if created {
		t.Fatal("reaped worker remained in controller ownership map")
	}
}
