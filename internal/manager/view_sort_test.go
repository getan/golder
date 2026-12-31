package manager

import (
	"testing"
	"time"
)

func TestProjectViewSortsStoppedAndFailedWorkersLast(t *testing.T) {
	now := time.Now()
	view := ProjectView(
		[]Worker{
			{ID: "stopped", Workspace: "a", Status: WorkerStopped, LastSeenAt: now},
			{ID: "active", Workspace: "z", Status: WorkerBusy, LastSeenAt: now},
			{ID: "idle", Workspace: "b", Status: WorkerIdle, LastSeenAt: now},
			{ID: "failed", Workspace: "c", Status: WorkerFailed, LastSeenAt: now},
		},
		[]Task{
			{ID: "blocked-task", Assignee: "stopped", Status: TaskBlocked, BlockedReason: "worker_stopped", UpdatedAt: now},
			{ID: "running-task", Assignee: "active", Status: TaskRunning, UpdatedAt: now},
			{ID: "done-task", Assignee: "failed", Status: TaskDone, UpdatedAt: now},
		},
		now,
	)
	got := make([]string, len(view.Workers))
	for i, worker := range view.Workers {
		got[i] = worker.ID
	}
	want := []string{"active", "idle", "stopped", "failed"}
	if len(got) != len(want) {
		t.Fatalf("workers = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("workers = %v, want %v", got, want)
		}
	}
	if view.Workers[2].Status != WorkerStopped || view.Workers[3].Status != WorkerFailed {
		t.Fatalf("terminal statuses changed: %+v", view.Workers)
	}
}

func TestProjectViewSortsUnknownWorkersLast(t *testing.T) {
	now := time.Now()
	view := ProjectView([]Worker{
		{ID: "unknown", Workspace: "a", Status: WorkerUnknown, LastSeenAt: now},
		{ID: "active", Workspace: "z", Status: WorkerBusy, LastSeenAt: now},
		{ID: "idle", Workspace: "b", Status: WorkerIdle, LastSeenAt: now},
	}, nil, now)
	if got := view.Workers[len(view.Workers)-1]; got.ID != "unknown" || got.Status != WorkerUnknown {
		t.Fatalf("unknown worker was not sorted last: %+v", view.Workers)
	}
	for _, row := range view.Workers[:len(view.Workers)-1] {
		if row.ID == "unknown" {
			t.Fatalf("unknown worker appeared before active workers: %+v", view.Workers)
		}
	}
}
