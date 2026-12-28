package runtime

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/getan/golder/internal/agentcore"
	"github.com/getan/golder/internal/agenttool"
	"github.com/getan/golder/internal/provider"
)

func requestHasSyntheticText(req provider.CompletionRequest, needle string) bool {
	for _, msg := range req.Context.Messages {
		if u, ok := msg.(agentcore.UserMessage); ok && u.Synthetic && strings.Contains(textContentOf(u.Content), needle) {
			return true
		}
	}
	return false
}

// A todo-less websearch batch must run normally (no gate refusal) and be
// followed by exactly one ephemeral soft todo reminder before the next model
// request. The run can still finish with a plain answer for a simple lookup.
func TestWebSearchBatchBeforeTodoExecutesAndGetsSoftReminder(t *testing.T) {
	store := agenttool.NewTodoStore()
	p := &fauxProvider{turns: []fauxTurn{
		multiToolCallTurn(
			agentcore.NewToolCallContent("call-0", "websearch", json.RawMessage(`{"query":"a"}`)),
			agentcore.NewToolCallContent("call-1", "websearch", json.RawMessage(`{"query":"b"}`)),
			agentcore.NewToolCallContent("call-2", "websearch", json.RawMessage(`{"query":"c"}`)),
		),
		textTurn("Answer from the search results."),
	}}
	cfg := newFauxRunCfg(p, &agenttool.TodoTool{Store: store}, echoTool("websearch", agentcore.ToolExecutionParallel, false))
	cfg.GuideTodo = true

	_, msgs := collectStream(t, agentLoop(context.Background(), userTurn(), cfg))

	if p.callCount() != 2 {
		t.Fatalf("provider called %d times, want 2", p.callCount())
	}
	var results int
	for _, m := range msgs {
		if r, ok := m.(agentcore.ToolResultMessage); ok {
			results++
			if r.IsError {
				t.Fatalf("tool call was refused instead of running: %+v", r)
			}
		}
		if u, ok := m.(agentcore.UserMessage); ok && strings.Contains(textContentOf(u.Content), "executed tools without creating a todo list") {
			t.Fatal("soft todo reminder leaked into persisted messages")
		}
	}
	if results != 3 {
		t.Fatalf("got %d websearch results, want 3", results)
	}
	if requestHasSyntheticText(p.requestAt(0), "executed tools without creating a todo list") {
		t.Fatal("soft reminder was injected before any tool ran")
	}
	if !requestHasSyntheticText(p.requestAt(1), "executed tools without creating a todo list") {
		t.Fatal("missing soft todo reminder after the todo-less tool batch")
	}
	if requestHasSyntheticText(p.requestAt(1), "call todo alone first") {
		t.Fatal("old hard-gate refusal text is still present")
	}
}

// The soft reminder is one-shot: subsequent todo-less tool batches do not keep
// nagging the model.
func TestSoftTodoReminderIsOneShot(t *testing.T) {
	store := agenttool.NewTodoStore()
	p := &fauxProvider{turns: []fauxTurn{
		toolCallTurn("s1", "websearch", `{"query":"a"}`),
		toolCallTurn("s2", "websearch", `{"query":"b"}`),
		textTurn("Done."),
	}}
	cfg := newFauxRunCfg(p, &agenttool.TodoTool{Store: store}, echoTool("websearch", agentcore.ToolExecutionParallel, false))
	cfg.GuideTodo = true

	collectStream(t, agentLoop(context.Background(), userTurn(), cfg))

	if p.callCount() != 3 {
		t.Fatalf("provider called %d times, want 3", p.callCount())
	}
	if !requestHasSyntheticText(p.requestAt(1), "executed tools without creating a todo list") {
		t.Fatal("first todo-less batch did not get the soft reminder")
	}
	if requestHasSyntheticText(p.requestAt(2), "executed tools without creating a todo list") {
		t.Fatal("soft reminder was repeated on a later batch")
	}
}

// After the soft reminder, a todo created in this run still uses the existing
// UnfinishedWork continuation: a text-only settle with open items does not end
// the run early, and completing the todo lets the run finish.
func TestTodoAfterSoftReminderKeepsUnfinishedWorkContinuation(t *testing.T) {
	store := agenttool.NewTodoStore()
	p := &fauxProvider{turns: []fauxTurn{
		toolCallTurn("s1", "websearch", `{"query":"a"}`),
		planTurn("plan", `[{"content":"inspect","status":"in_progress"}]`),
		textTurn("I will inspect it next."),
		planTurn("plan-done", `[{"content":"inspect","status":"completed"}]`),
		textTurn("Done."),
	}}
	cfg := newFauxRunCfg(p, &agenttool.TodoTool{Store: store}, echoTool("websearch", agentcore.ToolExecutionParallel, false))
	cfg.GuideTodo = true

	_, msgs := collectStream(t, agentLoop(context.Background(), userTurn(), cfg))

	if p.callCount() != 5 {
		t.Fatalf("provider called %d times, want 5 (search, todo, continuation, complete, done)", p.callCount())
	}
	if !requestHasSyntheticText(p.requestAt(1), "executed tools without creating a todo list") {
		t.Fatal("soft reminder missing before the todo turn")
	}
	var continuations int
	for _, m := range msgs {
		if r, ok := m.(agentcore.ToolResultMessage); ok && r.IsError {
			t.Fatalf("unexpected tool error: %+v", r)
		}
		if u, ok := m.(agentcore.UserMessage); ok && u.Synthetic && strings.Contains(textContentOf(u.Content), "todo list still has unfinished items") {
			continuations++
		}
	}
	if continuations != 1 {
		t.Fatalf("got %d unfinished-work continuations, want 1", continuations)
	}
}

// A todo left open by an earlier request is not this run's plan: it must not
// suppress the soft reminder, and it must not trigger UnfinishedWork early-stop
// prevention after the model answers without updating it.
func TestStaleTodoIsNotTreatedAsThisRunsPlan(t *testing.T) {
	store := agenttool.NewTodoStore()
	store.Set([]agenttool.TodoItem{{Content: "old", Status: agenttool.TodoInProgress}})
	p := &fauxProvider{turns: []fauxTurn{
		toolCallTurn("s1", "websearch", `{"query":"a"}`),
		textTurn("Answer."),
	}}
	cfg := newFauxRunCfg(p, &agenttool.TodoTool{Store: store}, echoTool("websearch", agentcore.ToolExecutionParallel, false))
	cfg.GuideTodo = true

	collectStream(t, agentLoop(context.Background(), userTurn(), cfg))

	if p.callCount() != 2 {
		t.Fatalf("provider called %d times, want 2", p.callCount())
	}
	if !requestHasSyntheticText(p.requestAt(1), "executed tools without creating a todo list") {
		t.Fatal("stale todo suppressed the soft reminder")
	}
}

// Without a todo tool there is no guidance to give and no gate to apply.
func TestNoTodoToolSkipsSoftGuidance(t *testing.T) {
	p := &fauxProvider{turns: []fauxTurn{
		toolCallTurn("s1", "websearch", `{"query":"a"}`),
		textTurn("Answer."),
	}}
	cfg := newFauxRunCfg(p, echoTool("websearch", agentcore.ToolExecutionParallel, false))
	cfg.GuideTodo = true

	collectStream(t, agentLoop(context.Background(), userTurn(), cfg))

	if p.callCount() != 2 {
		t.Fatalf("provider called %d times, want 2", p.callCount())
	}
	if requestHasSyntheticText(p.requestAt(1), "executed tools without creating a todo list") {
		t.Fatal("soft reminder injected without a todo tool")
	}
}
