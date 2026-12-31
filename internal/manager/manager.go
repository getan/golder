package manager

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/getan/golder/internal/filelock"
	"github.com/getan/golder/internal/privatepath"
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

var ErrWorkerReadOnly = errors.New("manager: worker is read-only; create an opted-in worker")

// WorkerRejectedError means the task was definitively not accepted, either
// because it was refused or because sending it never began. Transport failures
// after sending remain uncertain and must not use this type.
type WorkerRejectedError struct{ Err error }

func (e *WorkerRejectedError) Error() string { return "worker rejected dispatch: " + e.Err.Error() }
func (e *WorkerRejectedError) Unwrap() error { return e.Err }

// WorkerProviderUnavailableError carries a safe, value-free readiness reason.
type WorkerProviderUnavailableError struct{ Reason string }

func (e *WorkerProviderUnavailableError) Error() string { return e.Reason }

// Manager owns the control-plane state. It is safe for concurrent use.
type Manager struct {
	root              string
	backend           Backend
	registry          *Registry
	tasks             *TaskStore
	leases            *LeaseStore
	paths             *PathPolicy
	board             *BoardStore
	bigTasks          map[string]bigTaskRef
	reviewMu          sync.Mutex
	boardDeliverMu    sync.Mutex
	boardDeliverLocks map[string]*sync.Mutex

	mu        sync.Mutex
	replayMu  sync.Mutex
	auditMu   sync.Mutex
	auditPath string
	publishMu sync.RWMutex
	shutdown  bool
	eventSeq  atomic.Uint64
	idSeq     atomic.Uint64
	events    chan Event
	wake      chan Event
	closed    bool
	unlock    func()
	creating  map[string]bool
	// Close waits for direct writes before releasing the manager state lock.
	projectWrites sync.WaitGroup
}

// NewManager opens the manager state under root.
func NewManager(root string, backend Backend) (*Manager, error) {
	if root == "" {
		return nil, errors.New("manager: empty root")
	}
	if err := privatepath.EnsureDir(root); err != nil {
		return nil, err
	}
	unlock, err := filelock.Acquire(filepath.Join(root, "manager"))
	if err != nil {
		return nil, fmt.Errorf("manager: another writer owns the session or the lock is unavailable: %w", err)
	}
	registry, err := OpenRegistry(filepath.Join(root, "workers.json"))
	if err != nil {
		unlock()
		return nil, err
	}
	tasks, err := openTaskStore(filepath.Join(root, "tasks.jsonl"), filepath.Join(root, "tasks.snapshot.json"), true)
	if err != nil {
		unlock()
		return nil, err
	}
	paths, err := OpenPathPolicy(filepath.Join(root, "paths.json"))
	if err != nil {
		unlock()
		return nil, err
	}
	board, err := openBoardStore(filepath.Join(root, "board.jsonl"), filepath.Join(root, "board.state.json"), true)
	if err != nil {
		unlock()
		return nil, err
	}
	// Manual plans were removed from the product. Ignore and clean up any
	// legacy plan.json from older builds so it can never affect live state.
	if err := os.Remove(filepath.Join(root, "plan.json")); err != nil && !errors.Is(err, os.ErrNotExist) {
		// Best-effort cleanup: an unreadable legacy file is simply ignored.
	}
	m := &Manager{
		root: root, backend: backend, registry: registry, tasks: tasks, leases: NewLeaseStore(), paths: paths,
		board: board, bigTasks: make(map[string]bigTaskRef),
		auditPath: filepath.Join(root, "audit.jsonl"),
		events:    make(chan Event, 256), wake: make(chan Event, 64), unlock: unlock, creating: make(map[string]bool),
	}
	if err := m.restoreLeases(); err != nil {
		unlock()
		return nil, err
	}
	if err := m.repairLegacyDispatchFailures(); err != nil {
		unlock()
		return nil, err
	}
	if err := m.pruneLegacyDiscoveredWorkers(); err != nil {
		unlock()
		return nil, err
	}
	if err := m.ReconcileOrphanReceipts(context.Background()); err != nil {
		unlock()
		return nil, err
	}
	// Bounded history: settled tasks past the retention policy are forgotten
	// here, before any worker can observe them. Pruning is housekeeping, so a
	// failure is not worth refusing to start over — the next open retries.
	if _, err := m.tasks.Prune(time.Now().UTC(), DefaultPrunePolicy()); err != nil {
		m.audit("tasks.prune_failed", "", "", map[string]any{"error": err.Error()})
	}
	// Dead tasks are cleared on open, so a manager does not accumulate one stuck
	// record per destroyed worker. The age bound keeps this from racing a worker
	// that is being torn down right now, and reviews are never swept: those are
	// deliverables, and only an operator may close one.
	if _, err := m.DismissOrphans(context.Background(), DismissOrphansRequest{MinAge: OrphanDismissMinAge}); err != nil {
		m.audit("tasks.dismiss_orphans_failed", "", "", map[string]any{"error": err.Error()})
	}
	return m, nil
}

// OrphanDismissMinAge is how long a dead task must have been idle before the
// automatic sweep takes it. Long enough that a worker shutting down normally has
// finished writing, short enough that the record does not linger across a
// session.
const OrphanDismissMinAge = time.Hour

// HandleWorkerEvent applies a structured worker notification received over GWP.
func (m *Manager) HandleWorkerEvent(ctx context.Context, workerID, method string, params json.RawMessage) error {
	switch method {
	case "worker.board":
		return m.boardWorkerEvent(ctx, workerID, params)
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
func (m *Manager) BlockTask(ctx context.Context, taskID string, attempt int, instance, reason string) (Task, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	task, err := m.taskAttemptLocked(taskID, attempt, instance)
	if err != nil {
		return Task{}, err
	}
	if task.Status != TaskDispatching && task.Status != TaskRunning && task.Status != TaskBlocked {
		return Task{}, fmt.Errorf("manager: cannot block a %s task", task.Status)
	}
	task.Status, task.BlockedReason = TaskBlocked, Brief(reason, 160)
	settleTaskProgress(&task, settledTaskStep(task.Status))
	return m.appendWorkerTaskLocked(ctx, EventTaskBlocked, task)
}

// FailTask marks a task failed at the worker's request.
func (m *Manager) FailTask(ctx context.Context, taskID string, attempt int, instance, reason string) (Task, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	task, err := m.taskAttemptLocked(taskID, attempt, instance)
	if err != nil {
		return Task{}, err
	}
	if task.Status != TaskDispatching && task.Status != TaskRunning && task.Status != TaskBlocked {
		return Task{}, fmt.Errorf("manager: cannot fail a %s task", task.Status)
	}
	task.Status, task.BlockedReason = TaskFailed, Brief(reason, 160)
	settleTaskProgress(&task, settledTaskStep(task.Status))
	code, retryable := ClassifyFailure(reason)
	task.Failure = &TaskFailure{Code: code, Message: Brief(reason, 300), Source: "worker",
		Retryable: retryable, Attempt: task.Attempt, CreatedAt: time.Now().UTC()}
	m.leases.Release(task.WriteScope.LeaseID)
	task.WriteScope.LeaseID = ""
	m.setWorkerIdleLocked(task.Assignee)
	return m.appendWorkerTaskLocked(ctx, EventTaskFailed, task)
}

// Events returns all control-plane events for dashboards.
func (m *Manager) Events() <-chan Event { return m.events }

// WakeEvents returns only events that should wake the manager model.
func (m *Manager) WakeEvents() <-chan Event { return m.wake }

// Workers returns the current registry snapshot.
func (m *Manager) Workers() []Worker { return m.registry.List() }

// WorkersByID returns one registered worker, for diagnostics projections.
func (m *Manager) WorkersByID(id string) (Worker, bool) { return m.registry.Get(id) }

// Tasks returns the current task snapshot.
func (m *Manager) Tasks() []Task { return m.tasks.List() }

// Leases returns active repository write leases.
func (m *Manager) Leases() []Lease { return m.leases.List() }

// RequireRevalidation is called when a conversation reopens its worker state.
// A persisted pane and last-known model do not establish a live control peer.
func (m *Manager) RequireRevalidation() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return errors.New("manager: session closed")
	}
	return m.registry.requireRevalidation()
}

