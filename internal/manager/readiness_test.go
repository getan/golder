package manager

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestProviderNotReadyRejectsAssignmentBeforeMutation(t *testing.T) {
	ctx := t.Context()
	backend := newFakeBackend()
	m, err := NewManager(t.TempDir(), backend)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	project := t.TempDir()
	worker, err := m.CreateWorker(ctx, CreateWorkerRequest{Name: "w", Project: project, Capabilities: []string{"read", "write"}})
	if err != nil {
		t.Fatal(err)
	}
	worker.ProviderState, worker.ProviderIssue = ProviderNotReady, "credential unavailable"
	if err := m.registry.Upsert(ctx, worker); err != nil {
		t.Fatal(err)
	}
	task, err := m.CreateTask(ctx, CreateTaskRequest{Goal: "write", Repo: project, Mode: "write"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.AssignTask(ctx, task.ID, worker.ID); err == nil || !strings.Contains(err.Error(), "credential unavailable") {
		t.Fatalf("assignment error = %v", err)
	}
	got, _ := m.Task(task.ID)
	if got.Status != TaskQueued || got.Attempt != 0 || got.Assignee != "" || len(m.Leases()) != 0 {
		t.Fatalf("rejected assignment changed task or authorization: %+v", got)
	}
	if len(backend.sends) != 0 {
		t.Fatal("unready worker received a task")
	}
	view := m.View(time.Now())
	if len(view.Workers) != 1 || view.Workers[0].Dispatchable || view.Workers[0].ProviderIssue != worker.ProviderIssue {
		t.Fatalf("unready projection = %+v", view)
	}
}

func TestCredentialRefreshRejectionRestoresTaskAndUpdatesReadiness(t *testing.T) {
	backend := newFakeBackend()
	m, err := NewManager(t.TempDir(), backend)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = m.Close() })
	project := t.TempDir()
	worker, err := m.CreateWorker(t.Context(), CreateWorkerRequest{Name: "w", Project: project})
	if err != nil {
		t.Fatal(err)
	}
	task, err := m.CreateTask(t.Context(), CreateTaskRequest{Goal: "write", Repo: project, Mode: "write"})
	if err != nil {
		t.Fatal(err)
	}
	backend.mu.Lock()
	backend.sendErr = &WorkerRejectedError{Err: &WorkerProviderUnavailableError{Reason: "selected provider credential is unavailable"}}
	backend.mu.Unlock()
	if _, err := m.AssignTask(t.Context(), task.ID, worker.ID); err == nil {
		t.Fatal("dispatch succeeded after credential refresh failed")
	}
	task, _ = m.Task(task.ID)
	worker, _ = m.WorkersByID(worker.ID)
	if task.Status != TaskQueued || task.Attempt != 0 || len(m.Leases()) != 0 || worker.ProviderState != ProviderNotReady || worker.Dispatchable() {
		t.Fatalf("rejected dispatch state: task=%+v worker=%+v", task, worker)
	}
	log, err := os.ReadFile(filepath.Join(m.root, "tasks.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(log), `"kind":"task.assigned"`) || !strings.Contains(string(log), `"kind":"task.dispatching"`) || !strings.Contains(string(log), `"kind":"task.dispatch_rejected"`) {
		t.Fatalf("rejected dispatch wrote an incorrect event history: %s", log)
	}
}

func TestDispatchableRequiresReadyIdleAndAuthenticatedEndpoint(t *testing.T) {
	worker := Worker{GWPSocket: "socket", GWPTokenFile: "token", ProviderState: ProviderReady, Status: WorkerReady}
	if !worker.Dispatchable() {
		t.Fatal("ready worker rejected")
	}
	for _, status := range []WorkerStatus{WorkerStarting, WorkerBusy, WorkerStopping, WorkerStopped, WorkerFailed, WorkerUnknown, WorkerDestroyed} {
		worker.Status = status
		if worker.Dispatchable() {
			t.Errorf("%s was dispatchable", status)
		}
	}
	worker.Status = WorkerIdle
	for _, state := range []ProviderReadiness{"", ProviderNotReady} {
		worker.ProviderState = state
		if worker.Dispatchable() {
			t.Errorf("provider state %q was dispatchable", state)
		}
	}
}

func TestKeylessReadinessOnlyForLocalEndpoints(t *testing.T) {
	for _, tc := range []struct {
		provider, endpoint string
		want               bool
	}{
		{"ollama", "", true},
		{"openai", "http://127.0.0.1:9000/v1", true},
		{"openai", "http://[::1]:9000/v1", true},
		{"openai", "http://localhost:9000/v1", true},
		{"openai", "https://localhost.example.test/v1", false},
		{"openai", "https://api.example.test/v1", false},
		{"openai", "", false},
	} {
		launch := WorkerLaunch{Provider: tc.provider, BaseURL: tc.endpoint}
		if got := launch.PermitsAnonymous(); got != tc.want {
			t.Errorf("%s %s: anonymous=%t want %t", tc.provider, tc.endpoint, got, tc.want)
		}
	}
}

type refreshBackend struct {
	*fakeBackend
	refreshed Worker
	refreshes int
}

func (b *refreshBackend) RefreshWorker(_ context.Context, _ Worker) (Worker, error) {
	b.refreshes++
	return b.refreshed, nil
}

func TestUnknownWorkerRevalidatesHelloBeforeRecovery(t *testing.T) {
	backend := &refreshBackend{fakeBackend: newFakeBackend()}
	m, err := NewManager(t.TempDir(), backend)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	worker, err := m.CreateWorker(t.Context(), CreateWorkerRequest{Name: "w", Project: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	backend.refreshed = worker
	backend.refreshed.ProviderState, backend.refreshed.ProviderIssue = ProviderNotReady, "missing credential"
	worker.Status, worker.LastError = WorkerUnknown, "connection lost"
	if err := m.registry.Upsert(t.Context(), worker); err != nil {
		t.Fatal(err)
	}
	if err := m.SyncRegistry(t.Context()); err != nil {
		t.Fatal(err)
	}
	got, _ := m.WorkersByID(worker.ID)
	if backend.refreshes != 1 || got.ProviderState != ProviderNotReady || got.ProviderIssue != "missing credential" || got.Dispatchable() {
		t.Fatalf("recovered without readiness: %+v, refreshes=%d", got, backend.refreshes)
	}
}

func TestPersistedWorkersRequireRevalidationBeforeDispatch(t *testing.T) {
	backend := &refreshBackend{fakeBackend: newFakeBackend()}
	m, err := NewManager(t.TempDir(), backend)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = m.Close() })
	worker, err := m.CreateWorker(t.Context(), CreateWorkerRequest{Name: "w", Project: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	backend.refreshed = worker
	if err := m.RequireRevalidation(); err != nil {
		t.Fatal(err)
	}
	got, _ := m.WorkersByID(worker.ID)
	if got.Status != WorkerUnknown || got.ProviderState != "" || got.Dispatchable() {
		t.Fatalf("saved readiness was trusted: %+v", got)
	}
	if err := m.SyncRegistry(t.Context()); err != nil {
		t.Fatal(err)
	}
	got, _ = m.WorkersByID(worker.ID)
	if backend.refreshes != 1 || !got.Dispatchable() {
		t.Fatalf("verified worker was not restored: %+v, refreshes=%d", got, backend.refreshes)
	}
}
