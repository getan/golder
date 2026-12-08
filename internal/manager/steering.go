package manager

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"
)

// TaskMessage binds a steering message to one exact attempt, not merely to
// whichever task happens to be running when it arrives.
type TaskMessage struct {
	TaskID         string `json:"taskId"`
	Attempt        int    `json:"attempt"`
	WorkerInstance string `json:"workerInstance"`
	Body           string `json:"body"`
}

type TaskQuestion struct {
	Subscription
	Question
}

func (m *Manager) SendMessage(ctx context.Context, taskID, kind, body string) (Task, error) {
	method, ok := map[string]string{"send": "worker.send", "advice": "task.advise", "evidence": "task.request_evidence"}[kind]
	if !ok || strings.TrimSpace(body) == "" || len(body) > 4096 {
		return Task{}, errors.New("manager: expected a nonempty message of at most 4096 bytes")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	task, ok := m.tasks.Get(taskID)
	if !ok {
		return Task{}, ErrTaskNotFound
	}
	if task.Status != TaskRunning && task.Status != TaskBlocked && task.Status != TaskReview && task.Status != TaskChangesRequested {
		return Task{}, errors.New("manager: task is not active")
	}
	worker, ok := m.registry.Get(task.Assignee)
	if !ok || m.backend == nil || m.closed || worker.WorkerInstance != task.WorkerInstance {
		return Task{}, errors.New("manager: task worker no longer matches this attempt")
	}
	// For completed runs, advice/evidence is carried by the next explicit
	// reopen. Never launch a second run as an undocumented message side effect.
	if task.Status == TaskRunning || task.Status == TaskBlocked {
		params, _ := json.Marshal(TaskMessage{task.ID, task.Attempt, task.WorkerInstance, body})
		if err := m.backend.Send(ctx, worker, method, params); err != nil {
			return Task{}, err
		}
	}
	task.Advice = appendBounded(task.Advice, Advice{kind, body, time.Now().UTC()}, 24)
	m.audit(method, worker.ID, task.ID, nil)
	return m.appendTaskLocked(EventTaskAdvice, task)
}
