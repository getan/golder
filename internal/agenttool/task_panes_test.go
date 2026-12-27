package agenttool

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/getan/golder/internal/agentcore"
	"github.com/getan/golder/internal/permissions"
	"github.com/getan/golder/internal/tuiosctl"
)

type taskPaneFixture struct {
	paneCloseFake
	truncated bool
}

func (f *taskPaneFixture) ListWindows(ctx context.Context) (tuiosctl.WindowList, error) {
	list, err := f.paneCloseFake.ListWindows(ctx)
	list.Total = len(list.Windows)
	if f.truncated {
		list.Total++
	}
	return list, err
}

func (f *taskPaneFixture) CloseWindow(ctx context.Context, id string) error {
	if err := f.paneCloseFake.CloseWindow(ctx, id); err != nil {
		return err
	}
	f.windows = slices.DeleteFunc(f.windows, func(w tuiosctl.Window) bool { return w.WindowID == id })
	return nil
}

func TestTaskCleanupClosesOnlyOwnedPanes(t *testing.T) {
	g := NewControlGuard(t.TempDir())
	g.InspectOnly, g.TaskOwned = true, true
	f := &taskPaneFixture{paneCloseFake: paneCloseFake{windows: []tuiosctl.Window{
		{WindowID: "own"}, {WindowID: "manager"}, {WindowID: "other", DisplayName: "helper"},
		{WindowID: "helper", DisplayName: "helper"}, {WindowID: "browser"},
	}}}
	g.panes["helper"] = controlledPane{}
	g.panes["browser"] = controlledPane{browser: true}
	g.externalPanes["other"] = externalPaneLease{}
	released := false
	g.panes["already-exited"] = controlledPane{cleanup: func() { released = true }}
	dial := func() (paneCloseClient, func(), error) { return f, func() {}, nil }
	f.truncated = true
	if err := g.closeTaskPanes(t.Context(), dial); err == nil || released || len(f.calls) != 1 {
		t.Fatalf("truncated listing authorized teardown: %v, %v", err, f.calls)
	}
	f.truncated = false
	err := g.closeTaskPanes(t.Context(), dial)
	if err == nil || !strings.Contains(err.Error(), "browser left open") || !released {
		t.Fatalf("cleanup = %v, exited helper released = %v", err, released)
	}
	var closed []string
	for _, call := range f.calls {
		if strings.HasPrefix(call, "close:") {
			closed = append(closed, call)
		}
	}
	if !slices.Equal(closed, []string{"close:helper"}) {
		t.Fatalf("closed %v", closed)
	}
}

func TestTaskCleanupDoesNotReplayUnknownClose(t *testing.T) {
	g := NewControlGuard(t.TempDir())
	win := tuiosctl.Window{WindowID: "helper"}
	g.panes[win.WindowID] = controlledPane{}
	f := &taskPaneFixture{paneCloseFake: paneCloseFake{windows: []tuiosctl.Window{win}, closeErr: errors.New("lost reply")}}
	if _, err := g.closeManagedPane(t.Context(), f, win, false, time.Second); err == nil {
		t.Fatal("close should be unconfirmed")
	}
	err := g.closeTaskPanes(t.Context(), func() (paneCloseClient, func(), error) { return f, func() {}, nil })
	if err == nil || !slices.Equal(f.calls, []string{"close:helper", "list"}) {
		t.Fatalf("cleanup replayed lost reply: %v, %v", f.calls, err)
	}
}

func TestTaskCleanupQuitsOnlyUnpausedBrowser(t *testing.T) {
	root := shortRoot(t)
	const browserID = "task-browser"
	win := tuiosctl.Window{WindowID: "task-pane", ForegroundCmd: "golder"}
	ctl := newControlFake(t, filepath.Join(root, "browser.sock"), browserID, "quit")
	managedPane(t, root, win.WindowID, ctl.path, browserID, true)
	g := NewControlGuard(root)
	g.panes[win.WindowID] = controlledPane{browser: true}
	g.rememberBrowser(browserID, ctl.path, win.WindowID, "", "")
	f := &taskPaneFixture{paneCloseFake: paneCloseFake{windows: []tuiosctl.Window{win}, result: tuiosctl.WaitResult{Matched: true}}}
	dial := func() (paneCloseClient, func(), error) { return f, func() {}, nil }
	ctl.mu.Lock()
	ctl.paused = true
	ctl.mu.Unlock()
	if err := g.closeTaskPanes(t.Context(), dial); !errors.Is(err, ErrTaskBrowserPaused) {
		t.Fatalf("paused cleanup = %v", err)
	}
	if quits, _ := ctl.counts(); quits != 0 || !slices.Equal(f.calls, []string{"list"}) {
		t.Fatalf("cleanup touched paused browser: quits=%d, pane calls=%v", quits, f.calls)
	}
	ctl.mu.Lock()
	ctl.paused = false // simulate the operator resolving the pause
	ctl.mu.Unlock()
	if err := g.closeTaskPanes(t.Context(), dial); err != nil {
		t.Fatal(err)
	}
	if quits, _ := ctl.counts(); quits != 1 || len(f.windows) != 0 {
		t.Fatalf("graceful cleanup: quits=%d, panes=%v", quits, f.windows)
	}
}

