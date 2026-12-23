package agenttool

import (
	"context"
	"encoding/json"
	"os/exec"
	"strings"
	"testing"

	"github.com/getan/golder/internal/agentcore"
	"github.com/getan/golder/internal/tuiosctl"
)

// The full-stack preset arranges a backend, a frontend and a browser pane, and
// the browser carries its own control socket under the workspace.
func TestWorkspacePresetFullStack(t *testing.T) {
	if _, err := exec.LookPath("kitty-browse"); err != nil {
		t.Skip("kitty-browse is not installed")
	}
	root := t.TempDir()
	tool := NewWorkspaceTool(root, true)
	specs, err := tool.presetPlan(workspaceArgs{Preset: PresetFullStack, URL: "http://localhost:5173"})
	if err != nil {
		t.Fatal(err)
	}
	if len(specs) != 3 {
		t.Fatalf("panes = %d (%+v), want backend, frontend, browser", len(specs), specs)
	}
	if specs[0].Name != "backend" || specs[1].Name != "frontend" || specs[2].Kind != "browser" {
		t.Errorf("plan = %+v, want backend, frontend, browser", specs)
	}
	// The socket lives in the workspace when the path fits there, and in the
	// project's private runtime directory when it does not (a long t.TempDir
	// name is exactly that case); both are discoverable from .golder/browser.
	if !validBrowserSocketLocation(root, specs[2].Socket) || specs[2].URL != "http://localhost:5173" {
		t.Errorf("browser pane = %+v, want a discoverable control socket and the url", specs[2])
	}
	if len(specs[2].Socket) > unixSocketPathLimit {
		t.Errorf("browser socket %q is %d bytes", specs[2].Socket, len(specs[2].Socket))
	}
}

func TestWorkspacePresetBrowserRequestsExitCleanup(t *testing.T) {
	withEmbeddedBrowser(t, selfExecutable(t))
	root := shortRoot(t)
	f, socket := startTuiosFake(t)
	browserParams := make(chan map[string]any, 1)
	f.answer = func(verb string, params map[string]any) any {
		switch verb {
		case "new-window":
			name, _ := params["name"].(string)
			if name == "browser" {
				browserParams <- params
			}
			return map[string]any{"type": "window_created", "window_id": name + "-id"}
		case "wait-for":
			return &tuiosctl.Error{Code: "window_not_found", Message: "pane already exited"}
		default:
			return map[string]any{"type": "ok"}
		}
	}
	tool := NewWorkspaceTool(root, true)
	trustFakeControl(tool.Control)
	t.Cleanup(func() { tool.Control.release("browser-id") })
	tool.newClient = func(ctx context.Context) (*tuiosctl.Client, error) {
		return tuiosctl.Dial(ctx, tuiosctl.Options{Socket: socket, Session: "work", PaneID: "w1"})
	}
	result, err := tool.create(context.Background(), workspaceArgs{Preset: PresetReview})
	if err != nil || result.IsError {
		t.Fatalf("workspace create failed: result=%+v err=%v", result, err)
	}
	select {
	case params := <-browserParams:
		if params["close_on_exit"] != true || params["keep_open"] != nil {
			t.Fatalf("workspace browser options = %v", params)
		}
	default:
		t.Fatal("workspace did not create a browser pane")
	}
	if f.seen("close-window") {
		t.Fatal("startup did not prove a live pane should be force-closed")
	}
}

// A preset that does not exist is a clear error, not an empty plan.
func TestWorkspacePresetUnknown(t *testing.T) {
	tool := NewWorkspaceTool(t.TempDir(), true)
	if _, err := tool.presetPlan(workspaceArgs{Preset: "nope"}); err == nil {
		t.Fatal("an unknown preset must fail")
	}
	if _, err := tool.presetPlan(workspaceArgs{}); err == nil {
		t.Fatal("create without a preset must fail")
	}
}

// A snapshot merges a terminal tail and a browser state into one result, and
// names each pane.
func TestWorkspaceSnapshotMergesPanes(t *testing.T) {
	tool := NewWorkspaceTool(t.TempDir(), true)
	tool.panes["backend"] = workspacePane{Name: "backend", Kind: "terminal", WindowID: "w-back"}
	tool.panes["browser"] = workspacePane{Name: "browser", Kind: "browser", WindowID: "w-browse", Socket: "/tmp/x.sock"}
	tool.capture = func(context.Context, string, int) (string, error) { return "backend log line", nil }
	tool.browserSnapshot = func(context.Context, string) (map[string]any, error) {
		return map[string]any{"url": "http://localhost:3000", "title": "App"}, nil
	}
	res, err := tool.Execute(context.Background(), "1", json.RawMessage(`{"action":"snapshot","lines":20}`), nil)
	if err != nil {
		t.Fatal(err)
	}
	if res.IsError {
		t.Fatalf("snapshot failed: %s", agentcore.ContentToText(res.Content))
	}
	text := agentcore.ContentToText(res.Content)
	for _, want := range []string{"backend log line", "http://localhost:3000", "w-browse"} {
		if !strings.Contains(text, want) {
			t.Errorf("snapshot = %s, want %q", text, want)
		}
	}
}

// A sub-agent may read the arranged panes and nothing else.
func TestWorkspaceSubAgentCannotCreateOrClose(t *testing.T) {
	tool := NewWorkspaceTool(t.TempDir(), false)
	if strings.Contains(string(tool.Schema()), `"create"`) {
		t.Error("the read schema must not advertise create")
	}
	res, err := tool.Execute(context.Background(), "1", json.RawMessage(`{"action":"create","preset":"review"}`), nil)
	if err != nil {
		t.Fatal(err)
	}
	if !res.IsError {
		t.Fatal("a sub-agent create must be refused")
	}
	res, err = tool.Execute(context.Background(), "1", json.RawMessage(`{"action":"close","name":"backend"}`), nil)
	if err != nil {
		t.Fatal(err)
	}
	if !res.IsError {
		t.Fatal("a sub-agent close must be refused")
	}
}

// snapshot with no arranged panes says so instead of returning an empty array.
func TestWorkspaceSnapshotWithoutPanes(t *testing.T) {
	tool := NewWorkspaceTool(t.TempDir(), true)
	res, err := tool.Execute(context.Background(), "1", json.RawMessage(`{"action":"snapshot"}`), nil)
	if err != nil {
		t.Fatal(err)
	}
	if !res.IsError {
		t.Fatal("snapshot with no panes must be an error")
	}
}
