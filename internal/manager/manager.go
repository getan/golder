package manager

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"
)

// Backend is the workspace/runtime adapter. The manager core does not know
// whether a worker is a local pane, a remote process or a test double.
type Backend interface {
	ListWorkers(ctx context.Context) ([]Worker, error)
	CreateWorker(ctx context.Context, req CreateWorkerRequest) (Worker, error)
	StartWorker(ctx context.Context, worker Worker) (Worker, error)
	StopWorker(ctx context.Context, worker Worker) error
	DestroyWorker(ctx context.Context, worker Worker, force bool) error
	Send(ctx context.Context, worker Worker, method string, params json.RawMessage) error
}

// WorkerEventSink receives structured worker notifications over GWP.
type WorkerEventSink interface {
	HandleWorkerEvent(context.Context, string, string, json.RawMessage) error
}

// Manager owns the control-plane state. It is safe for concurrent use.
type Manager struct {
	root     string
	backend  Backend
	registry *Registry
	tasks    *TaskStore
	leases   *LeaseStore

	mu        sync.Mutex
	auditMu   sync.Mutex
	auditPath string
	publishMu sync.RWMutex
	shutdown  bool
	eventSeq  atomic.Uint64
	idSeq     atomic.Uint64
	events    chan Event
	wake      chan Event
	closed    bool
}

// NewManager opens the manager state under root.
func NewManager(root string, backend Backend) (*Manager, error) {
	if root == "" {
		return nil, errors.New("manager: empty root")
	}
	if err := os.MkdirAll(root, 0o700); err != nil {
		return nil, err
	}
	registry, err := OpenRegistry(filepath.Join(root, "workers.json"))
	if err != nil {
		return nil, err
	}
	tasks, err := OpenTaskStore(filepath.Join(root, "tasks.jsonl"), filepath.Join(root, "tasks.snapshot.json"))
	if err != nil {
		return nil, err
	}
	m := &Manager{
		root: root, backend: backend, registry: registry, tasks: tasks, leases: NewLeaseStore(),
		auditPath: filepath.Join(root, "audit.jsonl"),
		events:    make(chan Event, 256), wake: make(chan Event, 64),
	}
	if setter, ok := backend.(interface{ SetWorkerEventSink(WorkerEventSink) }); ok {
		setter.SetWorkerEventSink(m)
	}
	return m, nil
}

// HandleWorkerEvent applies a structured worker notification received over GWP.
func (m *Manager) HandleWorkerEvent(ctx context.Context, workerID, method string, params json.RawMessage) error {
	switch method {
	case "task.progress":
		var req ProgressRequest
		if err := json.Unmarshal(params, &req); err != nil {
			return err
		}
		if err := m.verifyWorkerTask(workerID, req.TaskID); err != nil {
			return err
		}
		_, err := m.Progress(ctx, req)
		return err
	case "task.evidence":
		var req EvidenceRequest
		if err := json.Unmarshal(params, &req); err != nil {
			return err
		}
		if err := m.verifyWorkerTask(workerID, req.TaskID); err != nil {
			return err
		}
		_, err := m.AddEvidence(ctx, req)
		return err
	case "task.review":
		var req struct {
			TaskID         string `json:"taskId"`
			Attempt        int    `json:"attempt"`
			WorkerInstance string `json:"workerInstance"`
		}
		if err := json.Unmarshal(params, &req); err != nil {
			return err
		}
		if err := m.verifyWorkerTask(workerID, req.TaskID); err != nil {
			return err
		}
		_, err := m.SubmitReview(ctx, req.TaskID, req.Attempt, req.WorkerInstance)
		return err
	case "worker.question":
		var req QuestionRequest
		if err := json.Unmarshal(params, &req); err != nil {
			return err
		}
		if err := m.verifyWorkerTask(workerID, req.TaskID); err != nil {
			return err
		}
		_, err := m.WorkerQuestion(ctx, req)
		return err
	case "worker.explanation":
		var req struct {
			TaskID         string `json:"taskId"`
			Attempt        int    `json:"attempt"`
			WorkerInstance string `json:"workerInstance"`
			Body           string `json:"body"`
		}
		if err := json.Unmarshal(params, &req); err != nil {
			return err
		}
		if err := m.verifyWorkerTask(workerID, req.TaskID); err != nil {
			return err
		}
		_, err := m.Explain(ctx, req.TaskID, req.Attempt, req.WorkerInstance, req.Body)
		return err
	case "worker.answer":
		var req AnswerRequest
		if err := json.Unmarshal(params, &req); err != nil {
			return err
		}
		if err := m.verifyWorkerTask(workerID, req.TaskID); err != nil {
			return err
		}
		_, err := m.WorkerAnswer(ctx, req)
		return err
	case "task.blocked":
		var req struct {
			TaskID         string `json:"taskId"`
			Attempt        int    `json:"attempt"`
			WorkerInstance string `json:"workerInstance"`
			Reason         string `json:"reason"`
		}
		if err := json.Unmarshal(params, &req); err != nil {
			return err
		}
		if err := m.verifyWorkerTask(workerID, req.TaskID); err != nil {
			return err
		}
		_, err := m.BlockTask(ctx, req.TaskID, req.Attempt, req.WorkerInstance, req.Reason)
		return err
	case "task.failed":
		var req struct {
			TaskID         string `json:"taskId"`
			Attempt        int    `json:"attempt"`
			WorkerInstance string `json:"workerInstance"`
			Reason         string `json:"reason"`
		}
		if err := json.Unmarshal(params, &req); err != nil {
			return err
		}
		if err := m.verifyWorkerTask(workerID, req.TaskID); err != nil {
			return err
		}
		_, err := m.FailTask(ctx, req.TaskID, req.Attempt, req.WorkerInstance, req.Reason)
		return err
	default:
		return fmt.Errorf("manager: unknown worker event %q", method)
	}
}

