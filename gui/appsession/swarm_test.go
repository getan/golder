package appsession

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/getan/golder/internal/agentcore"
	"github.com/getan/golder/internal/agenttool"
	"github.com/getan/golder/internal/manager"
	"github.com/getan/golder/internal/permissions"
	"github.com/getan/golder/internal/runtime"
	"github.com/getan/golder/internal/session"
	"github.com/getan/golder/internal/swarmlease"
)

type guiSwarmTestBackend struct {
	mu      sync.Mutex
	workers map[string]manager.Worker
	stopped int
	owner   *swarmlease.Lease
}

func (b *guiSwarmTestBackend) SetSwarmOwner(owner *swarmlease.Lease, _ string) { b.owner = owner }
func (b *guiSwarmTestBackend) ListWorkers(context.Context) ([]manager.Worker, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	var workers []manager.Worker
	for _, w := range b.workers {
		workers = append(workers, w)
	}
	return workers, nil
}
func (b *guiSwarmTestBackend) CreateWorker(_ context.Context, req manager.CreateWorkerRequest) (manager.Worker, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.workers == nil {
		b.workers = make(map[string]manager.Worker)
	}
	w := manager.Worker{ID: req.Name, Name: req.Name, Project: req.Project, WorkerInstance: "instance-" + req.Name,
		Template: req.Template, Status: manager.WorkerReady, ProviderState: manager.ProviderReady,
		Provider: req.Launch.Provider, Model: req.Launch.Model, PermissionMode: req.Launch.Permissions,
		GWPSocket: "fixture-socket", GWPTokenFile: "fixture-token"}
	b.workers[w.ID] = w
	return w, nil
}
func (b *guiSwarmTestBackend) StartWorker(_ context.Context, w manager.Worker) (manager.Worker, error) {
	return w, nil
}
func (b *guiSwarmTestBackend) StopWorker(_ context.Context, _ manager.Worker) error { return nil }
func (b *guiSwarmTestBackend) StopOwnedWorker(_ context.Context, _ manager.Worker) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.stopped++
	return nil
}
func (b *guiSwarmTestBackend) DestroyWorker(_ context.Context, _ manager.Worker, _ bool) error {
	return nil
}
func (b *guiSwarmTestBackend) Send(_ context.Context, _ manager.Worker, _ string, _ json.RawMessage) error {
	return nil
}

