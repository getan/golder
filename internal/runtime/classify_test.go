package runtime

// The task classifier decides which early-stop guards apply. These tests pin the
// two halves that matter: the parse (a wrong parse would either nag a question or
// let real work stop) and the loop's use of the class.

import (
	"context"
	"strings"
	"testing"

	"github.com/getan/golder/internal/agentcore"
	"github.com/getan/golder/internal/agenttool"
)

func TestParseTaskClass(t *testing.T) {
	cases := map[string]TaskClass{
		"WORK":           TaskClassWork,
		"work":           TaskClassWork,
		"WORK.":          TaskClassWork,
		"  ANSWER  ":     TaskClassAnswer,
		"Answer: ANSWER": TaskClassAnswer,
		"ANSWERED":       TaskClassUnknown, // must not read as ANSWER
		"WORKING":        TaskClassUnknown,
		"":               TaskClassUnknown,
		// A sentence that contains only WORK is still WORK: parseTaskClass is
		// deliberately tolerant of prose around the one word, because a model that
		// ignores the "one word" instruction should not lose its classification.
		"I think this is WORK maybe": TaskClassWork,
		"ANSWER or WORK":             TaskClassUnknown,
	}
	for reply, want := range cases {
		if got := parseTaskClass(reply); got != want {
			t.Errorf("parseTaskClass(%q) = %v, want %v", reply, got, want)
		}
	}
}

func TestFirstUserTextSkipsSyntheticMessages(t *testing.T) {
	msgs := agentcore.MessageList{
		// A reminder/continuation this program wrote to itself.
		agentcore.UserMessage{RoleField: agentcore.RoleUser,
			Content: agentcore.ContentList{agentcore.NewTextContent("Your todo list has unfinished items.")}},
		agentcore.UserMessage{RoleField: agentcore.RoleUser, InputID: "old-input",
			Content: agentcore.ContentList{agentcore.NewTextContent("old request")}},
		// The real submission.
		agentcore.UserMessage{RoleField: agentcore.RoleUser, InputID: "input-1",
			Content: agentcore.ContentList{agentcore.NewTextContent("fix the cache bug")}},
	}
	if got := firstUserTextOf(msgs); got != "fix the cache bug" {
		t.Fatalf("firstUserTextOf = %q, want the real submission", got)
	}
	if got := firstUserTextOf(nil); got != "" {
		t.Fatalf("empty list returned %q", got)
	}
}

// stubClassifier installs a fake side call for the duration of one test.
func stubClassifier(t *testing.T, reply string, err error) {
	t.Helper()
	orig := classifyStream
	classifyStream = func(context.Context, *RunConfig, string) (string, error) {
		return reply, err
	}
	t.Cleanup(func() { classifyStream = orig })
}

func TestClassifyTaskFallsBackToUnknown(t *testing.T) {
	if got := ClassifyTask(context.Background(), &RunConfig{}, ""); got != TaskClassUnknown {
		t.Fatalf("empty request classified as %v", got)
	}
	stubClassifier(t, "", context.Canceled)
	if got := ClassifyTask(context.Background(), &RunConfig{}, "do something"); got != TaskClassUnknown {
		t.Fatalf("failed classifier returned %v, want Unknown", got)
	}
	stubClassifier(t, "maybe", nil)
	if got := ClassifyTask(context.Background(), &RunConfig{}, "do something"); got != TaskClassUnknown {
		t.Fatalf("ambiguous reply returned %v, want Unknown", got)
	}
}

func TestClassifyTaskReadsTheSideCall(t *testing.T) {
	stubClassifier(t, "ANSWER", nil)
	if got := ClassifyTask(context.Background(), &RunConfig{}, "what is a mutex?"); got != TaskClassAnswer {
		t.Fatalf("answer classified as %v", got)
	}
	stubClassifier(t, "WORK", nil)
	if got := ClassifyTask(context.Background(), &RunConfig{}, "fix the race"); got != TaskClassWork {
		t.Fatalf("work classified as %v", got)
	}
}

// workRequest is a user turn that carries an InputID, so the classifier can tell
// it from a synthetic continuation.
func workRequest(text string) *agentcore.AgentContext {
	return &agentcore.AgentContext{Messages: agentcore.MessageList{
		agentcore.UserMessage{RoleField: agentcore.RoleUser, InputID: "input-1",
			Content: agentcore.ContentList{agentcore.NewTextContent(text)}},
	}}
}

// A request classified ANSWER must not be nudged: one paragraph is a complete
// answer to a question, and the nudge exists for announced-but-unperformed work.
func TestAnswerClassSuppressesFirstTurnNudge(t *testing.T) {
	stubClassifier(t, "ANSWER", nil)
	p := &fauxProvider{turns: []fauxTurn{textTurn("A mutex is a lock that serializes access.")}}
	cfg := newFauxRunCfg(p)
	cfg.FirstTurnNudge = true
	cfg.ClassifyTasks = true

	collectStream(t, agentLoop(context.Background(), workRequest("what is a mutex?"), cfg))

	if p.callCount() != 1 {
		t.Fatalf("provider called %d times for an ANSWER, want 1 (no nudge)", p.callCount())
	}
}

