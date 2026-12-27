package agenttool

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/getan/kitty-browse/browserhost"

	"github.com/getan/golder/internal/agentcore"
	"github.com/getan/golder/internal/browserctl"
	"github.com/getan/golder/internal/browserpool"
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
			p, owned := g.pane(id)
			if owned && p.browser {
				step, cancel := context.WithTimeout(ctx, 2*time.Second)
				err := g.releaseExitedBrowserPane(step, c, id)
				cancel()
				if err != nil {
					failed = append(failed, fmt.Errorf("pane %s owner not reconciled: %w", id, err))
					continue
				}
			}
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

// releaseExitedBrowserPane observes the exact hub identity first. If the owner
// was already released it sends no action; otherwise it requires the daemon's
// exact exit event and a fresh complete list before touching that owner.
func (g *ControlGuard) releaseExitedBrowserPane(ctx context.Context, c paneCloseClient, id string) error {
	if _, taken := g.browserTakeoverForWindow(id); taken {
		return errors.New("browser is under operator control")
	}
	pane := paneIdentity(g.Root, id)
	bid, ownedBrowser, ok := g.browserRecordForWindow(id)
	if !ok || pane.BrowserID != bid || canonicalBrowserSocket(pane.Socket) != ownedBrowser.socket {
		return errors.New("browser pane does not match its in-process launch record")
	}
	opts, identity, err := pane.sharedLease(g.id)
	if err != nil {
		return err
	}
	inspect := func() (bool, error) {
		state, owner, err := browserhost.InspectSharedOwner(ctx, opts, identity.ViewID, identity.BrowserID, identity.HubEpoch, identity.LeaseID)
		if err != nil {
			return false, fmt.Errorf("browser owner state is unknown: %w", err)
		}
		switch state {
		case "absent":
			_, err = ForgetBrowserViewRecord(pane.Root, identity, g.id)
			return true, err
		case "closing":
			result := browserpool.WaitForViewClosed(ctx, opts, identity)
			if result.State != browserpool.ReleaseClosed {
				return false, fmt.Errorf("browser view close not confirmed: %s", result.State)
			}
			_, err = ForgetBrowserViewRecord(pane.Root, identity, g.id)
			return true, err
		case "protected":
			return false, ErrTaskBrowserPaused
		case "live":
			if owner == "absent" {
				return true, nil // another owner retains the live view
			}
			if owner != "present" {
				return false, errors.New("browser owner identity is ambiguous")
			}
			return false, nil
		default:
			return false, fmt.Errorf("browser identity is %s; no release sent", state)
		}
	}
	if done, err := inspect(); done || err != nil {
		return err
	}
	exited, err := c.WaitFor(ctx, tuiosctl.WaitParams{Condition: "window-exit", Window: id, Timeout: 2 * time.Second})
	if err != nil || !exited.Matched {
		return fmt.Errorf("browser pane exit not confirmed: %v", err)
	}
	present, err := paneStillPresent(ctx, c, id)
	if err != nil || present {
		return fmt.Errorf("browser pane absence not confirmed: %v", err)
	}
	if done, err := inspect(); done || err != nil {
		return err
	}
	_, _, released, err := releaseSharedPaneOwner(ctx, pane, g.id, false)
	if err != nil {
		return err
	}
	switch released {
	case "detached":
		return nil
	case "closing":
		result := browserpool.WaitForViewClosed(ctx, opts, identity)
		if result.State != browserpool.ReleaseClosed {
			return fmt.Errorf("browser view close not confirmed: %s", result.State)
		}
		_, err = ForgetBrowserViewRecord(pane.Root, identity, g.id)
		return err
	case "protected":
		return ErrTaskBrowserPaused
	default:
		return fmt.Errorf("browser owner left open: %s", released)
	}
}

// ErrTaskBrowserPaused means cleanup deliberately left the view to the person.
var ErrTaskBrowserPaused = errors.New("browser is paused; left open for the operator")

// browserCloseStatus requires explicit busy and pause fields: a partial or
// unknown response is not evidence that closing the browser is safe.
func browserCloseStatus(ctx context.Context, c *browserctl.Client, browserID string) (browserTakeoverStatusValue, error) {
	raw, _, err := c.Action(ctx, "interaction.status", map[string]any{}, browserctl.Target{BrowserID: browserID}, 2*time.Second)
	if err != nil {
		return browserTakeoverStatusValue{}, fmt.Errorf("read browser interaction state; no close sent: %w", err)
	}
	var state struct {
		Busy   *bool  `json:"busy"`
		Paused *bool  `json:"paused"`
		Action string `json:"action"`
	}
	if err := json.Unmarshal(raw, &state); err != nil || state.Busy == nil || state.Paused == nil {
		return browserTakeoverStatusValue{}, errors.New("browser interaction state is incomplete or invalid; no close sent")
	}
	return browserTakeoverStatusValue{Busy: *state.Busy, Paused: *state.Paused, Action: state.Action}, nil
}

// waitForBrowserIdle only polls the read-only interaction status. It never
// sends a close while an action is active or after an uncertain status error.
func waitForBrowserIdle(ctx context.Context, status func(context.Context) (browserTakeoverStatusValue, error)) error {
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		state, err := status(ctx)
		if err != nil {
			return err
		}
		if state.Paused {
			return ErrTaskBrowserPaused
		}
		if !state.Busy {
			return ctx.Err()
		}
		select {
		case <-ctx.Done():
			if state.Action != "" {
				return fmt.Errorf("browser still busy (action %q); no close sent: %w", state.Action, ctx.Err())
			}
			return fmt.Errorf("browser still busy; no close sent: %w", ctx.Err())
		case <-ticker.C:
		}
	}
}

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
	if timeout <= 0 || timeout > tuiosMaxTimeout {
		timeout = browserCloseTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	bid, ownedBrowser, ok := g.browserRecordForWindow(win.WindowID)
	if !ok {
		return nil, errors.New("browser launch has no verified endpoint; inspect the pane manually")
	}
	stateClient, err := browserctl.Dial(ownedBrowser.socket)
	if err != nil {
		return nil, err
	}
	defer stateClient.CloseIdleConnections()
	if err := waitForBrowserIdle(ctx, func(ctx context.Context) (browserTakeoverStatusValue, error) {
		if _, taken := g.browserTakeoverForWindow(win.WindowID); taken {
			return browserTakeoverStatusValue{}, errors.New("browser is under operator control")
		}
		return browserCloseStatus(ctx, stateClient, bid)
	}); err != nil {
		return nil, err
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
	out, err := closePane(ctx, c, win, pane, force, timeout, g.id)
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
