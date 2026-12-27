package agenttool

// Closing a browser pane has to do three things in this order: prove that the
// pane is the browser golder started, ask that browser to leave on its own, and
// only then remove the pane.
//
// The proof is what makes this safe. golder's own `browse` runs as a program
// called "golder", which any shell can also be, and after the browser exits the
// pane's foreground program changes anyway. A socket path alone is no better:
// the same path can serve a second browser. So close uses the exact pane id
// plus the control socket and browserId recorded when the pane was started, and
// refuses — without sending keys, a quit or a hard close — when any of them no
// longer matches. force:true is the caller's explicit "close the pane anyway",
// never something cancellation, a timeout or a failed probe turns on by itself.

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/getan/kitty-browse/browserhost"

	"github.com/getan/golder/internal/browserctl"
	"github.com/getan/golder/internal/browserpool"
	"github.com/getan/golder/internal/tuiosctl"
)

const browserCloseTimeout = 10 * time.Second

// browserControl is the part of the control client close needs: what the
// endpoint says it is, and whether it can quit.
type browserControl interface {
	Info(context.Context) (browserctl.Info, error)
	Quit(context.Context) error
	CloseIdleConnections()
}

type paneCloseClient interface {
	PaneID() string
	ListWindows(context.Context) (tuiosctl.WindowList, error)
	SendKeys(context.Context, string, string, int) error
	WaitFor(context.Context, tuiosctl.WaitParams) (tuiosctl.WaitResult, error)
	CloseWindow(context.Context, string) error
}

func paneCloseTimeout(ms int) time.Duration {
	if ms <= 0 {
		return browserCloseTimeout
	}
	return tuiosTimeout(ms)
}

// waitForSharedPaneStop retries only an explicit busy response, which means
// the hub did not dispatch a stop. In particular, transport errors and unknown
// outcomes must be returned immediately and must never be replayed.
func waitForSharedPaneStop(ctx context.Context, request func(context.Context) (string, error)) (string, error) {
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		state, err := request(ctx)
		if err != nil || state != "busy" {
			return state, err
		}
		select {
		case <-ctx.Done():
			return "busy", nil
		case <-ticker.C:
		}
	}
}

// browserPane is what golder knows about a pane it started as a browser. The
// zero value means "golder did not start this pane", which limits close to
// closing a plain pane.
type browserPane struct {
	Root              string
	Name              string
	Managed           bool
	Embedded          bool
	WindowID          string
	Socket            string
	Program           string
	BrowserID         string
	ConversationID    string
	Instance          string
	Profile           string
	PersistentProfile string
	OwnerID           string
	HubEpoch          string
	LeaseID           string
	TrustedLaunch     bool
}

// paneIdentity resolves the recorded identity for one exact pane id.
func paneIdentity(cwd, windowID string) browserPane {
	record, ok := managedBrowserPane(cwd, windowID)
	if !ok {
		return browserPane{}
	}
	return browserPane{
		Root: record.Root, Name: record.Name, Managed: true, Embedded: record.Embedded,
		WindowID: record.WindowID, Socket: record.Socket, Program: record.Program,
		BrowserID:      record.BrowserID,
		ConversationID: record.ConversationID, Instance: record.Instance, Profile: record.Profile, PersistentProfile: record.PersistentProfile,
		OwnerID: record.OwnerID, HubEpoch: record.HubEpoch, LeaseID: record.LeaseID, TrustedLaunch: record.TrustedLaunch,
	}
}

