package agenttool

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/getan/golder/internal/browserstartup"
	"github.com/getan/golder/internal/tuiosctl"
)

func TestManagedBrowserWindowClosesOnlyOnProcessExit(t *testing.T) {
	for _, embedded := range []bool{false, true} {
		spec := paneSpec{Name: "browser", Argv: []string{"browser", "about:blank"}, Embedded: embedded}
		params := browserWindowParams("/project", spec)
		if !params.CloseOnExit || !params.RequireCloseOnExit || params.KeepOpen || params.Focus {
			t.Fatalf("embedded=%t: browser pane options = %+v", embedded, params)
		}
	}
}

func TestBrowserLaunchRequestsDaemonExitCleanup(t *testing.T) {
	withEmbeddedBrowser(t, selfExecutable(t))
	root := shortRoot(t)
	f, socket := startTuiosFake(t)
	f.answer = func(verb string, params map[string]any) any {
		switch verb {
		case "new-window":
			if params["close_on_exit"] != true || params["keep_open"] != nil {
				t.Errorf("browser launch did not request exit cleanup: %v", params)
			}
			return map[string]any{"type": "window_created", "window_id": "created"}
		case "wait-for":
			return &tuiosctl.Error{Code: "window_not_found", Message: "pane already exited"}
		default:
			return map[string]any{"type": "ok"}
		}
	}
	g := NewControlGuard(root)
	trustFakeControl(g)
	t.Cleanup(func() { g.release("created") })
	ctx := withControlGuard(context.Background(), g)
	dial := func(ctx context.Context) (*tuiosctl.Client, error) {
		return tuiosctl.Dial(ctx, tuiosctl.Options{Socket: socket, Session: "work", PaneID: "w1"})
	}
	_, window, err := startBrowserPaneWithProfile(ctx, root, "browser", "about:blank", "", dial)
	if window != "created" || err == nil || !strings.Contains(err.Error(), "removed before startup completed") {
		t.Fatalf("startup after pane exit: window=%q err=%v", window, err)
	}
	if !f.seen("new-window") || f.seen("close-window") {
		t.Fatalf("unexpected pane lifecycle calls: new=%t close=%t", f.seen("new-window"), f.seen("close-window"))
	}
}

func TestBrowserStartupExitsWithoutWaitingForReadinessTimeout(t *testing.T) {
	exit := make(chan browserPaneExit, 1)
	code := 139
	exit <- browserPaneExit{code: &code}
	start := time.Now()
	err := waitForBrowserStartup(context.Background(), paneSpec{Socket: filepath.Join(t.TempDir(), "missing.sock")}, 25*time.Second, exit)
	if err == nil || !strings.Contains(err.Error(), "139") {
		t.Fatalf("early exit=%v", err)
	}
	if time.Since(start) > time.Second {
		t.Fatal("early exit waited for the readiness deadline")
	}
}

func TestBrowserStartupPaneAlreadyRemovedDoesNotWaitForTimeout(t *testing.T) {
	exit := make(chan browserPaneExit, 1)
	exit <- browserPaneExit{err: &tuiosctl.Error{Code: "window_not_found", Message: "pane no longer exists"}}
	start := time.Now()
	err := waitForBrowserStartup(context.Background(), paneSpec{Socket: filepath.Join(t.TempDir(), "missing.sock")}, 25*time.Second, exit)
	if err == nil || !strings.Contains(err.Error(), "removed before startup completed") {
		t.Fatalf("removed pane: %v", err)
	}
	if time.Since(start) > time.Second {
		t.Fatal("already-removed pane waited for the readiness deadline")
	}
}

func TestBrowserStartupTimeoutDoesNotCloseLivePane(t *testing.T) {
	f, socket := startTuiosFake(t)
	c, err := tuiosctl.Dial(context.Background(), tuiosctl.Options{Socket: socket, Session: "work", PaneID: "w1"})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	spec := paneSpec{Socket: filepath.Join(t.TempDir(), "missing.sock"), StartupReport: filepath.Join(t.TempDir(), "startup.json")}
	_, err = waitAndAdoptBrowserPane(context.Background(), c, t.TempDir(), spec, "created", time.Millisecond)
	if err == nil {
		t.Fatal("missing endpoint should fail readiness")
	}
	if f.seen("close-window") {
		t.Fatal("startup timeout must not close a pane whose process may still be alive")
	}
}

func TestBrowserStartupUsesFailureReportAndTerminalPhase(t *testing.T) {
	path := filepath.Join(t.TempDir(), "startup.json")
	r, err := browserstartup.New(path)
	if err != nil {
		t.Fatal(err)
	}
	r.Phase("browser_connected")
	r.Phase("initializing_renderer")
	r.Fail(errors.New("no graphics support"), 1)
	err = waitForBrowserStartup(context.Background(), paneSpec{StartupReport: path, Socket: filepath.Join(t.TempDir(), "none.sock")}, 25*time.Second, nil)
	if err == nil || !strings.Contains(err.Error(), "terminal_initialization") || !strings.Contains(err.Error(), "no graphics support") {
		t.Fatalf("startup=%v", err)
	}
}

func TestBrowserStartupTimeoutDoesNotClaimBrowserIsRunningOrMissing(t *testing.T) {
	err := waitForBrowserStartup(context.Background(), paneSpec{Socket: filepath.Join(t.TempDir(), "none.sock")}, time.Millisecond, nil)
	if err == nil || strings.Contains(err.Error(), "is running") || strings.Contains(err.Error(), "check that Chromium is installed") {
		t.Fatalf("misleading startup error: %v", err)
	}
}
