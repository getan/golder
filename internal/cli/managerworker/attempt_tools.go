package managerworker

import (
	"time"

	"github.com/getan/golder/internal/agentcore"
	"github.com/getan/golder/internal/cli/run"
	"github.com/getan/golder/internal/manager"
)

const (
	workerCleanupBudget = 5 * time.Second
	workerStopBudget    = 10 * time.Second
)

const workerToolPrompt = `Work only on the assigned task. Use bash for inspection, builds and tests; the shell can write files, so prefer apply_patch for repository edits because it takes the write lease and keeps them serialized with other agents. Use tuios, workspace or browser for tasks needing a live surface. Keep new helper panes in the worker's workspace and do not steal focus. Close the exact helper pane you created as soon as it is no longer needed, including before submitting your review. Prefer tuios close to browser quit; never force-close a browser or close a pane waiting for the operator. Do not use other agents' panes. Do not seek alternative ways to perform an action requiring operator confirmation; report the blocker.`

// Rebuild stateful tools for every attempt. A new task or a revision must not
// inherit a browser binding, a workspace layout, shell sessions or a todo list.
// Only replace tools admitted by SetupEnv's config and availability policy.
func attemptTools(base []agentcore.AgentTool, project string, scope manager.WriteScope) []agentcore.AgentTool {
	tools := scopedTools(base, scope)
	fresh := run.ToolRegistry(run.ManagedSessionTools(project, true))
	for i, t := range tools {
		if replacement, ok := fresh.Get(t.Name()); ok {
			tools[i] = replacement
		}
	}
	return tools
}
