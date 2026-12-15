package runtime

// Regression tests for the unfinished-todo continuation. Several providers end
// a turn with "I'll now do X" and a plain end_turn instead of calling the next
// tool; the loop used to accept that as a finished answer and settle the run.
// The model's own todo list is the deterministic counter-signal.

import (
	"context"
	"strings"
	"testing"

	"github.com/getan/golder/internal/agentcore"
	"github.com/getan/golder/internal/agenttool"
)

func todoRun(t *testing.T, p *fauxProvider, store *agenttool.TodoStore) RunConfig {
	t.Helper()
	cfg := newFauxRunCfg(p, &agenttool.TodoTool{Store: store})
	cfg.LoopConfig.Model = "faux"
	return cfg
}

// planTurn scripts the todo tool call that declares the run's plan.
func planTurn(id, todos string) fauxTurn {
	return toolCallTurn(id, "todo", `{"todos":`+todos+`}`)
}

func userTurn() *agentcore.AgentContext {
	return &agentcore.AgentContext{Messages: agentcore.MessageList{
		agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: agentcore.ContentList{agentcore.NewTextContent("do the work")}},
	}}
}

// A text-only turn with an open todo item declared in this run must not settle
// the run: the model is asked to continue, and the continuation names the
// unfinished plan. The budget bounds the loop even if the model never resumes.
func TestUnfinishedTodoContinuesAfterTextOnlyTurn(t *testing.T) {
	store := agenttool.NewTodoStore()
	p := &fauxProvider{turns: []fauxTurn{
		planTurn("t1", `[{"content":"step two","status":"in_progress"}]`),
		textTurn("Step two is next; I will inspect the config."),
	}}
	cfg := todoRun(t, p, store)

	_, msgs := collectStream(t, agentLoop(context.Background(), userTurn(), cfg))

	wantCalls := 1 + 1 + unfinishedContinueMax // plan, settled turn, both continuations
	if p.callCount() != wantCalls {
		t.Fatalf("provider called %d times, want %d", p.callCount(), wantCalls)
	}
	var continuations int
	for _, m := range msgs {
		u, ok := m.(agentcore.UserMessage)
		if ok && strings.Contains(textContentOf(u.Content), "todo list still has unfinished items") {
			if !u.Synthetic {
				t.Fatal("unfinished-work continuation was not marked synthetic")
			}
			continuations++
		}
	}
	if continuations != unfinishedContinueMax {
		t.Fatalf("fed back %d continuations, want %d", continuations, unfinishedContinueMax)
	}
}

// A completed plan is an ordinary finished answer: no continuation, one call.
func TestCompletedTodoEndsRun(t *testing.T) {
	store := agenttool.NewTodoStore()
	p := &fauxProvider{turns: []fauxTurn{
		planTurn("t1", `[{"content":"step one","status":"completed"}]`),
		textTurn("All done."),
	}}
	cfg := todoRun(t, p, store)

	collectStream(t, agentLoop(context.Background(), userTurn(), cfg))

	if p.callCount() != 2 {
		t.Fatalf("provider called %d times for a completed plan, want 2", p.callCount())
	}
}

// Closing the last item during the continuation ends the run: the plan the model
// declared is finished, so the final prose is a real answer.
func TestTodoCompletedDuringContinuationStops(t *testing.T) {
	store := agenttool.NewTodoStore()
	p := &fauxProvider{turns: []fauxTurn{
		planTurn("t1", `[{"content":"step one","status":"in_progress"}]`),
		textTurn("I will do it next."),
		planTurn("t2", `[{"content":"step one","status":"completed"}]`),
		textTurn("Done."),
	}}
	cfg := todoRun(t, p, store)

	collectStream(t, agentLoop(context.Background(), userTurn(), cfg))

	// plan → prose (continued) → plan complete → final prose.
	if p.callCount() != 4 {
		t.Fatalf("provider called %d times after the plan closed, want 4", p.callCount())
	}
}

// A list left open by an earlier request in the same session is not this run's
// work. Treating it as unfinished would turn every ordinary answer afterwards
// into a continuation loop — the state this session itself hit.
func TestStaleOpenTodoDoesNotContinue(t *testing.T) {
	store := agenttool.NewTodoStore()
	store.Set([]agenttool.TodoItem{{Content: "old request", Status: agenttool.TodoInProgress}})
	p := &fauxProvider{turns: []fauxTurn{textTurn("Here is the answer.")}}
	cfg := todoRun(t, p, store)

	collectStream(t, agentLoop(context.Background(), userTurn(), cfg))

	if p.callCount() != 1 {
		t.Fatalf("provider called %d times for a stale plan, want 1", p.callCount())
	}
}

// No todo tool in the registry keeps the historical behavior: a text-only turn
// settles immediately.
func TestNoTodoToolKeepsNaturalEnd(t *testing.T) {
	p := &fauxProvider{turns: []fauxTurn{textTurn("done")}}
	cfg := newFauxRunCfg(p)

	collectStream(t, agentLoop(context.Background(), userTurn(), cfg))

	if p.callCount() != 1 {
		t.Fatalf("provider called %d times without a todo tool, want 1", p.callCount())
	}
	if cfg.UnfinishedWork != nil {
		t.Fatal("UnfinishedWork was derived without a todo tool")
	}
}
