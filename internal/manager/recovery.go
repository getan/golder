package manager

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"time"

	"github.com/getan/golder/internal/permissions"
)

const taskLeaseTTL = 2 * time.Hour

func canonicalRepo(path string) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	return permissions.Canonical(abs), nil
}

// The task log is authoritative for leases, so the state of a task and its
// reservation cannot get out of sync after a crash between two file writes.
func (m *Manager) restoreLeases() error {
	now := time.Now().UTC()
	for _, task := range m.tasks.List() {
		if task.WriteScope.LeaseID == "" || task.Status == TaskDone || task.Status == TaskFailed {
			continue
		}
		// Old records had a lease id but no deadline. They never get a fresh
		// two hours on every manager restart.
		if !task.CleanupPending && task.WriteScope.LeaseExpiresAt.IsZero() {
			task.WriteScope.LeaseExpiresAt = task.UpdatedAt.Add(taskLeaseTTL)
			if _, err := m.tasks.Append(EventTaskProgress, task); err != nil {
				return err
			}
		}
		if !task.CleanupPending && !now.Before(task.WriteScope.LeaseExpiresAt) {
			if err := m.expireLeaseLocked(task); err != nil {
				return err
			}
			continue
		}
		repo, err := canonicalRepo(task.WriteScope.Repo)
		if err != nil {
			return err
		}
		m.leases.leases[task.WriteScope.LeaseID] = Lease{ID: task.WriteScope.LeaseID, Repo: repo,
			TaskID: task.ID, WorkerID: task.Assignee, WorkerInstance: task.WorkerInstance,
			CreatedAt: task.UpdatedAt, ExpiresAt: task.WriteScope.LeaseExpiresAt, CleanupHold: task.CleanupPending}
	}
	return nil
}

// repairLegacyDispatchFailures cleans records written by the older manager,
// which mutated task/worker state before discovering that a discovered pane had
// no GWP endpoint. No request could have reached a worker in that case, so the
// rollback is definitive rather than an uncertain-dispatch retry.
func (m *Manager) repairLegacyDispatchFailures() error {
	for _, task := range m.tasks.List() {
		if task.Status != TaskBlocked || task.BlockedReason != "dispatch_unknown" || task.Attempt != 1 || task.Assignee == "" {
			continue
		}
		worker, ok := m.registry.Get(task.Assignee)
		if !ok || worker.GWPSocket != "" || worker.GWPTokenFile != "" {
			continue
		}
		if task.WriteScope.LeaseID != "" {
			m.leases.Release(task.WriteScope.LeaseID)
		}
		task.Assignee, task.WorkerInstance, task.SessionID, task.RunID = "", "", "", ""
		task.Attempt = 0
		task.Status, task.BlockedReason = TaskQueued, ""
		task.Progress = TaskProgress{}
		task.WorkerCursors, task.ReplayGap, task.PathGrants = nil, false, nil
		task.WriteScope.LeaseID, task.WriteScope.LeaseExpiresAt = "", time.Time{}
		if _, err := m.appendTaskLocked(EventTaskDispatchRejected, task); err != nil {
			return err
		}
		if worker.Status == WorkerBusy {
			if err := m.registry.setStatus(context.Background(), worker.ID, WorkerReady); err != nil {
				return err
			}
		}
	}
	return nil
}

// pruneLegacyDiscoveredWorkers removes records created by the old discovery
// path. They have no control endpoint and can never accept a task. Historical
// done/failed tasks keep their assignee for audit; active tasks are requeued or
// blocked before the registry entry is forgotten.
func (m *Manager) pruneLegacyDiscoveredWorkers() error {
	for _, worker := range m.registry.List() {
		if worker.GWPSocket != "" && worker.GWPTokenFile != "" {
			continue
		}
		for _, task := range m.tasks.List() {
			if task.Assignee != worker.ID {
				continue
			}
			if task.CleanupPending {
				continue
			}
			switch {
			case task.Status == TaskQueued || task.Status == TaskBlocked && task.BlockedReason == "dispatch_unknown":
				if task.WriteScope.LeaseID != "" {
					m.leases.Release(task.WriteScope.LeaseID)
				}
				task.Assignee, task.WorkerInstance, task.SessionID, task.RunID = "", "", "", ""
				task.Attempt = 0
				task.Status, task.BlockedReason = TaskQueued, ""
				task.Progress = TaskProgress{}
				task.WorkerCursors, task.ReplayGap, task.PathGrants = nil, false, nil
				task.WriteScope.LeaseID, task.WriteScope.LeaseExpiresAt = "", time.Time{}
				if _, err := m.appendTaskLocked(EventTaskProgress, task); err != nil {
					return err
				}
			case task.Status == TaskDispatching || task.Status == TaskRunning || task.Status == TaskReview || task.Status == TaskChangesRequested || task.Status == TaskBlocked:
				if task.WriteScope.LeaseID != "" {
					m.leases.Release(task.WriteScope.LeaseID)
				}
				task.Status, task.BlockedReason = TaskBlocked, "worker_stopped"
				task.WriteScope.LeaseID, task.WriteScope.LeaseExpiresAt = "", time.Time{}
				if _, err := m.appendTaskLocked(EventTaskBlocked, task); err != nil {
					return err
				}
			}
		}
		if err := m.registry.Remove(context.Background(), worker.ID); err != nil {
			return err
		}
	}
	return nil
}

