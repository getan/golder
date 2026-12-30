package manager

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// SwarmPlan is coordinator-authored structure shown in the Overview panel.
// It never replaces task state: status always comes from Task records.
type SwarmPlan struct {
	Goal    SwarmPlanGoal     `json:"goal,omitempty"`
	Tasks   map[string]string `json:"tasks,omitempty"`
	Threads []SwarmPlanThread `json:"threads,omitempty"`
	// UpdatedAt is set by PlanStore when the coordinator publishes a plan. It
	// is authoritative for staleness relative to Task.CreatedAt; callers
	// cannot supply it through plan_set.
	UpdatedAt time.Time `json:"updatedAt,omitempty"`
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

type PlanStore struct {
	mu       sync.RWMutex
	path     string
	plan     SwarmPlan
	restored bool
}

func OpenPlanStore(path string) (*PlanStore, error) {
	p := &PlanStore{path: path}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return p, nil
	}
	if err != nil {
		return nil, err
	}
	if len(data) > 0 {
		if err := json.Unmarshal(data, &p.plan); err != nil {
			return nil, fmt.Errorf("manager: invalid plan: %w", err)
		}
		if p.plan.Configured() {
			p.restored = true
			if p.plan.UpdatedAt.IsZero() {
				if info, statErr := os.Stat(path); statErr == nil && !info.ModTime().IsZero() {
					p.plan.UpdatedAt = info.ModTime().UTC()
				}
			}
		}
	}
	return p, nil
}

// Configured reports whether a plan has any coordinator-authored content.
func (p SwarmPlan) Configured() bool {
	return strings.TrimSpace(p.Goal.Title) != "" || strings.TrimSpace(p.Goal.Line) != "" ||
		len(p.Tasks) > 0 || len(p.Threads) > 0
}

// PlanStatus is a live projection over the persisted plan and current tasks.
// It is never persisted; a manual plan can be fresh, stale, or restored while
// the task/worker data beside it continues to update from authoritative state.
type PlanStatus struct {
	Set               bool       `json:"set"`
	Restored          bool       `json:"restored,omitempty"`
	UpdatedAt         time.Time  `json:"updatedAt,omitempty"`
	Stale             bool       `json:"stale,omitempty"`
	NewerTasks        int        `json:"newerTasks,omitempty"`
	Source            string     `json:"source,omitempty"`
	CurrentTaskID     string     `json:"currentTaskId,omitempty"`
	CurrentTaskStatus TaskStatus `json:"currentTaskStatus,omitempty"`
	CurrentGoal       string     `json:"currentGoal,omitempty"`
}

// PlanStatusFor derives freshness and the current focus from authoritative
// task records. A newer task (CreatedAt after the plan update) marks the manual
// plan stale; the current focus still comes from live tasks so an old plan is
// never silently presented as the current task goal.
func PlanStatusFor(plan SwarmPlan, restored bool, tasks []Task) PlanStatus {
	status := PlanStatus{Set: plan.Configured(), UpdatedAt: plan.UpdatedAt}
	if !status.Set {
		status.UpdatedAt = time.Time{}
		status.Restored = false
	} else {
		status.Restored = restored
		if !plan.UpdatedAt.IsZero() {
			for _, task := range tasks {
				if task.CreatedAt.After(plan.UpdatedAt) {
					status.NewerTasks++
				}
			}
			status.Stale = status.NewerTasks > 0
		}
	}
	if task, ok := currentPlanTask(tasks); ok {
		status.CurrentTaskID = task.ID
		status.CurrentTaskStatus = task.Status
		status.CurrentGoal = task.Goal
	}
	switch {
	case status.Set && !status.Stale:
		status.Source = "manual"
	case hasLivePlanTasks(tasks):
		status.Source = "live"
	default:
		status.Source = "none"
	}
	return status
}

func isOrphanQueuedTask(task Task) bool {
	return task.Status == TaskQueued && (task.Assignee == "" || task.Attempt == 0)
}

func hasLivePlanTasks(tasks []Task) bool {
	for _, task := range tasks {
		if !isOrphanQueuedTask(task) {
			return true
		}
	}
	return false
}

