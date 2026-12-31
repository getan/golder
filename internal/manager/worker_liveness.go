package manager

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// WorkerPaneChecker is the optional backend capability that distinguishes a
// closed pane from an inconclusive control-socket probe.
type WorkerPaneChecker interface {
	WorkerPaneAvailable(context.Context, Worker) (bool, error)
}

func workerRef(worker Worker) string {
	if worker.Name != "" {
		return worker.Name
	}
	return worker.ID
}

// EnsureWorkerDispatchable is the fail-fast preflight for reusing a worker. It
// checks the exact instance, pane existence (when the backend can answer) and
// liveness, so an unreachable pane cannot create an orphaned queued task.
func (m *Manager) EnsureWorkerDispatchable(ctx context.Context, workerID, instance string) (Worker, error) {
	if m == nil || m.backend == nil {
		return Worker{}, errors.New("manager: worker backend unavailable")
	}
	worker, ok := m.registry.Get(workerID)
	if !ok {
		return Worker{}, ErrWorkerNotFound
	}
	if instance != "" && worker.WorkerInstance != instance {
		return Worker{}, errors.New("manager: worker instance changed; request fresh confirmation")
	}
	if worker.Status == WorkerStopped || worker.Status == WorkerDestroyed || worker.Status == WorkerFailed || worker.Status == WorkerUnknown {
		return Worker{}, unavailableWorkerError(worker)
	}
	_, hasPaneChecker := m.backend.(WorkerPaneChecker)
	needsProbe := hasPaneChecker || worker.HeartbeatStale(time.Now()) || !worker.Dispatchable()
	if !needsProbe {
		return worker, nil
	}
	probed := m.probeWorkers(ctx, []Worker{worker})
	result, ok := probed[worker.ID]
	if !ok {
		return Worker{}, fmt.Errorf("manager: worker %s liveness could not be confirmed; retry or create a new worker", workerRef(worker))
	}
	if !result.alive {
		if result.reason == "" {
			result.reason = WorkerReasonGWPUnreachable
		}
		m.mu.Lock()
		err := m.applyProbeFailureLocked(ctx, worker, result)
		m.mu.Unlock()
		if err != nil {
			return Worker{}, err
		}
		if result.reason == WorkerReasonPaneMissing || result.reason == WorkerReasonProcessExited {
			return Worker{}, fmt.Errorf("manager: worker %s pane is no longer available; create a new worker", workerRef(worker))
		}
		return Worker{}, fmt.Errorf("manager: worker %s is unreachable (%s); create a new worker", workerRef(worker), result.reason)
	}
	m.mu.Lock()
	current, ok := m.registry.Get(workerID)
	if !ok || current.WorkerInstance != worker.WorkerInstance {
		m.mu.Unlock()
		return Worker{}, errors.New("manager: worker instance changed; request fresh confirmation")
	}
	if result.refreshed != nil {
		refreshed := *result.refreshed
		preserveWorkerWorkspaceMetadata(&refreshed, current)
		refreshed.Reason, refreshed.LastError = "", ""
		current = refreshed
	}
	if err := m.registry.Upsert(ctx, current); err != nil {
		m.mu.Unlock()
		return Worker{}, err
	}
	updated, _ := m.registry.Get(workerID)
	m.mu.Unlock()
	// Busy/readiness admission stays in AssignTask so policy and provider
	// binding checks keep their established precedence. This preflight only
	// establishes that the exact pane/instance is live when it returns.
	return updated, nil
}

func unavailableWorkerError(worker Worker) error {
	if worker.Status == WorkerUnknown && (worker.Reason == WorkerReasonPaneMissing || worker.Reason == WorkerReasonProcessExited) {
		return fmt.Errorf("manager: worker %s pane is no longer available; create a new worker", workerRef(worker))
	}
	return fmt.Errorf("manager: worker %s is %s; create a new worker", workerRef(worker), worker.Status)
}

func (m *Manager) applyProbeFailureLocked(ctx context.Context, worker Worker, result workerProbe) error {
	current, ok := m.registry.Get(worker.ID)
	if !ok || current.WorkerInstance != worker.WorkerInstance || current.Status == WorkerStopped {
		return nil
	}
	reason := result.reason
	if reason == "" {
		reason = current.Reason
	}
	if reason == "" {
		reason = WorkerReasonGWPUnreachable
	}
	current.Status, current.Reason = WorkerUnknown, reason
	current.LastError = Brief(probeFailure(result), 160)
	return m.registry.Upsert(ctx, current)
}