// A request classified WORK keeps the historical guard: a preamble with no tool
// call gets its one bounded second chance.
func TestWorkClassKeepsFirstTurnNudge(t *testing.T) {
	stubClassifier(t, "WORK", nil)
	p := &fauxProvider{turns: []fauxTurn{
		textTurn("Sure, I will inspect the config and fix it."),
		textTurn("Done."),
	}}
	cfg := newFauxRunCfg(p)
	cfg.FirstTurnNudge = true
	cfg.ClassifyTasks = true

	_, msgs := collectStream(t, agentLoop(context.Background(), workRequest("fix the config"), cfg))

	if p.callCount() != 2 {
		t.Fatalf("provider called %d times for WORK, want 2 (nudged once)", p.callCount())
	}
	nudges := 0
	for _, m := range msgs {
		if u, ok := m.(agentcore.UserMessage); ok && strings.Contains(textContentOf(u.Content), "has not used a single tool") {
			nudges++
		}
	}
	if nudges != 1 {
		t.Fatalf("nudged %d times, want 1", nudges)
	}
}

func TestWorkClassNudgesWithoutIntentMarker(t *testing.T) {
	stubClassifier(t, "WORK", nil)
	p := &fauxProvider{turns: []fauxTurn{textTurn("好的。"), textTurn("Done.")}}
	cfg := newFauxRunCfg(p)
	cfg.FirstTurnNudge, cfg.ClassifyTasks = true, true
	collectStream(t, agentLoop(context.Background(), workRequest("fix the config"), cfg))
	if p.callCount() != 2 {
		t.Fatalf("got %d calls, want one bounded continuation", p.callCount())
	}
}

func TestWorkClassLeavesQuestionAlone(t *testing.T) {
	stubClassifier(t, "WORK", nil)
	p := &fauxProvider{turns: []fauxTurn{textTurn("Which database should I use?")}}
	cfg := newFauxRunCfg(p)
	cfg.FirstTurnNudge, cfg.ClassifyTasks = true, true
	collectStream(t, agentLoop(context.Background(), workRequest("fix the config"), cfg))
	if p.callCount() != 1 {
		t.Fatalf("question triggered a continuation: %d calls", p.callCount())
	}
}

func TestAnswerClassificationDoesNotOverrideNewTodo(t *testing.T) {
	stubClassifier(t, "ANSWER", nil)
	store := agenttool.NewTodoStore()
	p := &fauxProvider{turns: []fauxTurn{
		planTurn("t1", `[{"content":"step","status":"in_progress"}]`),
		textTurn("Continue."),
	}}
	cfg := todoRun(t, p, store)
	cfg.ClassifyTasks = true
	collectStream(t, agentLoop(context.Background(), workRequest("do this"), cfg))
	if p.callCount() != 2+unfinishedContinueMax {
		t.Fatalf("open todo did not trigger bounded continuations: %d", p.callCount())
	}
}

// When the classifier cannot answer, the loop keeps its old behavior: guards on.
// Erring toward "this was work" is the safe direction for a coding agent.
func TestUnknownClassKeepsHistoricalGuards(t *testing.T) {
	stubClassifier(t, "", context.DeadlineExceeded)
	p := &fauxProvider{turns: []fauxTurn{
		textTurn("I will inspect the config next."),
		textTurn("Done."),
	}}
	cfg := newFauxRunCfg(p)
	cfg.FirstTurnNudge = true
	cfg.ClassifyTasks = true

	collectStream(t, agentLoop(context.Background(), workRequest("fix the config"), cfg))

	if p.callCount() != 2 {
		t.Fatalf("provider called %d times with Unknown class, want 2 (guarded)", p.callCount())
	}
}

// Classification must not appear as a message: the person never sees the side
// call, and the model must not see it either.
func TestClassificationLeavesNoMessage(t *testing.T) {
	stubClassifier(t, "ANSWER", nil)
	p := &fauxProvider{turns: []fauxTurn{textTurn("Because the flag defaults to false.")}}
	cfg := newFauxRunCfg(p)
	cfg.ClassifyTasks = true

	_, msgs := collectStream(t, agentLoop(context.Background(), workRequest("why is it false?"), cfg))

	for _, m := range msgs {
		if u, ok := m.(agentcore.UserMessage); ok && strings.Contains(textContentOf(u.Content), "ANSWER or WORK") {
			t.Fatal("the classification prompt leaked into the conversation")
		}
	}
	if p.callCount() != 1 {
		t.Fatalf("provider called %d times, want 1 (classification is a side call)", p.callCount())
	}
}