func currentPlanTask(tasks []Task) (Task, bool) {
	var active, latest Task
	var hasActive, hasLatest bool
	for _, task := range tasks {
		if isOrphanQueuedTask(task) {
			continue
		}
		if isOpenPlanTask(task.Status) {
			if !hasActive || planTaskMoreRecent(task, active) {
				active, hasActive = task, true
			}
		}
		if !hasLatest || planTaskMoreRecent(task, latest) {
			latest, hasLatest = task, true
		}
	}
	if hasActive {
		return active, true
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

// DeriveLivePlan produces the auto-updated Plan and Threads shown when no
// fresh manual plan exists (or the manual plan is stale). It is a pure
// projection of task records and worker names; no agent tool call can lag
// behind the actual work.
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

func isOpenPlanTask(status TaskStatus) bool {
	switch status {
	case TaskQueued, TaskDispatching, TaskRunning, TaskBlocked, TaskReview, TaskChangesRequested:
		return true
	}
	return false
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

// ParseSwarmPlan decodes and validates coordinator plan input without changing
// the persisted plan. This lets mutations such as spawn/assign reject an
// invalid plan before creating workers or tasks.
func ParseSwarmPlan(raw []byte) (SwarmPlan, error) {
	var plan SwarmPlan
	if err := json.Unmarshal(raw, &plan); err != nil {
		return SwarmPlan{}, fmt.Errorf("invalid plan JSON: %w", err)
	}
	clean, err := validateSwarmPlan(plan)
	if err != nil {
		return SwarmPlan{}, err
	}
	return clean, nil
}

func validateSwarmPlan(plan SwarmPlan) (SwarmPlan, error) {
	clean := SwarmPlan{Goal: SwarmPlanGoal{
		Title: Brief(plan.Goal.Title, 120),
		Line:  Brief(plan.Goal.Line, 400),
	}}
	if len(plan.Tasks) > 64 {
		return clean, errors.New("manager: plan has too many tasks")
	}
	if len(plan.Tasks) > 0 {
		clean.Tasks = make(map[string]string, len(plan.Tasks))
		for key, value := range plan.Tasks {
			key = Brief(key, 80)
			if key == "" {
				continue
			}
			clean.Tasks[key] = Brief(value, 400)
		}
	}
	if len(plan.Threads) > 12 {
		return clean, errors.New("manager: plan has too many threads")
	}
	for i, thread := range plan.Threads {
		id := Brief(thread.ID, 40)
		if id == "" {
			id = "t" + strconv.Itoa(i+1)
		}
		if len(thread.Tasks) > 24 {
			return clean, errors.New("manager: plan thread has too many tasks")
		}
		tasks := make([]string, 0, len(thread.Tasks))
		for _, task := range thread.Tasks {
			if task = Brief(task, 80); task != "" {
				tasks = append(tasks, task)
			}
		}
		clean.Threads = append(clean.Threads, SwarmPlanThread{
			ID: id, Title: Brief(thread.Title, 120), Goal: Brief(thread.Goal, 400),
			Tasks: tasks,
		})
	}
	return clean, nil
}

func (p *PlanStore) get() SwarmPlan {
	p.mu.RLock()
	defer p.mu.RUnlock()
	out := p.plan
	if out.Tasks != nil {
		out.Tasks = make(map[string]string, len(p.plan.Tasks))
		for k, v := range p.plan.Tasks {
			out.Tasks[k] = v
		}
	}
	out.Threads = make([]SwarmPlanThread, len(p.plan.Threads))
	for i, thread := range p.plan.Threads {
		thread.Tasks = append([]string(nil), thread.Tasks...)
		out.Threads[i] = thread
	}
	return out
}

func (p *PlanStore) set(plan SwarmPlan) error {
	clean, err := validateSwarmPlan(plan)
	if err != nil {
		return err
	}
	clean.UpdatedAt = time.Now().UTC()
	p.mu.Lock()
	defer p.mu.Unlock()
	if err := writeJSONAtomic(p.path, clean); err != nil {
		return err
	}
	p.plan = clean
	p.restored = false
	return nil
}

func (p *PlanStore) clear() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if err := os.Remove(p.path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	p.plan = SwarmPlan{}
	p.restored = false
	return nil
}

func (p *PlanStore) wasRestored() bool {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.restored
}
