package manager

import (
	"testing"
	"time"

	"github.com/getan/golder/internal/agentcore"
)

func TestTaskUsageAggregatesAttemptsWithoutReplayDuplicates(t *testing.T) {
	task := Task{ID: "t", Assignee: "a", Status: TaskRunning}
	first := agentcore.TokenTotals{InputTokens: 100, OutputTokens: 10, Responses: 1}
	second := agentcore.TokenTotals{InputTokens: 150, OutputTokens: 20, Responses: 2, MissingResponses: 1}
	for _, usage := range []agentcore.TokenTotals{first, first, second, first, second} {
		task.accumulateUsage(usage)
		task.Progress.Merge(TaskProgress{Usage: usage})
	}
	if got := task.UsageByWorker["a"]; got != second {
		t.Fatalf("attempt usage = %+v", got)
	}
	task.Assignee = "b"
	task.Progress = TaskProgress{}
	third := agentcore.TokenTotals{InputTokens: 20, OutputTokens: 3, Responses: 1}
	task.accumulateUsage(third)
	task.Progress.Merge(TaskProgress{Usage: third})
	view := ProjectView([]Worker{{ID: "a", Name: "a"}, {ID: "b", Name: "b"}}, []Task{task}, time.Now())
	if view.TotalUsage.InputTokens != 170 || view.TotalUsage.OutputTokens != 23 || view.TotalUsage.MissingResponses != 1 {
		t.Fatalf("workspace total = %+v", view.TotalUsage)
	}
	for _, worker := range view.Workers {
		if worker.ID == "a" && worker.TotalUsage != second || worker.ID == "b" && worker.TotalUsage != third {
			t.Fatalf("worker usage = %+v", worker)
		}
	}
	copy := cloneTask(task)
	copy.UsageByWorker["a"] = agentcore.TokenTotals{}
	if task.UsageByWorker["a"] != second {
		t.Fatal("task snapshot aliases the usage map")
	}
}

func TestProjectViewPrefersCurrentAttemptToOldFailure(t *testing.T) {
	now := time.Now()
	view := ProjectView([]Worker{{ID: "w", Name: "w", Status: WorkerBusy}}, []Task{
		{ID: "old", Assignee: "w", Status: TaskFailed, UpdatedAt: now.Add(-time.Minute)},
		{ID: "current", Assignee: "w", Status: TaskRunning, UpdatedAt: now},
	}, now)
	if got := view.Workers[0]; got.TaskID != "current" || got.TaskStatus != TaskRunning {
		t.Fatalf("worker shows historical task: %+v", got)
	}
	view = ProjectView([]Worker{{ID: "w", Name: "w", Status: WorkerIdle}}, []Task{
		{ID: "old", Assignee: "w", Status: TaskFailed, UpdatedAt: now.Add(-time.Minute)},
		{ID: "review", Assignee: "w", Status: TaskReview, UpdatedAt: now},
	}, now)
	if got := view.Workers[0]; got.TaskID != "review" || got.TaskStatus != TaskReview {
		t.Fatalf("pending review hidden by historical failure: %+v", got)
	}
}