// SyncRegistry refreshes only workers explicitly created and registered by the
// manager. Ordinary panes discovered by the workspace backend are never adopted.
func (m *Manager) SyncRegistry(ctx context.Context) error {
	if err := m.ReconcileOrphanReceipts(ctx); err != nil {
		return err
	}
	if m.backend == nil {
		return nil
	}
	workers, err := m.backend.ListWorkers(ctx)
	if err != nil {
		return err
	}
	byInstance := make(map[string]Worker)
	byID := make(map[string]Worker)
	for _, worker := range workers {
		byInstance[worker.WorkerInstance] = worker
		byID[worker.ID] = worker
	}

	// Decide which workers need a control probe before taking the state lock: a
	// probe waits on a socket, and holding m.mu across it would serialize every
	// other manager operation behind the slowest worker.
	now := time.Now()
	var probes []Worker
	for _, worker := range m.registry.List() {
		if worker.GWPSocket == "" || worker.GWPTokenFile == "" || worker.Status == WorkerStopped {
			continue // legacy discovered records are pruned at startup
		}
		if worker.Status == WorkerUnknown {
			probes = append(probes, worker)
			continue
		}
		if _, seen := byInstance[worker.WorkerInstance]; seen {
			continue
		}
		if _, seen := byID[worker.ID]; seen {
			continue
		}
		if now.Sub(worker.LastSeenAt) < registryProbeAfter {
			continue // a worker seen a moment ago does not need the round trip
		}
		probes = append(probes, worker)
	}
	// Pane discovery is not proof of death: a freshly created worker pane reports
	// an empty ForegroundCmd until its command settles, which used to downgrade a
	// healthy GWP endpoint to unknown and make it undispatchable. Ask the worker
	// itself, concurrently, and never read an inconclusive probe as a death.
	probed := m.probeWorkers(ctx, probes)

	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return nil
	}
	for _, worker := range m.registry.List() {
		if worker.GWPSocket == "" || worker.GWPTokenFile == "" {
			continue // legacy discovered records are pruned at startup
		}
		if worker.Status == WorkerStopped {
			continue
		}
		if worker.Status == WorkerUnknown {
			result, ok := probed[worker.ID]
			if !ok {
				continue
			}
			if !result.alive {
				if result.reason != "" {
					if err := m.applyProbeFailureLocked(ctx, worker, result); err != nil {
						return err
					}
				}
				continue
			}
			if result.refreshed == nil || result.refreshed.WorkerInstance != worker.WorkerInstance {
				continue
			}
			original := worker
			worker = *result.refreshed
			preserveWorkerWorkspaceMetadata(&worker, original)
			worker.Reason, worker.LastError = "", ""
			if err := m.registry.Upsert(ctx, worker); err != nil {
				return err
			}
			continue
		}
		_, seen := byInstance[worker.WorkerInstance]
		if !seen {
			_, seen = byID[worker.ID]
		}
		if !seen {
			result, ok := probed[worker.ID]
			if !ok {
				// Inconclusive: the round's budget ran out before this probe ran.
				// Leaving the record untouched is the only honest answer.
				continue
			}
			if !result.alive {
				if result.reason == "" {
					result.reason = WorkerReasonProcessExited
				}
				if err := m.applyProbeFailureLocked(ctx, worker, result); err != nil {
					return err
				}
				continue
			}
		}
		if time.Since(worker.LastSeenAt) >= 3*time.Second {
			// Presence refreshes the heartbeat, not the runtime status or endpoint.
			if err := m.registry.Upsert(ctx, worker); err != nil {
				return err
			}
		}
	}
	return m.sweepLeasesLocked(time.Now())
}

// DefaultWorkerWorkspace resolves a name for preview and duplicate checking.
// The backend independently verifies the target before creating a pane.
func (m *Manager) DefaultWorkerWorkspace(name string) string {
	if b, ok := m.backend.(interface{ DefaultWorkerWorkspace(string) string }); ok {
		return b.DefaultWorkerWorkspace(name)
	}
	return name
}

// CreateWorker creates and registers a worker.
func (m *Manager) CreateWorker(ctx context.Context, req CreateWorkerRequest) (Worker, error) {
	if req.Name == "" {
		return Worker{}, errors.New("manager: worker name is required")
	}
	if err := validateWorkerName(req.Name); err != nil {
		return Worker{}, err
	}
	if req.Project == "" {
		return Worker{}, errors.New("manager: worker project is required")
	}
	if req.WorkspaceMode == "" {
		req.WorkspaceMode = WorkspaceModeShared
	}
	if req.WorkspaceMode != WorkspaceModeShared && req.WorkspaceMode != WorkspaceModeWorktree {
		return Worker{}, fmt.Errorf("manager: workspace mode must be %s or %s", WorkspaceModeShared, WorkspaceModeWorktree)
	}
	if m.backend == nil {
		return Worker{}, errors.New("manager: no backend")
	}
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return Worker{}, errors.New("manager: session closed")
	}
	if req.Workspace == "" {
		req.Workspace = m.DefaultWorkerWorkspace(req.Name)
	}
	for _, prior := range m.registry.List() {
		if strings.EqualFold(prior.Name, req.Name) {
			m.mu.Unlock()
			return Worker{}, fmt.Errorf("manager: worker %q already exists in workspace %q", req.Name, prior.Workspace)
		}
	}
	key := strings.ToLower(req.Name)
	if m.creating[key] {
		m.mu.Unlock()
		return Worker{}, fmt.Errorf("manager: worker %q is already being created", req.Name)
	}
	m.creating[key] = true
	m.projectWrites.Add(1)
	m.mu.Unlock()
	defer func() {
		m.mu.Lock()
		delete(m.creating, key)
		m.mu.Unlock()
		m.projectWrites.Done()
	}()
	workspaceInfo, cleanupWorkspace, err := m.prepareWorkerWorkspace(ctx, &req)
	if err != nil {
		return Worker{}, err
	}
	registered := false
	if cleanupWorkspace != nil {
		defer func() {
			if !registered {
				cleanupWorkspace()
			}
		}()
	}
	worker, err := m.backend.CreateWorker(ctx, req)
	if err != nil {
		return Worker{}, err
	}
	defer func() {
		if !registered {
			cleanup, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			_ = m.backend.DestroyWorker(cleanup, worker, true)
		}
	}()
	if worker.ID == "" {
		worker.ID = req.Name
	}
	if worker.Template == "" {
		worker.Template = req.Template
	}
	if len(worker.Capabilities) == 0 && len(req.Capabilities) > 0 {
		worker.Capabilities = append([]string(nil), req.Capabilities...)
	}
	worker.Name = req.Name
	worker.NameFresh = false
	worker.NameForTask = ""
	if err := validateWorkerCheckout(req, workspaceInfo, worker); err != nil {
		return Worker{}, err
	}
	worker.WorkspaceMode = workspaceInfo.Mode
	worker.Worktree = workspaceInfo.Worktree
	worker.WorktreeBranch = workspaceInfo.Branch
	worker.WorktreeBase = workspaceInfo.BaseCommit
	worker.WorktreeGitDir = workspaceInfo.GitDir
	worker.WorktreeCommonDir = workspaceInfo.CommonDir
	worker.WorktreeSource = workspaceInfo.Source
	if worker.Status == "" {
		worker.Status = WorkerReady
	}
	if worker.StartedAt.IsZero() {
		worker.StartedAt = time.Now().UTC()
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return Worker{}, errors.New("manager: session closed")
	}
	if _, exists := m.registry.Get(worker.ID); exists {
		return Worker{}, fmt.Errorf("manager: worker %q already exists", worker.ID)
	}
	if err := m.registry.Upsert(ctx, worker); err != nil {
		return Worker{}, err
	}
	registered = true
	m.audit("worker.create", worker.ID, "", nil)
	m.publish(EventWorkerCreated, "", worker.ID, 0, worker.WorkerInstance, worker)
	return worker, nil
}

