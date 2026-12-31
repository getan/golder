package tui

import (
	"context"
	"strings"

	"github.com/getan/golder/internal/agentcore"
	"github.com/getan/golder/internal/runtime"
	"github.com/getan/golder/internal/swarmrouting"
)

const swarmRoutingGuide = swarmrouting.Guide

// installSwarmRouting applies the mode at each catalog refresh, including after
// extensions rebuild the system prompt. The execution guard also rejects stale
// or hallucinated task calls instead of silently creating a different agent.
func installSwarmRouting(cfg *runtime.RunConfig) {
	previousSync := cfg.SyncTools
	cfg.SyncTools = func(ctx context.Context, ac *agentcore.AgentContext) {
		if previousSync != nil {
			previousSync(ctx, ac)
		}
		tools := make([]agentcore.AgentTool, 0, len(ac.Tools))
		for _, tool := range ac.Tools {
			if tool != nil && tool.Name() != "task" {
				tools = append(tools, tool)
			}
		}
		ac.Tools = tools
		if !strings.HasSuffix(ac.SystemPrompt, swarmRoutingGuide) {
			ac.SystemPrompt += swarmRoutingGuide
		}
	}
	previousGate := cfg.Batch.BeforeToolCall
	cfg.Batch.BeforeToolCall = func(ctx context.Context, call agentcore.AgentToolCall) *agentcore.BeforeToolCallDecision {
		if call.Name == "task" {
			content := agentcore.ContentList{agentcore.NewTextContent("Swarm mode is enabled: delegate with swarm spawn or assign, including for read-only work.")}
			return &agentcore.BeforeToolCallDecision{Block: true, Content: &content}
		}
		if previousGate != nil {
			return previousGate(ctx, call)
		}
		return nil
	}
}
