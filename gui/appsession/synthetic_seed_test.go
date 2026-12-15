package appsession

import (
	"testing"

	"github.com/getan/golder/internal/agentcore"
)

// TestSeedHidesSyntheticUserMessages: runtime-injected user-role prompts are
// not the person's turns, so restoring a session must not show them as such.
func TestSeedHidesSyntheticUserMessages(t *testing.T) {
	c := &Controller{index: map[string]int{}}
	c.seed([]agentcore.Message{
		agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: agentcore.ContentList{agentcore.NewTextContent("what I typed")}},
		agentcore.UserMessage{RoleField: agentcore.RoleUser, Synthetic: true, Content: agentcore.ContentList{agentcore.NewTextContent("Your todo list still has unfinished items, so this task is not complete.")}},
		agentcore.AssistantMessage{RoleField: agentcore.RoleAssistant, Content: agentcore.ContentList{agentcore.NewTextContent("answer")}},
	})
	items := c.Snapshot().Items
	if len(items) != 2 || items[0].Kind != ItemUser || items[0].Text != "what I typed" || items[1].Kind != ItemAssistant {
		t.Fatalf("seeded items = %+v", items)
	}
}
