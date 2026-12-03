package tui

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/getan/golder/internal/agentcore"
	"github.com/getan/golder/internal/agenttool"
	"github.com/getan/golder/internal/cli/run"
	"github.com/getan/golder/internal/computersetup"
	"github.com/getan/golder/internal/computeruse"
	"github.com/getan/golder/internal/permissions"
)

type computerPickerBackend struct {
	closed  chan struct{}
	targets []computeruse.Target
	apps    []computeruse.Application
	once    sync.Once
}

func (b *computerPickerBackend) Targets(context.Context) ([]computeruse.Target, error) {
	return b.targets, nil
}

func (b *computerPickerBackend) Applications(context.Context, string) ([]computeruse.Application, error) {
	return b.apps, nil
}

func (*computerPickerBackend) LaunchApplication(context.Context, computeruse.Application) error {
	return nil
}

func (*computerPickerBackend) Validate(context.Context, computeruse.Target, bool) error {
	return nil
}
func (b *computerPickerBackend) Close() error {
	b.once.Do(func() { close(b.closed) })
	return nil
}

func backendFactory(backend computeruse.PlatformBackend) func() (computeruse.PlatformBackend, error) {
	return func() (computeruse.PlatformBackend, error) { return backend, nil }
}

func TestComputerStatusDoesNotStartOrRequireDesktopSession(t *testing.T) {
	m := NewModel(Options{})
	m.running = true
	next, cmd := m.runComputer("/computer status")
	m = next.(Model)
	text := strings.Join(m.transcript.contentLines(), "\n")
	if cmd != nil || !strings.Contains(text, "Screen Recording:") || !strings.Contains(text, "Accessibility:") || !strings.Contains(text, "do not authorize a target window") {
		t.Fatalf("status was not a non-prompting permission report: %q", text)
	}
}

func TestComputerSetupFailureReportsReasonAndPermissions(t *testing.T) {
	s := newRemoteTestSession(t)
	setup := newComputerSetup(s.header.ID, "", false, nil)
	s.computerSetup = setup
	m := NewModel(Options{})
	m.session = s
	next, _ := m.computerTargetsReady(computerTargetsMsg{setup: setup, err: errors.New("no matching visible window"),
		perms: computeruse.PermissionState{ScreenCapture: "granted", Accessibility: "denied"}})
	m = next.(Model)
	text := strings.Join(m.transcript.contentLines(), "\n")
	for _, want := range []string{"no matching visible window", "Screen Recording: granted", "Accessibility: denied"} {
		if !strings.Contains(text, want) {
			t.Fatalf("failure missing %q: %q", want, text)
		}
	}
	if s.computerSetup != nil {
		t.Fatal("failed setup remained active")
	}
}

func TestComputerPickerRequiresSeparateReadOnlyGrantAndCancels(t *testing.T) {
	s := newRemoteTestSession(t)
	s.perms = permissions.New(permissions.ReadOnly)
	backend := &computerPickerBackend{closed: make(chan struct{}), targets: []computeruse.Target{{ID: "opaque", Application: "Calculator", Window: "Calculator"}}}
	setup := newComputerSetupWith(computersetup.Options{SessionID: s.header.ID, ReadOnly: true, Backend: backendFactory(backend)})
	if err := setup.Resolve(context.Background()); err != nil {
		t.Fatal(err)
	}
	s.computerSetup = setup
	m := NewModel(Options{})
	m.session = s
	got, _ := m.computerTargetsReady(computerTargetsMsg{setup: setup})
	m = got.(Model)
	if m.menu.pickKind != "computer-target" || len(m.menu.pick) != 1 {
		t.Fatalf("target picker not shown: %+v", m.menu)
	}
	got, _ = m.submitSlashSelected()
	m = got.(Model)
	if m.menu.pickKind != "computer-grant" || len(m.menu.pick) != 1 || m.menu.pick[0].Value != "observe" {
		t.Fatalf("read-only mode exposed a control grant: %+v", m.menu.pick)
	}
	got, _ = m.Update(keyPress("ctrl+c"))
	m = got.(Model)
	if m.menu.picking() || s.computerSetup != nil {
		t.Fatal("cancel did not close the selection")
	}
	select {
	case <-backend.closed:
	case <-time.After(time.Second):
		t.Fatal("canceled picker leaked its backend")
	}
}

