package appsession

import (
	"context"
	"fmt"
	"os"
	"time"

	"github.com/getan/kitty-browse/browserhost"

	"github.com/getan/golder/internal/agenttool"
	"github.com/getan/golder/internal/browserbinding"
	"github.com/getan/golder/internal/browserctl"
)

// browserctlDial is the permission-checked browser client constructor. It is a
// variable so tests can substitute a transport without a real socket.
var browserctlDial = browserctl.Dial

// BrowserPreview is one live browser page the GUI can show.
type BrowserPreview struct {
	Socket   string
	Browser  string
	TabID    string
	TargetID string
	URL      string
	Title    string
}

func (p BrowserPreview) Endpoint() browserbinding.Endpoint {
	return browserbinding.Endpoint{Socket: browserbinding.SocketKey(p.Socket), BrowserID: p.Browser}
}

// BrowserBinding is the same object used by this controller's broker tools.
// A session change creates a new object, invalidating old GUI observations.
func (c *Controller) BrowserBinding() *browserbinding.Binding {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.browser
}

func (c *Controller) currentBrowserBinding(binding *browserbinding.Binding) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return !c.closed && binding != nil && c.browser == binding
}

// BrowserSnapshot reconciles lifecycle only, not foreground selection. Tab
// selection belongs to the host, and an ambiguous inventory never switches it.
func (c *Controller) BrowserSnapshot(ctx context.Context, binding *browserbinding.Binding) (browserbinding.Snapshot, []BrowserPreview) {
	if !c.currentBrowserBinding(binding) {
		return browserbinding.Snapshot{}, nil
	}
	browsers := c.Browsers(ctx)
	if !c.currentBrowserBinding(binding) || ctx.Err() != nil {
		return browserbinding.Snapshot{}, nil
	}
	if len(browsers) == 1 {
		binding.Restore(browsers[0].Endpoint())
	}
	state := binding.Snapshot()
	if endpoint := state.Endpoint; endpoint.Socket != "" {
		if _, err := os.Stat(endpoint.Socket); os.IsNotExist(err) {
			binding.Clear(state)
			state = binding.Snapshot()
		}
	}
	return state, browsers
}

// SelectBrowser revalidates the session and live identity before changing the
// shared binding. A stale GUI row is never authority to attach another session.
func (c *Controller) SelectBrowser(ctx context.Context, binding *browserbinding.Binding, preview BrowserPreview) error {
	if !c.currentBrowserBinding(binding) {
		return fmt.Errorf("browser conversation changed")
	}
	for _, live := range c.Browsers(ctx) {
		if live.Endpoint() != preview.Endpoint() {
			continue
		}
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.closed || c.browser != binding || ctx.Err() != nil {
			return fmt.Errorf("browser conversation changed or selection cancelled")
		}
		binding.Select(live.Endpoint())
		return nil
	}
	return fmt.Errorf("browser is no longer available in this conversation")
}

// CloseBrowserSurface handles an explicit person-confirmed close. The target is
// captured before dispatch and observed afterwards; a lost response or changed
// hub is reported as unknown and never triggers a second quit.
func (c *Controller) CloseBrowserSurface(ctx context.Context, surface *BrowserSurface, socket, browserID string) error {
	if surface == nil || socket == "" || browserID == "" {
		return fmt.Errorf("browser close target is incomplete")
	}
	c.mu.Lock()
	if c.closed || c.readOnly {
		c.mu.Unlock()
		return fmt.Errorf("browser session is closed or read-only")
	}
	cwd, sessionID := c.cwd, c.header.ID
	c.mu.Unlock()
	surface.mu.Lock()
	matches := !surface.closed && surface.target.BrowserID == browserID && surface.socket == browserOperatorSocket(socket)
	surface.mu.Unlock()
	if !matches {
		return fmt.Errorf("browser surface generation changed")
	}
	observe, err := agenttool.SessionBrowserObserver(cwd, sessionID, socket, browserID)
	if err != nil {
		return err
	}
	return closeBrowserAndObserve(ctx, surface, observe)
}

