package agenttool

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/getan/golder/internal/agentcore"
	"github.com/getan/golder/internal/browserctl"
	"github.com/getan/golder/internal/tuiosctl"
)

// CloseTaskPanes runs after tool execution has drained, including on task
// cancellation. Only IDs returned by this attempt's launch calls are eligible.
// The caller supplies a separate, bounded cleanup context.
func CloseTaskPanes(ctx context.Context, tools []agentcore.AgentTool) error {
	// A tool policy can hide tuios without hiding workspace or browser.
	for _, raw := range tools {
		var g *ControlGuard
		var dial tuiosClientFactory
		switch t := raw.(type) {
		case *TuiosTool:
			g, dial = t.Control, t.newClient
		case *WorkspaceTool:
			g, dial = t.Control, t.newClient
		case *BrowserTool:
			g, dial = t.Control, t.newTuios
		}
		if g != nil && g.TaskOwned {
			return g.closeTaskPanes(ctx, func() (paneCloseClient, func(), error) {
				c, err := dial(ctx)
				if err != nil {
					return nil, nil, err
				}
				return c, func() { _ = c.Close() }, nil
			})
		}
	}
	return nil
}

func (g *ControlGuard) closeTaskPanes(ctx context.Context, dial func() (paneCloseClient, func(), error)) error {
	g.launchMu.Lock()
	defer g.launchMu.Unlock()
	g.mu.Lock()
	ids := make([]string, 0, len(g.panes))
	for id := range g.panes {
		ids = append(ids, id)
	}
	g.mu.Unlock()
	if len(ids) == 0 {
		return nil
	}
	slices.Sort(ids)
	c, done, err := dial()
	if err != nil {
		return fmt.Errorf("could not reach workspace to clean up worker panes %v: %w", ids, err)
	}
	defer done()
	windows, err := c.ListWindows(ctx)
	if err != nil || windows.Total > len(windows.Windows) {
		return fmt.Errorf("could not verify worker panes %v in workspace (incomplete listing or error: %v)", ids, err)
	}
	live := make(map[string]tuiosctl.Window, len(windows.Windows))
	for _, win := range windows.Windows {
		live[win.WindowID] = win
	}
	var failed []error
	for _, id := range ids {
		win, present := live[id]
		if !present {
			g.release(id)
			continue
		}
		step, cancel := context.WithTimeout(ctx, 2*time.Second)
		_, err := g.closeManagedPane(step, c, win, false, 2*time.Second)
		cancel()
		if err != nil {
			failed = append(failed, fmt.Errorf("pane %s left open: %w", id, err))
			continue
		}
		g.release(id)
	}
	return errors.Join(failed...)
}

// ErrTaskBrowserPaused means cleanup deliberately left the view to the person.
var ErrTaskBrowserPaused = errors.New("browser is paused; left open for the operator")

// closeManagedPane uses in-process launch records, never a matching pane name
// or checkout metadata. In particular a worker cannot quit an adopted browser
// or a browser that is waiting for the operator.
func (g *ControlGuard) closeManagedPane(ctx context.Context, c paneCloseClient, win tuiosctl.Window, force bool, timeout time.Duration) (map[string]any, error) {
	p, owned := g.pane(win.WindowID)
	if !owned || win.WindowID == c.PaneID() || sensitivePane(win) {
		return nil, errors.New("refusing to close a pane this agent does not own")
	}
	if p.closeUnconfirmed {
		return nil, errors.New("previous close was not confirmed; inspect the pane manually")
	}
	if !p.browser {
		return g.closeAndVerifyPane(ctx, c, win, browserPane{}, force, timeout)
	}
	if force {
		return nil, errors.New("managed agents do not force-close browser panes")
	}
	if _, taken := g.browserTakeoverForWindow(win.WindowID); taken {
		return nil, errors.New("browser is under operator control")
	}
	bid, ownedBrowser, ok := g.browserRecordForWindow(win.WindowID)
	if !ok {
		return nil, errors.New("browser launch has no verified endpoint; inspect the pane manually")
	}
	stateClient, err := browserctl.Dial(ownedBrowser.socket)
	if err != nil {
		return nil, err
	}
	defer stateClient.CloseIdleConnections()
	state, err := browserTakeoverStatus(ctx, stateClient, bid)
	if err != nil {
		return nil, err
	}
	if state.Paused {
		return nil, ErrTaskBrowserPaused
	}
	if state.Busy {
		return nil, errors.New("browser is busy; left open for the operator")
	}
	// Match the launch record to the guard before sending quit. The record
	// keeps the exact executable and view identity used by ordinary close.
	pane := paneIdentity(g.Root, win.WindowID)
	if !pane.Managed || pane.BrowserID != bid || canonicalBrowserSocket(pane.Socket) != ownedBrowser.socket {
		return nil, errors.New("browser pane does not match its launch record")
	}
	return g.closeAndVerifyPane(ctx, c, win, pane, false, timeout)
}

func (g *ControlGuard) closeAndVerifyPane(ctx context.Context, c paneCloseClient, win tuiosctl.Window, pane browserPane, force bool, timeout time.Duration) (map[string]any, error) {
	out, err := closePane(ctx, c, win, pane, force, timeout)
	if err == nil {
		var present bool
		present, err = paneStillPresent(ctx, c, win.WindowID)
		if present {
			err = errors.New("pane is still present after close")
		}
	}
	if err != nil {
		g.mu.Lock()
		if p, ok := g.panes[win.WindowID]; ok {
			p.closeUnconfirmed = true
			g.panes[win.WindowID] = p
		}
		g.mu.Unlock()
	}
	return out, err
}