func TestGUISwarmToggleAndSessionLifecycle(t *testing.T) {
	t.Setenv("GOLDER_HOME", t.TempDir())
	store, err := session.NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	backend := &guiSwarmTestBackend{}
	tool := &agenttool.SwarmTool{}
	taskTool := runtime.NewTaskTool(nil, nil)
	c := New(Options{GUI: true, Model: "test-model", ProviderName: "test-provider", Cwd: t.TempDir(), Store: store,
		Tools: []agentcore.AgentTool{tool, taskTool}, Permissions: permissions.New(permissions.Auto),
		NewSwarmBackend: func(string) manager.Backend { return backend }})
	if err := c.Open(t.Context()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	if err := c.SetSwarmEnabled(true); err != nil {
		t.Fatal(err)
	}
	if !c.StatusSnapshot().SwarmEnabled || backend.owner == nil || !c.agentCtx.ActivatedTools["swarm"] {
		t.Fatal("GUI swarm was not bound to the session and tool")
	}
	cfg := c.buildConfig()
	if cfg.SyncTools == nil || cfg.Batch.BeforeToolCall == nil {
		t.Fatal("swarm routing was not installed in the GUI run")
	}
	cfg.SyncTools(t.Context(), c.agentCtx)
	if !strings.Contains(c.agentCtx.SystemPrompt, "# Swarm delegation mode") {
		t.Fatal("GUI coordinator did not receive the shared swarm guide")
	}
	for _, item := range c.agentCtx.Tools {
		if item.Name() == "task" {
			t.Fatal("task tool remained advertised in swarm mode")
		}
	}
	if decision := cfg.Batch.BeforeToolCall(t.Context(), agentcore.AgentToolCall{Name: "task"}); decision == nil || !decision.Block {
		t.Fatal("swarm mode did not block stale task calls")
	}
	c.mu.Lock()
	c.running = true
	c.mu.Unlock()
	if err := c.SetSwarmEnabled(false); !errors.Is(err, ErrBusy) {
		t.Fatalf("changing routing mid-turn = %v, want ErrBusy", err)
	}
	c.mu.Lock()
	c.running = false
	c.mu.Unlock()
	result, err := tool.Execute(t.Context(), "call", json.RawMessage(`{"action":"spawn","name":"gui-worker","goal":"inspect GUI","mode":"read"}`), nil)
	if err != nil || result.IsError {
		t.Fatalf("swarm spawn: %+v, %v", result, err)
	}
	view, err := c.SwarmView(t.Context())
	if err != nil || len(view.Workers) != 1 || view.Workers[0].Name != "gui-worker" || len(view.Tasks) != 1 {
		t.Fatalf("GUI swarm view: %+v, %v", view, err)
	}
	if err := c.SetSwarmEnabled(false); err != nil || c.StatusSnapshot().SwarmEnabled {
		t.Fatalf("disable routing: %v", err)
	}
	if strings.Contains(c.agentCtx.SystemPrompt, "# Swarm delegation mode") {
		t.Fatal("disabled swarm retained its routing guide")
	}
	foundTask := false
	for _, item := range c.agentCtx.Tools {
		foundTask = foundTask || item.Name() == "task"
	}
	if !foundTask {
		t.Fatal("disabling swarm did not restore the task tool")
	}
	result, err = tool.Execute(t.Context(), "off-call", json.RawMessage(`{"action":"status"}`), nil)
	if err != nil || !result.IsError {
		t.Fatalf("disabled swarm tool unexpectedly accepted a call: %+v, %v", result, err)
	}
	if _, err := c.SwarmView(t.Context()); err != nil {
		t.Fatalf("disabling routing removed worker history: %v", err)
	}
	if err := c.SetSwarmEnabled(true); err != nil {
		t.Fatal(err)
	}
	if err := c.NewSession(t.Context()); err != nil {
		t.Fatal(err)
	}
	if c.StatusSnapshot().SwarmEnabled {
		t.Fatal("swarm routing leaked to the next conversation")
	}
	if _, err := c.SwarmView(t.Context()); err == nil {
		t.Fatal("old swarm accessible from the new conversation")
	}
	backend.mu.Lock()
	stopped := backend.stopped
	backend.mu.Unlock()
	if stopped != 1 {
		t.Fatalf("session switch stopped %d workers, want 1", stopped)
	}
}

func TestGUISwarmRejectsReadOnlyAndBusy(t *testing.T) {
	c := New(Options{GUI: true})
	c.readOnly = true
	if err := c.SetSwarmEnabled(true); err == nil {
		t.Fatal("read-only session enabled swarm")
	}
	c.readOnly, c.running = false, true
	// A closed/uninitialized GUI is also unavailable; neither case may bind.
	if err := c.SetSwarmEnabled(true); err == nil {
		t.Fatal("unavailable session enabled swarm")
	}
}

func TestGUISwarmOwnerLeaseUsesCanonicalStateRoot(t *testing.T) {
	realRoot, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(t.TempDir(), "home-link")
	if err := os.Symlink(realRoot, alias); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	t.Setenv("GOLDER_HOME", alias)
	store, err := session.NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	backend := &guiSwarmTestBackend{}
	c := New(Options{GUI: true, Model: "test-model", ProviderName: "test-provider", Cwd: t.TempDir(), Store: store,
		Tools: []agentcore.AgentTool{&agenttool.SwarmTool{}}, Permissions: permissions.New(permissions.Auto),
		NewSwarmBackend: func(string) manager.Backend { return backend }})
	if err := c.Open(t.Context()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	if err := c.SetSwarmEnabled(true); err != nil {
		t.Fatal(err)
	}
	wantDir := filepath.Join(realRoot, "swarm", "owners")
	if got := filepath.Dir(backend.owner.Path()); got != wantDir {
		t.Fatalf("owner directory = %q, want %q", got, wantDir)
	}
	watch, err := swarmlease.Open(backend.owner.Path(), wantDir, true)
	if err != nil {
		t.Fatalf("workspace could not open canonical owner lease: %v", err)
	}
	watch.Close()
}
