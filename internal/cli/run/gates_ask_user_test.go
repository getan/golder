package run

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/getan/golder/internal/agentcore"
	"github.com/getan/golder/internal/agenttool"
	"github.com/getan/golder/internal/runtime"
)

// TestInstallWiresAskUserTool locks the ask_user wiring: the tool instance in
// the run's registry is the one the model calls, so Install must put the
// driver's interactive channel on that exact instance.
func TestInstallWiresAskUserTool(t *testing.T) {
	asked := false
	g := NewGates(GatesOpts{
		AskUser: func(_ context.Context, req agenttool.AskUserRequest) (agenttool.AskUserAnswer, error) {
			asked = true
			return agenttool.AskUserAnswer{Index: 1, Label: "v1.6.22"}, nil
		},
	})
	tool := &agenttool.AskUserTool{}
	cfg := &runtime.RunConfig{}
	cfg.Batch.ToolExecutorConfig.Registry = ToolRegistry([]agentcore.AgentTool{tool})
	g.Install(cfg, nil, HookDeps{})
	if tool.Ask == nil {
		t.Fatal("Install did not wire ask_user's interactive channel")
	}
	res, err := tool.Execute(context.Background(), "call-1",
		json.RawMessage(`{"question":"Which tag?","options":["lark-v1.5.73","v1.6.22"]}`), nil)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if !asked {
		t.Fatal("the driver's AskUser channel was not called")
	}
	if len(res.Content) != 1 {
		t.Fatalf("content = %#v", res.Content)
	}
	if tc, ok := res.Content[0].(agentcore.TextContent); !ok || !strings.Contains(tc.Text, "v1.6.22") {
		t.Fatalf("result = %#v, want the picked option", res.Content)
	}
}

// TestInstallLeavesAskUserUnavailableWithoutDriver: no AskUser in GatesOpts
// (headless, sub-agents) must leave the tool's channel nil so Execute explains
// instead of blocking.
func TestInstallLeavesAskUserUnavailableWithoutDriver(t *testing.T) {
	tool := &agenttool.AskUserTool{}
	cfg := &runtime.RunConfig{}
	cfg.Batch.ToolExecutorConfig.Registry = ToolRegistry([]agentcore.AgentTool{tool})
	NewGates(GatesOpts{}).Install(cfg, nil, HookDeps{})
	if tool.Ask != nil {
		t.Fatal("a gates chain without AskUser must leave the tool's channel nil")
	}
}
