package manager

import (
	"context"
	"strings"
	"time"
)

type coordinatorRunKey struct{}

// WithCoordinatorRun marks the context of one coordinator run/turn. The first
// task created under the same token opens a new big task; later tasks in the
// same run inherit it. The token is opaque and scoped to one Manager instance.
func WithCoordinatorRun(ctx context.Context, run string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	run = strings.TrimSpace(run)
	if run == "" {
		return ctx
	}
	return context.WithValue(ctx, coordinatorRunKey{}, run)
}

func coordinatorRunFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	run, _ := ctx.Value(coordinatorRunKey{}).(string)
	return strings.TrimSpace(run)
}

type bigTaskRef struct {
	ID   string
	Goal string
}

func taskOrigins(tasks []Task) map[string]string {
	origins := make(map[string]string)
	for _, task := range tasks {
		if origin := scheduledOriginTaskID(task.Goal); origin != "" {
			origins[task.ID] = origin
		}
	}
	return origins
}

// BigTaskIDForTask returns the task's persisted big task, falling back to the
// scheduled chain root for legacy tasks that predate big task ids.
func BigTaskIDForTask(taskID string, tasks []Task) string {
	taskID = strings.TrimSpace(taskID)
	if taskID == "" {
		return ""
	}
	origins := taskOrigins(tasks)
	for _, task := range tasks {
		if task.ID == taskID && strings.TrimSpace(task.BigTaskID) != "" {
			return strings.TrimSpace(task.BigTaskID)
		}
	}
	root := taskThreadRoot(taskID, origins)
	for _, task := range tasks {
		if task.ID == root && strings.TrimSpace(task.BigTaskID) != "" {
			return strings.TrimSpace(task.BigTaskID)
		}
	}
	if root != "" {
		return root
	}
	return taskID
}

// BigTaskGoalForTask returns the full big-task goal, preferring the stable
// snapshot carried by the task and falling back to the chain root's goal.
func BigTaskGoalForTask(taskID string, tasks []Task) string {
	taskID = strings.TrimSpace(taskID)
	if taskID == "" {
		return ""
	}
	origins := taskOrigins(tasks)
	root := taskThreadRoot(taskID, origins)
	var task, rootTask Task
	var haveTask, haveRoot bool
	for _, candidate := range tasks {
		if candidate.ID == taskID {
			task, haveTask = candidate, true
		}
		if root != "" && candidate.ID == root {
			rootTask, haveRoot = candidate, true
		}
	}
	if haveTask && strings.TrimSpace(task.BigTaskGoal) != "" {
		return strings.TrimSpace(task.BigTaskGoal)
	}
	if haveRoot && strings.TrimSpace(rootTask.BigTaskGoal) != "" {
		return strings.TrimSpace(rootTask.BigTaskGoal)
	}
	if haveRoot && strings.TrimSpace(rootTask.Goal) != "" {
		return strings.TrimSpace(rootTask.Goal)
	}
	if haveTask {
		return strings.TrimSpace(task.Goal)
	}
	return ""
}

// assignBigTaskLocked chooses the big task for a newly created task. It must
// run while the Manager lock is held. Scheduled follow-ups take precedence and
// inherit their originating task's big task; otherwise the first task in a
// coordinator run opens a new big task and later tasks in that run share it.
func (m *Manager) assignBigTaskLocked(ctx context.Context, goal string) (string, string) {
	run := coordinatorRunFromContext(ctx)
	if origin := scheduledOriginTaskID(goal); origin != "" {
		tasks := m.tasks.List()
		if id := BigTaskIDForTask(origin, tasks); id != "" {
			bigGoal := BigTaskGoalForTask(origin, tasks)
			if bigGoal == "" {
				bigGoal = goal
			}
			ref := bigTaskRef{ID: id, Goal: bigGoal}
			if run != "" {
				if _, ok := m.bigTasks[run]; !ok {
					m.bigTasks[run] = ref
				}
			}
			return id, bigGoal
		}
	}
	if run != "" {
		if ref, ok := m.bigTasks[run]; ok {
			return ref.ID, ref.Goal
		}
		ref := bigTaskRef{ID: m.nextID("big"), Goal: goal}
		m.bigTasks[run] = ref
		return ref.ID, ref.Goal
	}
	return m.nextID("big"), goal
}

// CoordinatorRunToken returns a unique token for a TUI run/turn. It is used
// only as an in-memory context scope; the persisted identifier is BigTaskID.
func CoordinatorRunToken(prefix string) string {
	prefix = strings.TrimSpace(prefix)
	if prefix == "" {
		prefix = "run"
	}
	return prefix + "-" + time.Now().UTC().Format("20060102T150405.000000000")
}
