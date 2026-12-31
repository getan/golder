package tui

import (
	"strings"
	"testing"
	"time"

	"github.com/charmbracelet/x/ansi"

	"github.com/getan/golder/internal/manager"
)

func TestSwarmSweepProtectsScheduledWorkerThenCleansCreatedMap(t *testing.T) {
	t.Setenv("GOLDER_SWARM_IDLE_WORKER_REAP_SECS", "1800")
	t.Setenv("GOLDER_SWARM_TERMINAL_WORKER_RETENTION_SECS", "14400")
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

func TestSwarmCleanupHintsAndSummaryAreFriendly(t *testing.T) {
	t.Setenv("GOLDER_SWARM_IDLE_WORKER_REAP_SECS", "1800")
	t.Setenv("GOLDER_SWARM_TERMINAL_WORKER_RETENTION_SECS", "14400")
	m := NewModel(Options{})
	m.width, m.height = 140, 60
	m.swarm = swarmPanel{tab: "overview", selected: "stopped", view: manager.WorkspaceView{Workers: []manager.WorkerView{
		{ID: "idle", Name: "idle", Status: manager.WorkerIdle},
		{ID: "stopped", Name: "stopped", Status: manager.WorkerStopped},
	}}}
	got := ansi.Strip(m.swarmView())
	for _, want := range []string{"Auto-cleanup", "idle workers after 30m", "stopped/failed/unreachable records after 4h",
		"scheduled workers kept", "task history stays", "removed automatically after 4h"} {
		if !strings.Contains(got, want) {
			t.Fatalf("overview missing cleanup copy %q:\n%s", want, got)
		}
	}
	m.swarm.selected = "idle"
	got = ansi.Strip(m.swarmView())
	if !strings.Contains(got, "kept for a 30m reuse window") {
		t.Fatalf("idle worker cleanup hint missing:\n%s", got)
	}
	m.swarm.view.Workers[0].Schedules = []manager.WorkerScheduleView{{WorkerID: "idle", ID: "sched"}}
	got = ansi.Strip(m.swarmView())
	if !strings.Contains(got, "protected while a worker schedule exists") {
		t.Fatalf("scheduled worker cleanup hint missing:\n%s", got)
	}
}
