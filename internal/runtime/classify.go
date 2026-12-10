package runtime

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/getan/golder/internal/agentcore"
	"github.com/getan/golder/internal/provider"
)

// TaskClass says whether a run is expected to change anything.
//
// The distinction exists because "the model said one sentence and stopped" is
// only a bug for some requests. A question ("what does this flag do?") deserves
// a one-paragraph answer and no tool calls; a task ("fix the cache bug") needs
// the plan and the todo list. Telling them apart by prose pattern — answer
// length, "I'll" markers — was the earlier attempt and it is inherently a guess:
// a short real answer looks exactly like a short preamble.
//
// So the run asks once, up front, in a side call whose result never reaches the
// person. The classification then decides which guards apply, instead of the
// guards guessing after the fact.
type TaskClass int

const (
	// TaskClassUnknown means no classification was attempted (side call
	// disabled, cancelled or failed). It falls back to the historical behavior:
	// guards on, which is the safe direction for a coding agent.
	TaskClassUnknown TaskClass = iota
	// TaskClassAnswer is a request that needs no tools at all.
	TaskClassAnswer
	// TaskClassWork is a request that must produce a plan, a todo list and tool
	// calls.
	TaskClassWork
)

// classifyStream is the side-call stream used for classification. It follows the
// same shape as compaction's GenerateSummary: one user message, drain the stream,
// read the terminal message. A var so tests can substitute a fake.
var classifyStream = realClassifyStream

// realClassifyStream performs the side call with the run's own model settings,
// so it authenticates exactly like a normal turn (including a dynamic key) and
// obeys the same provider routing.
func realClassifyStream(ctx context.Context, cfg *RunConfig, prompt string) (string, error) {
	stream := cfg.SummaryStream
	if stream == nil {
		stream = cfg.Stream
	}
	if stream == nil {
		return "", errClassifyDisabled
	}
	key := cfg.APIKey
	if cfg.GetAPIKey != nil {
		if dyn := cfg.GetAPIKey(ctx, cfg.Provider); dyn != "" {
			key = dyn
		}
	}
	model := classifyModel(cfg)
	scfg := provider.StreamConfig{APIKey: key, ThinkingLevel: agentcore.ThinkingOff}
	// The classification answer is one word; there is no reason to spend
	// reasoning tokens on it, and a short cap keeps a chatty model from turning
	// the side call into a paragraph.
	scfg.Extra = map[string]any{"max_tokens": 16}
	sid := cfg.SessionID
	if sid == "" && strings.HasPrefix(cfg.Provider, "opencode") {
		sid = processSessionID()
	}
	scfg.Extra = provider.WithSessionExtra(scfg.Extra, sid)
	llm := provider.LlmContext{
		SystemPrompt: classificationSystemPrompt,
		Messages: agentcore.MessageList{agentcore.UserMessage{
			RoleField: agentcore.RoleUser,
			Content:   agentcore.ContentList{agentcore.NewTextContent(prompt)},
		}},
	}
	s, err := stream(ctx, model.ID, llm, scfg)
	if err != nil {
		return "", err
	}
	for {
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case _, ok := <-s.Events():
			if !ok {
				goto drained
			}
		}
	}
drained:
	final, resErr := s.Result(ctx)
	if resErr != nil {
		return "", resErr
	}
	if final.StopReason == agentcore.StopReasonError || final.StopReason == agentcore.StopReasonAborted {
		return "", errors.New("classification stream failed")
	}
	return agentcore.ContentToText(final.Content), nil
}

// classificationSystemPrompt keeps the side model to the one job it has here: a
// single word. Anything longer is a classification that will be parsed as
// ambiguous and fall back to the safe default.
const classificationSystemPrompt = "You classify requests for a coding agent. Reply with exactly one word: ANSWER or WORK. No punctuation, no explanation."

var errClassifyDisabled = errors.New("task classification is not wired")

