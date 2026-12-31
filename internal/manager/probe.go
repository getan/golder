package manager

import (
	"context"
	"errors"
	"sync"
	"time"
)

const (
	// registryProbeAfter is how long a worker may go unseen by pane discovery
	// before the manager asks it directly.
	registryProbeAfter = 3 * time.Second
	// registryProbeBudget caps one round of probes. Workers still unprobed when
	// it expires are left untouched rather than guessed at.
	registryProbeBudget = 8 * time.Second
	// registryProbeLimit bounds concurrent probes so a large registry does not
	// open one socket per worker at once.
	registryProbeLimit = 8
)

// workerProbe is one control-plane liveness answer.
type workerProbe struct {
	alive     bool
	err       error
	refreshed *Worker
	reason    string
}

func probeFailure(p workerProbe) string {
	if p.err != nil {
		return p.err.Error()
	}
	return "control probe failed"
}

// probeWorkers asks each worker for a liveness answer concurrently, inside one
// shared budget. A probe that times out or is cut short is absent from the
// result: an inconclusive round is not evidence that a worker died, and reading
// it as one would downgrade a healthy worker on a slow host.
func (m *Manager) probeWorkers(ctx context.Context, workers []Worker) map[string]workerProbe {
	if len(workers) == 0 || m.backend == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, registryProbeBudget)
	defer cancel()
	var (
		mu  sync.Mutex
		out = make(map[string]workerProbe, len(workers))
		sem = make(chan struct{}, registryProbeLimit)
		wg  sync.WaitGroup
	)
	for _, worker := range workers {
		wg.Add(1)
		go func(worker Worker) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
			case <-ctx.Done():
				return
			}
			defer func() { <-sem }()
			paneChecked := false
			if checker, ok := m.backend.(WorkerPaneChecker); ok {
				available, paneErr := checker.WorkerPaneAvailable(ctx, worker)
				if paneErr != nil {
					// The workspace answer is inconclusive; leave the record
					// untouched and keep counting it conservatively.
					return
				}
				paneChecked = true
				if !available {
					mu.Lock()
					out[worker.ID] = workerProbe{
						alive: false, err: errors.New("worker pane is no longer available"), reason: WorkerReasonPaneMissing,
					}
					mu.Unlock()
					return
				}
			}
			var refreshed *Worker
			var err error
			if worker.Status == WorkerUnknown {
				if refresher, ok := m.backend.(interface {
					RefreshWorker(context.Context, Worker) (Worker, error)
				}); ok {
					var current Worker
					current, err = refresher.RefreshWorker(ctx, worker)
					if err == nil {
						refreshed = &current
					}
				} else {
					err = errors.New("worker readiness cannot be refreshed")
				}
			} else {
				err = m.backend.Send(ctx, worker, "ping", nil)
			}
			if err != nil && (ctx.Err() != nil ||
				errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled)) {
				// No answer is not the same answer as a refusal.
				return
			}
			reason := ""
			if err != nil {
				if paneChecked {
					reason = WorkerReasonGWPUnreachable
				} else if worker.Status != WorkerUnknown {
					reason = WorkerReasonProcessExited
				}
			}
			mu.Lock()
			out[worker.ID] = workerProbe{alive: err == nil, err: err, refreshed: refreshed, reason: reason}
			mu.Unlock()
		}(worker)
	}
	wg.Wait()
	return out
}