// closePane keeps normal browser teardown ahead of tuios' hard pane close.
func closePane(ctx context.Context, c paneCloseClient, win tuiosctl.Window, pane browserPane, force bool, timeout time.Duration, ownerIDs ...string) (map[string]any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if win.WindowID == "" {
		return nil, errors.New("close requires an exact window id")
	}
	if win.WindowID == c.PaneID() {
		return nil, errors.New("refusing to close the pane golder is running in")
	}
	if pane.Managed && pane.WindowID != "" && pane.WindowID != win.WindowID {
		return nil, fmt.Errorf("pane %s is not the browser pane %q golder started; nothing was closed", win.WindowID, pane.WindowID)
	}
	if pane.Managed && (win.Own || win.ControlOrigin == "operator-claimed") {
		return nil, errors.New("refusing to close an operator-controlled browser pane")
	}
	// Some workspace daemons report an empty foreground command for a command
	// pane. Treat that as "unknown", not as the path component ".".
	rawProgram := strings.TrimSpace(win.ForegroundCmd)
	program := ""
	if rawProgram != "" {
		program = filepath.Base(rawProgram)
	}
	// A golder browser is the pane golder recorded as one, and nothing else. The
	// name "golder" is the binary every agent pane golder runs is called, this
	// tool's own pane included, so the name alone proves nothing: an unrecorded
	// pane that happens to run golder is a plain pane, and it is closed the way
	// any other pane is. The record keeps the exact base name used at launch, so
	// a versioned or renamed install still matches. Only the daemon's foreground
	// program counts; a pane title or display name never identifies a browser
	// here.
	//
	// An empty foreground is not a mismatch for an embedded browser: the exact
	// pane id was already checked above, and the endpoint below is still proved
	// against the recorded socket and browserId before any quit is sent.
	recordedEmbedded := pane.Managed && pane.Embedded && pane.WindowID == win.WindowID
	embedded := recordedEmbedded &&
		(rawProgram == "" || program == "golder" || (pane.Program != "" && program == filepath.Base(pane.Program)))
	// An external kitty-browse is a name no other program here answers to, so an
	// unrecorded one stays held to the verification below.
	external := program == "kitty-browse" ||
		(!pane.Embedded && pane.Program != "" && program == filepath.Base(pane.Program))
	if !embedded && !external {
		// A pane that is not (or is no longer) a browser. Nothing is sent into
		// it: the daemon's foreground program decides, not the pane's title or
		// display name.
		if !pane.Managed && !pane.Embedded {
			// The ordinary case, and the one the record settles: golder never
			// started a browser here, so this is an exact pane close with no
			// keys and no quit.
			if err := c.CloseWindow(ctx, win.WindowID); err != nil {
				return nil, err
			}
			return map[string]any{"close_mode": "pane"}, nil
		}
		if !force {
			return nil, fmt.Errorf("pane %s now runs %q, not the browser golder started; nothing was sent. Inspect the pane, or use force:true", win.WindowID, win.ForegroundCmd)
		}
		return hardClose(ctx, c, win, pane, fmt.Sprintf("the pane no longer reports a browser (foreground %q)", win.ForegroundCmd))
	}
	if !pane.Managed || pane.Socket == "" || pane.BrowserID == "" {
		// golder cannot prove which endpoint belongs to this pane, so a quit or
		// a keystroke could reach a different browser.
		if !force {
			return nil, fmt.Errorf("pane %s runs %q, but golder did not start it (or has no complete record of it) and cannot prove which control endpoint belongs to it; no keys and no quit were sent. Inspect the pane, or use force:true", win.WindowID, win.ForegroundCmd)
		}
		return hardClose(ctx, c, win, pane, fmt.Sprintf("pane %s is an unverified %s pane", win.WindowID, program))
	}

	info, ctl, err := identifyBrowserPane(ctx, pane)
	if err != nil {
		if !force {
			return nil, err
		}
		return hardClose(ctx, c, win, pane, err.Error())
	}
	defer ctl.CloseIdleConnections()

	if timeout <= 0 || timeout > tuiosMaxTimeout {
		timeout = browserCloseTimeout
	}
	grace, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	mode := "browser-quit"
	var verifyShared func(context.Context) (bool, error)
	type waitOutcome struct {
		result tuiosctl.WaitResult
		err    error
	}
	var pendingWait <-chan waitOutcome
	var quitErr error
	switch {
	case pane.ConversationID != "":
		ownerID := ""
		if len(ownerIDs) > 0 {
			ownerID = ownerIDs[0]
		}
		opts, identity, err := pane.sharedLease(ownerID)
		if err != nil {
			return nil, err
		}
		// Start the daemon exit wait before asking the pane to leave, so a
		// close-on-exit pane is less likely to disappear before subscription.
		wait := make(chan waitOutcome, 1)
		started := make(chan struct{})
		go func() {
			close(started)
			result, err := c.WaitFor(grace, tuiosctl.WaitParams{Condition: "window-exit", Window: win.WindowID, Timeout: timeout})
			wait <- waitOutcome{result: result, err: err}
		}()
		<-started
		pendingWait = wait
		state, err := waitForSharedPaneStop(grace, func(ctx context.Context) (string, error) {
			return browserhost.RequestSharedPaneStop(ctx, opts, identity.ViewID, identity.BrowserID, identity.HubEpoch, identity.LeaseID)
		})
		if err != nil {
			return nil, fmt.Errorf("browser pane stop outcome is unknown; inspect before retrying: %w", err)
		}
		switch state {
		case "requested", "closing":
			mode = "owner-stop"
			verifyShared = func(ctx context.Context) (bool, error) {
				state, owner, err := browserhost.InspectSharedOwner(ctx, opts, identity.ViewID, identity.BrowserID, identity.HubEpoch, identity.LeaseID)
				if err != nil {
					return false, fmt.Errorf("browser owner state is unknown: %w", err)
				}
				switch state {
				case "absent":
					return false, nil
				case "closing":
					result := browserpool.WaitForViewClosed(ctx, opts, identity)
					if result.State != browserpool.ReleaseClosed {
						return false, fmt.Errorf("browser view shutdown was not confirmed (%s): %v", result.State, result.Err)
					}
					return false, nil
				case "live":
					if owner != "absent" {
						return false, errors.New("pane owner is still active; no further close was sent")
					}
					ack, err := browserhost.AckSharedPaneStop(ctx, opts, identity.ViewID, identity.BrowserID, identity.HubEpoch, identity.LeaseID)
					if err != nil || ack != "acknowledged" && ack != "absent" {
						return false, fmt.Errorf("pane stop acknowledgment is %s: %v", ack, err)
					}
					return ack == "acknowledged", nil
				case "protected":
					return false, ErrTaskBrowserPaused
				default:
					return false, fmt.Errorf("browser view identity is %s; no further action was sent", state)
				}
			}
		case "protected":
			return nil, ErrTaskBrowserPaused
		case "busy":
			return nil, fmt.Errorf("browser view is %s; no pane or view was closed", state)
		default:
			return nil, fmt.Errorf("browser pane stop returned %s; inspect before retrying", state)
		}
	case info.HasCapability(browserctl.CapQuit):
		quitErr = ctl.Quit(grace)
	case !embedded:
		// A positively identified external kitty-browse that predates
		// /v1/quit: its own Escape/Ctrl+Q return path is the only graceful exit
		// it has. Identity was proved above, so these keys reach that browser
		// and no other.
		mode = "browser-exit"
		quitErr = requestBrowserExit(grace, c, win.WindowID)
	default:
		// A verified endpoint that cannot quit. Never fall back to keys for a
		// process golder started: no evidence says it reads them as exit.
		if !force {
			return nil, fmt.Errorf("browser %s in pane %s does not advertise %q; no keys and no hard close were sent; retry with force:true to close the pane", info.BrowserID, win.WindowID, browserctl.CapQuit)
		}
		return hardClose(ctx, c, win, pane, fmt.Sprintf("browser %s does not advertise %q", info.BrowserID, browserctl.CapQuit))
	}
	var exited tuiosctl.WaitResult
	if quitErr == nil {
		if pendingWait != nil {
			select {
			case outcome := <-pendingWait:
				exited, quitErr = outcome.result, outcome.err
			case <-grace.Done():
				quitErr = grace.Err()
			}
		} else {
			exited, quitErr = c.WaitFor(grace, tuiosctl.WaitParams{
				Condition: "window-exit", Window: win.WindowID, Timeout: timeout,
			})
		}
		if quitErr == nil && !exited.Matched {
			quitErr = errors.New("browser exit was not confirmed")
		}
	}
	if ctx.Err() != nil {
		return nil, ctx.Err() // cancellation is never permission to hard-kill
	}
	if quitErr != nil {
		if verifyShared != nil {
			return nil, fmt.Errorf("pane stop was sent but exit was not confirmed: %w; inspect before another action", quitErr)
		}
		// CloseOnExit may remove the pane before quit/wait-for resolves it.
		var derr *tuiosctl.Error
		if verifyShared == nil && errors.As(quitErr, &derr) && derr.Code == "window_not_found" {
			present, probeErr := paneStillPresent(ctx, c, win.WindowID)
			if probeErr != nil {
				return nil, probeErr
			}
			if !present {
				forgetBrowserPane(pane.Root, win.WindowID)
				return map[string]any{"close_mode": "already-closed", "browser_id": info.BrowserID}, nil
			}
		}
		if !force {
			return nil, fmt.Errorf("%s exit was not confirmed (budget %s): %w; no hard close was sent; retry or explicitly use force:true", program, timeout, quitErr)
		}
		return hardClose(ctx, c, win, pane, quitErr.Error())
	}
	detached := false
	if verifyShared != nil {
		detached, err = verifyShared(grace)
		if err != nil {
			return nil, err
		}
	}

	// A successful window-exit wait observes process exit, not screen silence or
	// socket disappearance. Close only the remaining pane shell; CloseOnExit
	// panes have already gone. Do not interpret a failed listing as absence.
	present, err := paneStillPresent(ctx, c, win.WindowID)
	if err != nil {
		return nil, err
	}
	if present {
		if err := c.CloseWindow(ctx, win.WindowID); err != nil {
			var derr *tuiosctl.Error
			if !errors.As(err, &derr) || derr.Code != "window_not_found" {
				return nil, err
			}
		}
	}
	if detached {
		// A co-owner still uses the view; keep its discovery record until normal
		// metadata reconciliation can prove that generation is gone.
		forgetBrowserPaneMemory(win.WindowID)
		mode = "owner-detached"
	} else {
		forgetBrowserPane(pane.Root, win.WindowID)
	}
	out := map[string]any{"close_mode": mode, "browser_id": info.BrowserID}
	if exited.ExitCode != nil {
		out["exit_code"] = *exited.ExitCode
	}
	return out, nil
}