func TestComputerToolIsRevokedWhenConversationChanges(t *testing.T) {
	ctx := context.Background()
	backend := &computerPickerBackend{closed: make(chan struct{})}
	desktop := computeruse.New(backend)
	if err := desktop.Start(ctx, computeruse.Target{ID: "window"}, computeruse.Capabilities{Observe: true}); err != nil {
		t.Fatal(err)
	}
	s := newRemoteTestSession(t)
	s.reg = agenttool.NewToolRegistry()
	tool := &agenttool.ComputerTool{Session: desktop, Mode: s.perms}
	if err := s.reg.Register(tool); err != nil {
		t.Fatal(err)
	}
	s.agentCtx.Tools = append(s.agentCtx.Tools, tool)
	s.computerTool = tool
	s.stopComputer()
	if desktop.Status().Active || s.computerTool != nil || len(s.agentCtx.Tools) != 0 {
		t.Fatal("computer authority survived session cleanup")
	}
	if _, ok := s.reg.Get("computer"); ok {
		t.Fatal("computer tool remained registered")
	}
	_ = desktop.Close()
}

func TestRunEndRemovesStoppedComputerTool(t *testing.T) {
	for _, stopped := range []bool{false, true} {
		t.Run(map[bool]string{false: "active", true: "stopped"}[stopped], func(t *testing.T) {
			s := newRemoteTestSession(t)
			s.reg = agenttool.NewToolRegistry()
			desktop := computeruse.New(&computerPickerBackend{closed: make(chan struct{})})
			if err := desktop.Start(context.Background(), computeruse.Target{ID: "window"}, computeruse.Capabilities{Observe: true}); err != nil {
				t.Fatal(err)
			}
			defer desktop.Close()
			tool := &agenttool.ComputerTool{Session: desktop, Mode: s.perms}
			if err := s.reg.Register(tool); err != nil {
				t.Fatal(err)
			}
			s.agentCtx.Tools = append(s.agentCtx.Tools, tool)
			s.computerTool = tool
			m := NewModel(Options{})
			m.session, m.running = s, true
			if stopped {
				desktop.Stop()
			}
			m.Update(runEndMsg{})
			_, registered := s.reg.Get("computer")
			if registered == stopped || (s.computerTool == nil) != stopped || (len(s.agentCtx.Tools) == 0) != stopped {
				t.Fatalf("stopped=%v registered=%v tool=%v tools=%d", stopped, registered, s.computerTool, len(s.agentCtx.Tools))
			}
			if stopped {
				if err := s.reg.Register(&agenttool.ComputerTool{Session: desktop}); err != nil {
					t.Fatalf("stopped tool blocked a new registration: %v", err)
				}
			}
		})
	}
}

func TestSuggestedComputerTargetStartsUniqueAndHandlesAmbiguity(t *testing.T) {
	for _, tc := range []struct {
		name     string
		targets  []computeruse.Target
		wantKind string
		wantRows int
		wantCmd  bool
	}{
		{"unique", []computeruse.Target{{ID: "a", Application: "Calculator"}, {ID: "b", Application: "Notes"}}, "", 0, true},
		{"multiple", []computeruse.Target{{ID: "a", Application: "Calculator"}, {ID: "b", Application: "Calculator"}, {ID: "c", Application: "Notes"}}, "computer-target", 2, false},
		{"missing", []computeruse.Target{{ID: "a", Application: "Notes"}}, "computer-target", 1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newRemoteTestSession(t)
			backend := &computerPickerBackend{closed: make(chan struct{}), targets: tc.targets}
			setup := newComputerSetupWith(computersetup.Options{SessionID: s.header.ID, Suggested: "Calculator", Backend: backendFactory(backend)})
			if err := setup.Resolve(context.Background()); err != nil {
				t.Fatal(err)
			}
			s.computerSetup = setup
			m := NewModel(Options{})
			m.session = s
			got, cmd := m.computerTargetsReady(computerTargetsMsg{setup: setup})
			m = got.(Model)
			if (cmd != nil) != tc.wantCmd || m.menu.pickKind != tc.wantKind || len(m.menu.pick) != tc.wantRows || s.computerTool != nil {
				t.Fatalf("kind=%q rows=%d tool=%v cmd=%v", m.menu.pickKind, len(m.menu.pick), s.computerTool, cmd)
			}
			if tc.wantCmd {
				_ = backend.Close() // command was deliberately not run
			}
			s.cancelComputerSetup()
		})
	}
}

func TestComputerApplicationAmbiguityRequiresChoice(t *testing.T) {
	s := newRemoteTestSession(t)
	apps := []computeruse.Application{{ID: "one", Name: "Calculator", Detail: "/one"}, {ID: "two", Name: "Calculator", Detail: "/two"}}
	backend := &computerPickerBackend{closed: make(chan struct{}), apps: apps}
	setup := newComputerSetupWith(computersetup.Options{SessionID: s.header.ID, Suggested: "Calculator", Backend: backendFactory(backend)})
	if err := setup.Resolve(context.Background()); err != nil {
		t.Fatal(err)
	}
	s.computerSetup = setup
	m := NewModel(Options{})
	m.session = s
	next, cmd := m.computerTargetsReady(computerTargetsMsg{setup: setup})
	m = next.(Model)
	if cmd != nil || m.menu.pickKind != "computer-application" || len(m.menu.pick) != 2 {
		t.Fatalf("application ambiguity was not presented: kind=%q rows=%d", m.menu.pickKind, len(m.menu.pick))
	}
	_, cmd = m.submitSlashSelected()
	if cmd == nil {
		t.Fatal("selecting an application did not schedule launch")
	}
	s.cancelComputerSetup()
}