// verifyWorkerTask rejects a notification whose task is not assigned to the
// connection's worker. Attempt/instance fencing happens in the individual
// methods; this closes the remaining hole where another worker's task id could
// be named directly.
func (m *Manager) verifyWorkerTask(workerID, taskID string) error {
	if workerID == "" {
		return errors.New("manager: worker event without worker id")
	}
	task, ok := m.tasks.Get(taskID)
	if !ok {
		return ErrTaskNotFound
	}
	if task.Assignee != workerID {
		return errors.New("manager: worker event for another worker's task")
	}
	return nil
}

// BlockTask marks a task blocked at the worker's request.
func (m *Manager) BlockTask(_ context.Context, taskID string, attempt int, instance, reason string) (Task, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	task, err := m.taskAttemptLocked(taskID, attempt, instance)
	if err != nil {
		return Task{}, err
	}
	task.Status, task.BlockedReason = TaskBlocked, reason
	return m.appendTaskLocked(EventTaskBlocked, task)
}

// FailTask marks a task failed at the worker's request.
func (m *Manager) FailTask(_ context.Context, taskID string, attempt int, instance, reason string) (Task, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	task, err := m.taskAttemptLocked(taskID, attempt, instance)
	if err != nil {
		return Task{}, err
	}
	task.Status, task.BlockedReason = TaskFailed, reason
	m.leases.Release(task.WriteScope.LeaseID)
	task.WriteScope.LeaseID = ""
	m.setWorkerIdleLocked(task.Assignee)
	return m.appendTaskLocked(EventTaskFailed, task)
}

// Events returns all control-plane events for dashboards.
func (m *Manager) Events() <-chan Event { return m.events }

// WakeEvents returns only events that should wake the manager model.
func (m *Manager) WakeEvents() <-chan Event { return m.wake }

// Workers returns the current registry snapshot.
func (m *Manager) Workers() []Worker { return m.registry.List() }

// Tasks returns the current task snapshot.
func (m *Manager) Tasks() []Task { return m.tasks.List() }

// Leases returns active repository write leases.
func (m *Manager) Leases() []Lease { return m.leases.List() }

// SyncRegistry discovers workers from the backend without creating or
// controlling them.
func (m *Manager) SyncRegistry(ctx context.Context) error {
	if m.backend == nil {
		return nil
	}
	workers, err := m.backend.ListWorkers(ctx)
	if err != nil {
		return err
	}
	for _, worker := range workers {
		if err := m.registry.Upsert(ctx, worker); err != nil {
			return err
		}
	}
	return nil
}

