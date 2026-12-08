package manager

import (
	"testing"
	"time"
)

func TestRecommendationIsAdvisoryAndFencedByQuestion(t *testing.T) {
	ctx := t.Context()
	m, err := NewManager(t.TempDir(), newFakeBackend())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = m.Close() })
	w, err := m.CreateWorker(ctx, CreateWorkerRequest{Name: "reviewer", Project: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	task, err := m.CreateTask(ctx, CreateTaskRequest{Goal: "check the test report"})
	if err != nil {
		t.Fatal(err)
	}
	task, err = m.AssignTask(ctx, task.ID, w.ID)
	if err != nil {
		t.Fatal(err)
	}
	ask := func(id string) {
		t.Helper()
		if _, err := m.WorkerQuestion(ctx, QuestionRequest{ID: id, TaskID: task.ID, Attempt: task.Attempt, WorkerInstance: w.WorkerInstance, Body: "Which case?", Blocking: true}); err != nil {
			t.Fatal(err)
		}
	}
	ask("first")
	input, ok := m.ReviewInput(task.ID, true)
	if !ok || input.Goal != "" || input.Question != "" || input.QuestionID != "first" {
		t.Fatalf("unexpected metadata projection: %+v", input)
	}
	if err := m.RecordRecommendation(input, "Review the failure cases."); err != nil {
		t.Fatal(err)
	}
	got, _ := m.Task(task.ID)
	if got.Status != TaskBlocked || got.Review.Verdict != "" || got.Recommendation == "" {
		t.Fatalf("recommendation changed task state: %+v", got)
	}
	if got.RecommendedState != TaskStateKey(got) {
		t.Fatalf("recommendation state = %q, want %q", got.RecommendedState, TaskStateKey(got))
	}
	if view := m.View(time.Now()); len(view.Workers) != 1 || view.Workers[0].Recommendation == "" {
		t.Fatalf("current recommendation is not visible: %+v", view)
	}
	if _, err := m.AnswerQuestion(ctx, AnswerRequest{TaskID: task.ID, QuestionID: "first", Answer: "failure cases"}); err != nil {
		t.Fatal(err)
	}
	ask("second")
	if err := m.RecordRecommendation(input, "stale result"); err == nil {
		t.Fatal("recommendation for the prior question was accepted")
	}
	if view := m.View(time.Now()); len(view.Workers) != 1 || view.Workers[0].Recommendation != "" {
		t.Fatalf("stale recommendation is still visible: %+v", view)
	}
}
