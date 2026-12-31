package tui

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/getan/golder/internal/agentcore"
	"github.com/getan/golder/internal/agenttool"
	"github.com/getan/golder/internal/cli"
	"github.com/getan/golder/internal/cli/run"
	"github.com/getan/golder/internal/manager"
	"github.com/getan/golder/internal/permissions"
	"github.com/getan/golder/internal/provider"
	"github.com/getan/golder/internal/session"
)

type swarmTestBackend struct {
	mu          sync.Mutex
	entered     chan manager.CreateWorkerRequest
	release     <-chan struct{}
	workers     []manager.Worker
	sent        []manager.Task
	stopped     []manager.Worker
	pingErr     error
	paneMissing bool
	stopErr     error
	unready     bool
}

func (b *swarmTestBackend) ListWorkers(context.Context) ([]manager.Worker, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]manager.Worker(nil), b.workers...), nil
}
func (b *swarmTestBackend) WorkerPaneAvailable(context.Context, manager.Worker) (bool, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return !b.paneMissing, nil
}
func (b *swarmTestBackend) CreateWorker(ctx context.Context, req manager.CreateWorkerRequest) (manager.Worker, error) {
	if b.entered != nil {
		b.entered <- req
	}
	if b.release != nil {
		select {
		case <-b.release:
		case <-ctx.Done():
			return manager.Worker{}, ctx.Err()
		}
	}
	worker := manager.Worker{ID: req.Name, Name: req.Name, Workspace: req.Workspace, Project: req.Project,
		WorkerInstance: "instance-" + req.Name, SessionID: "session-" + req.Name,
		Provider: req.Launch.Provider, Model: req.Launch.Model, PermissionMode: req.Launch.Permissions, Capabilities: []string{"read", "write"},
		Status: manager.WorkerReady, ProviderState: manager.ProviderReady, GWPSocket: "socket", GWPTokenFile: "token-file"}
	if b.unready {
		worker.ProviderState, worker.ProviderIssue = manager.ProviderNotReady, "credential unavailable"
	}
	b.mu.Lock()
	b.workers = append(b.workers, worker)
	b.mu.Unlock()
	return worker, nil
}
func (b *swarmTestBackend) StartWorker(_ context.Context, w manager.Worker) (manager.Worker, error) {
	return w, nil
}
func (b *swarmTestBackend) StopWorker(context.Context, manager.Worker) error          { return nil }
func (b *swarmTestBackend) DestroyWorker(context.Context, manager.Worker, bool) error { return nil }
func (b *swarmTestBackend) StopOwnedWorker(_ context.Context, w manager.Worker) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.stopped = append(b.stopped, w)
	return b.stopErr
}
func (b *swarmTestBackend) Send(_ context.Context, _ manager.Worker, method string, raw json.RawMessage) error {
	if method == "ping" {
		b.mu.Lock()
		err := b.pingErr
		b.mu.Unlock()
		return err
	}
	if method == "task.assign" {
		var task manager.Task
		if err := json.Unmarshal(raw, &task); err != nil {
			return err
		}
		b.mu.Lock()
		b.sent = append(b.sent, task)
		b.mu.Unlock()
	}
	return nil
}