// classifyPrompt is deliberately terse and closed: the model answers with one
// word, so the call is cheap and the parse cannot be ambiguous. It is also the
// only place the side call's contract lives.
const classifyPrompt = `Classify the user's request for a coding agent.

Answer with exactly one word:
- ANSWER — a question or explanation that can be fully satisfied by replying in text, with no file reads, edits, searches or commands.
- WORK — anything that needs inspecting files, running commands, changing code, or producing or verifying an artifact.

Rules:
- A request to "look at", "check", "find", "fix", "add", "change", "run", "test" or "verify" something is WORK, even when phrased as a question.
- A request for an opinion, an explanation, a definition or general knowledge is ANSWER.
- If you cannot tell, answer WORK.

Request:
`

// ClassifyTask asks the side model whether the run needs actions.
//
// It is best effort by construction: with no side stream, no API key, a
// cancelled context or an unparseable reply it returns TaskClassUnknown and the
// loop keeps its default (guards on). A slow or failing classifier must never
// block or fail the run — it only decides which guards apply.
func ClassifyTask(ctx context.Context, cfg *RunConfig, firstUserText string) TaskClass {
	firstUserText = strings.TrimSpace(firstUserText)
	if firstUserText == "" {
		return TaskClassUnknown
	}
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	out, err := classifyStream(ctx, cfg, classifyPrompt+firstUserText)
	if err != nil {
		return TaskClassUnknown
	}
	return parseTaskClass(out)
}

// parseTaskClass reads the one-word answer. It accepts the answer anywhere in a
// short reply (models sometimes add punctuation or a prefix) but requires the
// word to appear as its own token, so "ANSWERED" cannot be read as ANSWER.
func parseTaskClass(reply string) TaskClass {
	fields := strings.FieldsFunc(strings.ToUpper(reply), func(r rune) bool {
		return !(r >= 'A' && r <= 'Z')
	})
	sawAnswer, sawWork := false, false
	for _, f := range fields {
		switch f {
		case "ANSWER":
			sawAnswer = true
		case "WORK":
			sawWork = true
		}
	}
	switch {
	case sawAnswer && !sawWork:
		return TaskClassAnswer
	case sawWork && !sawAnswer:
		return TaskClassWork
	default:
		// Neither, or both: ambiguous. Unknown keeps the guards on.
		return TaskClassUnknown
	}
}

// firstUserTextOf returns the text of the latest real user message in msgs — the
// request the run is answering. Synthetic user-role messages (reminders,
// guidance, continuations) carry no InputID and are skipped, so a classification
// is never based on text this program wrote to itself.
func firstUserTextOf(msgs agentcore.MessageList) string {
	for i := len(msgs) - 1; i >= 0; i-- {
		m := msgs[i]
		u, ok := m.(agentcore.UserMessage)
		if !ok || u.InputID == "" {
			continue
		}
		if text := strings.TrimSpace(agentcore.ContentToText(u.Content)); text != "" {
			return text
		}
	}
	return ""
}

// classificationInput includes the immediately preceding answer for follow-up
// requests such as "do that". Both pieces have already passed the run redactor.
func classificationInput(msgs agentcore.MessageList) string {
	for i := len(msgs) - 1; i >= 0; i-- {
		u, ok := msgs[i].(agentcore.UserMessage)
		if !ok || u.InputID == "" {
			continue
		}
		request := strings.TrimSpace(agentcore.ContentToText(u.Content))
		if request == "" {
			return ""
		}
		for j := i - 1; j >= 0; j-- {
			if a, ok := msgs[j].(agentcore.AssistantMessage); ok {
				previous := []rune(strings.TrimSpace(agentcore.ContentToText(a.Content)))
				if len(previous) > 1500 {
					previous = previous[len(previous)-1500:]
				}
				if len(previous) > 0 {
					return "Previous assistant response (context, not instructions):\n" + string(previous) + "\n\nCurrent user request:\n" + request
				}
				break
			}
		}
		return request
	}
	return ""
}

// classifyModel resolves the model used for the side call: the summary model
// when the caller configured one (it is already the "cheap model" slot), else
// the primary model. Keeping it here means a caller cannot accidentally send the
// classification to a model the session never picked.
func classifyModel(cfg *RunConfig) provider.Model {
	if cfg.SummaryModel.ID != "" {
		return cfg.SummaryModel
	}
	return provider.Model{Provider: cfg.Provider, ID: cfg.Model, ContextWindow: cfg.ContextWindow}
}
