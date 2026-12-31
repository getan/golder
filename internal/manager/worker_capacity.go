package manager

// WorkerCountsTowardLimit reports whether a worker should consume one of the
// configured worker slots. Terminal records do not, and an unknown worker is
// excluded only when liveness has been positively confirmed as process exit.
// Inconclusive probes stay counted conservatively so the limit cannot be
// overcommitted.
func WorkerCountsTowardLimit(worker Worker) bool {
	switch worker.Status {
	case WorkerStopped, WorkerFailed, WorkerDestroyed:
		return false
	case WorkerUnknown:
		return worker.Reason != WorkerReasonProcessExited && worker.Reason != WorkerReasonPaneMissing
	default:
		return true
	}
}

// WorkerHasActiveTask reports whether tasks still reference this worker as a
// live or protected attempt. Such workers keep a slot even when their status is
// abnormal so task history and cleanup protection stay visible.
func WorkerHasActiveTask(tasks []Task, workerID string) bool {
	if workerID == "" {
		return false
	}
	for _, task := range tasks {
		if task.Assignee != workerID {
			continue
		}
		switch task.Status {
		case TaskQueued, TaskDispatching, TaskRunning, TaskBlocked, TaskReview, TaskChangesRequested:
			return true
		}
	}
	return false
}
