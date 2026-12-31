package manager

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

const (
	// DefaultIdleWorkerReapAfter is how long a reusable idle worker is kept
	// before its process/pane and registry entry are reclaimed. Active workers
	// and workers with schedules are never reaped.
	DefaultIdleWorkerReapAfter = 30 * time.Minute
	// DefaultTerminalWorkerRetention keeps stopped/failed worker records long
	// enough for inspection while bounding durable registry growth.
	DefaultTerminalWorkerRetention = 4 * time.Hour
)

// WorkerSweepOptions controls the automatic worker garbage collector.
// A zero duration disables that class of cleanup.
type WorkerSweepOptions struct {
	IdleAfter         time.Duration
	TerminalRetention time.Duration
	// Keep protects a worker from cleanup (for example a worker that still has
	// a conversation-owned schedule).
	Keep func(Worker) bool
}

// WorkerSweepResult reports what one sweep reclaimed or could not reclaim.
type WorkerSweepResult struct {
	Reaped   []string
	Warnings []string
}

func workerDurationEnv(name string, fallback time.Duration) time.Duration {
	raw, ok := os.LookupEnv(name)
	if !ok {
		return fallback
	}
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return fallback
	}
	secs, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || secs < 0 || secs > int64((24*365*time.Hour)/time.Second) {
		return fallback
	}
	return time.Duration(secs) * time.Second
}

// DefaultWorkerSweepOptions mirrors the session's environment knobs. Set
// GOLDER_SWARM_IDLE_WORKER_REAP_SECS=0 or
// GOLDER_SWARM_TERMINAL_WORKER_RETENTION_SECS=0 to disable that sweep.
func DefaultWorkerSweepOptions() WorkerSweepOptions {
	return WorkerSweepOptions{
		IdleAfter:         workerDurationEnv("GOLDER_SWARM_IDLE_WORKER_REAP_SECS", DefaultIdleWorkerReapAfter),
		TerminalRetention: workerDurationEnv("GOLDER_SWARM_TERMINAL_WORKER_RETENTION_SECS", DefaultTerminalWorkerRetention),
	}
}

type workerSweepCandidate struct {
	worker Worker
	reason string
}

func workerIsTerminal(worker Worker) bool {
	switch worker.Status {
	case WorkerStopped, WorkerFailed, WorkerDestroyed:
		return true
	case WorkerUnknown:
		return worker.Reason == WorkerReasonProcessExited || worker.Reason == WorkerReasonPaneMissing
	default:
		return false
	}
}

func workerIsReusableIdle(status WorkerStatus) bool {
	return status == WorkerIdle || status == WorkerReady
}

// workerLastActivityLocked returns the newest task activity for this worker.
// For idle/reusable workers LastSeenAt is deliberately ignored because the
// registry heartbeat refreshes it even while no work is happening.
func (m *Manager) workerLastActivityLocked(worker Worker, terminal bool) time.Time {
	last := worker.StartedAt
	for _, task := range m.tasks.List() {
		if task.Assignee != worker.ID {
			continue
		}
		if task.CreatedAt.After(last) {
			last = task.CreatedAt
		}
		if task.UpdatedAt.After(last) {
			last = task.UpdatedAt
		}
	}
	if terminal && worker.LastSeenAt.After(last) {
		last = worker.LastSeenAt
	}
	if last.IsZero() {
		last = worker.LastSeenAt
	}
	return last
}

// SweepWorkers reclaims unused workers while preserving idle workers that are
// still inside the reuse window. It never touches a worker with an active task
// and rechecks the instance under the destroy lock before acting.
func (m *Manager) SweepWorkers(ctx context.Context, now time.Time, opts WorkerSweepOptions) WorkerSweepResult {
	result := WorkerSweepResult{Reaped: []string{}, Warnings: []string{}}
	if m == nil {
		return result
	}
	if ctx == nil {
		ctx = context.Background()
	}
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return result
	}
	candidates := make([]workerSweepCandidate, 0, 4)
	for _, worker := range m.registry.List() {
		if len(m.activeWorkerTasksLocked(worker.ID)) != 0 {
			continue
		}
		terminal := workerIsTerminal(worker)
		if !terminal && !workerIsReusableIdle(worker.Status) {
			continue
		}
		last := m.workerLastActivityLocked(worker, terminal)
		var threshold time.Duration
		var reason string
		if terminal {
			threshold, reason = opts.TerminalRetention, "terminal_retention"
		} else {
			threshold, reason = opts.IdleAfter, "idle_reuse_window"
		}
		if threshold <= 0 || last.IsZero() || now.Sub(last) < threshold {
			continue
		}
		candidates = append(candidates, workerSweepCandidate{worker: worker, reason: reason})
	}
	m.mu.Unlock()

	for _, candidate := range candidates {
		if opts.Keep != nil && opts.Keep(candidate.worker) {
			continue
		}
		if ctx.Err() != nil {
			result.Warnings = append(result.Warnings, "worker cleanup cancelled: "+ctx.Err().Error())
			break
		}
		// This is an automatic stop, not an operator action. Use the guarded
		// path so a pane claimed by another agent is never closed.
		if err := m.StopOwnedWorkerInstance(ctx, candidate.worker.ID, candidate.worker.WorkerInstance); err != nil {
			if errors.Is(err, ErrWorkerNotFound) {
				continue
			}
			result.Warnings = append(result.Warnings, fmt.Sprintf("%s: %v", candidate.worker.ID, Brief(err.Error(), 160)))
			continue
		}
		err := m.DestroyWorkerInstance(ctx, candidate.worker.ID, candidate.worker.WorkerInstance, false)
		if err != nil {
			if errors.Is(err, ErrWorkerNotFound) {
				continue
			}
			result.Warnings = append(result.Warnings, fmt.Sprintf("%s: %v", candidate.worker.ID, Brief(err.Error(), 160)))
			continue
		}
		m.audit("worker.reap", candidate.worker.ID, "", map[string]any{"reason": candidate.reason})
		result.Reaped = append(result.Reaped, candidate.worker.ID)
	}
	return result
}