// CreateWorker creates and registers a worker.
func (m *Manager) CreateWorker(ctx context.Context, req CreateWorkerRequest) (Worker, error) {
	if req.Name == "" {
		return Worker{}, errors.New("manager: worker name is required")
	}
	if req.Project == "" {
		return Worker{}, errors.New("manager: worker project is required")
	}
	if m.backend == nil {
		return Worker{}, errors.New("manager: no backend")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	worker, err := m.backend.CreateWorker(ctx, req)
	if err != nil {
		return Worker{}, err
	}
	if worker.ID == "" {
		worker.ID = req.Name
	}
	if worker.Status == "" {
		worker.Status = WorkerReady
	}
	if worker.StartedAt.IsZero() {
		worker.StartedAt = time.Now().UTC()
	}
	if _, exists := m.registry.Get(worker.ID); exists {
		// Do not leak a runtime the registry refused to adopt. Destroy is
		// best-effort: the duplicate error is the answer either way.
		_ = m.backend.DestroyWorker(ctx, worker, true)
		return Worker{}, fmt.Errorf("manager: worker %q already exists", worker.ID)
	}
	if err := m.registry.Upsert(ctx, worker); err != nil {
		_ = m.backend.DestroyWorker(ctx, worker, true)
		return Worker{}, err
	}
	m.audit("worker.create", worker.ID, "", nil)
	m.publish(EventWorkerCreated, "", worker.ID, 0, worker.WorkerInstance, worker)
	return worker, nil
}

// StartWorker starts a previously stopped worker.
func (m *Manager) StartWorker(ctx context.Context, id string) error {
	if m.backend == nil {
		return errors.New("manager: no backend")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	worker, ok := m.registry.Get(id)
	if !ok {
		return ErrWorkerNotFound
	}
	started, err := m.backend.StartWorker(ctx, worker)
	if err != nil {
		return err
	}
	worker = started
	if worker.ID == "" {
		worker.ID = id
	}
	worker.Status = WorkerReady
	if err := m.registry.Upsert(ctx, worker); err != nil {
		return err
	}
	m.audit("worker.start", id, "", nil)
	m.publish(EventWorkerStarted, "", id, 0, worker.WorkerInstance, worker)
	return nil
}

// StopWorker gracefully stops a worker but retains its identity and history.
func (m *Manager) StopWorker(ctx context.Context, id string) error {
	if m.backend == nil {
		return errors.New("manager: no backend")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	worker, ok := m.registry.Get(id)
	if !ok {
		return ErrWorkerNotFound
	}
	if err := m.backend.StopWorker(ctx, worker); err != nil {
		return err
	}
	worker.Status = WorkerStopped
	if err := m.registry.Upsert(ctx, worker); err != nil {
		return err
	}
	m.blockWorkerTasksLocked(id, "worker_stopped", EventTaskBlocked, TaskBlocked)
	m.audit("worker.stop", id, "", nil)
	m.publish(EventWorkerStopped, "", id, 0, worker.WorkerInstance, worker)
	return nil
}

// DestroyWorker removes a worker runtime and registry entry. Active tasks
// require force; project repositories and session history are never deleted.
func (m *Manager) DestroyWorker(ctx context.Context, id string, force bool) error {
	if m.backend == nil {
		return errors.New("manager: no backend")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	worker, ok := m.registry.Get(id)
	if !ok {
		return ErrWorkerNotFound
	}
	active := m.activeWorkerTasksLocked(id)
	if len(active) > 0 && !force {
		return fmt.Errorf("manager: worker %q has %d active tasks", id, len(active))
	}
	if err := m.backend.DestroyWorker(ctx, worker, force); err != nil {
		return err
	}
	if force {
		m.blockWorkerTasksLocked(id, "worker_destroyed", EventTaskFailed, TaskFailed)
	}
	m.leases.ReleaseWorker(id)
	if err := m.registry.Remove(ctx, id); err != nil {
		return err
	}
	m.audit("worker.destroy", id, "", map[string]any{"force": force})
	m.publish(EventWorkerDestroyed, "", id, 0, worker.WorkerInstance, worker)
	return nil
}

// CreateTask creates a queued task.
func (m *Manager) CreateTask(ctx context.Context, req CreateTaskRequest) (Task, error) {
	if req.Goal == "" {
		return Task{}, errors.New("manager: task goal is required")
	}
	mode := req.Mode
	if mode == "" {
		mode = "read"
	}
	if mode != "read" && mode != "write" {
		return Task{}, fmt.Errorf("manager: invalid write mode %q", mode)
	}
	if mode == "write" && req.Repo == "" {
		return Task{}, errors.New("manager: write task requires repo")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if req.Assignee != "" {
		if _, ok := m.registry.Get(req.Assignee); !ok {
			return Task{}, fmt.Errorf("%w: %s", ErrWorkerNotFound, req.Assignee)
		}
	}
	now := time.Now().UTC()
	task := Task{
		ID: m.nextID("task"), Goal: req.Goal, Assignee: req.Assignee,
		Status: TaskQueued, CreatedAt: now, UpdatedAt: now,
		WriteScope: WriteScope{Repo: req.Repo, Mode: mode},
		Review:     Review{MaxRounds: 3},
	}
	return m.appendTaskLocked(EventTaskCreated, task)
}

// AssignTask assigns a queued task to a worker and sends task.assign over the
// backend. Write tasks must hold the repository lease.
func (m *Manager) AssignTask(ctx context.Context, taskID, workerID string) (Task, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	task, ok := m.tasks.Get(taskID)
	if !ok {
		return Task{}, ErrTaskNotFound
	}
	if task.Status != TaskQueued && !(task.Status == TaskBlocked && task.BlockedReason == "lease_busy") {
		return Task{}, fmt.Errorf("manager: task %s is %s", taskID, task.Status)
	}
	worker, ok := m.registry.Get(workerID)
	if !ok {
		return Task{}, ErrWorkerNotFound
	}
	if worker.Status == WorkerStopped || worker.Status == WorkerFailed {
		return Task{}, fmt.Errorf("manager: worker %s is %s", workerID, worker.Status)
	}
	// A worker runs one task at a time (its process rejects a second assign).
	// Refuse here, before mutating the task or taking a lease, so the manager
	// never has to unwind an assignment the worker could not accept.
	for _, active := range m.activeWorkerTasksLocked(workerID) {
		if active.ID != task.ID {
			return Task{}, fmt.Errorf("manager: worker %s is busy with task %s", workerID, active.ID)
		}
	}
	if task.WriteScope.Mode == "write" {
		lease, err := m.leases.Acquire(task.WriteScope.Repo, task.ID, workerID, 2*time.Hour)
		if err != nil {
			task.Status, task.BlockedReason = TaskBlocked, "lease_busy"
			updated, saveErr := m.appendTaskLocked(EventTaskBlocked, task)
			if saveErr != nil {
				return Task{}, saveErr
			}
			return updated, err
		}
		task.WriteScope.LeaseID = lease.ID
	}
	task.Assignee = workerID
	task.Attempt++
	task.WorkerInstance = worker.WorkerInstance
	task.SessionID = worker.SessionID
	task.Status, task.BlockedReason = TaskRunning, ""
	worker.Status = WorkerBusy
	if err := m.registry.Upsert(ctx, worker); err != nil {
		m.leases.Release(task.WriteScope.LeaseID)
		return Task{}, err
	}
	assigned, err := m.appendTaskLocked(EventTaskAssigned, task)
	if err != nil {
		m.leases.Release(task.WriteScope.LeaseID)
		return Task{}, err
	}
	if m.backend == nil {
		return Task{}, errors.New("manager: no backend")
	}
	payload, _ := json.Marshal(assigned)
	if err := m.backend.Send(ctx, worker, "task.assign", payload); err != nil {
		if task.WriteScope.LeaseID != "" {
			m.leases.Release(task.WriteScope.LeaseID)
		}
		m.setWorkerIdleLocked(workerID)
		latest, _ := m.tasks.Get(task.ID)
		latest.Status, latest.BlockedReason = TaskBlocked, "send_failed"
		latest.WriteScope.LeaseID = ""
		blocked, saveErr := m.appendTaskLocked(EventTaskBlocked, latest)
		if saveErr != nil {
			return Task{}, saveErr
		}
		return blocked, fmt.Errorf("manager: task %s blocked: task.assign: %w", task.ID, err)
	}
	latest, _ := m.tasks.Get(task.ID)
	return latest, nil
}

// Progress records a worker progress snapshot.
func (m *Manager) Progress(_ context.Context, req ProgressRequest) (Task, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	task, err := m.taskAttemptLocked(req.TaskID, req.Attempt, req.WorkerInstance)
	if err != nil {
		return Task{}, err
	}
	switch task.Status {
	case TaskReview, TaskChangesRequested, TaskDone, TaskFailed:
		return Task{}, fmt.Errorf("manager: task %s is %s", task.ID, task.Status)
	}
	// Merge instead of replace: a worker emits one aspect per event (step,
	// last tool, context tokens), and replacing would erase the others on every
	// context-usage tick.
	if req.Progress.Step != "" {
		task.Progress.Step = req.Progress.Step
	}
	if req.Progress.LastTool != "" {
		task.Progress.LastTool = req.Progress.LastTool
	}
	if len(req.Progress.FilesChanged) > 0 {
		task.Progress.FilesChanged = req.Progress.FilesChanged
	}
	if req.Progress.Tests != "" {
		task.Progress.Tests = req.Progress.Tests
	}
	if req.Progress.Tokens > 0 {
		task.Progress.Tokens = req.Progress.Tokens
	}
	if req.RunID != "" {
		task.RunID = req.RunID
	}
	if task.BlockedReason != "question" && task.BlockedReason != "manager_question" {
		task.Status, task.BlockedReason = TaskRunning, ""
	}
	return m.appendTaskLocked(EventTaskProgress, task)
}

// AddEvidence records bounded, redacted evidence.
func (m *Manager) AddEvidence(_ context.Context, req EvidenceRequest) (Task, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	task, err := m.taskAttemptLocked(req.TaskID, req.Attempt, req.WorkerInstance)
	if err != nil {
		return Task{}, err
	}
	if !req.Evidence.Redacted {
		return Task{}, errors.New("manager: evidence must be redacted")
	}
	req.Evidence.CreatedAt = time.Now().UTC()
	task.Evidence = append(task.Evidence, req.Evidence)
	return m.appendTaskLocked(EventTaskEvidence, task)
}

// SubmitReview moves a task into manager review and wakes the manager.
func (m *Manager) SubmitReview(_ context.Context, taskID string, attempt int, instance string) (Task, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	task, err := m.taskAttemptLocked(taskID, attempt, instance)
	if err != nil {
		return Task{}, err
	}
	switch task.Status {
	case TaskRunning, TaskBlocked, TaskChangesRequested:
	default:
		return Task{}, fmt.Errorf("manager: task %s is %s", taskID, task.Status)
	}
	// A worker can finish before its blocking question is answered. Refusing the
	// review would leave a finished worker with a task stuck in running; mark
	// the review and keep the question open for the manager to see.
	task.Status, task.BlockedReason = TaskReview, ""
	return m.appendTaskLocked(EventTaskReview, task)
}

// ReviewTask applies a manager verdict.
func (m *Manager) ReviewTask(_ context.Context, taskID string, req ReviewRequest) (Task, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	task, ok := m.tasks.Get(taskID)
	if !ok {
		return Task{}, ErrTaskNotFound
	}
	if task.Status != TaskReview {
		return Task{}, fmt.Errorf("manager: task %s is not in review", taskID)
	}
	task.Review = Review{
		Verdict: req.Verdict, By: "manager", Round: task.Review.Round,
		MaxRounds: task.Review.MaxRounds, Comments: req.Comments,
		RequestedEvidence: req.RequestedEvidence, UpdatedAt: time.Now().UTC(),
	}
	switch req.Verdict {
	case "approve":
		task.Status = TaskDone
		m.leases.Release(task.WriteScope.LeaseID)
		task.WriteScope.LeaseID = ""
		m.setWorkerIdleLocked(task.Assignee)
		return m.appendTaskLocked(EventTaskDone, task)
	case "needs_changes":
		task.Review.Round++
		if task.Review.Round > task.Review.MaxRounds {
			task.Status, task.BlockedReason = TaskBlocked, "review_limit"
			m.setWorkerIdleLocked(task.Assignee)
			return m.appendTaskLocked(EventTaskBlocked, task)
		}
		task.Status = TaskChangesRequested
		return m.appendTaskLocked(EventTaskChangesRequested, task)
	case "reject":
		task.Status, task.BlockedReason = TaskFailed, "rejected"
		m.leases.Release(task.WriteScope.LeaseID)
		task.WriteScope.LeaseID = ""
		m.setWorkerIdleLocked(task.Assignee)
		return m.appendTaskLocked(EventTaskFailed, task)
	default:
		return Task{}, fmt.Errorf("manager: invalid review verdict %q", req.Verdict)
	}
}

// ReopenTask asks a worker to revise after needs_changes.
func (m *Manager) ReopenTask(ctx context.Context, taskID string) (Task, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	task, ok := m.tasks.Get(taskID)
	if !ok {
		return Task{}, ErrTaskNotFound
	}
	if task.Status != TaskChangesRequested {
		return Task{}, fmt.Errorf("manager: task %s is not changes_requested", taskID)
	}
	worker, ok := m.registry.Get(task.Assignee)
	if !ok {
		return Task{}, ErrWorkerNotFound
	}
	if m.backend == nil {
		return Task{}, errors.New("manager: no backend")
	}
	// A reopen is a new attempt: the attempt/instance fence changes, so the
	// worker's old events are rejected and the worker adopts the new values.
	task.Attempt++
	task.WorkerInstance = worker.WorkerInstance
	task.SessionID = worker.SessionID
	task.Status, task.BlockedReason = TaskRunning, ""
	task.Progress = TaskProgress{}
	worker.Status = WorkerBusy
	if err := m.registry.Upsert(ctx, worker); err != nil {
		return Task{}, err
	}
	running, err := m.appendTaskLocked(EventTaskAssigned, task)
	if err != nil {
		return Task{}, err
	}
	payload, _ := json.Marshal(running)
	if err := m.backend.Send(ctx, worker, "task.reopen", payload); err != nil {
		m.setWorkerIdleLocked(worker.ID)
		latest, _ := m.tasks.Get(task.ID)
		latest.Status, latest.BlockedReason = TaskChangesRequested, ""
		reverted, saveErr := m.appendTaskLocked(EventTaskChangesRequested, latest)
		if saveErr != nil {
			return Task{}, saveErr
		}
		return reverted, fmt.Errorf("manager: task %s not reopened: %w", task.ID, err)
	}
	latest, _ := m.tasks.Get(task.ID)
	return latest, nil
}

// AskWorker sends a manager question to a worker.
func (m *Manager) AskWorker(ctx context.Context, req QuestionRequest) (Task, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	task, err := m.taskAttemptLocked(req.TaskID, req.Attempt, req.WorkerInstance)
	if err != nil {
		return Task{}, err
	}
	if m.backend == nil {
		return Task{}, errors.New("manager: no backend")
	}
	question := newQuestion(m.nextID("q"), req, "manager")
	task.Questions = append(task.Questions, question)
	if req.Blocking {
		task.Status, task.BlockedReason = TaskBlocked, "manager_question"
	}
	payload, _ := json.Marshal(question)
	worker, ok := m.registry.Get(task.Assignee)
	if !ok {
		return Task{}, ErrWorkerNotFound
	}
	if err := m.backend.Send(ctx, worker, "worker.question", payload); err != nil {
		return Task{}, err
	}
	return m.appendTaskLocked(EventManagerQuestion, task)
}

// WorkerQuestion records a worker question and wakes the manager when blocking.
func (m *Manager) WorkerQuestion(_ context.Context, req QuestionRequest) (Task, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	task, err := m.taskAttemptLocked(req.TaskID, req.Attempt, req.WorkerInstance)
	if err != nil {
		return Task{}, err
	}
	questionID := req.ID
	if questionID == "" {
		questionID = m.nextID("q")
	}
	question := newQuestion(questionID, req, "worker")
	task.Questions = append(task.Questions, question)
	if req.Blocking {
		task.Status, task.BlockedReason = TaskBlocked, "question"
	}
	return m.appendTaskLocked(EventWorkerQuestion, task)
}

// AnswerQuestion answers an open question and sends manager.answer to the worker.
func (m *Manager) AnswerQuestion(ctx context.Context, req AnswerRequest) (Task, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	task, ok := m.tasks.Get(req.TaskID)
	if !ok {
		return Task{}, ErrTaskNotFound
	}
	if req.Attempt != 0 || req.WorkerInstance != "" {
		if _, err := m.taskAttemptLocked(req.TaskID, req.Attempt, req.WorkerInstance); err != nil {
			return Task{}, err
		}
	}
	index := findQuestion(task.Questions, req.QuestionID)
	if index < 0 {
		return Task{}, errors.New("manager: question not found")
	}
	q := &task.Questions[index]
	if q.Status != "open" {
		return Task{}, errors.New("manager: question is not open")
	}
	q.Answer, q.AnsweredBy, q.UpdatedAt = req.Answer, "manager", time.Now().UTC()
	if req.Reject {
		q.Status = "rejected"
	} else {
		q.Status = "answered"
	}
	m.unblockQuestionLocked(&task)
	if m.backend == nil {
		return Task{}, errors.New("manager: no backend")
	}
	payload, _ := json.Marshal(q)
	worker, ok := m.registry.Get(task.Assignee)
	if !ok {
		return Task{}, ErrWorkerNotFound
	}
	if err := m.backend.Send(ctx, worker, "manager.answer", payload); err != nil {
		return Task{}, err
	}
	return m.appendTaskLocked(EventManagerAnswer, task)
}

// WorkerAnswer records a worker's answer to a manager question.
func (m *Manager) WorkerAnswer(_ context.Context, req AnswerRequest) (Task, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	task, ok := m.tasks.Get(req.TaskID)
	if !ok {
		return Task{}, ErrTaskNotFound
	}
	if req.Attempt != 0 || req.WorkerInstance != "" {
		if _, err := m.taskAttemptLocked(req.TaskID, req.Attempt, req.WorkerInstance); err != nil {
			return Task{}, err
		}
	}
	index := findQuestion(task.Questions, req.QuestionID)
	if index < 0 {
		return Task{}, errors.New("manager: question not found")
	}
	q := &task.Questions[index]
	if q.Status != "open" || q.AskedBy != "manager" {
		return Task{}, errors.New("manager: question is not an open manager question")
	}
	q.Answer, q.AnsweredBy, q.UpdatedAt = req.Answer, "worker", time.Now().UTC()
	q.Status = "answered"
	m.unblockQuestionLocked(&task)
	return m.appendTaskLocked(EventWorkerAnswer, task)
}

// Explain records a non-blocking worker explanation.
func (m *Manager) Explain(_ context.Context, taskID string, attempt int, instance, body string) (Task, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	task, err := m.taskAttemptLocked(taskID, attempt, instance)
	if err != nil {
		return Task{}, err
	}
	task.Explanations = append(task.Explanations, Explanation{Body: body, CreatedAt: time.Now().UTC()})
	return m.appendTaskLocked(EventWorkerExplanation, task)
}

// Wait waits until a task reaches a terminal state.
func (m *Manager) Wait(ctx context.Context, taskID string) (Task, error) {
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		task, ok := m.tasks.Get(taskID)
		if !ok {
			return Task{}, ErrTaskNotFound
		}
		switch task.Status {
		case TaskReview, TaskDone, TaskFailed, TaskBlocked:
			return task, nil
		}
		select {
		case <-ctx.Done():
			return Task{}, ctx.Err()
		case <-ticker.C:
		}
	}
}

// Task returns the current snapshot of one task.
func (m *Manager) Task(id string) (Task, bool) { return m.tasks.Get(id) }

// Close snapshots tasks and closes event channels.
func (m *Manager) Close() error {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return nil
	}
	m.closed = true
	m.mu.Unlock()
	err := m.tasks.Snapshot()
	if closer, ok := m.backend.(io.Closer); ok {
		if closeErr := closer.Close(); err == nil {
			err = closeErr
		}
	}
	m.publishMu.Lock()
	m.shutdown = true
	close(m.events)
	close(m.wake)
	m.publishMu.Unlock()
	return err
}

func (m *Manager) appendTaskLocked(kind EventKind, task Task) (Task, error) {
	updated, err := m.tasks.Append(kind, task)
	if err != nil {
		return Task{}, err
	}
	m.publish(kind, task.ID, task.Assignee, task.Attempt, task.WorkerInstance, updated)
	return updated, nil
}

func (m *Manager) taskAttemptLocked(id string, attempt int, instance string) (Task, error) {
	task, ok := m.tasks.Get(id)
	if !ok {
		return Task{}, ErrTaskNotFound
	}
	if attempt != task.Attempt || instance != task.WorkerInstance {
		return Task{}, errors.New("manager: stale task attempt")
	}
	return task, nil
}

func (m *Manager) activeWorkerTasksLocked(workerID string) []Task {
	var out []Task
	for _, task := range m.tasks.List() {
		if task.Assignee != workerID {
			continue
		}
		switch task.Status {
		case TaskQueued, TaskRunning, TaskBlocked, TaskReview, TaskChangesRequested:
			out = append(out, task)
		}
	}
	return out
}

func (m *Manager) blockWorkerTasksLocked(workerID, reason string, kind EventKind, status TaskStatus) {
	for _, task := range m.activeWorkerTasksLocked(workerID) {
		task.Status, task.BlockedReason = status, reason
		m.leases.Release(task.WriteScope.LeaseID)
		task.WriteScope.LeaseID = ""
		_, _ = m.tasks.Append(kind, task)
		m.publish(kind, task.ID, task.Assignee, task.Attempt, task.WorkerInstance, task)
	}
}

func (m *Manager) setWorkerIdleLocked(workerID string) {
	if workerID == "" {
		return
	}
	if worker, ok := m.registry.Get(workerID); ok {
		worker.Status = WorkerIdle
		_ = m.registry.Upsert(context.Background(), worker)
	}
}

func (m *Manager) unblockQuestionLocked(task *Task) {
	if task.BlockedReason != "question" && task.BlockedReason != "manager_question" {
		return
	}
	for _, question := range task.Questions {
		if question.Blocking && question.Status == "open" {
			return
		}
	}
	task.Status, task.BlockedReason = TaskRunning, ""
}

func newQuestion(id string, req QuestionRequest, askedBy string) Question {
	now := time.Now().UTC()
	return Question{
		ID: id, Body: req.Body, Options: req.Options, Blocking: req.Blocking,
		Urgency: req.Urgency, Context: req.Context, Status: "open", AskedBy: askedBy,
		CreatedAt: now, UpdatedAt: now, ExpiresAt: req.ExpiresAt,
	}
}

func findQuestion(questions []Question, id string) int {
	for i := range questions {
		if questions[i].ID == id {
			return i
		}
	}
	return -1
}

func (m *Manager) nextID(prefix string) string {
	return fmt.Sprintf("%s-%d-%d", prefix, time.Now().UnixNano(), m.idSeq.Add(1))
}

func (m *Manager) publish(kind EventKind, taskID, workerID string, attempt int, instance string, payload any) {
	m.publishMu.RLock()
	defer m.publishMu.RUnlock()
	if m.shutdown {
		return
	}
	seq := m.eventSeq.Add(1)
	event := Event{Seq: seq, Time: time.Now().UTC(), Kind: kind, TaskID: taskID, WorkerID: workerID, Attempt: attempt, Instance: instance}
	if payload != nil {
		event.Payload, _ = json.Marshal(payload)
	}
	select {
	case m.events <- event:
	default:
	}
	if event.WakesManager() {
		select {
		case m.wake <- event:
		default:
		}
	}
}

func (m *Manager) audit(action, workerID, taskID string, extra map[string]any) {
	m.auditMu.Lock()
	defer m.auditMu.Unlock()
	record := map[string]any{"time": time.Now().UTC(), "action": action, "workerId": workerID, "taskId": taskID}
	for key, value := range extra {
		record[key] = value
	}
	data, err := json.Marshal(record)
	if err != nil {
		return
	}
	file, err := os.OpenFile(m.auditPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return
	}
	_, _ = file.Write(append(data, '\n'))
	_ = file.Close()
}