func TestManagedBrowserCloseWaitsForBusy(t *testing.T) {
	for _, tc := range []struct {
		name     string
		statuses []browserTakeoverStatusValue
		timeout  time.Duration
		wantErr  string
		wantQuit int
	}{
		{"recovers", []browserTakeoverStatusValue{{Busy: true, Action: "navigate"}, {}}, time.Second, "", 1},
		{"stays busy", []browserTakeoverStatusValue{{Busy: true, Action: "navigate"}}, 30 * time.Millisecond, `action "navigate"`, 0},
		{"becomes paused", []browserTakeoverStatusValue{{Busy: true, Action: "navigate"}, {Paused: true}}, time.Second, "browser is paused", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := shortRoot(t)
			const browserID = "task-browser"
			win := tuiosctl.Window{WindowID: "task-pane", ForegroundCmd: "golder"}
			ctl := newControlFake(t, filepath.Join(root, "browser.sock"), browserID, "quit")
			ctl.setStatuses(tc.statuses...)
			managedPane(t, root, win.WindowID, ctl.path, browserID, true)
			g := NewControlGuard(root)
			g.panes[win.WindowID] = controlledPane{browser: true}
			g.rememberBrowser(browserID, ctl.path, win.WindowID, "", "")
			f := &taskPaneFixture{paneCloseFake: paneCloseFake{windows: []tuiosctl.Window{win}, result: tuiosctl.WaitResult{Matched: true}}}
			_, err := g.closeManagedPane(t.Context(), f, win, false, tc.timeout)
			if tc.wantErr == "" && err != nil || tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)) {
				t.Fatalf("close error = %v, want %q", err, tc.wantErr)
			}
			if quits, _ := ctl.counts(); quits != tc.wantQuit {
				t.Fatalf("quit calls = %d, want %d", quits, tc.wantQuit)
			}
			if tc.wantQuit == 0 && len(f.calls) != 0 {
				t.Fatalf("unexpected pane action: %v", f.calls)
			}
		})
	}
}

type managedTestRunner struct{ controlRunner }

func (*managedTestRunner) SandboxArgv(string, string, string, string) ([]string, func(), error) {
	return nil, nil, errors.New("expected a scoped policy")
}

func TestManagedTerminalPreservesLeaseEvenInFullAccess(t *testing.T) {
	root := t.TempDir()
	g := NewControlGuard(root)
	g.Mode.Set(permissions.FullAccess)
	g.InspectOnly = true
	runner := &managedTestRunner{}
	g.Runner = runner
	ctx := agentcore.WithHostControlGrant(t.Context())
	if err := g.checkPane(ctx, tuiosctl.Window{WindowID: "other"}, "own", true, true); err == nil {
		t.Fatal("worker got control of a foreign pane")
	}
	if _, err := g.cwd(t.TempDir()); err == nil {
		t.Fatal("worker pane cwd moved outside the project")
	}
	_, cleanup, isolated, err := g.launchArgvFor(ctx, []string{"/bin/sh"}, root, false, false)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	if !isolated || !runner.policy.ReadOnlyFilesystem {
		t.Fatalf("unexpected helper sandbox policy: %+v", runner.policy)
	}
	b := &BashTool{Dir: root, Permissions: g.Mode, Sandbox: runner, InspectOnly: true}
	_, cleanup, msg, ok, sandboxed := b.sandboxArgv(ctx, resolveShell("", "darwin", shellLookPath), "pwd", "require_escalated", false)
	if cleanup != nil {
		defer cleanup()
	}
	if !ok || !sandboxed || !runner.policy.ReadOnlyFilesystem || !slices.Contains(runner.argv, "-i") {
		t.Fatalf("managed bash was not scrubbed and contained: %q, %+v", msg, runner.policy)
	}
}
