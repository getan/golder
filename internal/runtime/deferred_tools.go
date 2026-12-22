package runtime

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/getan/golder/internal/agentcore"
	"github.com/getan/golder/internal/agenttool"
)

const loadToolsName = "load_tools"

const loadToolsSchema = `{
  "type": "object",
  "properties": {
    "names": {
      "type": "array",
      "minItems": 1,
      "items": {"type": "string"},
      "description": "Names of deferred tools to activate for subsequent requests."
    }
  },
  "required": ["names"],
  "additionalProperties": false
}`

var loadToolsSchemaJSON = json.RawMessage(loadToolsSchema)

type loadToolsArgs struct {
	Names []string `json:"names"`
}

type loadToolsTool struct {
	available []string
}

func (t loadToolsTool) Name() string { return loadToolsName }

func (t loadToolsTool) Description() string {
	return "Activate deferred tool schemas so they are included in the next model request. " +
		"Available deferred tools: " + strings.Join(t.available, ", ") + ". " +
		"Call with {\"names\":[...]}; once loaded, a tool stays available for the session."
}

func (t loadToolsTool) Schema() json.RawMessage { return loadToolsSchemaJSON }

func (t loadToolsTool) ExecutionMode() agentcore.ToolExecutionMode {
	return agentcore.ToolExecutionParallel
}

func (t loadToolsTool) Execute(context.Context, string, json.RawMessage, agentcore.ToolUpdateFunc) (agentcore.AgentToolResult, error) {
	return agentcore.AgentToolResult{}, fmt.Errorf("load_tools is intercepted by the runtime loop")
}

func parseLoadToolsArgs(raw json.RawMessage) ([]string, error) {
	var args loadToolsArgs
	if err := json.Unmarshal(raw, &args); err != nil {
		return nil, fmt.Errorf("load_tools arguments are not valid JSON: %v", err)
	}
	if len(args.Names) == 0 {
		return nil, fmt.Errorf("load_tools requires a non-empty names array")
	}
	seen := make(map[string]bool, len(args.Names))
	out := make([]string, 0, len(args.Names))
	for _, name := range args.Names {
		name = strings.TrimSpace(name)
		if name == "" || seen[name] {
			continue
		}
		seen[name] = true
		out = append(out, name)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("load_tools requires at least one tool name")
	}
	return out, nil
}

// requestTools builds the tool catalog for one model request. Deferred tools
// omitted from the active set are represented by one small load_tools tool.
// Sorting by name keeps the provider tool prefix deterministic across turns.
func requestTools(agentCtx *agentcore.AgentContext) []agentcore.AgentTool {
	if agentCtx == nil {
		return nil
	}
	seedDeferredToolsFromHistory(agentCtx)
	active := make([]agentcore.AgentTool, 0, len(agentCtx.Tools)+1)
	seenNames := make(map[string]bool, len(agentCtx.Tools))
	var deferred []string
	for _, tool := range agentCtx.Tools {
		if tool == nil {
			continue
		}
		name := tool.Name()
		if seenNames[name] {
			continue
		}
		seenNames[name] = true
		if agenttool.DeferredSchema(tool) && !agentCtx.ActivatedTools[name] {
			deferred = append(deferred, name)
			continue
		}
		active = append(active, tool)
	}
	if len(deferred) > 0 {
		sort.Strings(deferred)
		active = append(active, loadToolsTool{available: deferred})
	}
	sort.SliceStable(active, func(i, j int) bool { return active[i].Name() < active[j].Name() })
	return active
}

func seedDeferredToolsFromHistory(agentCtx *agentcore.AgentContext) {
	if agentCtx == nil || agentCtx.DeferredToolsSeeded {
		return
	}
	agentCtx.DeferredToolsSeeded = true
	if agentCtx.ActivatedTools == nil {
		agentCtx.ActivatedTools = make(map[string]bool)
	}
	available := make(map[string]bool, len(agentCtx.Tools))
	for _, tool := range agentCtx.Tools {
		if tool != nil && agenttool.DeferredSchema(tool) {
			available[tool.Name()] = true
		}
	}
	if len(available) == 0 {
		return
	}
	for _, msg := range agentCtx.Messages {
		var am agentcore.AssistantMessage
		switch m := msg.(type) {
		case agentcore.AssistantMessage:
			am = m
		case *agentcore.AssistantMessage:
			if m == nil {
				continue
			}
			am = *m
		default:
			continue
		}
		for _, call := range am.ToolCalls() {
			if call.Name == loadToolsName {
				if names, err := parseLoadToolsArgs(call.Arguments); err == nil {
					for _, name := range names {
						if available[name] {
							agentCtx.ActivatedTools[name] = true
						}
					}
				}
				continue
			}
			if available[call.Name] {
				agentCtx.ActivatedTools[call.Name] = true
			}
		}
	}
}