func TestNewTurnCancelsPendingComputerSetupBeforeStarting(t *testing.T) {
	s := newRemoteTestSession(t)
	backend := &computerPickerBackend{closed: make(chan struct{})}
	setup := newComputerSetupWith(computersetup.Options{SessionID: s.header.ID, Backend: backendFactory(backend)})
	if err := setup.Resolve(context.Background()); err != nil {
		t.Fatal(err)
	}
	s.computerSetup = setup
	m := NewModel(Options{})
	m.session = s
	m.startRunFn = func(string, *agentcore.SkillInvocation) (chan tea.Msg, tea.Cmd) {
		if setup.ctx.Err() == nil || s.computerSetup != nil {
			t.Error("new turn started before desktop setup was canceled")
		}
		return make(chan tea.Msg, 1), nil
	}
	_, _ = m.startPrompt("another request")
	select {
	case <-backend.closed:
	case <-time.After(time.Second):
		t.Fatal("canceled desktop setup leaked its backend")
	}
}

func TestComputerRequestHonorsToolPolicyAndOnlyQueuesSelection(t *testing.T) {
	t.Setenv("TUIOS_ENV", "1")
	t.Setenv("TUIOS_SOCKET", "/tmp/example.sock")
	t.Setenv("TUIOS_SESSION", "test")
	t.Setenv("TUIOS_PANE_ID", "agent-pane")
	s := newRemoteTestSession(t)
	base := &agenttool.TodoTool{Store: agenttool.NewTodoStore()}
	s.computerEnabled = true
	s.agentCtx.Tools = append(s.agentCtx.Tools, base)
	s.reg = agenttool.NewToolRegistry()
	s.toolPolicy = run.NewToolPolicy(nil, []string{"computer"})
	s.installComputerRequest()
	if s.computerRequest != nil {
		t.Fatal("request tool bypassed the computer deny policy")
	}
	s.toolPolicy = run.ToolPolicy{}
	s.installComputerRequest()
	if s.computerRequest == nil {
		t.Fatal("operator request tool was not installed")
	}
	s.approvalCh = newEventChan()
	result, err := s.computerRequest.Execute(context.Background(), "request", json.RawMessage(`{"application":"Calculator"}`), nil)
	if err != nil || result.IsError {
		t.Fatalf("request failed: %+v %v", result, err)
	}
	select {
	case msg := <-s.approvalCh:
		req, ok := msg.(computerRequestedMsg)
		if !ok || req.sessionID != s.header.ID || req.application != "Calculator" || s.computerTool != nil {
			t.Fatalf("unsafe request event: %#v", msg)
		}
	default:
		t.Fatal("request did not reach the local operator interface")
	}
	s.computerRequest.Reset()
	side := context.WithValue(context.Background(), computerSideThreadKey{}, true)
	result, err = s.computerRequest.Execute(side, "request", json.RawMessage(`{"application":"Calculator"}`), nil)
	if err != nil || !result.IsError {
		t.Fatalf("side-thread request was not rejected: %+v %v", result, err)
	}
	select {
	case msg := <-s.approvalCh:
		t.Fatalf("side thread reached the local picker: %#v", msg)
	default:
	}
}

func TestComputerRequestOpensPickerAfterTurnWithoutGrantingAccess(t *testing.T) {
	t.Setenv("TUIOS_ENV", "1")
	t.Setenv("TUIOS_SOCKET", "/tmp/example.sock")
	t.Setenv("TUIOS_SESSION", "test")
	t.Setenv("TUIOS_PANE_ID", "agent-pane")
	s := newRemoteTestSession(t)
	s.computerEnabled = true
	s.agentCtx.Tools = append(s.agentCtx.Tools, &agenttool.TodoTool{Store: agenttool.NewTodoStore()})
	s.reg = agenttool.NewToolRegistry()
	m := NewModel(Options{})
	m.session = s
	m.running = true
	m.runCh = newEventChan()
	next, _ := m.Update(computerRequestedMsg{sessionID: s.header.ID, application: "Calculator"})
	m = next.(Model)
	if m.computerSuggested != "Calculator" || s.computerTool != nil {
		t.Fatal("request did not remain an unauthorised suggestion")
	}
	next, cmd := m.Update(runEndMsg{})
	m = next.(Model)
	if cmd == nil || s.computerSetup == nil || s.computerSetup.Suggested() != "Calculator" || s.computerTool != nil {
		t.Fatalf("picker was not scheduled safely: setup=%+v tool=%v", s.computerSetup, s.computerTool)
	}
	s.cancelComputerSetup()
}
