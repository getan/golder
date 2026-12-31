package manager

import (
	"testing"
	"time"
)

func streamingTask(t *testing.T) (*Manager, Worker, Task) {
	t.Helper()
	ctx := t.Context()
	m, err := NewManager(t.TempDir(), newFakeBackend())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = m.Close() })
	worker, err := m.CreateWorker(ctx, CreateWorkerRequest{Name: "worker", Project: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	task, err := m.CreateTask(ctx, CreateTaskRequest{Goal: "inspect GUI", Mode: "read"})
	if err != nil {
		t.Fatal(err)
	}
	task, err = m.AssignTask(ctx, task.ID, worker.ID)
	if err != nil {
		t.Fatal(err)
	}
	task, err = m.Progress(ctx, ProgressRequest{
		TaskID: task.ID, Attempt: task.Attempt, WorkerInstance: task.WorkerInstance,
		Progress: TaskProgress{
			Step: "Streaming", ActiveTool: "bash", ActiveToolID: "call-1",
			ToolStartedAt: time.Now(), ActiveToolsSet: true,
			ActiveTools: map[string]ToolExecutionProgress{"call-1": {CallID: "call-1", Name: "bash"}},
			OutputTail:  "evidence",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if task.Progress.Step != "Streaming" {
		t.Fatalf("setup progress = %+v", task.Progress)
	}
	return m, worker, task
}

func workerRow(t *testing.T, m *Manager, workerID string) WorkerView {
	t.Helper()
	for _, row := range ProjectView(m.Workers(), m.Tasks(), time.Now()).Workers {
		if row.ID == workerID {
			return row
		}
	}
	t.Fatalf("worker %s missing from view", workerID)
	return WorkerView{}
}

func TestSubmitReviewAndApproveReplaceStreamingStep(t *testing.T) {
	ctx := t.Context()
	m, worker, task := streamingTask(t)
	reviewed, err := m.SubmitReview(ctx, task.ID, task.Attempt, task.WorkerInstance)
	if err != nil {
		t.Fatal(err)
	}
	if reviewed.Progress.Step != "Awaiting review" || reviewed.Progress.ActiveTool != "" || reviewed.Progress.ActiveTools != nil || !reviewed.Progress.ActiveToolsSet {
		t.Fatalf("review progress = %+v", reviewed.Progress)
	}
	if reviewed.Progress.OutputTail != "evidence" {
		t.Fatalf("review lost evidence: %+v", reviewed.Progress)
	}
	if row := workerRow(t, m, worker.ID); row.Step != "" || row.TaskStatus != TaskReview {
		t.Fatalf("review worker row = %+v", row)
	}
	done, err := m.ReviewTask(ctx, task.ID, ReviewRequest{Verdict: "approve"})
	if err != nil {
		t.Fatal(err)
	}
	if done.Progress.Step != "Done" || done.Progress.ActiveTool != "" {
		t.Fatalf("done progress = %+v", done.Progress)
	}
	if row := workerRow(t, m, worker.ID); row.Step != "" || row.TaskStatus != TaskDone {
		t.Fatalf("done worker row = %+v", row)
	}
}

func TestReviewVerdictsReplaceStreamingStep(t *testing.T) {
	for _, tc := range []struct {
		verdict     string
		wantStatus  TaskStatus
		wantStep    string
		wantBlocked string
	}{
		{"approve", TaskDone, "Done", ""},
		{"needs_changes", TaskChangesRequested, "Changes requested", ""},
		{"reject", TaskFailed, "Rejected", "rejected"},
	} {
		t.Run(tc.verdict, func(t *testing.T) {
			ctx := t.Context()
			m, worker, task := streamingTask(t)
			if _, err := m.SubmitReview(ctx, task.ID, task.Attempt, task.WorkerInstance); err != nil {
				t.Fatal(err)
			}
			got, err := m.ReviewTask(ctx, task.ID, ReviewRequest{Verdict: tc.verdict, Comments: []string{"checked"}})
			if err != nil {
				t.Fatal(err)
			}
			if got.Status != tc.wantStatus || got.BlockedReason != tc.wantBlocked || got.Progress.Step != tc.wantStep || got.Progress.ActiveTool != "" {
				t.Fatalf("verdict %s: task=%+v progress=%+v", tc.verdict, got, got.Progress)
			}
			if row := workerRow(t, m, worker.ID); row.Step != "" {
				t.Fatalf("verdict %s: worker row kept stale step %q", tc.verdict, row.Step)
			}
		})
	}
}

func TestBlockAndFailClearActiveProgress(t *testing.T) {
	ctx := t.Context()
	m, _, task := streamingTask(t)
	if _, err := m.BlockTask(ctx, task.ID, task.Attempt, task.WorkerInstance, "operator_required"); err != nil {
		t.Fatal(err)
	}
	blocked, _ := m.Task(task.ID)
	if blocked.Status != TaskBlocked || blocked.Progress.Step != "Blocked" || blocked.Progress.ActiveTool != "" {
		t.Fatalf("blocked progress = %+v", blocked.Progress)
	}
	m2, _, task2 := streamingTask(t)
	failed, err := m2.FailTask(ctx, task2.ID, task2.Attempt, task2.WorkerInstance, "boom")
	if err != nil {
		t.Fatal(err)
	}
	if failed.Status != TaskFailed || failed.Progress.Step != "Failed" || failed.Progress.ActiveTool != "" {
		t.Fatalf("failed progress = %+v", failed.Progress)
	}
}
