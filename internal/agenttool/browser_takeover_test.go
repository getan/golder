package agenttool

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/getan/golder/internal/agentcore"
	"github.com/getan/golder/internal/browserctl"
	"github.com/getan/golder/internal/panecontrol"
	"github.com/getan/golder/internal/tuiosctl"
)

func TestBrowserTakeoverOnlyWaitsForMutations(t *testing.T) {
	for _, tc := range []struct {
		name, status string
		generation   uint64
		calls        int
	}{
		{"observing", `{"busy":true,"readOnly":true}`, 7, 2},
		{"already paused and observing", `{"busy":true,"readOnly":true,"paused":true,"pauseGeneration":6}`, 6, 1},
		{"mutating", `{"busy":true}`, 0, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := &fakeBrowser{replies: map[string]string{
				"interaction.status": tc.status,
				"interaction.pause":  `{"paused":true,"pauseGeneration":7}`,
			}}
			generation, err := pauseBrowserForTakeoverOn(context.Background(), browserctl.NewWithTransport("stub", fake), "browser-1")
			if generation != tc.generation || (err != nil) != (tc.generation == 0) || len(fake.actions) != tc.calls {
				t.Fatalf("takeover: generation=%d, err=%v, calls=%v", generation, err, fake.actions)
			}
		})
	}
}

func TestBrowserTakeoverStateIsOperatorClaimed(t *testing.T) {
	g := NewControlGuard(t.TempDir())
	g.panes["w2"] = controlledPane{browser: true, isolated: true, policy: controlPolicyStamp()}
	g.recordBrowserTakeover(browserTakeover{
		WindowID: "w2", BrowserID: "browser-1", Socket: "browser.sock",
		OwnerID: "operator", OwnerLabel: "operator",
	})
	win := tuiosctl.Window{WindowID: "w2", ForegroundCmd: "kitty-browse"}
	state := g.controlState(win, "own", "session", "socket")
	if !state.controlled || state.origin != "operator-claimed" || state.scope != "session" ||
		!state.inputAllowed || state.ownerID != "operator" || state.ownerLabel != "operator" {
		t.Fatalf("takeover state = %+v, want operator-claimed session input", state)
	}
	if !g.browserTakeoverHeld("browser-1") {
		t.Fatal("takeover was not visible to the browser tool")
	}
	if _, ok := g.clearBrowserTakeover("w2"); !ok {
		t.Fatal("takeover could not be cleared")
	}
	state = g.controlState(win, "own", "session", "socket")
	if !state.controlled || state.origin != "agent-created" || state.inputAllowed ||
		!strings.Contains(state.reason, "browser tool") {
		t.Fatalf("released browser state = %+v, want agent-created browser refusal", state)
	}
}

func TestBrowserPaneClaimReachesReviewPath(t *testing.T) {
	g := NewControlGuard(t.TempDir())
	win := tuiosctl.Window{WindowID: "browser", ForegroundCmd: "kitty-browse"}
	if err := g.claimRefusal(win, "own"); err != nil {
		t.Fatalf("browser pane was refused before review: %v", err)
	}
}

func TestClaimBrowserPaneRecordsTakeover(t *testing.T) {
	old := pauseBrowserForTakeover
	pauseBrowserForTakeover = func(context.Context, string, string) (uint64, error) { return 7, nil }
	t.Cleanup(func() { pauseBrowserForTakeover = old })

	tool := NewTuiosTool(t.TempDir(), true)
	tool.Control.browsers["browser-1"] = controlledBrowser{socket: "browser.sock", window: "w2", policy: controlPolicyStamp()}
	res, err := tool.claimBrowserPane(context.Background(), tuiosctl.Window{WindowID: "w2"}, tuiosArgs{Scope: panecontrol.ScopeSession})
	if err != nil {
		t.Fatal(err)
	}
	text := agentcore.ContentToText(res.Content)
	for _, want := range []string{
		`"control_origin":"operator-claimed"`,
		`"input_allowed":true`,
		`"automation":"paused"`,
		`"pause_generation":7`,
	} {
		if res.IsError || !strings.Contains(text, want) {
			t.Fatalf("claim result missing %s: %s", want, text)
		}
	}
	if !tool.Control.browserTakeoverHeld("browser-1") {
		t.Fatal("claim did not record the browser takeover")
	}
}

func TestBrowserTakeoverRefusesAgentMutation(t *testing.T) {
	tool := newFakeBrowserTool(t, true, t.TempDir())
	tool.Control.recordBrowserTakeover(browserTakeover{
		WindowID: "w2", BrowserID: "browser-1", Socket: "stub",
		OwnerID: "operator", OwnerLabel: "operator",
	})
	if err := tool.browserTakeoverRefusal("browser-1", "status"); err != nil {
		t.Fatalf("read-only status was refused: %v", err)
	}
	err := tool.browserTakeoverRefusal("browser-1", "click")
	if err == nil || !strings.Contains(err.Error(), "browser_paused") || !strings.Contains(err.Error(), "operator") {
		t.Fatalf("mutation refusal = %v, want non-retryable browser_paused", err)
	}

	_, err = tool.PrepareCall(context.Background(), json.RawMessage(`{"action":"click","tab":"tab-2"}`))
	if err == nil || !strings.Contains(err.Error(), "browser_paused") {
		t.Fatalf("PrepareCall allowed a mutation under takeover: %v", err)
	}
}
