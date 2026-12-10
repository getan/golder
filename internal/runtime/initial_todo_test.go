package runtime

import (
	"context"
	"strings"
	"testing"

	"github.com/getan/golder/internal/agentcore"
	"github.com/getan/golder/internal/agenttool"
)

func TestInitialTodoGateResumedSession(t *testing.T) {
	store := agenttool.NewTodoStore()
	store.Set([]agenttool.TodoItem{{Content: "old", Status: agenttool.TodoCompleted}})
	p := &fauxProvider{turns: []fauxTurn{
		toolCallTurn("early", "echo", `{}`),
		planTurn("plan", `[{"content":"inspect","status":"completed"}]`),
		toolCallTurn("after", "echo", `{}`),
		textTurn("Done."),
	}}
	cfg := newFauxRunCfg(p, &agenttool.TodoTool{Store: store}, echoTool("echo", agentcore.ToolExecutionParallel, false))
	cfg.RequireInitialTodo = true
	ctx := &agentcore.AgentContext{Messages: agentcore.MessageList{
		agentcore.NewUserInput(agentcore.ContentList{agentcore.NewTextContent("old task")}),
		agentcore.AssistantMessage{RoleField: agentcore.RoleAssistant, Content: agentcore.ContentList{agentcore.NewTextContent("old answer")}},
		agentcore.NewUserInput(agentcore.ContentList{agentcore.NewTextContent("continue with the new task")}),
	}}
	_, msgs := collectStream(t, agentLoop(context.Background(), ctx, cfg))
	var early, after *agentcore.ToolResultMessage
	for _, msg := range msgs {
		if r, ok := msg.(agentcore.ToolResultMessage); ok {
			switch r.ToolCallID {
			case "early":
				copy := r
				early = &copy
			case "after":
				copy := r
				after = &copy
			}
		}
	}
	if early == nil || !early.IsError || !strings.Contains(textContentOf(early.Content), "call todo") {
		t.Fatalf("early call was not refused with actionable feedback: %+v", early)
	}
	if after == nil || after.IsError {
		t.Fatalf("tool after accepted todo did not run: %+v", after)
	}
	firstRequest := p.requestAt(0)
	var sawReminder bool
	for _, msg := range firstRequest.Context.Messages {
		if u, ok := msg.(agentcore.UserMessage); ok && strings.Contains(textContentOf(u.Content), "call todo first, alone") {
			sawReminder = true
		}
	}
	if !sawReminder {
		t.Fatal("provider did not receive the first-tool reminder")
	}
	var sawFeedback bool
	for _, msg := range p.requestAt(1).Context.Messages {
		if r, ok := msg.(agentcore.ToolResultMessage); ok && r.ToolCallID == "early" && r.IsError && strings.Contains(textContentOf(r.Content), "call todo") {
			sawFeedback = true
		}
	}
	if !sawFeedback {
		t.Fatal("provider did not receive the refusal and todo guidance")
	}
	for _, msg := range msgs {
		if u, ok := msg.(agentcore.UserMessage); ok && strings.Contains(textContentOf(u.Content), "call todo first, alone") {
			t.Fatal("private reminder leaked into persisted messages")
		}
	}
}

func TestInitialTodoGateBoundsRepeatedRefusal(t *testing.T) {
	p := &fauxProvider{turns: []fauxTurn{
		toolCallTurn("one", "echo", `{}`),
		toolCallTurn("two", "echo", `{}`),
		toolCallTurn("three", "echo", `{}`),
	}}
	cfg := newFauxRunCfg(p, &agenttool.TodoTool{Store: agenttool.NewTodoStore()}, echoTool("echo", agentcore.ToolExecutionParallel, false))
	cfg.RequireInitialTodo = true
	_, msgs := collectStream(t, agentLoop(context.Background(), userTurn(), cfg))
	if p.callCount() != 2 {
		t.Fatalf("got %d turns, expected bounded refusal after two", p.callCount())
	}
	for _, msg := range msgs {
		if r, ok := msg.(agentcore.ToolResultMessage); ok && !r.IsError {
			t.Fatalf("unexpected tool execution: %+v", r)
		}
	}
}

func TestInitialTodoGateAllowsTextOnly(t *testing.T) {
	p := &fauxProvider{turns: []fauxTurn{textTurn("Hello!")}}
	cfg := newFauxRunCfg(p, &agenttool.TodoTool{Store: agenttool.NewTodoStore()})
	cfg.RequireInitialTodo = true
	collectStream(t, agentLoop(context.Background(), userTurn(), cfg))
	if p.callCount() != 1 {
		t.Fatalf("text-only response requested %d model turns", p.callCount())
	}
}

func TestInitialTodoRejectsEmptyAndMixedBatches(t *testing.T) {
	for _, calls := range [][]agentcore.AgentToolCall{
		{{Name: "echo", Arguments: []byte(`{}`)}},
		{{Name: "todo", Arguments: []byte(`{"todos":[]}`)}},
		{{Name: "todo", Arguments: []byte(`{"todos":[{"content":"x"}]}`)}, {Name: "echo", Arguments: []byte(`{}`)}},
	} {
		if isInitialTodo(calls) {
			t.Fatalf("accepted invalid initial batch: %+v", calls)
		}
	}
	if !isInitialTodo([]agentcore.AgentToolCall{{Name: "todo", Arguments: []byte(`{"todos":[{"content":"x"}]}`)}}) {
		t.Fatal("rejected a standalone non-empty todo")
	}
}
