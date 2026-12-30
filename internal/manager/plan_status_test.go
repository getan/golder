package manager

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestPlanUpdatedAtPersistsRestoredMarkerAndClear(t *testing.T) {
	root := filepath.Join(t.TempDir(), "manager")
	m, err := NewManager(root, newFakeBackend())
	if err != nil {
		t.Fatal(err)
	}
	plan := SwarmPlan{
		Goal:  SwarmPlanGoal{Title: "phase one", Line: "first milestone"},
		Tasks: map[string]string{"task-1": "inspect"},
	}
	if err := m.SetPlan(plan); err != nil {
		t.Fatal(err)
	}
	stored := m.Plan()
	if stored.UpdatedAt.IsZero() {
		t.Fatal("published plan did not get updatedAt")
	}
	status := m.PlanStatus()
	if !status.Set || status.Restored || status.UpdatedAt.IsZero() {
		t.Fatalf("fresh plan status = %+v", status)
	}
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}

	reopened, err := NewManager(root, newFakeBackend())
	if err != nil {
		t.Fatal(err)
	}
	restored := reopened.Plan()
	if restored.Goal.Title != plan.Goal.Title || restored.UpdatedAt.IsZero() {
		t.Fatalf("restored plan = %+v", restored)
	}
	if status := reopened.PlanStatus(); !status.Set || !status.Restored || status.Stale {
		t.Fatalf("restored plan status = %+v", status)
	}
	if err := reopened.SetPlan(restored); err != nil {
		t.Fatal(err)
	}
	if status := reopened.PlanStatus(); status.Restored {
		t.Fatalf("plan_set did not clear restored marker: %+v", status)
	}
	if err := reopened.ClearPlan(); err != nil {
		t.Fatal(err)
	}
	if reopened.Plan().Configured() {
		t.Fatalf("plan stayed configured after clear: %+v", reopened.Plan())
	}
	if status := reopened.PlanStatus(); status.Set || status.Restored {
		t.Fatalf("cleared plan status = %+v", status)
	}
	if _, err := os.Stat(filepath.Join(root, "plan.json")); !os.IsNotExist(err) {
		t.Fatalf("cleared plan.json still exists: %v", err)
	}
	if err := reopened.Close(); err != nil {
		t.Fatal(err)
	}

	afterClear, err := NewManager(root, newFakeBackend())
	if err != nil {
		t.Fatal(err)
	}
	defer afterClear.Close()
	if status := afterClear.PlanStatus(); status.Set || status.Restored {
		t.Fatalf("reopened cleared plan status = %+v", status)
	}
}

func TestOpenLegacyPlanUsesFileModTimeAndMarksRestored(t *testing.T) {
	path := filepath.Join(t.TempDir(), "plan.json")
	raw := []byte(`{"goal":{"title":"Legacy plan"},"tasks":{"t1":"old work"}}`)
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	store, err := OpenPlanStore(path)
	if err != nil {
		t.Fatal(err)
	}
	plan := store.get()
	if plan.Goal.Title != "Legacy plan" || plan.UpdatedAt.IsZero() || !store.wasRestored() {
		t.Fatalf("legacy plan = %+v restored=%v", plan, store.wasRestored())
	}
}

func TestPlanStatusForStalenessAndCurrentFocus(t *testing.T) {
	base := time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC)
	plan := SwarmPlan{Goal: SwarmPlanGoal{Title: "old phase"}, UpdatedAt: base}
	tasks := []Task{
		{ID: "old-done", Goal: "old", Status: TaskDone, CreatedAt: base.Add(-time.Hour), UpdatedAt: base.Add(-time.Hour)},
		{ID: "running", Goal: "current implementation", Status: TaskRunning, CreatedAt: base.Add(time.Hour), UpdatedAt: base.Add(2 * time.Hour)},
		{ID: "review", Goal: "awaiting review", Status: TaskReview, CreatedAt: base.Add(30 * time.Minute), UpdatedAt: base.Add(3 * time.Hour)},
		{ID: "newer-done", Goal: "later done", Status: TaskDone, CreatedAt: base.Add(4 * time.Hour), UpdatedAt: base.Add(4 * time.Hour)},
	}
	status := PlanStatusFor(plan, true, tasks)
	if !status.Set || !status.Restored || !status.Stale || status.NewerTasks != 3 {
		t.Fatalf("stale status = %+v", status)
	}
	if status.CurrentTaskID != "review" || status.CurrentTaskStatus != TaskReview || status.CurrentGoal != "awaiting review" {
		t.Fatalf("current focus = %+v", status)
	}
	fresh := PlanStatusFor(SwarmPlan{Goal: plan.Goal, UpdatedAt: base.Add(5 * time.Hour)}, false, tasks)
	if !fresh.Set || fresh.Restored || fresh.Stale || fresh.NewerTasks != 0 {
		t.Fatalf("fresh status = %+v", fresh)
	}
	noPlan := PlanStatusFor(SwarmPlan{}, false, tasks)
	if noPlan.Set || noPlan.Stale || noPlan.CurrentTaskID != "review" {
		t.Fatalf("no-plan status = %+v", noPlan)
	}
	onlyDone := PlanStatusFor(SwarmPlan{}, false, []Task{tasks[0], tasks[3]})
	if onlyDone.CurrentTaskID != "newer-done" {
		t.Fatalf("latest task fallback = %+v", onlyDone)
	}
}

func TestParseSwarmPlanRejectsInvalidBeforeMutation(t *testing.T) {
	if _, err := ParseSwarmPlan([]byte(`{not-json`)); err == nil {
		t.Fatal("invalid JSON plan accepted")
	}
	threads := make([]SwarmPlanThread, 0, 13)
	for i := 0; i < 13; i++ {
		threads = append(threads, SwarmPlanThread{Title: "t"})
	}
	raw, _ := json.Marshal(SwarmPlan{Threads: threads})
	if _, err := ParseSwarmPlan(raw); err == nil {
		t.Fatal("oversized plan accepted")
	}
}
