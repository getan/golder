package agenttool

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/getan/golder/internal/agentcore"
	"github.com/getan/golder/internal/memory"
)

// MemoryCoreTool exposes small durable memory blocks lazily. Unlike a system
// prompt injection, List returns only names and descriptions; Read loads one
// block on demand.
type MemoryCoreTool struct {
	Root      string
	ProjectID string
}

type memoryCoreArgs struct {
	Action   string `json:"action"`
	Name     string `json:"name"`
	MaxChars int    `json:"max_chars"`
}

func (t *MemoryCoreTool) Name() string { return "memory_core" }

func (t *MemoryCoreTool) Description() string {
	return "Lazily inspect small durable core-memory blocks (global preferences, " +
		"constraints, and current-project facts). Call only when a relevant preference " +
		"or project fact is needed, not at routine task startup. Use action=list to " +
		"discover names and short descriptions, then action=read for the one block " +
		"you need. Only global and the current project are visible."
}

func (t *MemoryCoreTool) Schema() json.RawMessage {
	return json.RawMessage(`{
  "type": "object",
  "properties": {
    "action": {"type": "string", "enum": ["list", "read"], "description": "list (default) returns names/descriptions; read loads one block."},
    "name": {"type": "string", "description": "Block name from action=list, e.g. global/preferences or project/constraints."},
    "max_chars": {"type": "integer", "description": "For read, maximum body characters (default 4000, capped at 8000)."}
  },
  "additionalProperties": false
}`)
}

func (t *MemoryCoreTool) ExecutionMode() agentcore.ToolExecutionMode {
	return agentcore.ToolExecutionParallel
}

func (t *MemoryCoreTool) Execute(ctx context.Context, id string, args json.RawMessage, onUpdate agentcore.ToolUpdateFunc) (agentcore.AgentToolResult, error) {
	a, bad := decodeArgs[memoryCoreArgs](args, "memory_core")
	if bad != nil {
		return *bad, nil
	}
	if strings.TrimSpace(t.Root) == "" {
		return agentcore.AgentToolResult{
			Content: agentcore.ContentList{agentcore.NewTextContent(
				"memory_core: no memory root configured; no core blocks available.")},
		}, nil
	}
	reader := memory.CoreReader{Root: t.Root, ProjectID: t.ProjectID}
	switch strings.ToLower(strings.TrimSpace(a.Action)) {
	case "", "list":
		blocks, err := reader.List()
		if err != nil {
			return errorResult(fmt.Sprintf("memory_core: %v", err)), nil
		}
		if len(blocks) == 0 {
			return agentcore.AgentToolResult{
				Content: agentcore.ContentList{agentcore.NewTextContent(
					"memory_core: no global or current-project core blocks.")},
				Details: blocks,
			}, nil
		}
		var b strings.Builder
		fmt.Fprintf(&b, "memory_core: %d block(s), lazy-loaded (use action=read name=...):", len(blocks))
		for _, block := range blocks {
			fmt.Fprintf(&b, "\n- %s — %s", block.Name, block.Description)
		}
		return agentcore.AgentToolResult{
			Content: agentcore.ContentList{agentcore.NewTextContent(b.String())},
			Details: blocks,
		}, nil
	case "read":
		name := strings.TrimSpace(a.Name)
		if name == "" {
			return errorResult("memory_core: action=read needs name (use action=list first)"), nil
		}
		content, err := reader.Read(name, a.MaxChars)
		if err != nil {
			return errorResult(fmt.Sprintf("memory_core: %v", err)), nil
		}
		var b strings.Builder
		fmt.Fprintf(&b, "memory_core: %s%s\n\n%s", content.Block.Name, sizeSuffix(content.Block.Size), content.Body)
		if content.Truncated {
			b.WriteString("\n\n[truncated; call read with a larger max_chars if needed]")
		}
		return agentcore.AgentToolResult{
			Content: agentcore.ContentList{agentcore.NewTextContent(b.String())},
			Details: content,
		}, nil
	default:
		return errorResult(fmt.Sprintf("memory_core: unknown action %q (want list or read)", a.Action)), nil
	}
}

func sizeSuffix(size int64) string {
	if size <= 0 {
		return ""
	}
	return fmt.Sprintf(" (%d bytes)", size)
}
