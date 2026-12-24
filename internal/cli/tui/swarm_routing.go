package tui

import (
	"context"
	"strings"

	"github.com/getan/golder/internal/agentcore"
	"github.com/getan/golder/internal/runtime"
)

const swarmRoutingGuide = "\n\n# Swarm delegation mode\nSwarm is enabled for this conversation. Route delegated work to a Swarm worker using swarm spawn or assign, including read-only work (mode=read). Do not use the task subagent tool in this mode. Workers are separate managed processes; task subagents are short-lived child runs outside Swarm mode. Delegate only when the user or applicable instructions authorize delegation. Review every worker result yourself with swarm review after inspecting its evidence; use approve, needs_changes, or reject. Do not hand ordinary task review to the user: ask the user only for permission or security decisions. A task verdict is not a tool-capability approval. Worker schedules are session-local, do not survive session shutdown, and never grant tool permissions. Use swarm schedule_list and schedule_delete to inspect or cancel them."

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
