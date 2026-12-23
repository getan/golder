package appsession

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/getan/kitty-browse/browserhost"

	"github.com/getan/golder/internal/browserctl"
	"github.com/getan/golder/internal/session"
)

func TestBorrowedBrowserRegistrationIsScopedAndDoesNotReplaceOwner(t *testing.T) {
	socket := filepath.Join(t.TempDir(), "browser.sock")
	view := &browserhost.RemoteView{Socket: socket, BrowserID: "browser-a"}
	c := &Controller{cwd: "/project", header: session.SessionHeader{ID: "session-a"}}
	var wg sync.WaitGroup
	for range 32 {
		wg.Go(func() { c.attachBorrowedBrowser(context.Background(), "/project", "session-a", view) })
	}
	wg.Wait()
	if !hasBrowserOperator(socket, "browser-a") || len(c.borrowedBrowsers) != 1 {
		t.Fatalf("borrowed registration = %+v", c.borrowedBrowsers)
	}
	owner := &fakeBrowserOperator{}
	removeOwner := RegisterBrowserOperator(socket, owner)
	t.Cleanup(removeOwner)
	c.mu.Lock()
	c.detachBorrowedBrowsersLocked()
	c.header.ID = "session-b"
	c.mu.Unlock()
	if browserOperator(socket) != owner {
		t.Fatal("old borrowed cleanup removed a replacement owner")
	}
	removeOwner()
	c.attachBorrowedBrowser(context.Background(), "/project", "session-a", view)
	if browserOperator(socket) != nil {
		t.Fatal("late discovery from the old session registered an operator")
	}
}

func TestBorrowedBrowserGenerationReplacement(t *testing.T) {
	socket := filepath.Join(t.TempDir(), "browser.sock")
	c := &Controller{cwd: "/project", header: session.SessionHeader{ID: "session-a"}}
	a := &browserhost.RemoteView{Socket: socket, BrowserID: "a"}
	b := &browserhost.RemoteView{Socket: socket, BrowserID: "b"}
	c.attachBorrowedBrowser(context.Background(), "/project", "session-a", a)
	c.attachBorrowedBrowser(context.Background(), "/project", "session-a", b)
	if hasBrowserOperator(socket, "a") || !hasBrowserOperator(socket, "b") {
		t.Fatal("replacement browser did not acquire its own operator")
	}
	c.mu.Lock()
	c.detachBorrowedBrowsersLocked()
	c.mu.Unlock()
	if browserOperator(socket) != nil {
		t.Fatal("borrowed operator remained after controller detach")
	}
}

type recordingChromeOperator struct {
	action string
	target browserctl.Target
	calls  int
	err    error
}

func (*recordingChromeOperator) SendOperatorInput(context.Context, BrowserOperatorInput) error {
	return nil
}
func (r *recordingChromeOperator) ChromeAction(_ context.Context, name string, _ any, target browserctl.Target, _ time.Duration) (json.RawMessage, browserctl.Meta, error) {
	r.action, r.target = name, target
	r.calls++
	return nil, browserctl.Meta{}, r.err
}

func TestExplicitCloseObservesWithoutRetryingQuit(t *testing.T) {
	for _, tc := range []struct {
		name, observed string
		closeErr       error
		wantErr        bool
	}{
		{"closed", "absent", nil, false},
		{"replaced", "replaced", nil, true},
		{"lost close response", "absent", errors.New("lost response"), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			op := &recordingChromeOperator{err: tc.closeErr}
			surface := &BrowserSurface{operator: op, target: browserctl.Target{BrowserID: "browser-a"}}
			observed := 0
			err := closeBrowserAndObserve(context.Background(), surface, func(context.Context) (string, error) {
				observed++
				return tc.observed, nil
			})
			if (err != nil) != tc.wantErr || op.calls != 1 || tc.closeErr != nil && observed != 0 {
				t.Fatalf("close=%v calls=%d observations=%d", err, op.calls, observed)
			}
		})
	}
}

func TestExplicitBrowserClosePinsGeneration(t *testing.T) {
	op := &recordingChromeOperator{}
	surface := &BrowserSurface{operator: op, target: browserctl.Target{BrowserID: "browser-a", TabID: "tab"}}
	if err := surface.CloseBrowser(context.Background()); err != nil {
		t.Fatal(err)
	}
	if op.action != "quit" || op.target.BrowserID != "browser-a" {
		t.Fatalf("close was not pinned: %s %+v", op.action, op.target)
	}
}
