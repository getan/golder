package manager

import (
	"fmt"
	"sort"
	"strings"
)

// SwarmPlan is the live overview structure shown in the Overview panel.
// It is always derived from task and worker records, never persisted or
// authored manually.
type SwarmPlan struct {
	Goal    SwarmPlanGoal     `json:"goal,omitempty"`
	Tasks   map[string]string `json:"tasks,omitempty"`
	Threads []SwarmPlanThread `json:"threads,omitempty"`
}

type SwarmPlanGoal struct {
	Title string `json:"title,omitempty"`
	Line  string `json:"line,omitempty"`
}

type SwarmPlanThread struct {
	ID    string   `json:"id,omitempty"`
	Title string   `json:"title,omitempty"`
	Goal  string   `json:"goal,omitempty"`
	Tasks []string `json:"tasks,omitempty"`
}

// Configured reports whether a plan has any coordinator-authored content.
func (p SwarmPlan) Configured() bool {
	return strings.TrimSpace(p.Goal.Title) != "" || strings.TrimSpace(p.Goal.Line) != "" ||
		len(p.Tasks) > 0 || len(p.Threads) > 0
}

// PlanStatus is the current task focus derived from authoritative task state.
// It is never persisted and has no manual-plan freshness state.
type PlanStatus struct {
	Source            string     `json:"source,omitempty"`
	CurrentTaskID     string     `json:"currentTaskId,omitempty"`
	CurrentTaskStatus TaskStatus `json:"currentTaskStatus,omitempty"`
	CurrentGoal       string     `json:"currentGoal,omitempty"`
}

// PlanStatusFor derives the current focus only from authoritative task records.
func PlanStatusFor(tasks []Task) PlanStatus {
	status := PlanStatus{Source: "none"}
	if task, ok := currentPlanTask(tasks); ok {
		status.CurrentTaskID = task.ID
		status.CurrentTaskStatus = task.Status
		status.CurrentGoal = task.Goal
		status.Source = "live"
	}
	return status
}

func isOrphanQueuedTask(task Task) bool {
	return task.Status == TaskQueued && (task.Assignee == "" || task.Attempt == 0)
}

func currentPlanTask(tasks []Task) (Task, bool) {
	// Focus follows the most recently updated task, not the newest still-open
	// one. An older blocked task must not reclaim the overview after a newer
	// task finishes; once work starts, its goal stays current through done
	// until another task is newer.
	var latest Task
	var hasLatest bool
	for _, task := range tasks {
		if isOrphanQueuedTask(task) {
			continue
		}
		// Cleanup may stamp an old orphan task with a fresh UpdatedAt when it
		// transitions it to dismissed; dismissed work is history, never focus.
		if task.Status == TaskDismissed {
			continue
		}
		if !hasLatest || planTaskMoreRecent(task, latest) {
			latest, hasLatest = task, true
		}
	}
	return latest, hasLatest
}

// scheduledOriginTaskID extracts the originating task id embedded in a
// scheduled follow-up's goal. It is the only durable lineage link available to
// automatically group live tasks into threads.
func scheduledOriginTaskID(goal string) string {
	const prefix = "[Swarm scheduled task "
	const marker = "originating task "
	if !strings.HasPrefix(goal, prefix) {
		return ""
	}
	first := goal
	if end := strings.IndexByte(first, '\n'); end >= 0 {
		first = first[:end]
	}
	index := strings.Index(first, marker)
	if index < 0 {
		return ""
	}
	rest := first[index+len(marker):]
	if end := strings.IndexByte(rest, ']'); end >= 0 {
		rest = rest[:end]
	}
	return strings.TrimSpace(rest)
}

func taskThreadRoot(taskID string, origins map[string]string) string {
	seen := map[string]bool{taskID: true}
	root := taskID
	for {
		origin := origins[root]
		if origin == "" || seen[origin] {
			return root
		}
		seen[origin] = true
		root = origin
	}
}