func executeLoadToolsCall(ctx context.Context, agentCtx *agentcore.AgentContext, call agentcore.AgentToolCall, emit agentcore.EmitFunc) agentcore.ToolResultMessage {
	if emit != nil {
		if err := emit(ctx, agentcore.ToolExecutionStartEvent{ToolCallID: call.ID, ToolName: call.Name, Args: call.Arguments}); err != nil {
			return loadToolsResult(call, "load_tools aborted before execution: "+err.Error(), true)
		}
	}
	names, err := parseLoadToolsArgs(call.Arguments)
	if err != nil {
		result := loadToolsResult(call, err.Error()+"; available deferred tools: "+strings.Join(deferredNames(agentCtx), ", "), true)
		emitLoadToolsEnd(ctx, emit, call, result)
		return result
	}
	if agentCtx.ActivatedTools == nil {
		agentCtx.ActivatedTools = make(map[string]bool)
	}
	byName := make(map[string]agentcore.AgentTool, len(agentCtx.Tools))
	deferred := make(map[string]bool)
	for _, tool := range agentCtx.Tools {
		if tool == nil {
			continue
		}
		byName[tool.Name()] = tool
		if agenttool.DeferredSchema(tool) {
			deferred[tool.Name()] = true
		}
	}
	var loaded, already, unknown []string
	for _, name := range names {
		if _, ok := byName[name]; !ok {
			unknown = append(unknown, name)
			continue
		}
		if !deferred[name] || agentCtx.ActivatedTools[name] {
			already = append(already, name)
			continue
		}
		loaded = append(loaded, name)
	}
	if len(unknown) > 0 {
		msg := "unknown tool(s): " + strings.Join(unknown, ", ")
		if avail := deferredNames(agentCtx); len(avail) > 0 {
			msg += "; available deferred tools: " + strings.Join(avail, ", ")
		}
		result := loadToolsResult(call, msg, true)
		emitLoadToolsEnd(ctx, emit, call, result)
		return result
	}
	for _, name := range loaded {
		agentCtx.ActivatedTools[name] = true
	}
	parts := make([]string, 0, 2)
	if len(loaded) > 0 {
		parts = append(parts, "Loaded tool schemas: "+strings.Join(loaded, ", ")+". They are available on the next model request.")
	}
	if len(already) > 0 {
		parts = append(parts, "Already active: "+strings.Join(already, ", ")+".")
	}
	if len(parts) == 0 {
		parts = append(parts, "No tools were loaded.")
	}
	result := loadToolsResult(call, strings.Join(parts, "\n"), false)
	emitLoadToolsEnd(ctx, emit, call, result)
	return result
}

func deferredNames(agentCtx *agentcore.AgentContext) []string {
	if agentCtx == nil {
		return nil
	}
	var names []string
	for _, tool := range agentCtx.Tools {
		if tool != nil && agenttool.DeferredSchema(tool) && !agentCtx.ActivatedTools[tool.Name()] {
			names = append(names, tool.Name())
		}
	}
	sort.Strings(names)
	return names
}

func loadToolsResult(call agentcore.AgentToolCall, text string, isError bool) agentcore.ToolResultMessage {
	return agentcore.ToolResultMessage{
		RoleField:  agentcore.RoleToolResult,
		ToolCallID: call.ID,
		ToolName:   call.Name,
		IsError:    isError,
		Content:    agentcore.ContentList{agentcore.NewTextContent(text)},
	}
}

func emitLoadToolsEnd(ctx context.Context, emit agentcore.EmitFunc, call agentcore.AgentToolCall, result agentcore.ToolResultMessage) {
	if emit == nil {
		return
	}
	_ = emit(ctx, agentcore.ToolExecutionEndEvent{
		ToolCallID: call.ID,
		ToolName:   call.Name,
		Result:     agentcore.AgentToolResult{Content: result.Content, IsError: result.IsError},
		IsError:    result.IsError,
	})
}
