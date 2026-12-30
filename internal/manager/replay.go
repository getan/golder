package manager

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

const ReplayLimit = 128

// WorkerEvent is a bounded, ordered projection, not a transcript message.
type WorkerEvent struct {
	Seq    uint64          `json:"seq"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
}

type Subscription struct {
	TaskID         string `json:"taskId"`
	Attempt        int    `json:"attempt"`
	WorkerInstance string `json:"workerInstance"`
	FromSeq        uint64 `json:"fromSeq"`
}

type WorkerReplay struct {
	Subscription
	Events   []WorkerEvent `json:"events"`
	Gap      bool          `json:"gap,omitempty"`
	Running  bool          `json:"running"`
	LastSeq  uint64        `json:"lastSeq"`
	Progress TaskProgress  `json:"progress"`
}

type WorkerHello struct {
	PID      int    `json:"pid"`
	PaneID   string `json:"paneId"`
	Project  string `json:"project"`
	Provider string `json:"provider"`
	Model    string `json:"model"`
	Running  bool   `json:"running"`
	// ProviderReady is the worker's own local configuration check (model
	// resolved, provider known, credential present). It is not a network probe:
	// a gateway outage still surfaces at dispatch time.
	ProviderReady *bool  `json:"providerReady"`
	ProviderIssue string `json:"providerIssue,omitempty"`
}

type replayKey struct{}
type replayCursor struct {
	instance string
	seq      uint64
}

// SyncPending catches up active attempts. One unreachable worker does not
// prevent updates from the other workers.
func (m *Manager) SyncPending(ctx context.Context) (int, error) {
	synced := make(map[string]bool)
	var first error
	for _, task := range m.Tasks() {
		if task.Attempt == 0 || task.Status == TaskDone || task.Status == TaskFailed || task.BlockedReason == "lease_expired" || task.BlockedReason == "worker_stopped" {
			continue
		}
		worker, ok := m.registry.Get(task.Assignee)
		if !ok || worker.GWPSocket == "" || worker.Status == WorkerStopped || worker.WorkerInstance != task.WorkerInstance {
			continue
		}
		if err := m.SyncTask(ctx, task.ID); err != nil {
			if first == nil {
				first = fmt.Errorf("%s: %w", worker.ID, err)
			}
			continue
		}
		synced[worker.ID] = true
	}
	return len(synced), first
}

// SyncTask pulls one coherent replay from the currently registered worker.
// Events from other attempts are never projected, even after a socket reconnect.
func (m *Manager) SyncTask(ctx context.Context, taskID string) error {
	syncer, ok := m.backend.(interface {
		Replay(context.Context, Worker, Subscription) (WorkerReplay, error)
	})
	if !ok {
		return nil
	}
	m.replayMu.Lock()
	defer m.replayMu.Unlock()
	m.mu.Lock()
	err := m.sweepLeasesLocked(time.Now())
	task, exists := m.tasks.Get(taskID)
	m.mu.Unlock()
	if err != nil || !exists || task.Attempt == 0 || task.Status == TaskDone || task.Status == TaskFailed || task.BlockedReason == "lease_expired" || task.BlockedReason == "worker_stopped" {
		return err
	}
	worker, ok := m.registry.Get(task.Assignee)
	if !ok || worker.Status == WorkerStopped || worker.GWPSocket == "" || worker.WorkerInstance != task.WorkerInstance {
		return nil
	}
	sub := Subscription{TaskID: task.ID, Attempt: task.Attempt, WorkerInstance: task.WorkerInstance, FromSeq: task.WorkerCursors[task.WorkerInstance]}
	batch, err := syncer.Replay(ctx, worker, sub)
	if err != nil {
		if ctx.Err() == nil {
			err = errors.Join(err, m.markUnreachable(ctx, worker))
		}
		return err
	}
	if batch.TaskID != sub.TaskID || batch.Attempt != sub.Attempt || batch.WorkerInstance != sub.WorkerInstance {
		return m.markAttemptMissing(ctx, task)
	}
	if batch.LastSeq < sub.FromSeq || len(batch.Events) > ReplayLimit+64 {
		return errors.New("manager: invalid worker replay cursor or size")
	}
	if err := m.noteReachable(ctx, worker, batch.Running); err != nil {
		return err
	}
	next := sub.FromSeq + 1
	for _, event := range batch.Events {
		if event.Seq < next {
			continue
		}
		if (event.Seq != next && !batch.Gap) || event.Seq > batch.LastSeq {
			return errors.New("manager: invalid worker event sequence")
		}
		var identity struct {
			TaskID         string `json:"taskId"`
			Attempt        int    `json:"attempt"`
			WorkerInstance string `json:"workerInstance"`
		}
		if json.Unmarshal(event.Params, &identity) != nil || identity.TaskID != sub.TaskID || identity.Attempt != sub.Attempt || identity.WorkerInstance != sub.WorkerInstance {
			return errors.New("manager: worker replay event identity mismatch")
		}
		eventCtx := context.WithValue(ctx, replayKey{}, replayCursor{sub.WorkerInstance, event.Seq})
		if err := m.HandleWorkerEvent(eventCtx, worker.ID, event.Method, event.Params); err != nil {
			return fmt.Errorf("worker event %d (%s): %w", event.Seq, event.Method, err)
		}
		next = event.Seq + 1
	}
	if batch.Gap {
		m.mu.Lock()
		defer m.mu.Unlock()
		latest, err := m.taskAttemptLocked(task.ID, sub.Attempt, sub.WorkerInstance)
		if err != nil {
			return err
		}
		latest.accumulateUsage(batch.Progress.Usage)
		previousUsage := latest.Progress.Usage
		latest.Progress = batch.Progress
		latest.Progress.Merge(TaskProgress{Usage: previousUsage})
		if latest.Progress.LastProgressAt.IsZero() {
			latest.Progress.LastProgressAt = time.Now().UTC()
		}
		latest.ReplayGap = true
		if batch.Running && (latest.Status == TaskDispatching || latest.BlockedReason == "dispatch_unknown" || latest.BlockedReason == "worker_unreachable") {
			latest.Status, latest.BlockedReason = TaskRunning, ""
		}
		latest = withReplayCursor(latest, replayCursor{sub.WorkerInstance, batch.LastSeq})
		_, err = m.appendTaskLocked(EventTaskProgress, latest)
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	latest, err := m.taskAttemptLocked(task.ID, sub.Attempt, sub.WorkerInstance)
	if err != nil {
		return err
	}
	if batch.Running && (latest.Status == TaskDispatching || latest.BlockedReason == "dispatch_unknown" || latest.BlockedReason == "worker_unreachable") {
		latest.Status, latest.BlockedReason = TaskRunning, ""
		_, err = m.appendTaskLocked(EventTaskProgress, latest)
		return err
	}
	if next-1 != batch.LastSeq {
		return errors.New("manager: incomplete replay without a gap marker")
	}
	return nil
}

func withReplayCursor(task Task, cursor replayCursor) Task {
	if task.WorkerCursors == nil {
		task.WorkerCursors = make(map[string]uint64)
	}
	task.WorkerCursors[cursor.instance] = max(task.WorkerCursors[cursor.instance], cursor.seq)
	return task
}

func (m *Manager) appendWorkerTaskLocked(ctx context.Context, kind EventKind, task Task) (Task, error) {
	if cursor, ok := ctx.Value(replayKey{}).(replayCursor); ok {
		task = withReplayCursor(task, cursor)
	}
	return m.appendTaskLocked(kind, task)
}

func appendBounded[T any](items []T, item T, limit int) []T {
	if len(items) >= limit {
		items = append([]T(nil), items[len(items)-limit+1:]...)
	}
	return append(items, item)
}

func (m *Manager) noteReachable(ctx context.Context, worker Worker, running bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	current, ok := m.registry.Get(worker.ID)
	if !ok || current.WorkerInstance != worker.WorkerInstance || current.Status == WorkerStopped || m.closed {
		return nil
	}
	if running {
		current.Status = WorkerBusy
	} else {
		current.Status = WorkerIdle
	}
	if current.Status == worker.Status && time.Since(current.LastSeenAt) < 3*time.Second {
		return nil
	}
	return m.registry.Upsert(ctx, current)
}

func (m *Manager) markAttemptMissing(ctx context.Context, task Task) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	current, err := m.taskAttemptLocked(task.ID, task.Attempt, task.WorkerInstance)
	if err != nil || current.Status != TaskDispatching && current.Status != TaskRunning && current.Status != TaskBlocked {
		return err
	}
	if current.BlockedReason == "worker_unreachable" {
		return nil
	}
	current.Status, current.BlockedReason = TaskBlocked, "worker_unreachable"
	_, err = m.appendTaskLocked(EventTaskBlocked, current)
	return err
}
