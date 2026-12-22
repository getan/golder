package runtime

import "github.com/getan/golder/internal/agentcore"

// readOnlyBeforeTodo lists the tools that answer a question instead of acting on
// the project. Requiring an initial todo before them made a plain status query
// impossible to answer and cost a whole round trip, while carrying no side
// effect that the initial plan is meant to precede.
var readOnlyBeforeTodo = map[string]bool{
	"read": true, "grep": true, "find": true, "view_image": true,
	"ask_user":     true,
	"workers_list": true, "workers_status": true, "tasks_report": true,
	"tasks_status": true, "approvals_list": true, "paths_list": true,
	"project_context": true, "get_context_remaining": true,
	"load_tools": true,
}

// onlyReadOnlyCalls reports whether every local call is a read-only lookup. A
// batch that mixes a lookup with an action is still gated in full, so the
// initial todo keeps preceding every side effect.
func onlyReadOnlyCalls(calls []agentcore.AgentToolCall) bool {
	if len(calls) == 0 {
		return false
	}
	for _, call := range calls {
		if !readOnlyBeforeTodo[call.Name] {
			return false
		}
	}
	return true
}