func closeBrowserAndObserve(ctx context.Context, surface *BrowserSurface, observe func(context.Context) (string, error)) error {
	if err := surface.CloseBrowser(ctx); err != nil {
		return fmt.Errorf("browser close outcome is unknown; inspect before retrying: %w", err)
	}
	tick := time.NewTicker(50 * time.Millisecond)
	defer tick.Stop()
	for {
		state, err := observe(ctx)
		if err != nil {
			return fmt.Errorf("browser close was sent but not confirmed: %w", err)
		}
		switch state {
		case "absent":
			return nil
		case "live", "closing", "protected":
		default:
			return fmt.Errorf("browser close was sent but its generation is %s; inspect before retrying", state)
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("browser close was sent but not confirmed: %w", ctx.Err())
		case <-tick.C:
		}
	}
}

// Browsers discovers Golder browser control sockets under the project. It is
// independent of tuios workspace discovery: a native GUI browser talks to the
// browser owner directly.
func (c *Controller) Browsers(ctx context.Context) []BrowserPreview {
	c.mu.Lock()
	cwd, sessionID, readOnly := c.cwd, c.header.ID, c.readOnly
	c.mu.Unlock()
	sockets := agenttool.BrowserSessionSocketPaths(cwd, sessionID)
	out := make([]BrowserPreview, 0, len(sockets))
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	for _, socket := range sockets {
		client, err := browserctlDial(socket)
		if err != nil {
			continue
		}
		probe, stop := context.WithTimeout(ctx, 800*time.Millisecond)
		info, ierr := client.Info(probe)
		stop()
		client.CloseIdleConnections()
		if ierr != nil {
			continue
		}
		if !readOnly && !hasBrowserOperator(socket, info.BrowserID) {
			if view, err := agenttool.ConnectSessionBrowser(ctx, cwd, sessionID, socket); err == nil && view.BrowserID == info.BrowserID {
				c.attachBorrowedBrowser(ctx, cwd, sessionID, view)
			}
		}
		preview := BrowserPreview{Socket: socket, Browser: info.BrowserID}
		if tab, err := browserctl.Foreground(info); err == nil {
			preview.TabID, preview.TargetID = tab.ID, tab.TargetID
			preview.URL, preview.Title = tab.URL, tab.Title
		}
		out = append(out, preview)
	}
	return out
}

type borrowedBrowser struct {
	browserID string
	detach    func()
}

// attachBorrowedBrowser rechecks the conversation after the network probe. A
// delayed discovery from an old session must not register a new operator in a
// replacement session or resurrect its view by starting a heartbeat.
func (c *Controller) attachBorrowedBrowser(ctx context.Context, cwd, sessionID string, view *browserhost.RemoteView) {
	if view == nil || view.BrowserID == "" || ctx.Err() != nil {
		return
	}
	key := browserOperatorSocket(view.Socket)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed || c.readOnly || c.cwd != cwd || c.header.ID != sessionID || ctx.Err() != nil {
		return
	}
	if old, ok := c.borrowedBrowsers[key]; ok {
		if old.browserID == view.BrowserID && hasBrowserOperator(view.Socket, view.BrowserID) {
			return
		}
		old.detach()
		delete(c.borrowedBrowsers, key)
	}
	detach, registered := registerBorrowedSharedBrowser(view)
	if !registered {
		return
	}
	if c.borrowedBrowsers == nil {
		c.borrowedBrowsers = make(map[string]borrowedBrowser)
	}
	c.borrowedBrowsers[key] = borrowedBrowser{browserID: view.BrowserID, detach: detach}
}

// Called under c.mu before the controller changes its conversation or closes.
func (c *Controller) detachBorrowedBrowsersLocked() {
	for _, browser := range c.borrowedBrowsers {
		browser.detach()
	}
	c.borrowedBrowsers = nil
}