func newTestSwarm(t *testing.T, backend manager.Backend) *swarmController {
	t.Helper()
	t.Setenv("GOLDER_HOME", t.TempDir())
	t.Setenv("GOLDER_MAX_SUBAGENTS", "4")
	c, err := newSwarmController("test-session", t.TempDir(), backend)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

func TestSwarmShutdownStopsOnlyWorkersCreatedByThisController(t *testing.T) {
	backend := &swarmTestBackend{}
	c := newTestSwarm(t, backend)
	launch := manager.WorkerLaunch{Provider: "dashscope", Model: "qwen-plus", Permissions: "auto", Sandbox: "auto"}
	c.updateLaunch(launch, nil)
	if _, err := c.core.CreateWorker(t.Context(), manager.CreateWorkerRequest{Name: "prior", Project: c.project, Launch: &launch}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.CallSwarm(t.Context(), json.RawMessage(`{"action":"spawn","name":"current","goal":"inspect"}`)); err != nil {
		t.Fatal(err)
	}
	if err := c.Shutdown(); err != nil {
		t.Fatal(err)
	}
	backend.mu.Lock()
	defer backend.mu.Unlock()
	if len(backend.stopped) != 1 || backend.stopped[0].ID != "current" || backend.stopped[0].WorkerInstance != "instance-current" {
		t.Fatalf("automatic stops = %+v", backend.stopped)
	}
	tasks := c.core.Tasks()
	if len(tasks) != 1 || tasks[0].Status != manager.TaskBlocked || tasks[0].BlockedReason != "worker_stopped" {
		t.Fatalf("shutdown task = %+v", tasks)
	}
}

func TestSwarmSwitchDetachesWithoutStoppingWorkers(t *testing.T) {
	backend := &swarmTestBackend{}
	c := newTestSwarm(t, backend)
	c.updateLaunch(manager.WorkerLaunch{Provider: "dashscope", Model: "qwen-plus", Permissions: "auto", Sandbox: "auto"}, nil)
	if _, err := c.CallSwarm(t.Context(), json.RawMessage(`{"action":"spawn","name":"worker","goal":"inspect"}`)); err != nil {
		t.Fatal(err)
	}
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	backend.mu.Lock()
	defer backend.mu.Unlock()
	if len(backend.stopped) != 0 {
		t.Fatalf("session switch stopped workers: %+v", backend.stopped)
	}
}

func TestSwarmShutdownDoesNotMarkUnconfirmedWorkerStopped(t *testing.T) {
	backend := &swarmTestBackend{stopErr: fmt.Errorf("cancellation not confirmed")}
	c := newTestSwarm(t, backend)
	c.updateLaunch(manager.WorkerLaunch{Provider: "dashscope", Model: "qwen-plus", Permissions: "auto", Sandbox: "auto"}, nil)
	if _, err := c.CallSwarm(t.Context(), json.RawMessage(`{"action":"spawn","name":"worker","goal":"inspect"}`)); err != nil {
		t.Fatal(err)
	}
	if err := c.Shutdown(); err == nil || !strings.Contains(err.Error(), "cancellation not confirmed") {
		t.Fatalf("shutdown error = %v", err)
	}
	worker, _ := c.core.WorkersByID("worker")
	if worker.Status == manager.WorkerStopped {
		t.Fatalf("unconfirmed worker marked stopped: %+v", worker)
	}
}

func TestSwarmKeepsTheOwnersNestedWorkingDirectoryBoundary(t *testing.T) {
	t.Setenv("GOLDER_HOME", t.TempDir())
	root := t.TempDir()
	nested := filepath.Join(root, "nested")
	for _, dir := range []string{filepath.Join(root, ".git"), nested} {
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	c, err := newSwarmController("nested-session", nested, &swarmTestBackend{})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if c.project != permissions.Canonical(nested) {
		t.Fatalf("worker project = %q, want the owner's nested directory", c.project)
	}
}

func TestSwarmCreatesWorkersConcurrentlyWithOwnerConfiguration(t *testing.T) {
	release := make(chan struct{})
	backend := &swarmTestBackend{entered: make(chan manager.CreateWorkerRequest, 2), release: release}
	c := newTestSwarm(t, backend)
	creds := provider.NewCredentialStore(nil)
	creds.SetOverride("dashscope", "owner-test-secret")
	c.updateLaunch(manager.WorkerLaunch{Provider: "dashscope", Model: "qwen-plus", BaseURL: "https://owner.invalid/v1",
		Permissions: "auto", Sandbox: "auto", AllowedTools: []string{"read", "apply_patch"}}, creds)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	results := make(chan error, 2)
	for _, name := range []string{"api", "ui"} {
		go func() {
			raw := json.RawMessage(fmt.Sprintf(`{"action":"spawn","name":%q,"goal":"work on separate files","mode":"write"}`, name))
			_, err := c.CallSwarm(ctx, raw)
			results <- err
		}()
	}
	for range 2 {
		select {
		case req := <-backend.entered:
			if req.Launch.Provider != "dashscope" || req.Launch.Model != "qwen-plus" || req.Launch.APIKey != "owner-test-secret" {
				close(release)
				t.Fatal("worker launch did not inherit the owner route and credential")
			}
			encoded, _ := json.Marshal(req)
			if strings.Contains(string(encoded), "owner-test-secret") {
				close(release)
				t.Fatal("credential escaped into the public worker request")
			}
		case <-ctx.Done():
			close(release)
			t.Fatal("worker creation was serialized behind another worker")
		}
	}
	close(release)
	for range 2 {
		if err := <-results; err != nil {
			t.Fatal(err)
		}
	}
	if tasks := c.core.Tasks(); len(tasks) != 2 || tasks[0].Status != manager.TaskRunning || tasks[1].Status != manager.TaskRunning {
		t.Fatalf("parallel assignments = %+v", tasks)
	}
	backend.mu.Lock()
	defer backend.mu.Unlock()
	if len(backend.sent) != 2 || backend.sent[0].Status != manager.TaskDispatching || backend.sent[1].Status != manager.TaskDispatching {
		t.Fatalf("dispatch was marked running before acknowledgement: %+v", backend.sent)
	}
}

func TestSwarmDoesNotCreateTaskForUnreadyWorker(t *testing.T) {
	backend := &swarmTestBackend{unready: true}
	c := newTestSwarm(t, backend)
	c.updateLaunch(manager.WorkerLaunch{Provider: "dashscope", Model: "qwen-plus", Permissions: "auto", Sandbox: "auto"}, nil)
	value, err := c.CallSwarm(t.Context(), json.RawMessage(`{"action":"spawn","name":"bad","goal":"inspect"}`))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(fmt.Sprint(value), "credential unavailable") || len(c.core.Tasks()) != 0 {
		t.Fatalf("unready spawn = %v; tasks = %+v", value, c.core.Tasks())
	}
}

func TestSwarmRefusesReuseAfterSessionPolicyChanges(t *testing.T) {
	c := newTestSwarm(t, &swarmTestBackend{})
	mode := permissions.New(permissions.Auto)
	c.mu.Lock()
	c.perms = mode
	c.mu.Unlock()
	c.updateLaunch(manager.WorkerLaunch{Provider: "dashscope", Model: "qwen-plus", Permissions: "auto", Sandbox: "auto"}, nil)
	if _, err := c.CallSwarm(t.Context(), json.RawMessage(`{"action":"spawn","name":"w","goal":"inspect"}`)); err != nil {
		t.Fatal(err)
	}
	mode.Set(permissions.Ask)
	_, err := c.CallSwarm(t.Context(), json.RawMessage(`{"action":"assign","workerId":"w","instance":"instance-w","goal":"next"}`))
	if err == nil || !strings.Contains(err.Error(), "permissions changed") || len(c.core.Tasks()) != 1 {
		t.Fatalf("stale worker policy accepted: err=%v tasks=%+v", err, c.core.Tasks())
	}
}

func TestSwarmOwnerPolicyFailsClosedAfterSessionEnds(t *testing.T) {
	backend := &swarmTestBackend{entered: make(chan manager.CreateWorkerRequest, 1)}
	c := newTestSwarm(t, backend)
	c.mu.Lock()
	c.perms = permissions.New(permissions.Auto)
	c.mu.Unlock()
	c.updateLaunch(manager.WorkerLaunch{Provider: "dashscope", Model: "qwen-plus", Permissions: "auto", Sandbox: "auto"}, nil)
	if _, err := c.CallSwarm(t.Context(), json.RawMessage(`{"action":"spawn","name":"w","goal":"inspect"}`)); err != nil {
		t.Fatal(err)
	}
	launch := (<-backend.entered).Launch
	if launch.ResolvePermissions == nil || launch.ResolvePermissions() != "auto" {
		t.Fatal("live owner policy was not bound to the worker")
	}
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	if got := launch.ResolvePermissions(); got != "" {
		t.Fatalf("closed session still grants owner policy %q", got)
	}
}

func TestSwarmCommandEnablesBeforeOpeningThePanel(t *testing.T) {
	t.Setenv("GOLDER_HOME", t.TempDir())
	project := t.TempDir()
	tool := &agenttool.SwarmTool{}
	s := &runSession{header: session.SessionHeader{ID: "enable-first"}, cwd: project,
		reg: run.ToolRegistry([]agentcore.AgentTool{tool}), agentCtx: &agentcore.AgentContext{Tools: []agentcore.AgentTool{tool}},
		perms: permissions.New(permissions.Auto), live: &cli.LiveConfig{ProviderName: "dashscope", Model: "qwen-plus"}}
	t.Cleanup(s.closeSwarm)
	m := NewModel(Options{NewSwarmBackend: func(string) manager.Backend { return &swarmTestBackend{} }})
	m.session, m.width, m.height = s, 80, 24
	next, cmd := m.runSlash("/swarm")
	if cmd == nil {
		t.Fatal("first /swarm did not start enabling the mode")
	}
	m = next.(Model)
	opened := cmd().(swarmOpenedMsg)
	if opened.err != nil {
		t.Fatal(opened.err)
	}
	next, _ = m.Update(opened)
	m = next.(Model)
	if s.swarm == nil || m.swarm.open || !s.agentCtx.ActivatedTools["swarm"] {
		t.Fatal("first /swarm did not enable the mode on the main screen")
	}
	if strip := ansi.Strip(strings.Join(m.swarmLines(80), "\n")); !strings.Contains(strip, "Swarm") || !strings.Contains(strip, "F7") {
		t.Fatalf("main-screen swarm strip lacks shortcut: %q", strip)
	}
	next, _ = m.runSlash("/swarm")
	if !next.(Model).swarm.open {
		t.Fatal("second /swarm did not open the worker tree")
	}
}

func TestSwarmShortcutAndCloseKeysDoNotInterruptRuns(t *testing.T) {
	c := newTestSwarm(t, &swarmTestBackend{})
	for _, key := range []tea.KeyPressMsg{{Code: tea.KeyEscape}, {Code: 'c', Mod: tea.ModCtrl}, {Code: tea.KeyF7}} {
		t.Run(key.String(), func(t *testing.T) {
			m := NewModel(Options{})
			m.session, m.width, m.height = &runSession{swarm: c}, 80, 24
			m.running = true
			m.input.SetValue("keep my draft")
			interrupted := false
			m.interruptFn = func() { interrupted = true }
			m = apply(t, m, tea.KeyPressMsg{Code: tea.KeyF7})
			if !m.swarm.open || m.input.Value() != "keep my draft" || !m.running {
				t.Fatal("F7 did not open the tree while preserving the active run and draft")
			}
			m.quitArmedAt, m.quitArmedKey = time.Now(), key.String()
			m = apply(t, m, key)
			if m.swarm.open || !m.running || interrupted || m.quitting || !m.quitArmedAt.IsZero() || m.input.Value() != "keep my draft" {
				t.Fatalf("%s affected the run or draft while closing the tree", key.String())
			}
		})
	}
}

func TestSwarmShortcutRequiresEnabledModeAndRespectsApproval(t *testing.T) {
	m := NewModel(Options{})
	m.session = &runSession{}
	m = apply(t, m, tea.KeyPressMsg{Code: tea.KeyF7})
	if m.swarm.open || m.swarm.opening {
		t.Fatal("F7 enabled swarm without the /swarm command")
	}
	c := newTestSwarm(t, &swarmTestBackend{})
	m.session.swarm = c
	m.approval.active = true
	m = apply(t, m, tea.KeyPressMsg{Code: tea.KeyF7})
	if m.swarm.open || !m.approval.active {
		t.Fatal("F7 displaced an active approval dialog")
	}
}

func TestSwarmCtrlCClosesReviewConfirmationWithoutVerdict(t *testing.T) {
	c := newTestSwarm(t, &swarmTestBackend{})
	for _, reviewing := range []bool{false, true} {
		m := NewModel(Options{})
		m.session = &runSession{swarm: c}
		m.running = true
		m.swarm = swarmPanel{open: true, reviewing: reviewing, confirmation: &swarmReviewConfirmation{taskID: "task", attempt: 1}}
		interrupted := false
		m.interruptFn = func() { interrupted = true }
		m = apply(t, m, tea.KeyPressMsg{Code: 'c', Mod: tea.ModCtrl})
		if m.swarm.open || interrupted || !m.running || (m.swarm.confirmation != nil) != reviewing {
			t.Fatalf("ctrl+c affected a review in flight (reviewing=%t)", reviewing)
		}
	}
}

func TestSwarmTaskGoalWrapsByDisplayWidthAndCapsAtFiveLines(t *testing.T) {
	m := NewModel(Options{})
	goal := strings.Repeat("测试功能", 28) + "结尾"
	workers := []manager.Worker{{ID: "w", Name: "worker"}}
	tasks := []manager.Task{{ID: "task", Assignee: "w", Goal: goal, Status: manager.TaskRunning}}
	view := manager.ProjectView(workers, tasks, time.Now())
	if got := view.Workers[0].Goal; got != goal {
		t.Fatalf("task goal was shortened before rendering: %q", got)
	}
	lines := m.swarmTaskLines(view.Workers[0].Goal, 72)
	if len(lines) < 2 || len(lines) > 5 || !strings.Contains(ansi.Strip(strings.Join(lines, "\n")), "结尾") {
		t.Fatalf("bounded goal did not wrap completely: %q", lines)
	}
	m.width, m.height = 72, 30
	m.swarm = swarmPanel{selected: "w", view: view}
	if rendered := ansi.Strip(m.swarmView()); !strings.Contains(rendered, "结尾") {
		t.Fatalf("worker tree hid the end of a bounded goal: %q", rendered)
	}
	lines = m.swarmTaskLines(strings.Repeat("项目任务", 150), 35)
	if len(lines) != 5 || !strings.HasSuffix(ansi.Strip(lines[4]), "…") {
		t.Fatalf("long goal was not capped with an ellipsis: %q", lines)
	}
	for _, line := range lines {
		if got := ansi.StringWidth(line); got > 35 {
			t.Fatalf("wrapped line width=%d exceeds 35: %q", got, line)
		}
	}
}

func TestSwarmViewOpensInCurrentSessionAndRequiresReviewConfirmation(t *testing.T) {
	backend := &swarmTestBackend{}
	c := newTestSwarm(t, backend)
	tool := &agenttool.SwarmTool{}
	s := &runSession{header: session.SessionHeader{ID: "test-session"}, cwd: c.project,
		reg: run.ToolRegistry([]agentcore.AgentTool{tool}), agentCtx: &agentcore.AgentContext{Tools: []agentcore.AgentTool{tool}},
		perms: permissions.New(permissions.Auto), live: &cli.LiveConfig{ProviderName: "dashscope", Model: "qwen-plus"}}
	if err := s.attachSwarm(c); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.closeSwarm)
	if _, err := c.CallSwarm(t.Context(), json.RawMessage(`{"action":"spawn","name":"reviewer","goal":"inspect"}`)); err != nil {
		t.Fatal(err)
	}
	task := c.core.Tasks()[0]
	task, err := c.core.SubmitReview(t.Context(), task.ID, task.Attempt, task.WorkerInstance)
	if err != nil {
		t.Fatal(err)
	}
	m := NewModel(Options{})
	m.session, m.width, m.height = s, 80, 24
	m.swarm = swarmPanel{open: true, selected: "reviewer", view: c.core.View(time.Now())}
	if got := m.swarmView(); !strings.Contains(got, "Coordinator") || !strings.Contains(got, "reviewer") {
		t.Fatalf("swarm view = %q", got)
	}
	if handled, cmd := m.swarmKey("a"); !handled || cmd != nil || m.swarm.confirmation == nil {
		t.Fatal("review did not request confirmation")
	}
	if got := m.swarmView(); !strings.Contains(got, task.ID) || !strings.Contains(got, "attempt 1") {
		t.Fatalf("confirmation lacks exact target: %q", got)
	}
	m.swarmKey("n")
	if m.swarm.confirmation != nil {
		t.Fatal("review cancellation was ignored")
	}
	m.swarmKey("esc")
	if m.swarm.open || s.swarm == nil {
		t.Fatal("closing the view stopped the swarm")
	}
}

func TestSwarmWakeIsFencedAndNotRepeatedAfterObservation(t *testing.T) {
	backend := &swarmTestBackend{}
	c := newTestSwarm(t, backend)
	c.updateLaunch(manager.WorkerLaunch{Provider: "dashscope", Model: "qwen-plus", Permissions: "auto", Sandbox: "auto"}, nil)
	_, err := c.CallSwarm(t.Context(), json.RawMessage(`{"action":"spawn","name":"reviewer","goal":"inspect"}`))
	if err != nil {
		t.Fatal(err)
	}
	tasks := c.core.Tasks()
	if len(tasks) != 1 {
		t.Fatalf("tasks = %+v", tasks)
	}
	task, err := c.core.SubmitReview(t.Context(), tasks[0].ID, tasks[0].Attempt, tasks[0].WorkerInstance)
	if err != nil {
		t.Fatal(err)
	}
	m := NewModel(Options{})
	m.collectSwarmWakes(c)
	if got, ok := m.takeSwarmWake(c); !ok || got.ID != task.ID || got.Status != manager.TaskReview {
		t.Fatalf("review wake = %+v, %t", got, ok)
	}
	m.swarm.pending = map[string]manager.Event{task.ID: {TaskID: task.ID, Attempt: task.Attempt, Instance: task.WorkerInstance}}
	if _, ok := m.takeSwarmWake(c); ok {
		t.Fatal("same task state woke the coordinator twice")
	}
	m.swarm.notified = nil
	c.markObserved(task)
	m.swarm.pending[task.ID] = manager.Event{TaskID: task.ID, Attempt: task.Attempt, Instance: task.WorkerInstance}
	if _, ok := m.takeSwarmWake(c); ok {
		t.Fatal("a result already observed through wait woke the coordinator")
	}
	m.swarm.pending[task.ID] = manager.Event{TaskID: task.ID, Attempt: task.Attempt + 1, Instance: task.WorkerInstance}
	if _, ok := m.takeSwarmWake(c); ok {
		t.Fatal("stale or mismatched attempt woke the coordinator")
	}
}

func TestSwarmWakeWaitsForAnIdleUnobstructedConversation(t *testing.T) {
	c := newTestSwarm(t, &swarmTestBackend{})
	c.updateLaunch(manager.WorkerLaunch{Provider: "dashscope", Model: "qwen-plus", Permissions: "auto", Sandbox: "auto"}, nil)
	if _, err := c.CallSwarm(t.Context(), json.RawMessage(`{"action":"spawn","name":"w","goal":"private task text"}`)); err != nil {
		t.Fatal(err)
	}
	task := c.core.Tasks()[0]
	if _, err := c.core.SubmitReview(t.Context(), task.ID, task.Attempt, task.WorkerInstance); err != nil {
		t.Fatal(err)
	}
	m := NewModel(Options{})
	m.session = &runSession{swarm: c}
	m.swarm.open = true
	var prompt string
	m.startRunFn = func(text string, _ *agentcore.SkillInvocation) (chan tea.Msg, tea.Cmd) {
		prompt = text
		return make(chan tea.Msg, 1), nil
	}
	msg := swarmRefreshMsg{controller: c, view: c.core.View(time.Now())}
	next, _ := m.updateSwarm(msg)
	m = next.(Model)
	if prompt != "" || len(m.swarm.pending) != 1 {
		t.Fatal("an open swarm view did not defer the wake")
	}
	m.swarm.open = false
	m.input.SetValue("unsent user draft")
	next, _ = m.updateSwarm(msg)
	m = next.(Model)
	if prompt != "" {
		t.Fatal("swarm interrupted a user draft")
	}
	m.input.Clear()
	next, _ = m.updateSwarm(msg)
	m = next.(Model)
	if !m.running || !strings.Contains(prompt, task.ID) || strings.Contains(prompt, "private task text") {
		t.Fatalf("unexpected wake prompt: %q", prompt)
	}
	if !strings.Contains(prompt, "record your own swarm review verdict") ||
		!strings.Contains(prompt, "permission or security decisions") {
		t.Fatalf("wake prompt did not ask the coordinator to review itself: %q", prompt)
	}
}

func TestCancelledSwarmOpenReleasesItsStateLock(t *testing.T) {
	t.Setenv("GOLDER_HOME", t.TempDir())
	project := t.TempDir()
	tool := &agenttool.SwarmTool{}
	s := &runSession{header: session.SessionHeader{ID: "cancelled-open"}, cwd: project,
		reg: run.ToolRegistry([]agentcore.AgentTool{tool})}
	m := NewModel(Options{NewSwarmBackend: func(string) manager.Backend { return &swarmTestBackend{} }})
	m.session = s
	next, cmd := m.openSwarm()
	if cmd == nil {
		t.Fatal("opening swarm did not return an asynchronous command")
	}
	m = next.(Model)
	s.closeSwarm()
	msg := cmd().(swarmOpenedMsg)
	if msg.err != nil || msg.lifetime.Err() == nil || msg.controller == nil {
		t.Fatalf("cancelled open = %+v", msg)
	}
	if err := msg.controller.Close(); err != nil {
		t.Fatal(err)
	}
	other, err := newSwarmController("cancelled-open", project, &swarmTestBackend{})
	if err != nil {
		t.Fatalf("cancelled open retained the session lock: %v", err)
	}
	_ = other.Close()
}

func TestClosingSwarmCancelsPendingWorkerCreation(t *testing.T) {
	release := make(chan struct{})
	defer close(release)
	backend := &swarmTestBackend{entered: make(chan manager.CreateWorkerRequest, 1), release: release}
	c := newTestSwarm(t, backend)
	c.updateLaunch(manager.WorkerLaunch{Provider: "dashscope", Model: "qwen-plus", Permissions: "auto", Sandbox: "auto"}, nil)
	result := make(chan error, 1)
	go func() {
		_, err := c.CallSwarm(context.Background(), json.RawMessage(`{"action":"spawn","name":"pending","goal":"inspect"}`))
		result <- err
	}()
	select {
	case <-backend.entered:
	case <-time.After(2 * time.Second):
		t.Fatal("worker creation did not begin")
	}
	closed := make(chan error, 1)
	go func() { closed <- c.Close() }()
	select {
	case err := <-closed:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("closing swarm did not cancel its pending creation")
	}
	if err := <-result; err == nil {
		t.Fatal("pending creation unexpectedly succeeded")
	}
}

func TestSwarmOpenDoesNotMutateAnActiveRun(t *testing.T) {
	t.Setenv("GOLDER_HOME", t.TempDir())
	project := t.TempDir()
	tool := &agenttool.SwarmTool{}
	s := &runSession{header: session.SessionHeader{ID: "run-started"}, cwd: project,
		reg: run.ToolRegistry([]agentcore.AgentTool{tool}), agentCtx: &agentcore.AgentContext{Tools: []agentcore.AgentTool{tool}},
		perms: permissions.New(permissions.Auto), live: &cli.LiveConfig{ProviderName: "dashscope", Model: "qwen-plus"}}
	m := NewModel(Options{NewSwarmBackend: func(string) manager.Backend { return &swarmTestBackend{} }})
	m.session = s
	next, cmd := m.openSwarm()
	m = next.(Model)
	msg := cmd().(swarmOpenedMsg)
	if msg.err != nil {
		t.Fatal(msg.err)
	}
	m.running = true
	next, _ = m.finishSwarmOpen(msg)
	m = next.(Model)
	if s.swarm != nil || s.agentCtx.ActivatedTools["swarm"] || m.swarm.open {
		t.Fatal("asynchronous open changed an in-flight agent context")
	}
	other, err := newSwarmController("run-started", project, &swarmTestBackend{})
	if err != nil {
		t.Fatalf("abandoned open kept its state lock: %v", err)
	}
	_ = other.Close()
}