// RenameWorkerInstance changes the display name of a reusable worker without
// changing its stable ID, instance, workspace or task history. The rename is
// fenced by the instance the operator saw, and the backend updates the pane
// display name when it is live.
func (m *Manager) RenameWorkerInstance(ctx context.Context, id, instance, name string) (Worker, error) {
	name = strings.TrimSpace(name)
	if id == "" || instance == "" || name == "" {
		return Worker{}, errors.New("manager: worker id, instance and name are required")
	}
	if err := validateWorkerName(name); err != nil {
		return Worker{}, err
	}
	if m.backend == nil {
		return Worker{}, errors.New("manager: no backend")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	worker, ok := m.registry.Get(id)
	if !ok {
		return Worker{}, ErrWorkerNotFound
	}
	if worker.WorkerInstance != instance {
		return Worker{}, errors.New("manager: worker instance changed; request fresh confirmation")
	}
	switch worker.Status {
	case WorkerStopped, WorkerFailed, WorkerDestroyed:
		return Worker{}, fmt.Errorf("manager: worker %q is %s; create a new worker", id, worker.Status)
	}
	for _, prior := range m.registry.List() {
		if prior.ID != id && strings.EqualFold(prior.Name, name) {
			return Worker{}, fmt.Errorf("manager: worker name %q is already used by %q", name, prior.ID)
		}
	}
	if worker.Name == name {
		return worker, nil
	}
	renamed := worker
	renamed.Name = name
	renamed.NameFresh = true
	renamed.NameForTask = ""
	if renamer, ok := m.backend.(interface {
		RenameWorker(context.Context, Worker, string) error
	}); ok {
		if err := renamer.RenameWorker(ctx, renamed, name); err != nil {
			return Worker{}, err
		}
	}
	if err := m.registry.Upsert(ctx, renamed); err != nil {
		return Worker{}, err
	}
	m.audit("worker.rename", id, "", map[string]any{"name": name})
	return renamed, nil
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
	preserveWorkerWorkspaceMetadata(&started, worker)
	if started.WorkerInstance != worker.WorkerInstance {
		if err := m.blockWorkerTasksLocked(id, "worker_stopped", EventTaskBlocked, TaskBlocked); err != nil {
			return err
		}
	}
	worker = started
	if worker.ID == "" {
		worker.ID = id
	}
	if err := m.registry.Upsert(ctx, worker); err != nil {
		return err
	}
	m.audit("worker.start", id, "", nil)
	m.publish(EventWorkerStarted, "", id, 0, worker.WorkerInstance, worker)
	return nil
}

// StopWorker gracefully stops a worker but retains its identity and history.
func (m *Manager) StopWorker(ctx context.Context, id string) error {
	return m.StopWorkerInstance(ctx, id, "")
}

// StopWorkerInstance binds an operator's stop to the worker instance shown at
// approval time, rather than a replacement that later reused the same id.
func (m *Manager) StopWorkerInstance(ctx context.Context, id, instance string) error {
	return m.stopWorkerInstance(ctx, id, instance, false)
}

// StopOwnedWorkerInstance is for automatic owner shutdown. The backend must
// independently protect operator-claimed panes; absence of that support fails closed.
func (m *Manager) StopOwnedWorkerInstance(ctx context.Context, id, instance string) error {
	if instance == "" {
		return errors.New("manager: automatic stop requires an exact worker instance")
	}
	return m.stopWorkerInstance(ctx, id, instance, true)
}

func (m *Manager) stopWorkerInstance(ctx context.Context, id, instance string, automatic bool) error {
	if m.backend == nil {
		return errors.New("manager: no backend")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	worker, ok := m.registry.Get(id)
	if !ok {
		return ErrWorkerNotFound
	}
	if instance != "" && worker.WorkerInstance != instance {
		return errors.New("manager: worker instance changed; request fresh confirmation")
	}
	if worker.Status == WorkerStopped {
		return nil
	}
	stop := m.backend.StopWorker
	if automatic {
		guarded, ok := m.backend.(interface {
			StopOwnedWorker(context.Context, Worker) error
		})
		if !ok {
			return errors.New("manager: backend cannot safely stop an owned worker automatically")
		}
		stop = guarded.StopOwnedWorker
	}
	if err := stop(ctx, worker); err != nil {
		return err
	}
	worker.Status = WorkerStopped
	if err := m.registry.Upsert(ctx, worker); err != nil {
		return err
	}
	var taskErr error
	if automatic {
		taskErr = m.blockUnsettledWorkerTasksLocked(id, worker.WorkerInstance, "worker_stopped")
	} else {
		taskErr = m.blockWorkerTasksLocked(id, "worker_stopped", EventTaskBlocked, TaskBlocked)
	}
	if taskErr != nil {
		return taskErr
	}
	m.audit("worker.stop", id, "", nil)
	m.publish(EventWorkerStopped, "", id, 0, worker.WorkerInstance, worker)
	return nil
}

// DestroyWorker removes a worker runtime and registry entry. Active tasks
// require force; project repositories and session history are never deleted.
func (m *Manager) DestroyWorker(ctx context.Context, id string, force bool) error {
	return m.DestroyWorkerInstance(ctx, id, "", force)
}

// DestroyWorkerInstance revalidates the instance named in operator consent.
func (m *Manager) DestroyWorkerInstance(ctx context.Context, id, instance string, force bool) error {
	if m.backend == nil {
		return errors.New("manager: no backend")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	worker, ok := m.registry.Get(id)
	if !ok {
		return ErrWorkerNotFound
	}
	if instance != "" && worker.WorkerInstance != instance {
		return errors.New("manager: worker instance changed; request fresh confirmation")
	}
	active := m.activeWorkerTasksLocked(id)
	if len(active) > 0 && !force {
		return fmt.Errorf("manager: worker %q has %d active tasks", id, len(active))
	}
	if err := m.backend.DestroyWorker(ctx, worker, force); err != nil {
		return err
	}
	if force {
		if err := m.blockWorkerTasksLocked(id, "worker_destroyed", EventTaskFailed, TaskFailed); err != nil {
			return err
		}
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
	req.Goal = strings.TrimSpace(req.Goal)
	if req.Goal == "" || len(req.Goal) > 4096 {
		return Task{}, errors.New("manager: task goal must be between 1 and 4096 bytes")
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
	if req.Repo != "" {
		repo, err := canonicalRepo(req.Repo)
		if err != nil {
			return Task{}, err
		}
		req.Repo = repo
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if req.Assignee != "" {
		if _, ok := m.registry.Get(req.Assignee); !ok {
			return Task{}, fmt.Errorf("%w: %s", ErrWorkerNotFound, req.Assignee)
		}
	}
	now := time.Now().UTC()
	bigTaskID, bigTaskGoal := m.assignBigTaskLocked(ctx, req.Goal)
	task := Task{
		ID: m.nextID("task"), BigTaskID: bigTaskID, BigTaskGoal: bigTaskGoal,
		Goal: req.Goal, Assignee: req.Assignee,
		Status: TaskQueued, CreatedAt: now, UpdatedAt: now,
		WriteScope: WriteScope{Repo: req.Repo, Mode: mode},
		Review:     Review{MaxRounds: 3},
	}
	if len(req.BoardNotes) > 0 {
		task.BoardNotes = append([]string(nil), req.BoardNotes[:min(8, len(req.BoardNotes))]...)
	}
	task.WorkspaceNote = req.WorkspaceNote
	return m.appendTaskLocked(EventTaskCreated, task)
}

// AssignTask assigns a queued task to a worker and sends task.assign over the
// backend. Write tasks must hold the repository lease.
func (m *Manager) AssignTask(ctx context.Context, taskID, workerID string) (Task, error) {
	return m.assignTask(ctx, taskID, workerID, "")
}

// AssignTaskInstance refuses to redirect an approved assignment to a worker
// that replaced the instance the operator saw.
func (m *Manager) AssignTaskInstance(ctx context.Context, taskID, workerID, instance string) (Task, error) {
	if instance == "" {
		return Task{}, errors.New("manager: worker instance is required")
	}
	return m.assignTask(ctx, taskID, workerID, instance)
}

func (m *Manager) assignTask(ctx context.Context, taskID, workerID, instance string) (Task, error) {
	// Reconcile an uncertain dispatch before allowing an explicit retry. If the
	// worker accepted the previous attempt, this turns it back into running (or
	// review) and the assignment below is rejected without creating a new attempt.
	if current, ok := m.Task(taskID); ok && current.Status == TaskBlocked &&
		(current.BlockedReason == "dispatch_unknown" || current.BlockedReason == "worker_unreachable") {
		if err := m.SyncTask(ctx, taskID); err != nil {
			return Task{}, err
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.backend == nil || m.closed {
		return Task{}, errors.New("manager: worker backend unavailable")
	}
	if err := m.sweepLeasesLocked(time.Now()); err != nil {
		return Task{}, err
	}
	task, ok := m.tasks.Get(taskID)
	if !ok {
		return Task{}, ErrTaskNotFound
	}
	if task.Status != TaskQueued && !(task.Status == TaskBlocked && (task.BlockedReason == "lease_busy" || task.BlockedReason == "worker_stopped" || task.BlockedReason == "lease_expired" || task.BlockedReason == "dispatch_unknown" || task.BlockedReason == "worker_unreachable")) {
		return Task{}, fmt.Errorf("manager: task %s is %s", taskID, task.Status)
	}
	worker, ok := m.registry.Get(workerID)
	if !ok {
		return Task{}, ErrWorkerNotFound
	}
	if instance != "" && (worker.WorkerInstance != instance || worker.Status == WorkerStopped) {
		return Task{}, errors.New("manager: worker instance changed or stopped; request fresh confirmation")
	}
	taskMode := task.WriteScope.Mode
	if taskMode == "" {
		taskMode = "read"
	}
	if _, err := ResolveWorkerTaskMode(worker, taskMode); err != nil {
		return Task{}, err
	}
	if worker.GWPSocket == "" || worker.GWPTokenFile == "" {
		return Task{}, fmt.Errorf("%w: %s", ErrWorkerReadOnly, workerID)
	}
	if worker.Status == WorkerStopped {
		started, err := m.backend.StartWorker(ctx, worker)
		if err != nil {
			return Task{}, err
		}
		preserveWorkerWorkspaceMetadata(&started, worker)
		worker = started
		if err := m.registry.Upsert(ctx, worker); err != nil {
			return Task{}, err
		}
	}
	if worker.Status == WorkerStarting || worker.Reason == WorkerReasonHelloPending {
		return Task{}, fmt.Errorf("manager: worker %s is still starting (%s); retry shortly or call workers_status", workerID, worker.Status)
	}
	if worker.Status == WorkerUnknown || worker.Status == WorkerFailed {
		return Task{}, fmt.Errorf("manager: worker %s is %s (%s): %s; call workers_status, then workers_start or recreate it",
			workerID, worker.Status, workerReasonOrNone(worker), Brief(worker.LastError, 160))
	}
	if worker.HeartbeatStale(time.Now()) {
		return Task{}, fmt.Errorf("manager: worker %s heartbeat is stale; refresh status or create a new worker", workerID)
	}
	if !worker.Dispatchable() {
		return Task{}, fmt.Errorf("manager: worker %s is not dispatchable (status=%s, provider=%s): %s", workerID, worker.Status, worker.ProviderState, Brief(worker.ProviderIssue, 160))
	}
	// A worker runs one task at a time (its process rejects a second assign).
	// Refuse here, before mutating the task or taking a lease, so the manager
	// never has to unwind an assignment the worker could not accept.
	for _, active := range m.activeWorkerTasksLocked(workerID) {
		if active.ID != task.ID && active.Attempt > 0 && active.BlockedReason != "lease_expired" && active.BlockedReason != "worker_stopped" {
			return Task{}, fmt.Errorf("manager: worker %s is busy with task %s", workerID, active.ID)
		}
	}
	if err := validateWorktreeTaskAssignment(worker, task); err != nil {
		return Task{}, err
	}
	if task.WriteScope.Mode == "write" && worker.WorkspaceMode == WorkspaceModeWorktree {
		if err := ensureWorktreeClean(ctx, worker); err != nil {
			return Task{}, err
		}
	}
	priorTask := cloneTask(task)
	if priorTask.WriteScope.LeaseID != "" && priorTask.WorkerInstance != worker.WorkerInstance {
		priorTask.WriteScope.LeaseID, priorTask.WriteScope.LeaseExpiresAt = "", time.Time{}
	}
	priorWorker := worker
	if task.WriteScope.LeaseID != "" && task.WorkerInstance != worker.WorkerInstance {
		m.leases.Release(task.WriteScope.LeaseID)
		task.WriteScope.LeaseID, task.WriteScope.LeaseExpiresAt = "", time.Time{}
	}
	if err := m.reserveLocked(&task, worker); err != nil {
		return Task{}, err
	}
	namedWorker, autoRenamed, err := m.autoNameWorkerForTaskLocked(ctx, task, worker)
	if err != nil {
		m.leases.Release(task.WriteScope.LeaseID)
		return Task{}, err
	}
	worker = namedWorker
	if autoRenamed {
		m.audit("worker.rename", worker.ID, task.ID, map[string]any{"name": worker.Name, "automatic": true})
	}
	recipientLock := m.boardRecipientLock(m.workerBoardName(worker))
	recipientLock.Lock()
	defer recipientLock.Unlock()
	task.Assignee = workerID
	task.WorkerName = worker.Name
	task.Attempt++
	task.WorkerCursors, task.ReplayGap, task.RunID = nil, false, ""
	task.Progress = TaskProgress{}
	task.Progress.LastProgressAt = time.Now().UTC()
	task.WorkerInstance = worker.WorkerInstance
	task.SessionID = worker.SessionID
	task.PathGrants = m.PathGrants(workerID)
	if task.WriteScope.Mode == "write" {
		task.WorktreeGrants = worktreePathGrants(worker)
	}
	task.Status, task.BlockedReason = TaskDispatching, ""
	notesSeq := m.applyBoardNotesToTask(&task, worker)
	worker.Status = WorkerBusy
	if err := m.registry.Upsert(ctx, worker); err != nil {
		m.leases.Release(task.WriteScope.LeaseID)
		if autoRenamed {
			err = errors.Join(err, m.restoreWorkerIdentityLocked(ctx, priorWorker, worker))
		}
		return Task{}, err
	}
	assigned, err := m.appendTaskLocked(EventTaskDispatching, task)
	if err != nil {
		m.leases.Release(task.WriteScope.LeaseID)
		if autoRenamed {
			err = errors.Join(err, m.restoreWorkerIdentityLocked(ctx, priorWorker, worker))
		}
		return Task{}, err
	}
	payload, _ := json.Marshal(assigned)
	if err := m.backend.Send(ctx, worker, "task.assign", payload); err != nil {
		var rejected *WorkerRejectedError
		if errors.As(err, &rejected) {
			rolledBack, rollbackErr := m.rollbackDispatchLocked(ctx, priorTask, priorWorker, task.WriteScope.LeaseID)
			if rollbackErr != nil {
				return Task{}, rollbackErr
			}
			if err := m.recordProviderRejectionLocked(ctx, priorWorker.ID, err); err != nil {
				return Task{}, err
			}
			return rolledBack, fmt.Errorf("manager: task %s dispatch rejected: %w", task.ID, err)
		}
		latest, _ := m.tasks.Get(task.ID)
		latest.Status, latest.BlockedReason = TaskBlocked, "dispatch_unknown"
		blocked, saveErr := m.appendTaskLocked(EventTaskBlocked, latest)
		if saveErr != nil {
			return Task{}, saveErr
		}
		return blocked, fmt.Errorf("manager: task %s blocked: task.assign: %w", task.ID, err)
	}
	latest, _ := m.tasks.Get(task.ID)
	latest.Status = TaskRunning
	assigned, err = m.appendTaskLocked(EventTaskAssigned, latest)
	if err == nil {
		m.markBoardNotesRead(worker, notesSeq)
	}
	return assigned, err
}

// Progress records a worker progress snapshot.
func (m *Manager) Progress(ctx context.Context, req ProgressRequest) (Task, error) {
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
	if req.Progress.LastProgressAt.IsZero() {
		req.Progress.LastProgressAt = time.Now().UTC()
	}
	task.accumulateUsage(req.Progress.Usage)
	task.Progress.Merge(req.Progress)
	if req.RunID != "" {
		task.RunID = req.RunID
	}
	if task.Status == TaskDispatching || task.Status == TaskRunning || task.BlockedReason == "dispatch_unknown" || task.BlockedReason == "worker_unreachable" {
		task.Status, task.BlockedReason = TaskRunning, ""
	}
	return m.appendWorkerTaskLocked(ctx, EventTaskProgress, task)
}

// AddEvidence records bounded, redacted evidence.
func (m *Manager) AddEvidence(ctx context.Context, req EvidenceRequest) (Task, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	task, err := m.taskAttemptLocked(req.TaskID, req.Attempt, req.WorkerInstance)
	if err != nil {
		return Task{}, err
	}
	if !req.Evidence.Redacted {
		return Task{}, errors.New("manager: evidence must be redacted")
	}
	if len(req.Evidence.Summary) > 16004 || len(req.Evidence.Kind) > 64 || len(req.Evidence.Source) > 128 {
		return Task{}, errors.New("manager: evidence exceeds size limit")
	}
	req.Evidence.CreatedAt = time.Now().UTC()
	task.Evidence = appendBounded(task.Evidence, req.Evidence, 32)
	return m.appendWorkerTaskLocked(ctx, EventTaskEvidence, task)
}

// SubmitReview moves a task into manager review and wakes the manager.
func (m *Manager) SubmitReview(ctx context.Context, taskID string, attempt int, instance string) (Task, error) {
	m.mu.Lock()
	task, err := m.taskAttemptLocked(taskID, attempt, instance)
	if err != nil {
		m.mu.Unlock()
		return Task{}, err
	}
	switch task.Status {
	case TaskDispatching, TaskRunning, TaskBlocked, TaskChangesRequested:
	default:
		m.mu.Unlock()
		return Task{}, fmt.Errorf("manager: task %s is %s", taskID, task.Status)
	}
	if task.WriteScope.Mode == "write" {
		if worker, ok := m.registry.Get(task.Assignee); ok && worker.WorkspaceMode == WorkspaceModeWorktree {
			workerCopy, taskIDCopy := worker, task.ID
			m.mu.Unlock()
			snapshot, diff, err := m.worktreeSnapshotForReview(ctx, workerCopy, taskIDCopy)
			if err != nil {
				return Task{}, fmt.Errorf("manager: snapshot worktree task %s: %w", taskIDCopy, err)
			}
			m.mu.Lock()
			task, err = m.taskAttemptLocked(taskID, attempt, instance)
			if err != nil {
				m.mu.Unlock()
				return Task{}, err
			}
			switch task.Status {
			case TaskDispatching, TaskRunning, TaskBlocked, TaskChangesRequested:
			default:
				m.mu.Unlock()
				return Task{}, fmt.Errorf("manager: task %s is %s", taskID, task.Status)
			}
			currentWorker, ok := m.registry.Get(task.Assignee)
			if !ok || currentWorker.WorkerInstance != workerCopy.WorkerInstance ||
				currentWorker.Worktree != workerCopy.Worktree || currentWorker.Project != workerCopy.Project {
				m.mu.Unlock()
				return Task{}, errors.New("manager: worker changed while capturing worktree review snapshot; inspect it again")
			}
			task.WorktreeSnapshot = snapshot
			task.WorktreeDiff = diff
		}
	}
	defer m.mu.Unlock()
	// A worker can finish before its blocking question is answered. Refusing the
	// review would leave a finished worker with a task stuck in running; mark
	// the review and keep the question open for the manager to see.
	task.Status, task.BlockedReason = TaskReview, ""
	settleTaskProgress(&task, settledTaskStep(task.Status))
	// Worker publishes settlement only after its attempt has stopped.
	m.setWorkerIdleLocked(task.Assignee)
	return m.appendWorkerTaskLocked(ctx, EventTaskReview, task)
}

// ReviewTask applies a manager verdict.
func (m *Manager) ReviewTask(ctx context.Context, taskID string, req ReviewRequest) (Task, error) {
	m.reviewMu.Lock()
	defer m.reviewMu.Unlock()
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return Task{}, errors.New("manager: session closed")
	}
	task, ok := m.tasks.Get(taskID)
	if !ok {
		m.mu.Unlock()
		return Task{}, ErrTaskNotFound
	}
	if task.Status != TaskReview {
		m.mu.Unlock()
		return Task{}, fmt.Errorf("manager: task %s is not in review", taskID)
	}
	if req.Attempt != 0 && req.Attempt != task.Attempt {
		m.mu.Unlock()
		return Task{}, errors.New("manager: stale review attempt")
	}
	if req.WorkerInstance != "" && req.WorkerInstance != task.WorkerInstance {
		m.mu.Unlock()
		return Task{}, errors.New("manager: stale review worker instance")
	}
	if !req.ExpectedUpdatedAt.IsZero() && !req.ExpectedUpdatedAt.Equal(task.UpdatedAt) {
		m.mu.Unlock()
		return Task{}, errors.New("manager: task changed since review was opened; inspect it again")
	}
	if req.Verdict != "approve" && req.Verdict != "needs_changes" && req.Verdict != "reject" {
		m.mu.Unlock()
		return Task{}, fmt.Errorf("manager: invalid review verdict %q", req.Verdict)
	}
	if req.Verdict == "approve" && task.WriteScope.Mode == "write" {
		worker, ok := m.registry.Get(task.Assignee)
		if task.WorktreeSnapshot.Commit != "" && (!ok || worker.WorkspaceMode != WorkspaceModeWorktree || worker.WorkerInstance != task.WorkerInstance) {
			m.mu.Unlock()
			return Task{}, errors.New("manager: reviewed worktree worker changed")
		}
		if ok && worker.WorkspaceMode == WorkspaceModeWorktree {
			if err := validateWorktreeTaskAssignment(worker, task); err != nil {
				m.mu.Unlock()
				return Task{}, err
			}
			expectedUpdated := task.UpdatedAt
			expectedAttempt := task.Attempt
			expectedInstance := task.WorkerInstance
			expectedSnapshot := task.WorktreeSnapshot
			taskCopy, workerCopy := task, worker
			m.mu.Unlock()
			if err := verifyWorktreeSnapshot(ctx, taskCopy, workerCopy); err != nil {
				return Task{}, fmt.Errorf("manager: verify worktree task %s snapshot: %w", taskID, err)
			}
			m.mu.Lock()
			current, ok := m.tasks.Get(taskID)
			if !ok {
				m.mu.Unlock()
				return Task{}, ErrTaskNotFound
			}
			if m.closed || current.Status != TaskReview || current.Attempt != expectedAttempt ||
				current.WorkerInstance != expectedInstance || !current.UpdatedAt.Equal(expectedUpdated) ||
				current.WorktreeSnapshot != expectedSnapshot {
				m.mu.Unlock()
				return Task{}, errors.New("manager: task changed while verifying worktree snapshot; inspect it again")
			}
			currentWorker, ok := m.registry.Get(current.Assignee)
			if !ok || currentWorker.WorkerInstance != workerCopy.WorkerInstance ||
				currentWorker.Worktree != workerCopy.Worktree || currentWorker.Project != workerCopy.Project ||
				currentWorker.WorktreeBranch != workerCopy.WorktreeBranch {
				m.mu.Unlock()
				return Task{}, errors.New("manager: worker changed while verifying worktree snapshot; inspect it again")
			}
			if err := applyWorktreeSnapshot(ctx, current, currentWorker); err != nil {
				m.mu.Unlock()
				return Task{}, fmt.Errorf("manager: commit worktree task %s: %w", taskID, err)
			}
			task = current
		}
	}
	defer m.mu.Unlock()
	if len(task.ReviewHistory) == 0 && task.Review.Verdict != "" {
		task.ReviewHistory = append(task.ReviewHistory, task.Review)
	}
	task.Review = Review{
		Verdict: req.Verdict, By: "manager", Round: task.Review.Round,
		MaxRounds: task.Review.MaxRounds, Comments: req.Comments,
		RequestedEvidence: req.RequestedEvidence, UpdatedAt: time.Now().UTC(),
	}
	if req.Verdict == "needs_changes" {
		task.Review.Round++
	}
	task.ReviewHistory = appendBounded(task.ReviewHistory, task.Review, 8)
	switch req.Verdict {
	case "approve":
		task.Status = TaskDone
		settleTaskProgress(&task, settledTaskStep(task.Status))
		m.leases.Release(task.WriteScope.LeaseID)
		task.WriteScope.LeaseID = ""
		m.setWorkerIdleLocked(task.Assignee)
		return m.appendTaskLocked(EventTaskDone, task)
	case "needs_changes":
		if task.Review.Round > task.Review.MaxRounds {
			task.Status, task.BlockedReason = TaskBlocked, "review_limit"
			settleTaskProgress(&task, "Review limit reached")
			m.leases.Release(task.WriteScope.LeaseID)
			task.WriteScope.LeaseID = ""
			m.setWorkerIdleLocked(task.Assignee)
			return m.appendTaskLocked(EventTaskBlocked, task)
		}
		task.Status = TaskChangesRequested
		settleTaskProgress(&task, settledTaskStep(task.Status))
		return m.appendTaskLocked(EventTaskChangesRequested, task)
	case "reject":
		task.Status, task.BlockedReason = TaskFailed, "rejected"
		settleTaskProgress(&task, "Rejected")
		m.leases.Release(task.WriteScope.LeaseID)
		task.WriteScope.LeaseID = ""
		m.setWorkerIdleLocked(task.Assignee)
		return m.appendTaskLocked(EventTaskFailed, task)
	default:
		return Task{}, fmt.Errorf("manager: invalid review verdict %q", req.Verdict)
	}
}

// DismissTask closes a task that can no longer progress and needs no decision.
//
// This exists because failed had no exit at all: no transition accepts a failed
// task, so it stayed in view attention permanently, and a forced worker destroy
// pushed its still-active tasks into exactly that state. Dismissing is not a
// verdict — it records that the outcome was abandoned, which is worth keeping
// distinct from approving it.
//
// A task that can still make progress is refused. A blocked task whose worker
// is alive may yet resume, and a review with a live worker still has its normal
// path, so dismissing those would be discarding work that is not yet lost.
func (m *Manager) DismissTask(_ context.Context, taskID string) (Task, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	task, ok := m.tasks.Get(taskID)
	if !ok {
		return Task{}, ErrTaskNotFound
	}
	// A single dismissal names one task, so it may close an orphaned review: the
	// operator is looking at exactly this task and asking for it. The bulk forms
	// default to leaving reviews alone because those act without that look.
	if ok, why := m.dismissableLocked(task, true); !ok {
		return Task{}, fmt.Errorf("manager: task %s: %s", taskID, why)
	}
	m.leases.Release(task.WriteScope.LeaseID)
	task.WriteScope.LeaseID, task.WriteScope.LeaseExpiresAt = "", time.Time{}
	task.Status, task.BlockedReason = TaskDismissed, ""
	settleTaskProgress(&task, settledTaskStep(task.Status))
	return m.appendTaskLocked(EventTaskDismissed, task)
}

// dismissableLocked decides whether one task may be closed right now. It is the
// single place that answers the question, so a single dismissal and a sweep can
// never disagree about what is safe.
//
// includeReview admits reviewed work at all. A review is a deliverable someone
// should look at, so the bulk paths leave it off by default: closing one without
// being asked would discard work the operator never saw. A single dismissal
// passes true — it names one task, which is the operator asking.
func (m *Manager) dismissableLocked(task Task, includeReview bool) (bool, string) {
	worker, alive := m.registry.Get(task.Assignee)
	workerDead := !alive || workerIsTerminal(worker)
	switch task.Status {
	case TaskFailed:
		// Always dismissible: no transition accepts a failed task.
		return true, ""
	case TaskBlocked:
		if !workerDead {
			return false, fmt.Sprintf("blocked and worker %s still exists; review, reopen or destroy it first", task.Assignee)
		}
		return true, ""
	case TaskReview:
		if !includeReview {
			return false, "review awaits an operator verdict"
		}
		if !workerDead {
			return false, fmt.Sprintf("review and worker %s still exists; review, reopen or destroy it first", task.Assignee)
		}
		return true, ""
	}
	return false, fmt.Sprintf("%s can still progress", task.Status)
}

// CanDismissTask reports whether DismissTask would accept this task right now.
// A caller uses it to offer the action only when it is available, and it applies
// the same rule the action itself applies: two copies of that rule would drift.
func (m *Manager) CanDismissTask(taskID string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	task, ok := m.tasks.Get(taskID)
	if !ok {
		return false
	}
	ok, _ = m.dismissableLocked(task, true)
	return ok
}

// DiscardQueuedTask removes an unattempted queued task record. This is for
// failed/abandoned assignments that never reached a worker; it never discards
// running, blocked, reviewed or terminal work.
func (m *Manager) DiscardQueuedTask(ctx context.Context, taskID string) (Task, error) {
	if taskID == "" {
		return Task{}, ErrTaskNotFound
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	task, ok := m.tasks.Get(taskID)
	if !ok {
		return Task{}, ErrTaskNotFound
	}
	if task.Status != TaskQueued || task.Attempt != 0 || task.WriteScope.LeaseID != "" {
		return Task{}, fmt.Errorf("manager: task %s is not an unattempted queued task", taskID)
	}
	removed, found, err := m.tasks.Remove(taskID)
	if err != nil {
		return Task{}, err
	}
	if !found {
		return Task{}, ErrTaskNotFound
	}
	m.audit("task.discard", task.Assignee, task.ID, nil)
	return removed, nil
}

// DiscardOrphanQueuedTasks removes every queued task that was never assigned
// or attempted. It is the cleanup entry for tasks left by a failed assign.
func (m *Manager) DiscardOrphanQueuedTasks(ctx context.Context) ([]Task, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	removed := make([]Task, 0)
	for _, task := range m.tasks.List() {
		if task.Status != TaskQueued || task.Attempt != 0 || task.Assignee != "" || task.WriteScope.LeaseID != "" {
			continue
		}
		taskRemoved, ok, err := m.tasks.Remove(task.ID)
		if err != nil {
			return removed, err
		}
		if ok {
			removed = append(removed, taskRemoved)
			m.audit("task.discard", "", task.ID, map[string]any{"reason": "orphan_queued"})
		}
	}
	return removed, nil
}

// DismissOrphansRequest bounds a bulk sweep.
type DismissOrphansRequest struct {
	// IncludeReview also closes reviewed work whose worker is gone. Off by
	// default because a review is a deliverable, not litter.
	IncludeReview bool
	// MinAge skips tasks touched more recently than this, so a sweep does not
	// race a worker that is being torn down right now.
	MinAge time.Duration
}

// DismissOrphans closes every task that can no longer progress. This is the
// batch form of DismissTask: a manager that accumulates dead tasks — one per
// destroyed worker — should be able to clear them in one call instead of asking
// the operator for one command per task.
//
// A task that can still move is never touched, and one that fails to append
// stops the sweep rather than leaving the store half-written.
func (m *Manager) DismissOrphans(_ context.Context, req DismissOrphansRequest) ([]Task, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := time.Now().UTC()
	var closed []Task
	for _, task := range m.tasks.List() {
		if ok, _ := m.dismissableLocked(task, req.IncludeReview); !ok {
			continue
		}
		if req.MinAge > 0 && now.Sub(task.UpdatedAt) < req.MinAge {
			continue
		}
		m.leases.Release(task.WriteScope.LeaseID)
		task.WriteScope.LeaseID, task.WriteScope.LeaseExpiresAt = "", time.Time{}
		task.Status, task.BlockedReason = TaskDismissed, ""
		updated, err := m.appendTaskLocked(EventTaskDismissed, task)
		if err != nil {
			return closed, err
		}
		closed = append(closed, updated)
	}
	return closed, nil
}

// ReopenTask asks a worker to revise after needs_changes.
func (m *Manager) ReopenTask(ctx context.Context, taskID string) (Task, error) {
	return m.reopenTask(ctx, taskID, 0, "")
}

// ReopenTaskAttempt fences a revision to the exact task attempt being reviewed.
func (m *Manager) ReopenTaskAttempt(ctx context.Context, taskID string, attempt int, instance string) (Task, error) {
	if attempt < 1 || instance == "" {
		return Task{}, errors.New("manager: task attempt and worker instance are required")
	}
	return m.reopenTask(ctx, taskID, attempt, instance)
}

func (m *Manager) reopenTask(ctx context.Context, taskID string, attempt int, instance string) (Task, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	task, ok := m.tasks.Get(taskID)
	if !ok {
		return Task{}, ErrTaskNotFound
	}
	if attempt != 0 && (task.Attempt != attempt || task.WorkerInstance != instance) {
		return Task{}, errors.New("manager: task attempt changed; request fresh confirmation")
	}
	if task.Status != TaskChangesRequested {
		return Task{}, fmt.Errorf("manager: task %s is not changes_requested", taskID)
	}
	worker, ok := m.registry.Get(task.Assignee)
	if !ok {
		return Task{}, ErrWorkerNotFound
	}
	if instance != "" && (worker.WorkerInstance != instance || worker.Status == WorkerStopped) {
		return Task{}, errors.New("manager: worker instance changed or stopped; request fresh confirmation")
	}
	if worker.GWPSocket == "" || worker.GWPTokenFile == "" {
		return Task{}, fmt.Errorf("%w: %s", ErrWorkerReadOnly, task.Assignee)
	}
	if m.backend == nil {
		return Task{}, errors.New("manager: no backend")
	}
	if worker.Status == WorkerStopped {
		started, err := m.backend.StartWorker(ctx, worker)
		if err != nil {
			return Task{}, err
		}
		preserveWorkerWorkspaceMetadata(&started, worker)
		worker = started
	}
	if worker.Status == WorkerUnknown || worker.Status == WorkerFailed {
		return Task{}, fmt.Errorf("manager: worker %s is %s", task.Assignee, worker.Status)
	}
	if worker.HeartbeatStale(time.Now()) {
		return Task{}, fmt.Errorf("manager: worker %s heartbeat is stale; refresh status or create a new worker", task.Assignee)
	}
	if !worker.Dispatchable() {
		return Task{}, fmt.Errorf("manager: worker %s is not dispatchable (status=%s, provider=%s): %s", task.Assignee, worker.Status, worker.ProviderState, Brief(worker.ProviderIssue, 160))
	}
	for _, active := range m.activeWorkerTasksLocked(task.Assignee) {
		if active.ID != task.ID && active.Attempt > 0 && active.BlockedReason != "lease_expired" && active.BlockedReason != "worker_stopped" {
			return Task{}, fmt.Errorf("manager: worker %s is busy with task %s", task.Assignee, active.ID)
		}
	}
	if err := validateWorktreeTaskAssignment(worker, task); err != nil {
		return Task{}, err
	}
	recipientLock := m.boardRecipientLock(m.workerBoardName(worker))
	recipientLock.Lock()
	defer recipientLock.Unlock()
	priorTask := cloneTask(task)
	if priorTask.WriteScope.LeaseID != "" && priorTask.WorkerInstance != worker.WorkerInstance {
		priorTask.WriteScope.LeaseID, priorTask.WriteScope.LeaseExpiresAt = "", time.Time{}
	}
	priorWorker := worker
	if task.WriteScope.LeaseID != "" && task.WorkerInstance != worker.WorkerInstance {
		m.leases.Release(task.WriteScope.LeaseID)
		task.WriteScope.LeaseID, task.WriteScope.LeaseExpiresAt = "", time.Time{}
	}
	hadLease := task.WriteScope.LeaseID != ""
	if err := m.reserveLocked(&task, worker); err != nil {
		return Task{}, err
	}
	releaseNewLease := func() {
		if !hadLease {
			m.leases.Release(task.WriteScope.LeaseID)
		}
	}
	// A reopen is a new attempt: the attempt/instance fence changes, so the
	// worker's old events are rejected and the worker adopts the new values.
	task.Attempt++
	task.WorkerCursors, task.ReplayGap, task.RunID = nil, false, ""
	task.WorkerName = worker.Name
	task.WorkerInstance = worker.WorkerInstance
	task.SessionID = worker.SessionID
	task.PathGrants = m.PathGrants(task.Assignee)
	if task.WriteScope.Mode == "write" {
		task.WorktreeGrants = worktreePathGrants(worker)
	}
	task.Status, task.BlockedReason = TaskDispatching, ""
	task.Progress = TaskProgress{}
	task.Progress.LastProgressAt = time.Now().UTC()
	notesSeq := m.applyBoardNotesToTask(&task, worker)
	worker.Status = WorkerBusy
	if err := m.registry.Upsert(ctx, worker); err != nil {
		releaseNewLease()
		return Task{}, err
	}
	running, err := m.appendTaskLocked(EventTaskDispatching, task)
	if err != nil {
		releaseNewLease()
		return Task{}, err
	}
	payload, _ := json.Marshal(running)
	if err := m.backend.Send(ctx, worker, "task.reopen", payload); err != nil {
		var rejected *WorkerRejectedError
		if errors.As(err, &rejected) {
			rolledBack, rollbackErr := m.rollbackDispatchLocked(ctx, priorTask, priorWorker, task.WriteScope.LeaseID)
			if rollbackErr != nil {
				return Task{}, rollbackErr
			}
			if err := m.recordProviderRejectionLocked(ctx, priorWorker.ID, err); err != nil {
				return Task{}, err
			}
			return rolledBack, fmt.Errorf("manager: task %s reopen rejected: %w", task.ID, err)
		}
		latest, _ := m.tasks.Get(task.ID)
		latest.Status, latest.BlockedReason = TaskBlocked, "dispatch_unknown"
		reverted, saveErr := m.appendTaskLocked(EventTaskBlocked, latest)
		if saveErr != nil {
			return Task{}, saveErr
		}
		return reverted, fmt.Errorf("manager: task %s not reopened: %w", task.ID, err)
	}
	latest, _ := m.tasks.Get(task.ID)
	latest.Status = TaskRunning
	reopened, err := m.appendTaskLocked(EventTaskAssigned, latest)
	if err == nil {
		m.markBoardNotesRead(worker, notesSeq)
	}
	return reopened, err
}

func (m *Manager) rollbackDispatchLocked(ctx context.Context, priorTask Task, priorWorker Worker, attemptedLeaseID string) (Task, error) {
	if priorTask.WriteScope.LeaseID == "" && attemptedLeaseID != "" {
		m.leases.Release(attemptedLeaseID)
	}
	workerErr := error(nil)
	if current, ok := m.registry.Get(priorWorker.ID); ok {
		workerErr = m.restoreWorkerIdentityLocked(ctx, priorWorker, current)
	}
	rolledBack, taskErr := m.appendTaskLocked(EventTaskDispatchRejected, priorTask)
	return rolledBack, errors.Join(workerErr, taskErr)
}

func (m *Manager) recordProviderRejectionLocked(ctx context.Context, workerID string, dispatchErr error) error {
	var unavailable *WorkerProviderUnavailableError
	if !errors.As(dispatchErr, &unavailable) {
		return nil
	}
	worker, ok := m.registry.Get(workerID)
	if !ok {
		return ErrWorkerNotFound
	}
	worker.ProviderState, worker.ProviderIssue = ProviderNotReady, Brief(unavailable.Reason, 160)
	return m.registry.Upsert(ctx, worker)
}

// AskWorker sends a manager question to a worker.
func (m *Manager) AskWorker(ctx context.Context, req QuestionRequest) (Task, error) {
	if strings.TrimSpace(req.Body) == "" || len(req.Body) > 4096 {
		return Task{}, errors.New("manager: question body must be between 1 and 4096 bytes")
	}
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
	task.Questions = appendBounded(task.Questions, question, 64)
	if req.Blocking {
		task.Status, task.BlockedReason = TaskBlocked, "manager_question"
	}
	payload, _ := json.Marshal(TaskQuestion{Subscription: Subscription{TaskID: task.ID, Attempt: task.Attempt, WorkerInstance: task.WorkerInstance}, Question: question})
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
func (m *Manager) WorkerQuestion(ctx context.Context, req QuestionRequest) (Task, error) {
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
	if findQuestion(task.Questions, questionID) >= 0 {
		return m.appendWorkerTaskLocked(ctx, EventTaskProgress, task)
	}
	question := newQuestion(questionID, req, "worker")
	if !question.ExpiresAt.IsZero() && !time.Now().Before(question.ExpiresAt) {
		question.Status = "expired"
	}
	task.Questions = appendBounded(task.Questions, question, 64)
	if req.Blocking && question.Status == "open" {
		task.Status, task.BlockedReason = TaskBlocked, "question"
	}
	return m.appendWorkerTaskLocked(ctx, EventWorkerQuestion, task)
}

// AnswerQuestion answers an open question and sends manager.answer to the worker.
func (m *Manager) AnswerQuestion(ctx context.Context, req AnswerRequest) (Task, error) {
	if strings.TrimSpace(req.Answer) == "" || len(req.Answer) > 4096 {
		return Task{}, errors.New("manager: answer must be between 1 and 4096 bytes")
	}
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
	if q.Status != "open" || q.AskedBy != "worker" || !q.ExpiresAt.IsZero() && !time.Now().Before(q.ExpiresAt) {
		return Task{}, errors.New("manager: question is not an open worker question")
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
	payload, _ := json.Marshal(TaskQuestion{Subscription: Subscription{TaskID: task.ID, Attempt: task.Attempt, WorkerInstance: task.WorkerInstance}, Question: *q})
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
func (m *Manager) WorkerAnswer(ctx context.Context, req AnswerRequest) (Task, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	task, ok := m.tasks.Get(req.TaskID)
	if !ok {
		return Task{}, ErrTaskNotFound
	}
	if _, err := m.taskAttemptLocked(req.TaskID, req.Attempt, req.WorkerInstance); err != nil {
		return Task{}, err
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
	if req.Reject {
		q.Status = "rejected"
	}
	m.unblockQuestionLocked(&task)
	return m.appendWorkerTaskLocked(ctx, EventWorkerAnswer, task)
}

// Explain records a non-blocking worker explanation.
func (m *Manager) Explain(ctx context.Context, taskID string, attempt int, instance, body string) (Task, error) {
	if strings.TrimSpace(body) == "" || len(body) > 4096 {
		return Task{}, errors.New("manager: explanation must be between 1 and 4096 bytes")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	task, err := m.taskAttemptLocked(taskID, attempt, instance)
	if err != nil {
		return Task{}, err
	}
	task.Explanations = appendBounded(task.Explanations, Explanation{Body: body, CreatedAt: time.Now().UTC()}, 32)
	return m.appendWorkerTaskLocked(ctx, EventWorkerExplanation, task)
}

// Wait waits until a task settles (including situations requiring a person).
func (m *Manager) Wait(ctx context.Context, taskID string) (Task, error) {
	ticker := time.NewTicker(300 * time.Millisecond)
	defer ticker.Stop()
	for {
		// A sync failure is a fact about the worker, not a reason to hide the
		// task's last known state: keep it and surface it with a settled task or
		// a cancelled wait.
		var syncErr error
		if err := m.SyncTask(ctx, taskID); err != nil && ctx.Err() == nil {
			syncErr = err
		}
		task, ok := m.tasks.Get(taskID)
		if !ok {
			return Task{}, ErrTaskNotFound
		}
		switch task.Status {
		case TaskReview, TaskDone, TaskFailed, TaskBlocked:
			return task, syncErr
		}
		select {
		case <-ctx.Done():
			return task, errors.Join(ctx.Err(), syncErr)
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
	defer m.unlock()
	m.projectWrites.Wait()
	var err error
	if closer, ok := m.backend.(io.Closer); ok {
		err = closer.Close()
	}
	err = errors.Join(err, m.tasks.Snapshot())
	m.publishMu.Lock()
	m.shutdown = true
	close(m.events)
	close(m.wake)
	m.publishMu.Unlock()
	return err
}

func (m *Manager) appendTaskLocked(kind EventKind, task Task) (Task, error) {
	if m.closed {
		return Task{}, errors.New("manager: session closed")
	}
	updated, err := m.tasks.Append(kind, task)
	if err != nil {
		return Task{}, err
	}
	m.mirrorTaskEvent(kind, updated)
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
	if worker, ok := m.registry.Get(task.Assignee); !ok || worker.WorkerInstance != instance {
		return Task{}, errors.New("manager: worker changed since task dispatch")
	}
	if task.BlockedReason == "lease_expired" || task.BlockedReason == "worker_stopped" || task.BlockedReason == "worker_destroyed" || task.BlockedReason == "owner_exited" {
		return Task{}, errors.New("manager: task attempt is no longer active")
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
		case TaskQueued, TaskDispatching, TaskRunning, TaskBlocked, TaskReview, TaskChangesRequested:
			out = append(out, task)
		}
	}
	return out
}

func (m *Manager) blockWorkerTasksLocked(workerID, reason string, kind EventKind, status TaskStatus) error {
	for _, task := range m.activeWorkerTasksLocked(workerID) {
		leaseID := task.WriteScope.LeaseID
		task.Status, task.BlockedReason = status, reason
		settleTaskProgress(&task, settledTaskStep(task.Status))
		task.WriteScope.LeaseID = ""
		task.WriteScope.LeaseExpiresAt = time.Time{}
		if _, err := m.appendTaskLocked(kind, task); err != nil {
			return err
		}
		m.leases.Release(leaseID)
	}
	return nil
}

// Automatic shutdown preserves completed reviews while releasing any write
// lease; only unfinished attempts become blocked.
func (m *Manager) blockUnsettledWorkerTasksLocked(workerID, instance, reason string) error {
	for _, task := range m.activeWorkerTasksLocked(workerID) {
		if task.WorkerInstance != instance {
			continue
		}
		leaseID := task.WriteScope.LeaseID
		kind := EventTaskBlocked
		switch task.Status {
		case TaskReview, TaskChangesRequested:
			if leaseID == "" {
				continue
			}
			if task.Status == TaskReview {
				kind = EventTaskReview
			} else {
				kind = EventTaskChangesRequested
			}
		default:
			if task.Status == TaskBlocked && task.BlockedReason == reason && leaseID == "" {
				continue
			}
			task.Status, task.BlockedReason = TaskBlocked, reason
		}
		settleTaskProgress(&task, settledTaskStep(task.Status))
		task.WriteScope.LeaseID = ""
		task.WriteScope.LeaseExpiresAt = time.Time{}
		if _, err := m.appendTaskLocked(kind, task); err != nil {
			return err
		}
		m.leases.Release(leaseID)
	}
	return nil
}

func (m *Manager) setWorkerIdleLocked(workerID string) {
	if workerID == "" {
		return
	}
	if worker, ok := m.registry.Get(workerID); ok && worker.Status != WorkerStopped && worker.Status != WorkerDestroyed && worker.Status != WorkerUnknown && worker.Status != WorkerFailed {
		worker.Status = WorkerIdle
		_ = m.registry.Upsert(context.Background(), worker)
	}
}

func settledTaskStep(status TaskStatus) string {
	switch status {
	case TaskReview:
		return "Awaiting review"
	case TaskDone:
		return "Done"
	case TaskFailed:
		return "Failed"
	case TaskBlocked:
		return "Blocked"
	case TaskChangesRequested:
		return "Changes requested"
	case TaskDismissed:
		return "Dismissed"
	default:
		return ""
	}
}

// settleTaskProgress replaces live activity with a stable terminal step so
// settled work never keeps advertising a streaming response or a running tool.
func settleTaskProgress(task *Task, step string) {
	task.Progress.Step = step
	task.Progress.ActiveTool, task.Progress.ActiveToolID = "", ""
	task.Progress.ToolStartedAt = time.Time{}
	task.Progress.ActiveTools = nil
	task.Progress.ActiveToolsSet = true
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
	wake := event.WakesManager()
	if task, ok := payload.(Task); kind == EventWorkerQuestion && ok {
		last := task.Questions[len(task.Questions)-1]
		wake = last.Blocking && last.Status == "open"
	}
	if wake {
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
