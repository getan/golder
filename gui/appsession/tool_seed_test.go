package appsession

import (
	"encoding/json"
	"testing"

	"github.com/getan/golder/internal/agentcore"
)

func TestSeedPairsReusedCallIDsByAssistantTurn(t *testing.T) {
	history := agentcore.MessageList{
		agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: agentcore.ContentList{agentcore.NewTextContent("first")}},
		agentcore.AssistantMessage{
			RoleField: agentcore.RoleAssistant,
			Content:   agentcore.ContentList{agentcore.NewToolCallContent("call_1", "bash", json.RawMessage(`{"command":"first"}`))},
		},
		agentcore.ToolResultMessage{
			RoleField: agentcore.RoleToolResult, ToolCallID: "call_1", ToolName: "bash",
			Content: agentcore.ContentList{agentcore.NewTextContent("first output")},
		},
		agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: agentcore.ContentList{agentcore.NewTextContent("second")}},
		agentcore.AssistantMessage{
			RoleField: agentcore.RoleAssistant,
			Content:   agentcore.ContentList{agentcore.NewToolCallContent("call_1", "bash", json.RawMessage(`{"command":"second"}`))},
		},
		agentcore.ToolResultMessage{
			RoleField: agentcore.RoleToolResult, ToolCallID: "call_1", ToolName: "bash",
			Content: agentcore.ContentList{agentcore.NewTextContent("second output")},
		},
	}
	c := &Controller{index: map[string]int{}}
	c.seed(history)
	var outputs []string
	seenIDs := map[string]bool{}
	for _, item := range c.Snapshot().Items {
		if item.Kind != ItemTool || item.Tool == nil {
			continue
		}
		if seenIDs[item.ID] {
			t.Fatalf("duplicate replayed item id: %s", item.ID)
		}
		seenIDs[item.ID] = true
		outputs = append(outputs, item.Tool.Output)
	}
	if len(outputs) != 2 || outputs[0] != "first output" || outputs[1] != "second output" {
		t.Fatalf("replayed outputs = %q, want [first output, second output]", outputs)
	}
}
