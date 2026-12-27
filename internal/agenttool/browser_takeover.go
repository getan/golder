package agenttool

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/getan/golder/internal/agentcore"
	"github.com/getan/golder/internal/browserctl"
	"github.com/getan/golder/internal/panecontrol"
	"github.com/getan/golder/internal/tuiosctl"
)

// browserTakeover is the operator's temporary ownership of one browser pane.
// It is separate from a tuios terminal lease: manual page input already belongs
// to the browser pane's operator surface, while agent page mutations must stop.
// The mechanism reuses browserhost's pause state, which is exactly the existing
// "manual input works, automatic mutations are refused" contract.
type browserTakeover struct {
	WindowID        string
	BrowserID       string
	Socket          string
	PauseGeneration uint64
	OwnerID         string
	OwnerLabel      string
	CreatedAt       time.Time
}

func (g *ControlGuard) browserRecordForWindow(window string) (string, controlledBrowser, bool) {
	if g == nil || window == "" {
		return "", controlledBrowser{}, false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	for id, browser := range g.browsers {
		if browser.window == window {
			return id, browser, true
		}
	}
	return "", controlledBrowser{}, false
}

func (g *ControlGuard) recordBrowserTakeover(takeover browserTakeover) {
	if g == nil {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.browserTakeovers == nil {
		g.browserTakeovers = map[string]browserTakeover{}
	}
	g.browserTakeovers[takeover.WindowID] = takeover
}

func (g *ControlGuard) clearBrowserTakeover(window string) (browserTakeover, bool) {
	if g == nil {
		return browserTakeover{}, false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	takeover, ok := g.browserTakeovers[window]
	delete(g.browserTakeovers, window)
	return takeover, ok
}

func (g *ControlGuard) browserTakeoverForWindow(window string) (browserTakeover, bool) {
	if g == nil {
		return browserTakeover{}, false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	takeover, ok := g.browserTakeovers[window]
	return takeover, ok
}

func (g *ControlGuard) browserTakeoverHeld(browserID string) bool {
	if g == nil || browserID == "" {
		return false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, takeover := range g.browserTakeovers {
		if takeover.BrowserID == browserID {
			return true
		}
	}
	return false
}

// pauseBrowserForTakeover is a seam so the pane-lease tests can exercise the
// control state without a live browser endpoint. Production uses the recorded
// browser socket and pauses automation through browserhost's existing action.
var pauseBrowserForTakeover = pauseBrowserForTakeoverWithClient

func pauseBrowserForTakeoverWithClient(ctx context.Context, socket, browserID string) (uint64, error) {
	c, err := browserctl.Dial(socket)
	if err != nil {
		return 0, fmt.Errorf("dial browser control socket: %w", err)
	}
	defer c.CloseIdleConnections()
	return pauseBrowserForTakeoverOn(ctx, c, browserID)
}

func pauseBrowserForTakeoverOn(ctx context.Context, c *browserctl.Client, browserID string) (uint64, error) {
	info, err := c.Info(ctx)
	if err != nil {
		return 0, fmt.Errorf("read browser identity: %w", err)
	}
	if browserID != "" && info.BrowserID != browserID {
		return 0, errors.New("browser identity changed before takeover")
	}
	state, err := browserTakeoverStatus(ctx, c, info.BrowserID)
	if err != nil {
		return 0, err
	}
	if state.Busy && !state.ReadOnly {
		return 0, errors.New("browser is operating; wait for the current action to finish before taking over")
	}
	if state.Paused {
		return state.PauseGeneration, nil
	}
	raw, _, err := c.Action(ctx, "interaction.pause", map[string]any{"reason": "user_requested"}, browserctl.Target{BrowserID: info.BrowserID}, 5*time.Second)
	if err != nil {
		return 0, fmt.Errorf("pause browser automation: %w", err)
	}
	var paused struct {
		PauseGeneration uint64 `json:"pauseGeneration"`
	}
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &paused)
	}
	if paused.PauseGeneration == 0 {
		state, err = browserTakeoverStatus(ctx, c, info.BrowserID)
		if err != nil {
			return 0, err
		}
		if !state.Paused {
			return 0, errors.New("browser did not enter automation pause")
		}
		paused.PauseGeneration = state.PauseGeneration
	}
	return paused.PauseGeneration, nil
}

type browserTakeoverStatusValue struct {
	Busy            bool   `json:"busy"`
	Action          string `json:"action"`
	ReadOnly        bool   `json:"readOnly"`
	Paused          bool   `json:"paused"`
	PauseGeneration uint64 `json:"pauseGeneration"`
}

func browserTakeoverStatus(ctx context.Context, c *browserctl.Client, browserID string) (browserTakeoverStatusValue, error) {
	raw, _, err := c.Action(ctx, "interaction.status", map[string]any{}, browserctl.Target{BrowserID: browserID}, 2*time.Second)
	if err != nil {
		return browserTakeoverStatusValue{}, fmt.Errorf("read browser interaction state: %w", err)
	}
	var state browserTakeoverStatusValue
	if err := json.Unmarshal(raw, &state); err != nil {
		return browserTakeoverStatusValue{}, fmt.Errorf("decode browser interaction state: %w", err)
	}
	return state, nil
}

// claimBrowserPane is the operator take-over path for a browser pane. The
// caller has already passed claimPane's exact operator confirmation and
// host-control gate. Pausing automation is what makes agent mutations fail
// non-retryably while manual page input remains available in the pane.
func (t *TuiosTool) claimBrowserPane(ctx context.Context, win tuiosctl.Window, a tuiosArgs) (agentcore.AgentToolResult, error) {
	if t.Control == nil {
		return tuiosError(errors.New("browser control policy is not configured")), nil
	}
	if a.Scope != panecontrol.ScopeSession {
		return tuiosError(errors.New("browser takeover requires scope=session; one-call takeover is not reusable")), nil
	}
	browserID, browser, ok := t.Control.browserRecordForWindow(win.WindowID)
	if !ok || browser.socket == "" {
		return tuiosError(errors.New("browser pane has no recorded control endpoint; open it with the browser tool first")), nil
	}
	pauseCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	generation, err := pauseBrowserForTakeover(pauseCtx, browser.socket, browserID)
	if err != nil {
		return tuiosError(fmt.Errorf("browser takeover: %w", err)), nil
	}
	t.Control.recordBrowserTakeover(browserTakeover{
		WindowID: win.WindowID, BrowserID: browserID, Socket: browser.socket,
		PauseGeneration: generation, OwnerID: "operator", OwnerLabel: "operator",
		CreatedAt: time.Now().UTC(),
	})
	out := map[string]any{
		"claimed": true, "window": win.WindowID, "browser": browserID,
		"control_origin": "operator-claimed", "control_scope": "session",
		"input_allowed": true, "automation": "paused", "pause_generation": generation,
		"note": "Operator takeover is active. Manual page input is available in the browser pane; agent page mutations are refused until tuios revoke and the local Resume automation control.",
	}
	return agentcore.AgentToolResult{Content: agentcore.ContentList{agentcore.NewTextContent(tuiosJSON(out))}, Details: out}, nil
}

// browserTakeoverRefusal is the browser-tool-side guard. Pausing the host
// already rejects agent mutations, but keeping this explicit check makes the
// refusal deterministic and readable even if the host pause was independently
// resumed or a test transport does not implement pause.
func (t *BrowserTool) browserTakeoverRefusal(browserID, action string) error {
	if t == nil || t.Control == nil || browserID == "" || browserReadOnly(action) {
		return nil
	}
	if !t.Control.browserTakeoverHeld(browserID) {
		return nil
	}
	return browserNotDispatched("browser_paused",
		"operator has taken over this browser; agent mutations are refused until the operator hands back and resumes automation",
		map[string]any{"browser": browserID})
}
