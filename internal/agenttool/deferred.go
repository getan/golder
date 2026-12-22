package agenttool

import "github.com/getan/golder/internal/agentcore"

// SchemaDeferred is implemented by tools that opt out of always-on schema
// advertising. The model activates such a tool by name through load_tools.
type SchemaDeferred interface {
	DeferSchema() bool
}

// deferredBuiltinNames is the built-in optional catalog. Core tools stay
// always visible; low-frequency capabilities are loaded on demand so a normal
// coding turn does not carry browser/computer/scheduler/memory schemas.
var deferredBuiltinNames = map[string]bool{
	"view_image":       true,
	"browser":          true,
	"computer":         true,
	"computer_request": true,
	"workspace":        true,
	"webfetch":         true,
	"websearch":        true,
	"session_search":   true,
	"memory_search":    true,
	"memory_core":      true,
	"schedule_create":  true,
	"schedule_list":    true,
	"schedule_delete":  true,
	"workers_list":     true,
	"workers_status":   true,
	"tasks_report":     true,
	"tasks_status":     true,
	"approvals_list":   true,
	"paths_list":       true,
	"project_context":  true,
}

// DeferredSchema reports whether tool's full schema should wait for load_tools.
// An explicit interface wins, which is how extensions/MCP tools and future
// plugins declare their own policy.
func DeferredSchema(tool agentcore.AgentTool) bool {
	if tool == nil {
		return false
	}
	if d, ok := tool.(SchemaDeferred); ok {
		return d.DeferSchema()
	}
	return deferredBuiltinNames[tool.Name()]
}