// DeriveLivePlan produces the auto-updated Plan and Threads shown in Overview.
// It is a pure projection of task records and worker names; no agent tool call
// can lag behind the actual work.
func DeriveLivePlan(status PlanStatus, tasks []Task, workers []Worker) SwarmPlan {
	plan := SwarmPlan{}
	if goal := strings.TrimSpace(status.CurrentGoal); goal != "" {
		plan.Goal = SwarmPlanGoal{
			Title: Brief(goal, 120),
			Line:  "Live from current task " + Brief(status.CurrentTaskID, 60),
		}
	}
	workerNames := make(map[string]string, len(workers))
	for _, worker := range workers {
		if worker.ID != "" && strings.TrimSpace(worker.Name) != "" {
			workerNames[worker.ID] = worker.Name
		}
	}
	eligible := make([]Task, 0, len(tasks))
	for _, task := range tasks {
		if !isOrphanQueuedTask(task) {
			eligible = append(eligible, task)
		}
	}
	if len(eligible) == 0 {
		return plan
	}
	newest := append([]Task(nil), eligible...)
	sort.Slice(newest, func(i, j int) bool {
		if !newest[i].CreatedAt.Equal(newest[j].CreatedAt) {
			return newest[i].CreatedAt.After(newest[j].CreatedAt)
		}
		return newest[i].ID > newest[j].ID
	})
	plan.Tasks = make(map[string]string, min(64, len(newest)))
	for i, task := range newest {
		if i >= 64 {
			break
		}
		name := strings.TrimSpace(task.WorkerName)
		if name == "" {
			name = workerNames[task.Assignee]
		}
		desc := Brief(task.Goal, 200)
		if name != "" {
			desc = name + " · " + desc
		}
		plan.Tasks[Brief(task.ID, 80)] = Brief(desc, 400)
	}
	origins := make(map[string]string)
	for _, task := range eligible {
		if origin := scheduledOriginTaskID(task.Goal); origin != "" {
			origins[task.ID] = origin
		}
	}
	groups := make(map[string][]Task)
	for _, task := range eligible {
		root := taskThreadRoot(task.ID, origins)
		groups[root] = append(groups[root], task)
	}
	roots := make([]string, 0, len(groups))
	rootTasks := make(map[string]Task, len(groups))
	for root, group := range groups {
		sort.Slice(group, func(i, j int) bool {
			if !group[i].CreatedAt.Equal(group[j].CreatedAt) {
				return group[i].CreatedAt.Before(group[j].CreatedAt)
			}
			return group[i].ID < group[j].ID
		})
		groups[root] = group
		for _, task := range group {
			if task.ID == root {
				rootTasks[root] = task
				break
			}
		}
		if len(group) < 2 {
			continue // single-task roots are already covered by Plan/Tasks
		}
		roots = append(roots, root)
	}
	sort.Slice(roots, func(i, j int) bool {
		gi, gj := groups[roots[i]], groups[roots[j]]
		li, lj := gi[len(gi)-1], gj[len(gj)-1]
		if !li.UpdatedAt.Equal(lj.UpdatedAt) {
			return li.UpdatedAt.After(lj.UpdatedAt)
		}
		return roots[i] < roots[j]
	})
	for _, root := range roots {
		if len(plan.Threads) >= 12 {
			break
		}
		group := groups[root]
		done := 0
		ids := make([]string, 0, len(group))
		for _, task := range group {
			if task.Status == TaskDone {
				done++
			}
			ids = append(ids, Brief(task.ID, 80))
		}
		title := "Task chain " + Brief(root, 80)
		if rootTask, ok := rootTasks[root]; ok {
			title = Brief(rootTask.Goal, 120)
		}
		plan.Threads = append(plan.Threads, SwarmPlanThread{
			ID:    fmt.Sprintf("t%d", len(plan.Threads)+1),
			Title: title,
			Goal:  fmt.Sprintf("%d task(s) · %d done", len(group), done),
			Tasks: ids,
		})
	}
	return plan
}

func planTaskMoreRecent(a, b Task) bool {
	if !a.UpdatedAt.Equal(b.UpdatedAt) {
		return a.UpdatedAt.After(b.UpdatedAt)
	}
	if !a.CreatedAt.Equal(b.CreatedAt) {
		return a.CreatedAt.After(b.CreatedAt)
	}
	return a.ID > b.ID
}
