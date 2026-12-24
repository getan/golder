package tui

import (
	"context"
	"strings"
	"testing"

	"github.com/getan/golder/internal/agentcore"
	"github.com/getan/golder/internal/agenttool"
	"github.com/getan/golder/internal/cli/run"
	"github.com/getan/golder/internal/runtime"
)

func TestSwarmRoutingSurvivesCatalogRefreshAndBlocksStaleTaskCalls(t *testing.T) {
	task, swarm := runtime.NewTaskTool(nil, nil), &agenttool.SwarmTool{}
	ac := &agentcore.AgentContext{}
	gateCalled := false
	var cfg runtime.RunConfig
	cfg.SyncTools = func(_ context.Context, ac *agentcore.AgentContext) {
		ac.Tools = []agentcore.AgentTool{task, swarm}
		ac.SystemPrompt = "rebuilt prompt"
	}
	cfg.Batch.BeforeToolCall = func(context.Context, agentcore.AgentToolCall) *agentcore.BeforeToolCallDecision {
		gateCalled = true
		return nil
	}
	installSwarmRouting(&cfg)
	for range 2 {
		cfg.SyncTools(t.Context(), ac)
		if len(ac.Tools) != 1 || ac.Tools[0].Name() != "swarm" || !strings.Contains(ac.SystemPrompt, "including read-only work") || strings.Count(ac.SystemPrompt, "# Swarm delegation mode") != 1 {
			t.Fatalf("mode not applied after refresh: %+v %q", ac.Tools, ac.SystemPrompt)
		}
	}
	if !strings.Contains(ac.SystemPrompt, "Review every worker result yourself") ||
		!strings.Contains(ac.SystemPrompt, "only for permission or security decisions") {
		t.Fatalf("swarm guide does not delegate review to the coordinator: %q", ac.SystemPrompt)
	}
	if dec := cfg.Batch.BeforeToolCall(t.Context(), agentcore.AgentToolCall{Name: "task"}); dec == nil || !dec.Block {
		t.Fatal("stale task call was not blocked")
	}
	cfg.Batch.BeforeToolCall(t.Context(), agentcore.AgentToolCall{Name: "swarm"})
	if !gateCalled {
		t.Fatal("normal authorization gate was bypassed")
	}
}

func TestSwarmModeSwitchKeepsWorkersAndRestoresTaskTool(t *testing.T) {
	c := newTestSwarm(t, &swarmTestBackend{})
	task := runtime.NewTaskTool(nil, nil)
	swarm := &agenttool.SwarmTool{}
	s := &runSession{swarm: c, swarmMode: true, reg: run.ToolRegistry([]agentcore.AgentTool{task, swarm}), agentCtx: &agentcore.AgentContext{SystemPrompt: "prompt" + swarmRoutingGuide}}
	m := NewModel(Options{})
	m.session = s
	next, _ := m.setSwarmMode(false)
	m = next.(Model)
	if s.swarmMode || s.swarm != c || c.ctx.Err() != nil || strings.Contains(s.agentCtx.SystemPrompt, "# Swarm delegation mode") {
		t.Fatal("disabling routing stopped workers or retained the mode prompt")
	}
	found := false
	for _, tool := range s.agentCtx.Tools {
		found = found || tool.Name() == "task"
	}
	if !found {
		t.Fatal("task tool was not restored")
	}
	next, _ = m.setSwarmMode(true)
	m = next.(Model)
	if !s.swarmMode || s.swarm != c {
		t.Fatal("could not restore worker routing")
	}
	m.running = true
	_, _ = m.setSwarmMode(false)
	if !s.swarmMode {
		t.Fatal("routing changed during an active run")
	}
}
