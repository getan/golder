package manager

import (
	"strings"
	"testing"
)

func TestResolveWorkerTaskMode(t *testing.T) {
	cases := []struct {
		name      string
		worker    Worker
		requested string
		want      string
		wantErr   string
	}{
		{
			name:   "coding inherits write",
			worker: Worker{Template: "coding", Capabilities: []string{"read", "write"}},
			want:   "write",
		},
		{
			name:      "coding rejects explicit read",
			worker:    Worker{Template: "coding", Capabilities: []string{"read", "write"}},
			requested: "read",
			wantErr:   "write-capable",
		},
		{
			name:   "read-only inherits read",
			worker: Worker{Template: "read-only", Capabilities: []string{"read"}},
			want:   "read",
		},
		{
			name:      "read-only rejects explicit write",
			worker:    Worker{Template: "read-only", Capabilities: []string{"read"}},
			requested: "write",
			wantErr:   "read-only",
		},
		{
			name:   "worktree inherits write",
			worker: Worker{Template: "coding", WorkspaceMode: WorkspaceModeWorktree, Capabilities: []string{"read", "write"}},
			want:   "write",
		},
		{
			name:      "worktree rejects explicit read",
			worker:    Worker{Template: "coding", WorkspaceMode: WorkspaceModeWorktree, Capabilities: []string{"read", "write"}},
			requested: "read",
			wantErr:   "write-capable",
		},
		{
			name:   "legacy metadata defaults write",
			worker: Worker{ID: "legacy"},
			want:   "write",
		},
		{
			name:      "legacy metadata accepts explicit read",
			worker:    Worker{ID: "legacy"},
			requested: "read",
			want:      "read",
		},
		{
			name:      "legacy metadata accepts explicit write",
			worker:    Worker{ID: "legacy"},
			requested: "write",
			want:      "write",
		},
		{
			name:      "invalid explicit mode",
			worker:    Worker{Template: "coding"},
			requested: "rw",
			wantErr:   "invalid task mode",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ResolveWorkerTaskMode(tc.worker, tc.requested)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("error = %v, want contains %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tc.want {
				t.Fatalf("mode = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestAssignTaskRejectsIncompatibleModeBeforeDispatch(t *testing.T) {
	ctx := t.Context()
	m := newTestManager(t)
	project := t.TempDir()

	reader, err := m.CreateWorker(ctx, CreateWorkerRequest{Name: "reader", Project: project, Template: "read-only"})
	if err != nil {
		t.Fatal(err)
	}
	writeTask, err := m.CreateTask(ctx, CreateTaskRequest{Goal: "write on reader", Mode: "write", Repo: project})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.AssignTask(ctx, writeTask.ID, reader.ID); err == nil || !strings.Contains(err.Error(), "read-only") {
		t.Fatalf("read-only worker write assignment error = %v", err)
	}
	if got, _ := m.Task(writeTask.ID); got.Status != TaskQueued || got.WriteScope.LeaseID != "" || got.Assignee != "" {
		t.Fatalf("rejected write assignment mutated task: %+v", got)
	}

	writer, err := m.CreateWorker(ctx, CreateWorkerRequest{Name: "writer", Project: project, Template: "coding"})
	if err != nil {
		t.Fatal(err)
	}
	readTask, err := m.CreateTask(ctx, CreateTaskRequest{Goal: "read on writer", Mode: "read"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.AssignTask(ctx, readTask.ID, writer.ID); err == nil || !strings.Contains(err.Error(), "write-capable") {
		t.Fatalf("write worker read assignment error = %v", err)
	}
	if got, _ := m.Task(readTask.ID); got.Status != TaskQueued || got.Assignee != "" {
		t.Fatalf("rejected read assignment mutated task: %+v", got)
	}
}