func (m *Manager) expireLeaseLocked(task Task) error {
	id := task.WriteScope.LeaseID
	task.WriteScope.LeaseID = ""
	task.WriteScope.LeaseExpiresAt = time.Time{}
	task.Status, task.BlockedReason = TaskBlocked, "lease_expired"
	if _, err := m.appendTaskLocked(EventTaskBlocked, task); err != nil {
		return err
	}
	m.leases.Release(id)
	return nil
}

func (m *Manager) sweepLeasesLocked(now time.Time) error {
	for _, task := range m.tasks.List() {
		if !task.CleanupPending && task.Status != TaskDone && task.Status != TaskFailed && task.WriteScope.LeaseID != "" &&
			!task.WriteScope.LeaseExpiresAt.IsZero() && !now.Before(task.WriteScope.LeaseExpiresAt) {
			if err := m.expireLeaseLocked(task); err != nil {
				return err
			}
			continue
		}
		changed := false
		for i := range task.Questions {
			q := &task.Questions[i]
			if q.Status == "open" && !q.ExpiresAt.IsZero() && !now.Before(q.ExpiresAt) {
				q.Status, q.UpdatedAt = "expired", now
				changed = true
			}
		}
		if changed {
			m.unblockQuestionLocked(&task)
			if _, err := m.appendTaskLocked(EventTaskProgress, task); err != nil {
				return err
			}
		}
	}
	return nil
}

func (m *Manager) reserveLocked(task *Task, worker Worker) error {
	if task.WriteScope.Mode != "write" {
		return nil
	}
	if len(worker.Capabilities) != 0 && !slices.Contains(worker.Capabilities, "write") {
		return errors.New("manager: worker template does not permit writing")
	}
	if task.WriteScope.Repo == "" {
		return errors.New("manager: write task requires a repository")
	}
	if !permissions.InsideResolved(task.WriteScope.Repo, worker.Project) {
		return fmt.Errorf("manager: worker project is outside the task repository")
	}
	lease, err := m.leases.acquire(task.WriteScope.Repo, task.ID, worker.ID, worker.WorkerInstance, taskLeaseTTL)
	if err != nil {
		return err
	}
	task.WriteScope.LeaseID, task.WriteScope.LeaseExpiresAt = lease.ID, lease.ExpiresAt
	return nil
}

func (m *Manager) markUnreachable(ctx context.Context, worker Worker) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return nil
	}
	current, ok := m.registry.Get(worker.ID)
	if !ok || current.WorkerInstance != worker.WorkerInstance || current.Status == WorkerStopped {
		return nil
	}
	if current.Status != WorkerUnknown && time.Since(current.LastSeenAt) < 10*time.Second {
		return nil
	}
	if err := m.registry.setStatus(ctx, current.ID, WorkerUnknown); err != nil {
		return err
	}
	for _, task := range m.activeWorkerTasksLocked(current.ID) {
		if task.Status == TaskDispatching || task.Status == TaskRunning || task.Status == TaskBlocked && task.BlockedReason == "dispatch_unknown" {
			task.Status, task.BlockedReason = TaskBlocked, "worker_unreachable"
			// Keep the lease until the worker's execution deadline: a lost
			// connection is not proof the writer has stopped.
			if _, err := m.appendTaskLocked(EventTaskBlocked, task); err != nil {
				return err
			}
		}
	}
	return nil
}