// identifyBrowserPane proves that the endpoint recorded for the pane still
// serves the browser golder started there. Everything close does afterwards
// depends on it, so any mismatch is an error rather than a warning.
func identifyBrowserPane(ctx context.Context, pane browserPane) (browserctl.Info, browserControl, error) {
	ctl, err := browserctl.Dial(pane.Socket)
	if err != nil {
		return browserctl.Info{}, nil, fmt.Errorf("pane %s: recorded control socket %s: %w; no keys and no quit were sent", pane.WindowID, pane.Socket, err)
	}
	probe, cancel := context.WithTimeout(ctx, browserProbeTimeout)
	defer cancel()
	info, err := ctl.Info(probe)
	if err != nil {
		ctl.CloseIdleConnections()
		return browserctl.Info{}, nil, fmt.Errorf("browser in pane %s cannot be verified: %w; no keys and no quit were sent", pane.WindowID, err)
	}
	if info.APIVersion != browserctl.APIVersion || info.BrowserID == "" {
		ctl.CloseIdleConnections()
		return browserctl.Info{}, nil, fmt.Errorf("control socket %s for pane %s is not a compatible browser; no keys and no quit were sent", pane.Socket, pane.WindowID)
	}
	if info.BrowserID != pane.BrowserID {
		ctl.CloseIdleConnections()
		return browserctl.Info{}, nil, fmt.Errorf("control socket %s now serves browser %q, not the %q golder started in pane %s; no keys and no quit were sent", pane.Socket, info.BrowserID, pane.BrowserID, pane.WindowID)
	}
	return info, ctl, nil
}

