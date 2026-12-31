package manager

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

type paneCheckBackend struct {
	*fakeBackend
	paneMu    sync.Mutex
	available map[string]bool
	paneErr   error
}

func newPaneCheckBackend() *paneCheckBackend {
	return &paneCheckBackend{fakeBackend: newFakeBackend(), available: map[string]bool{}}
}

func (b *paneCheckBackend) WorkerPaneAvailable(_ context.Context, worker Worker) (bool, error) {
	b.paneMu.Lock()
	defer b.paneMu.Unlock()
	if b.paneErr != nil {
		return true, b.paneErr
	}
	if available, ok := b.available[worker.ID]; ok {
		return available, nil
	}
	return true, nil
}

func setTestRegistryWorker(m *Manager, worker Worker) {
	m.registry.mu.Lock()
	m.registry.workers[worker.ID] = worker
	m.registry.mu.Unlock()
}

func TestEnsureWorkerDispatchableStaleRecoversThenPaneMissingFails(t *testing.T) {
	ctx := t.Context()
	backend := newPaneCheckBackend()
	m, err := NewManager(filepath.Join(t.TempDir(), "manager"), backend)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = m.Close() })
	worker, err := m.CreateWorker(ctx, CreateWorkerRequest{Name: "observe-probe", Project: t.TempDir(), Template: "read-only"})
	if err != nil {
		t.Fatal(err)
	}
	worker, _ = m.WorkersByID(worker.ID)
	worker.Status = WorkerIdle
	worker.LastSeenAt = time.Now().UTC().Add(-20 * time.Second)
	setTestRegistryWorker(m, worker)

	view := ProjectView(m.Workers(), nil, time.Now())
	row := view.Workers[0]
	if row.WorkerReason != WorkerReasonStaleHeartbeat || row.Dispatchable {
		t.Fatalf("stale view row = %+v", row)
	}
	recovered, err := m.EnsureWorkerDispatchable(ctx, worker.ID, worker.WorkerInstance)
	if err != nil {
		t.Fatalf("stale live worker preflight failed: %v", err)
	}
	if !recovered.DispatchableAt(time.Now()) || recovered.HeartbeatStale(time.Now()) {
		t.Fatalf("recovered worker = %+v", recovered)
	}

	backend.paneMu.Lock()
	backend.available[worker.ID] = false
	backend.paneMu.Unlock()
	if _, err := m.EnsureWorkerDispatchable(ctx, worker.ID, worker.WorkerInstance); err == nil || !strings.Contains(err.Error(), "pane is no longer available") {
		t.Fatalf("closed-pane preflight error = %v", err)
	}
	gone, _ := m.WorkersByID(worker.ID)
	if gone.Status != WorkerUnknown || gone.Reason != WorkerReasonPaneMissing || gone.Dispatchable() || WorkerCountsTowardLimit(gone) {
		t.Fatalf("closed-pane worker = %+v", gone)
	}
}

func TestSyncRegistryPaneMissingMarksUnreachableAndInconclusivePreserves(t *testing.T) {
	ctx := t.Context()
	backend := newPaneCheckBackend()
	m, err := NewManager(filepath.Join(t.TempDir(), "manager"), backend)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = m.Close() })

	closed, err := m.CreateWorker(ctx, CreateWorkerRequest{Name: "closed", Project: t.TempDir(), Template: "read-only"})
	if err != nil {
		t.Fatal(err)
	}
	backend.fakeBackend.mu.Lock()
	delete(backend.fakeBackend.workers, closed.ID)
	backend.fakeBackend.mu.Unlock()
	backend.paneMu.Lock()
	backend.available[closed.ID] = false
	backend.paneMu.Unlock()
	closed, _ = m.WorkersByID(closed.ID)
	closed.Status = WorkerIdle
	closed.LastSeenAt = time.Now().UTC().Add(-time.Minute)
	setTestRegistryWorker(m, closed)
	if err := m.SyncRegistry(ctx); err != nil {
		t.Fatal(err)
	}
	got, _ := m.WorkersByID(closed.ID)
	if got.Status != WorkerUnknown || got.Reason != WorkerReasonPaneMissing || got.Dispatchable() || WorkerCountsTowardLimit(got) {
		t.Fatalf("pane-missing sync worker = %+v", got)
	}

	uncertain, err := m.CreateWorker(ctx, CreateWorkerRequest{Name: "uncertain", Project: t.TempDir(), Template: "read-only"})
	if err != nil {
		t.Fatal(err)
	}
	backend.fakeBackend.mu.Lock()
	delete(backend.fakeBackend.workers, uncertain.ID)
	backend.fakeBackend.mu.Unlock()
	backend.paneMu.Lock()
	backend.paneErr = errors.New("workspace status unavailable")
	backend.paneMu.Unlock()
	uncertain, _ = m.WorkersByID(uncertain.ID)
	uncertain.Status = WorkerIdle
	uncertain.LastSeenAt = time.Now().UTC().Add(-time.Minute)
	setTestRegistryWorker(m, uncertain)
	if err := m.SyncRegistry(ctx); err != nil {
		t.Fatal(err)
	}
	got, _ = m.WorkersByID(uncertain.ID)
	if got.Status != WorkerIdle || got.DispatchableAt(time.Now()) || !WorkerCountsTowardLimit(got) {
		t.Fatalf("inconclusive probe worker = %+v", got)
	}
}
