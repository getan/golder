package runtime

// Regression tests for the one-shot first-turn nudge. A provider may answer a
// multi-step request with a short plan and end_turn before any todo exists;
// this seam gives such a run one bounded second chance.

import (
	"context"
	"strings"
	"testing"

	"github.com/getan/golder/internal/agentcore"
	"github.com/getan/golder/internal/agenttool"
)

func TestFirstTurnNudgeContinuesOnceThenSettles(t *testing.T) {
	p := &fauxProvider{turns: []fauxTurn{
		textTurn("Sure, I will inspect the config and fix it."),
		textTurn("I will do it now."),
		textTurn("Still describing the plan."),
	}}
	cfg := newFauxRunCfg(p)
	cfg.FirstTurnNudge = true

	_, msgs := collectStream(t, agentLoop(context.Background(), userTurn(), cfg))

	// First turn, one nudge, second settle: no third turn even though the model
	// still only narrates.
	if p.callCount() != 2 {
		t.Fatalf("provider called %d times, want 2", p.callCount())
	}
	nudges := 0
	for _, m := range msgs {
		if u, ok := m.(agentcore.UserMessage); ok && strings.Contains(textContentOf(u.Content), "has not used a single tool") {
			nudges++
		}
	}
	if nudges != 1 {
		t.Fatalf("nudged %d times, want exactly 1", nudges)
	}
}

func TestFirstTurnNudgeSkipsWhenAToolRan(t *testing.T) {
	p := &fauxProvider{turns: []fauxTurn{
		toolCallTurn("t1", "echo", `{}`),
		textTurn("Done with the one step."),
	}}
	cfg := newFauxRunCfg(p, echoTool("echo", agentcore.ToolExecutionParallel, false))
	cfg.FirstTurnNudge = true

	collectStream(t, agentLoop(context.Background(), userTurn(), cfg))

	if p.callCount() != 2 {
		t.Fatalf("provider called %d times, want 2 (tool then answer)", p.callCount())
	}
}

func TestFirstTurnNudgeSkipsQuestionAndLongAnswer(t *testing.T) {
	for _, text := range []string{
		"Which database should I use, Postgres or SQLite?",
		strings.Repeat("A complete answer with real content. ", 10),
		"the answer",
	} {
		p := &fauxProvider{turns: []fauxTurn{textTurn(text)}}
		cfg := newFauxRunCfg(p)
		cfg.FirstTurnNudge = true
		collectStream(t, agentLoop(context.Background(), userTurn(), cfg))
		if p.callCount() != 1 {
			t.Fatalf("text %q: provider called %d times, want 1", text[:min(20, len(text))], p.callCount())
		}
	}
}

func TestFirstTurnNudgeOffKeepsHistoricalBehavior(t *testing.T) {
	p := &fauxProvider{turns: []fauxTurn{textTurn("I will inspect it next.")}}
	cfg := newFauxRunCfg(p)
	collectStream(t, agentLoop(context.Background(), userTurn(), cfg))
	if p.callCount() != 1 {
		t.Fatalf("provider called %d times with the nudge disabled, want 1", p.callCount())
	}
}

func TestFirstTurnNudgesSeparateChoicesFromApprovals(t *testing.T) {
	p := &fauxProvider{turns: []fauxTurn{textTurn("I will inspect the config and fix it."), textTurn("Done.")}}
	cfg := newFauxRunCfg(p, &agenttool.TodoTool{Store: agenttool.NewTodoStore()})
	cfg.FirstTurnNudge = true
	cfg.RequireInitialTodo = true
	_, msgs := collectStream(t, agentLoop(context.Background(), userTurn(), cfg))
	guides := []string{textContentOf(firstTurnNudgeGuidance().Content)}
	for _, msg := range msgs {
		if user, ok := msg.(agentcore.UserMessage); ok && user.Synthetic {
			guides = append(guides, textContentOf(user.Content))
		}
	}
	if len(guides) != 2 {
		t.Fatalf("got %d guidance messages, want default and initial-todo nudge", len(guides))
	}
	for _, guide := range guides {
		for _, want := range []string{"ask_user", "Capability approvals", "approval dialog", "do not repeat"} {
			if !strings.Contains(guide, want) {
				t.Errorf("guidance missing %q: %s", want, guide)
			}
		}
	}
}
