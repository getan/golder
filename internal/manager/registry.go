package manager

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"
)

var ErrWorkerNotFound = errors.New("manager: worker not found")

type Registry struct {
	mu      sync.RWMutex
	path    string
	workers map[string]Worker
}

func OpenRegistry(path string) (*Registry, error) {
	r := &Registry{path: path, workers: make(map[string]Worker)}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return r, nil
	}
	if err != nil {
		return nil, err
	}
	var rows []Worker
	if err := json.Unmarshal(data, &rows); err != nil {
		return nil, err
	}
	for _, row := range rows {
		r.workers[row.ID] = row
	}
	return r, nil
}

func (r *Registry) Upsert(_ context.Context, worker Worker) error {
	if worker.ID == "" {
		return errors.New("manager: empty worker id")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	worker.LastSeenAt = time.Now().UTC()
	if prior, ok := r.workers[worker.ID]; ok {
		if worker.GWPSocket == "" {
			worker.GWPSocket = prior.GWPSocket
		}
		if worker.GWPTokenFile == "" {
			worker.GWPTokenFile = prior.GWPTokenFile
		}
		if worker.Name == "" {
			worker.Name = prior.Name
		}
		// A discovery scan reports what it can see (a pane exists), not what the
		// worker is doing. A busy worker stays busy until its task settles.
		if prior.Status == WorkerBusy && worker.Status == WorkerReady {
			worker.Status = prior.Status
		}
		if worker.Project == "" {
			worker.Project = prior.Project
		}
		if worker.Provider == "" {
			worker.Provider = prior.Provider
		}
		if worker.Model == "" {
			worker.Model = prior.Model
		}
		if worker.Thinking == "" {
			worker.Thinking = prior.Thinking
		}
		if worker.Role == "" {
			worker.Role = prior.Role
		}
		if len(worker.Capabilities) == 0 {
			worker.Capabilities = prior.Capabilities
		}
		if worker.StartedAt.IsZero() {
			worker.StartedAt = prior.StartedAt
		}
	}
	if worker.StartedAt.IsZero() {
		worker.StartedAt = time.Now().UTC()
	}
	r.workers[worker.ID] = worker
	return r.persistLocked()
}

func (r *Registry) Remove(_ context.Context, id string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.workers[id]; !ok {
		return ErrWorkerNotFound
	}
	delete(r.workers, id)
	return r.persistLocked()
}

func (r *Registry) Get(id string) (Worker, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	worker, ok := r.workers[id]
	return worker, ok
}

// restore writes back a prior worker record verbatim. Dispatch rollback must
// not go through Upsert's busy-state merge heuristic, which would otherwise
// keep the transient busy status instead of restoring the prior snapshot.
func (r *Registry) restore(worker Worker) error {
	if worker.ID == "" {
		return errors.New("manager: empty worker id")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.workers[worker.ID]; !ok {
		return nil
	}
	r.workers[worker.ID] = worker
	return r.persistLocked()
}

// A failed probe must not refresh the last successful observation.
func (r *Registry) setStatus(_ context.Context, id string, status WorkerStatus) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	worker, ok := r.workers[id]
	if !ok || worker.Status == status {
		return nil
	}
	worker.Status = status
	r.workers[id] = worker
	return r.persistLocked()
}

// requireRevalidation keeps historical identities but never treats a saved
// readiness snapshot as proof that the same process is still in control.
func (r *Registry) requireRevalidation() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	changed := false
	for id, worker := range r.workers {
		if worker.Status == WorkerStopped || worker.Status == WorkerDestroyed {
			continue
		}
		worker.Status, worker.Reason = WorkerUnknown, WorkerReasonHelloPending
		worker.ProviderState = ""
		r.workers[id] = worker
		changed = true
	}
	if changed {
		return r.persistLocked()
	}
	return nil
}

func (r *Registry) List() []Worker {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]Worker, 0, len(r.workers))
	for _, worker := range r.workers {
		out = append(out, worker)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

func (r *Registry) persistLocked() error {
	rows := make([]Worker, 0, len(r.workers))
	for _, worker := range r.workers {
		rows = append(rows, worker)
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].ID < rows[j].ID })
	return writeJSONAtomic(r.path, rows)
}

func writeJSONAtomic(path string, value any) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".golder-manager-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := json.NewEncoder(tmp).Encode(value); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpName, path)
}