// hardClose is the explicit force path: it removes the pane and says what was
// not confirmed. It never sends keys or a quit, and only runs when the caller
// asked for force.
func hardClose(ctx context.Context, c paneCloseClient, win tuiosctl.Window, pane browserPane, warning string) (map[string]any, error) {
	if err := c.CloseWindow(ctx, win.WindowID); err != nil {
		return nil, err
	}
	forgetBrowserPane(pane.Root, win.WindowID)
	return map[string]any{"close_mode": "forced", "warning": warning}, nil
}

// requestBrowserExit uses an older external kitty-browse's normal return path,
// which runs its browser/socket defers. It is only reachable after identify
// proved the endpoint, and only for a browser that does not advertise /v1/quit.
// Six ESC bytes yield at least three Escape events even when its key reader
// coalesces pairs. Ctrl+Q is a separate write after its 15ms Escape ambiguity
// window: concatenating ESC and Ctrl+Q can swallow the quit key as Alt input.
// This is input pacing, not polling for exit. No shell command, process-name
// kill or machine-wide browser action is used.
func requestBrowserExit(ctx context.Context, c paneCloseClient, window string) error {
	if err := c.SendKeys(ctx, window, "Escape", 6); err != nil {
		return err
	}
	timer := time.NewTimer(50 * time.Millisecond)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
	}
	return c.SendKeys(ctx, window, "ctrl+q", 0)
}

func paneStillPresent(ctx context.Context, c paneCloseClient, id string) (bool, error) {
	windows, err := c.ListWindows(ctx)
	if err != nil {
		return false, err
	}
	for _, win := range windows.Windows {
		if win.WindowID == id {
			return true, nil
		}
	}
	if windows.Total > len(windows.Windows) {
		return false, errors.New("pane absence cannot be verified from an incomplete listing")
	}
	return false, nil
}
