// This file implements pi's two-layer agent loop (US-006, FR-1). It strings
// together streaming assistant responses, batch tool execution, and the loop's
// six hooks with control flow kept faithful to pi's runLoop:
//
//   - Inner loop: one turn = stream an assistant response → execute its tool
//     calls → feed the results back, repeating until an assistant message has no
//     tool calls (a natural turn end).
//   - Outer loop: after the inner loop settles, pull getFollowUpMessages; if any
//     are returned they become the next pending input and the inner loop runs
//     again, otherwise the run ends.
//
// Per-turn hooks after each turn_end: getSteeringMessages (pulled after tool
// execution and injected before the next turn), prepareNextTurn (may swap
// context / model / thinkingLevel), shouldStopAfterTurn (true ⇒ agent_end +
// exit). Two stop reasons are handled specially: length (the response was
// truncated by the token cap) fails every tool call so the model resends
// (failToolCallsFromTruncatedMessage); error / aborted end the run immediately.
//
// agentLoop starts a fresh run from a prompt already appended to the context.
package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"runtime/debug"
	"strings"
	"time"

	"github.com/getan/golder/internal/agentcore"
	"github.com/getan/golder/internal/agenttool"
	"github.com/getan/golder/internal/compaction"
	"github.com/getan/golder/internal/contextbudget"
	"github.com/getan/golder/internal/provider"
	"github.com/getan/golder/internal/redact"
)

// nowMillis returns the current Unix time in milliseconds, the timestamp unit
// used for CompactionMessage checkpoints.
func nowMillis() int64 { return time.Now().UnixMilli() }

// processSessionID is the fallback session identity for runs without a real
// session id (e.g. process-isolated sub-agents). The opencode Zen Go endpoint
// requires x-opencode-session on every request, so a stable per-process id
// keeps those runs working; sharing one affinity bucket with the parent run
// is the desired sticky-routing behavior there anyway.
var processSessionID = provider.ProcessSessionID

// TurnUpdate is the optional result of PrepareNextTurn: any non-nil field
// replaces the corresponding piece of loop state before the next turn. It lets
// a caller swap the trimmed context, system prompt, tool set, model, or
// thinking level between turns (FR-6).
type TurnUpdate struct {
	Messages      *agentcore.MessageList
	SystemPrompt  *string
	Tools         *[]agentcore.AgentTool
	Model         *string
	ThinkingLevel *agentcore.ThinkingLevel
}

// StopDecision is the result of the OnStop seam. Block=true prevents the run
// from ending; Guidance, when non-empty, is appended as a user-role message to
// steer the forced continuation (the Stop / SubagentStop hook's reason). The
// zero value (Block=false) lets the run end.
type StopDecision struct {
	Block    bool
	Guidance string
}

// CompactionAttempt is one auto-compaction attempt, successful or not. The
// loop produces one record per try (including a retry) so a transient failure
// that disappears on the next attempt is still diagnosable after the process
// exits. Timestamp, DurationMS and Error are filled by the loop; the remaining
// fields describe what was compacted and which model did it.
type CompactionAttempt struct {
	Timestamp     time.Time `json:"ts"`
	Attempt       int       `json:"attempt"`
	Reason        string    `json:"reason"`
	SessionID     string    `json:"sessionId,omitempty"`
	Model         string    `json:"model,omitempty"`
	Provider      string    `json:"provider,omitempty"`
	ContextWindow int       `json:"contextWindow,omitempty"`
	TokensBefore  int       `json:"tokensBefore"`
	TokensAfter   int       `json:"tokensAfter"`
	Summarized    int       `json:"summarized,omitempty"`
	Kept          int       `json:"kept"`
	DurationMS    int64     `json:"durationMs"`
	Error         string    `json:"error,omitempty"`
	Skipped       bool      `json:"skipped,omitempty"`
}

// RunConfig is the full configuration for a loop run: the per-turn streaming
// config (embedded LoopConfig), the batch tool-execution config, and the four
// loop-level hooks. Every hook is optional (nil = default behavior).
type RunConfig struct {
	LoopConfig
	// Batch holds the tool registry and the prepare/before/after hooks used to
	// execute each assistant message's tool calls.
	Batch agenttool.BatchConfig
	// SyncTools runs on the loop goroutine before a new model request. It may
	// atomically publish a catalog, never during an in-flight tool batch.
	SyncTools func(context.Context, *agentcore.AgentContext)
	// ObserveEvent is non-blocking metadata delivery for host extensions.
	ObserveEvent func(agentcore.AgentEvent)

	// GetFollowUpMessages is consulted after the inner loop settles (an assistant
	// message with no tool calls). Returning messages continues the outer loop
	// with them as the next input; returning none ends the run (FR-9).
	GetFollowUpMessages func(ctx context.Context, agentCtx *agentcore.AgentContext) []agentcore.AgentMessage
	// GetSteeringMessages is pulled after each turn's tool execution and injected
	// before the next turn (pi per-turn semantics, FR-8).
	GetSteeringMessages func(ctx context.Context) []agentcore.AgentMessage
	// PrepareNextTurn runs after each turn_end and may swap context / model /
	// thinkingLevel for the next turn (FR-6).
	PrepareNextTurn func(ctx context.Context, agentCtx *agentcore.AgentContext) *TurnUpdate
	// ShouldStopAfterTurn runs after each turn_end; true ends the run with an
	// agent_end event (FR-7).
	ShouldStopAfterTurn func(ctx context.Context, agentCtx *agentcore.AgentContext) bool

	// UnfinishedWork reports work the model itself declared unfinished but has
	// not yet completed (the todo list). When it returns true, a turn that
	// produced visible text and no tool call does not end the run: the loop asks
	// the model to continue, up to unfinishedContinueMax consecutive times.
	//
	// This closes a gap that no provider's finish_reason can express. Several
	// models end a turn with "I'll now do X" instead of calling the next tool;
	// the stream says end_turn, so the loop used to settle the run and leave the
	// work half done. The todo list is model-maintained state, so this is a
	// deterministic signal rather than pattern-matching prose. nil disables it
	// (headless/in-memory runs that never expose the tool).
	UnfinishedWork func() bool

	// FirstTurnNudge, when true, gives a run that has not touched a single tool
	// one bounded second chance before it settles. Models across providers
	// sometimes answer a multi-step request with a short preamble ("Sure, I'll
	// inspect the config and fix it") and end_turn, so the run stops before the
	// first tool call and there is no todo list yet to consult. The nudge asks
	// that model once to act or state a conclusive answer; it fires at most once
	// per run, only when no tool ran at all, and only for a short answer that is
	// not a question. A long answer and a question are taken at face value.
	//
	// Off by default so a bare RunConfig keeps its historical behavior; drivers
	// that want it set it explicitly (see cli/run.NewConfig).
	FirstTurnNudge bool

	// RequireInitialTodo gates local tool execution until this run successfully
	// creates a non-empty todo list. Text-only answers remain unaffected.
	RequireInitialTodo bool

	// OnStop, when set, is consulted right before the run would end naturally (no
	// tool calls and no follow-up messages). Returning a decision with Block=true
	// keeps the loop running: any Guidance is appended as a user-role message to
	// steer the continued run (Stop / SubagentStop hooks, US-008/009, FR-10). The
	// seam carries no loop-protection itself — the caller's decorator owns the
	// consecutive-block counter and the FR-12 force-stop limit, so an ill-behaved
	// hook cannot loop forever. nil or a non-blocking decision lets the run end.
	OnStop func(ctx context.Context, agentCtx *agentcore.AgentContext) *StopDecision

	// Checkpoint, when set, is consulted at conversation-consistent points so a
	// driver can persist the conversation mid-run: a crash then loses at most the
	// round in flight instead of the whole session. It fires after each assistant
	// message is finalized (before any tool execution, which may run for
	// minutes), after tool results are appended, and after an in-place compaction
	// rewrote the context. compacted marks the last case: PersistCompaction has
	// already recorded the marker and rebased the durable cursor, when wired.
	// The hook runs on the loop goroutine, which exclusively owns
	// agentCtx.Messages, so it may read the slice directly; it sits on the turn
	// critical path, so implementations should keep it fast and never block on
	// user input. nil disables checkpointing.
	Checkpoint func(ctx context.Context, agentCtx *agentcore.AgentContext, compacted bool)

	// PersistCompaction commits the old context's unsaved tail and the summary
	// before the live window is replaced. A write error vetoes the replacement.
	// In-memory runs can leave this nil; side runs must not inherit it.
	PersistCompaction func(before agentcore.MessageList, summary agentcore.CompactionMessage) error

	// CompactionLog, when set, receives one record per auto-compaction attempt,
	// including an attempt that failed before a successful retry. It is a
	// diagnostic seam: an implementation should append a line and return; the
	// loop runs it on the turn critical path. nil disables logging.
	CompactionLog func(CompactionAttempt)

	// Reminders holds the per-turn system-reminder providers (US-002, FR-1/FR-2).
	// When non-empty, ephemeral <system-reminder> messages are injected into each
	// turn's LLM request through the existing TransformContext seam, so they never
	// enter the persisted history. nil / empty = no injection.
	Reminders *ReminderRegistry

	// Budget is the live context-window budget state shared by this run's tools
	// (get_context_remaining, new_context), its reminders, and the loop itself.
	// When nil the loop creates a run-local one, so tools and reminders work
	// without wiring; a driver that wants the low-budget reminder ladder to
	// survive across runs passes the session-scoped state it created once.
	Budget *contextbudget.State

	// Forks may inherit a history already at the compaction threshold. Compact
	// before their first request, not only after a response has added more data.
	compactBeforeFirstTurn bool

	// EventBuffer is the buffer size of the emitted EventStream. 0 gives fully
	// synchronous back-pressure (matching pi's awaited emit).
	EventBuffer int

	// SessionID, when set, is carried in the run's agent_start event so a
	// stream-json consumer sees the backing session id in the first event and can
	// resume the run later (mirrors pi/Claude Code). It is also the session key
	// under which auto-compaction checkpoints are persisted (see MemoryRoot).
	SessionID string

	// MemoryRoot enables the optional session-scoped Markdown checkpoint for
	// explicit memory lookup. Resume uses the JSONL marker instead. An empty
	// root disables the mirror, not session compaction or resume.
	MemoryRoot string
}

// LoopEventStream is the stream returned by the loop entry points: it carries
// AgentEvents and yields the messages newly produced during the run.
type LoopEventStream = agentcore.EventStream[agentcore.AgentEvent, []agentcore.AgentMessage]

// agentLoop starts a fresh run. The caller has already appended the initiating
// user message(s) to agentCtx.Messages. It returns immediately with an
// EventStream; a producer goroutine drives the loop and closes the stream when
// the run ends.
func agentLoop(ctx context.Context, agentCtx *agentcore.AgentContext, cfg RunConfig) *LoopEventStream {
	stream := agentcore.NewEventStream[agentcore.AgentEvent, []agentcore.AgentMessage](cfg.EventBuffer)
	go func() {
		// A panic anywhere in the loop must still terminate the stream: the
		// consumer blocks on Events() until Close, so an unrecovered panic
		// would hang the run — and its UI — forever, with no terminal event
		// and nothing for Ctrl+C to cancel. Report it as the run's error
		// instead (DrainStream surfaces it to the driver).
		defer func() {
			if rec := recover(); rec != nil {
				stream.SetError(fmt.Errorf("agent loop panic: %v\n%s", rec, debug.Stack()))
				stream.Close()
			}
		}()
		runLoop(ctx, agentCtx, cfg, stream)
	}()
	return stream
}

// StartRun is the exported entry point for a fresh run, used by out-of-package
// drivers (the interactive REPL, US-022). It is a thin wrapper over agentLoop so
// the loop internals stay unexported while callers outside the package can
// still launch a run and consume its event stream.
func StartRun(ctx context.Context, agentCtx *agentcore.AgentContext, cfg RunConfig) *LoopEventStream {
	return agentLoop(ctx, agentCtx, cfg)
}

// runLoop is the producer: it drives the two-layer loop, emitting events onto
// stream and setting the stream result to the messages produced during the run.
func runLoop(ctx context.Context, agentCtx *agentcore.AgentContext, cfg RunConfig, stream *LoopEventStream) {
	if cfg.SessionID != "" {
		agenttool.ConfigureBrowserSession(agentCtx.Tools, cfg.SessionID)
		if cfg.Batch.Registry != nil {
			agenttool.ConfigureBrowserSession(cfg.Batch.Registry.List(), cfg.SessionID)
		}
	}
	// Wire per-turn system-reminder injection (US-002) onto the TransformContext
	// seam. Reminders are appended to the request-shaped copy only, so they stay
	// ephemeral: never written back to agentCtx.Messages, never persisted, never
	// swept into a compaction summary.
	if !cfg.Reminders.Empty() {
		cfg.TransformContext = cfg.Reminders.wrapTransform(cfg.TransformContext)
	}
	// Adopt the run's todo store as the deterministic unfinished-work signal.
	// Deriving it here (not in one driver) is what makes continuation a loop
	// property: REPL, TUI, headless, SDK and Manager workers all reach this
	// point, and a run whose registry has no todo tool keeps the old behavior.
	if cfg.UnfinishedWork == nil && cfg.Batch.Registry != nil {
		for _, t := range cfg.Batch.Registry.List() {
			if todo, ok := t.(*agenttool.TodoTool); ok && todo.Store != nil {
				store := todo.Store
				// Only work the model declared during THIS run counts. A list
				// left open by an earlier request would otherwise turn every
				// ordinary answer in the session into a continuation loop.
				start := store.Revision()
				cfg.UnfinishedWork = func() bool {
					return store.Revision() > start && agenttool.HasOpenTodos(store.Snapshot())
				}
				break
			}
		}
	}
	// A resumed or caller-built context may predate the redactor. Sanitize it
	// once before the run records its start index; every later append goes
	// through the same helpers below.
	agentCtx.Messages = redactMessages(redact.SeamUserPrompt, agentCtx.Messages)

	// Adopt or create the run's budget state and publish it into the run
	// context: the tools and the budget reminder read it back, so every surface
	// sees the same live figures. The window and rollover capability follow this
	// run's configuration (a /model switch mid-session changes the window).
	budget := cfg.Budget
	if budget == nil {
		budget = contextbudget.New()
	}
	cfg.Budget = budget
	budget.SetWindow(cfg.ContextWindow)
	budget.SetRolloverEnabled(cfg.Compaction.Enabled && cfg.ContextWindow > 0)
	observeBudget(budget, agentCtx)
	ctx = contextbudget.WithState(ctx, budget)
	startIdx := len(agentCtx.Messages)
	var produced agentcore.MessageList
	persistCompaction := cfg.PersistCompaction
	cfg.PersistCompaction = func(before agentcore.MessageList, summary agentcore.CompactionMessage) error {
		if persistCompaction != nil {
			if err := persistCompaction(before, summary); err != nil {
				return err
			}
		}
		// Keep this run's output separate from the model window. Both collapsed
		// and retained new messages count exactly once in agent_end / Result.
		if startIdx < len(before) {
			produced = append(produced, before[startIdx:]...)
		}
		startIdx = summary.KeptCount + 1
		return nil
	}
	// tel accumulates structured telemetry (turn count, per-tool durations,
	// truncation count, compaction count, latest context-utilization ratio) from
	// the events emitted below, surfaced as a TelemetryEvent at run end.
	tel := newTelemetry()
	emit := func(ev agentcore.AgentEvent) error {
		tel.observe(ev)
		if cfg.ObserveEvent != nil {
			cfg.ObserveEvent(ev)
		}
		return stream.Emit(ctx, ev)
	}
	// emitFrom wraps the raw stream.Emit callback handed to streamAssistantResponse
	// and ExecuteToolCalls so telemetry observes those events (message_* and
	// tool_execution_*) too, without changing their signatures.
	emitFrom := func(c context.Context, ev agentcore.AgentEvent) error {
		tel.observe(ev)
		if cfg.ObserveEvent != nil {
			cfg.ObserveEvent(ev)
		}
		return stream.Emit(c, ev)
	}

	// finish emits the telemetry summary then agent_end (unless suppressed by a
	// prior emit error), records the run result, and closes the stream exactly
	// once. Telemetry is emitted first so a consumer sees the run's structured
	// metrics immediately before the terminal event.
	//
	// The final context figure is recorded here so the summary stays accurate
	// even when the run ended before (or between) turn boundaries — an
	// error/abort on the first turn, or a terminating tool batch — where
	// afterTurn never published one. A window-less summary used to make the TUI
	// clear the context gauge it had been showing.
	finish := func() {
		if cfg.ContextWindow > 0 {
			tokens := compaction.EstimateContextTokens(agentCtx.Messages).Tokens
			tel.recordContext(tokens, cfg.ContextWindow)
		}
		_ = emit(tel.summary())
		if startIdx < len(agentCtx.Messages) {
			produced = append(produced, agentCtx.Messages[startIdx:]...)
		}
		_ = emit(agentcore.AgentEndEvent{Messages: produced})
		stream.SetResult(produced)
		stream.Close()
	}

	// checkpoint offers the driver a mid-run persistence point. It runs on this
	// goroutine — the only one that mutates agentCtx.Messages — at boundaries
	// where no append is in flight, so the driver may read the slice directly.
	// compacted marks a call that follows an in-place context rewrite.
	checkpoint := func(compacted bool) {
		if cfg.Checkpoint != nil {
			cfg.Checkpoint(ctx, agentCtx, compacted)
		}
	}

	if err := emit(agentcore.AgentStartEvent{SessionID: cfg.SessionID}); err != nil {
		finish()
		return
	}
	if cfg.compactBeforeFirstTurn {
		maybeAutoCompact(ctx, agentCtx, &cfg, emit, tel)
		observeBudget(cfg.Budget, agentCtx)
	}

	// A stall is usually a model that spent its whole response reasoning. Asking
	// it again at the same (often "max") effort tends to reproduce the same
	// reasoning-only turn, which is exactly the opencode-go / deepseek loop.
	// Lower the effort for the continuation and restore the user's level as soon
	// as the model acts or answers, so this is a recovery step, not a settings
	// change.
	originalThinking := cfg.ThinkingLevel
	stallThinkingLow := false
	lowerThinkingForStall := func() {
		if stallThinkingLow {
			return
		}
		if cfg.ThinkingLevel == "" || cfg.ThinkingLevel == agentcore.ThinkingOff || cfg.ThinkingLevel == agentcore.ThinkingMinimal {
			return
		}
		stallThinkingLow = true
		cfg.ThinkingLevel = agentcore.ThinkingMinimal
	}
	restoreThinking := func() {
		if !stallThinkingLow {
			return
		}
		cfg.ThinkingLevel = originalThinking
		stallThinkingLow = false
	}

	// acted records whether this run ever asked for a tool (local or hosted).
	// nudged makes the first-turn nudge one-shot for the whole run, not one per
	// outer pass, so a second settle ends the run normally.
	acted := false
	nudged := false
	// The list must be newly accepted in this run, not an old resumed list.
	needFirstTodo := false
	if cfg.RequireInitialTodo && cfg.Batch.Registry != nil {
		tool, ok := cfg.Batch.Registry.Get("todo")
		_, needFirstTodo = tool.(*agenttool.TodoTool)
		needFirstTodo = ok && needFirstTodo
	}
	todoGateRefusals := 0

	for { // outer loop: pending / follow-up messages
		// stalls counts consecutive turns that produced nothing the person can
		// act on (no visible text, no tool call, reasoning only). It is the state
		// behind stallContinueMax: a model that ends a turn that way has not
		// finished the work, and the loop asks it to carry on rather than ending
		// the run on a silent turn. It is per pass of the outer loop — each pass
		// begins with new material for the model (a user message, a steering
		// message, or the OnStop guidance), and a fresh nudge deserves a fresh
		// budget — while "consecutive" is measured across the inner loop's turns.
		stalls := 0
		// unfinished counts consecutive settled turns that ended while the model's
		// own todo list still had an open item. It is reset by a turn that makes
		// progress (text plus a tool call) or by anything else resuming the loop.
		unfinished := 0
		for { // inner loop: turns until no tool calls
			if cfg.SyncTools != nil {
				cfg.SyncTools(ctx, agentCtx)
			}
			if err := emit(agentcore.TurnStartEvent{}); err != nil {
				finish()
				return
			}

			lcfg := cfg.LoopConfig
			if needFirstTodo {
				inner := lcfg.TransformContext
				lcfg.TransformContext = func(ctx context.Context, msgs agentcore.MessageList) agentcore.MessageList {
					if inner != nil {
						msgs = inner(ctx, msgs)
					}
					out := append(agentcore.MessageList(nil), msgs...)
					return append(out, agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: agentcore.ContentList{agentcore.NewTextContent(WrapSystemReminder(
						"If this request can be answered without tools, answer directly. Otherwise briefly explain your approach and call todo first, alone; after it succeeds, use the other tools. Ask first if a decision or authorization is needed."))}})
				}
			}
			sid := cfg.SessionID
			if sid == "" && strings.HasPrefix(lcfg.Provider, "opencode") {
				sid = processSessionID()
			}
			lcfg.Extra = provider.WithSessionExtra(lcfg.Extra, sid)
			assistant, err := streamAssistantResponse(ctx, agentCtx, lcfg, emitFrom)
			if err != nil {
				// emit was cancelled mid-stream; end the run.
				finish()
				return
			}
			// The assistant message is finalized and appended (or absent on an
			// early stream failure, where the checkpoint no-ops): persist before
			// the stop-reason switch so the user's prompt and the model's intent
			// — including tool calls that may now run for minutes — survive a
			// crash mid-turn.
			checkpoint(false)

			switch assistant.StopReason {
			case agentcore.StopReasonLength:
				// Truncated by the token cap: fail every tool call so the model
				// resends, then continue feeding back.
				toolResults := failToolCallsFromTruncatedMessage(agentCtx, assistant)
				checkpoint(false)
				if err := emit(agentcore.TurnEndEvent{Message: assistant, ToolResults: toolResults}); err != nil {
					finish()
					return
				}
				if afterTurn(ctx, agentCtx, &cfg, true, emit, tel) {
					finish()
					return
				}
				continue
			case agentcore.StopReasonError, agentcore.StopReasonAborted:
				// Terminal failure: emit the turn end and stop.
				_ = emit(agentcore.TurnEndEvent{Message: assistant})
				finish()
				return
			}

			calls := toAgentToolCalls(assistant.ToolCalls())
			server := serverToolCalls(assistant.ToolCalls())
			// Local calls are not dispatched until a standalone todo call succeeds.
			// Hosted calls have already run at the provider and cannot be gated here.
			if needFirstTodo && len(calls) > 0 && !isInitialTodo(calls) {
				todoGateRefusals++
				results := make([]agentcore.ToolResultMessage, 0, len(calls))
				for _, call := range calls {
					result := agentcore.ToolResultMessage{RoleField: agentcore.RoleToolResult, ToolCallID: call.ID, ToolName: call.Name, IsError: true,
						Content: agentcore.ContentList{agentcore.NewTextContent("Not executed: call todo alone first with a non-empty task list. Then retry this tool. If you can answer without tools, answer directly.")}}
					results = append(results, result)
					agentCtx.Messages = append(agentCtx.Messages, result)
				}
				checkpoint(false)
				if err := emit(agentcore.TurnEndEvent{Message: assistant, ToolResults: results}); err != nil {
					finish()
					return
				}
				if todoGateRefusals >= 2 || afterTurn(ctx, agentCtx, &cfg, true, emit, tel) {
					finish()
					return
				}
				continue
			}
			if len(calls) > 0 || len(server) > 0 {
				acted = true
			}
			if len(calls) == 0 && len(server) == 0 {
				// A turn that produced nothing the person can act on did not answer
				// anything: reasoning alone is not output (HasVisibleOutput), and the
				// shape is a model that spent its whole response thinking and then
				// stopped. The loop used to treat that as a natural end, so the run
				// simply stopped — the person saw the last tool card and nothing
				// else, with no error to explain it. Now the model is asked to carry
				// on, up to stallContinueMax times; after that the run stops with the
				// reason said out loud rather than in silence.
				stall := 0
				if assistant.HasThinking() && !assistant.HasVisibleOutput() && ctx.Err() == nil {
					stalls++
					stall = stalls
					if stalls <= stallContinueMax {
						agentCtx.Messages = append(agentCtx.Messages, stallContinuation())
						checkpoint(false)
						lowerThinkingForStall()
					}
				} else {
					stalls = 0
					restoreThinking()
				}
				// Visible prose and no tool call is normally a finished answer.
				// It is not finished when the model's own todo list still has an
				// open item: "I'll check the config next" is a progress report,
				// not a result. Ask it once more, with a bounded budget so a model
				// that keeps re-declaring incomplete work cannot loop forever.
				carryOn := false
				// A todo declared in this run is stronger evidence than the classifier.
				if stall == 0 && ctx.Err() == nil && cfg.UnfinishedWork != nil && cfg.UnfinishedWork() {
					if unfinished < unfinishedContinueMax {
						unfinished++
						carryOn = true
						agentCtx.Messages = append(agentCtx.Messages, unfinishedWorkContinuation())
						checkpoint(false)
					}
				} else if stall == 0 {
					unfinished = 0
				}
				ev := agentcore.TurnEndEvent{Message: assistant}
				switch {
				case stall > 0:
					// The turn is reported as what it was, with the limit, so every
					// front-end can say whether the run is carrying on by itself
					// (Stalled <= StallLimit) or has stopped (Stalled > StallLimit).
					ev.Stalled, ev.StallLimit = stall, stallContinueMax
				case carryOn:
					ev.Stalled, ev.StallLimit = unfinished, unfinishedContinueMax
				case unfinished > 0:
					// The continuation budget is spent while the plan is still open.
					// Report it as stopped rather than ending silently.
					ev.Stalled, ev.StallLimit = unfinished+1, unfinishedContinueMax
				}
				if err := emit(ev); err != nil {
					finish()
					return
				}
				// hadToolExecution is true for a stall on purpose: the continuation
				// message was just fed back, so this is the same "the model has new
				// material" boundary at which steering messages are pulled.
				if afterTurn(ctx, agentCtx, &cfg, stall > 0 || carryOn, emit, tel) {
					finish()
					return
				}
				if stall > 0 && stall <= stallContinueMax {
					continue // carry on inside this run; the model was asked to finish
				}
				if carryOn {
					continue // the open todo list asked for the next step
				}
				break // exit inner loop → consult follow-up messages
			}
			stalls = 0 // the model acted: whatever it was stuck on, it is not stuck now
			unfinished = 0
			restoreThinking()

			// Inject the run-level emitter into the context so tools (notably the
			// generic task tool) can retrieve it via ProgressEmitterFromContext and
			// surface a dispatched sub-agent's progress up this parent event stream.
			// emitFrom feeds the parent stream and is run-scoped, so a child's
			// SubAgentProgressEvent lands on the right run's stream.
			toolCtx := agentcore.WithProgressEmitter(ctx, emitFrom)
			// Also snapshot the conversation as of this batch so context-sensitive
			// hooks (the risk judge) can grade a call against the user intent and
			// recent history. The snapshot is a slice header; later appends write
			// past the captured length, so the view stays stable.
			toolCtx = agentcore.WithMessageSnapshot(toolCtx, agentCtx.Messages)
			// A task child that inherits the parent's system prompt also needs
			// the project instructions, environment and skill guidance the
			// parent is running under. The snapshot is read-only and never
			// changes after the batch starts.
			toolCtx = agentcore.WithSystemPromptSnapshot(toolCtx, agentCtx.SystemPrompt)
			// Use the model/provider and window active NOW, rather than the task
			// factory's launch-time defaults, without sharing mutable run state.
			toolCtx = withTaskRunConfig(toolCtx, cfg)
			// Refresh the budget figure the tools see so get_context_remaining
			// answers from this batch's context, not the previous turn's.
			observeBudget(cfg.Budget, agentCtx)
			// Hosted calls already ran provider-side: bracket them with
			// display-only start/end events (tool cards without execution,
			// approval, or registry lookup) around the local batch.
			if len(server) > 0 {
				for _, sc := range server {
					if err := emitFrom(ctx, agentcore.ToolExecutionStartEvent{
						ToolCallID: sc.ID, ToolName: sc.Name, Args: sc.Arguments,
					}); err != nil {
						finish()
						return
					}
					if err := emitFrom(ctx, agentcore.ToolExecutionEndEvent{
						ToolCallID: sc.ID, ToolName: sc.Name,
						Result: agentcore.AgentToolResult{
							Content: agentcore.ContentList{
								agentcore.NewTextContent("hosted: " + serverCallSummary(sc)),
							},
						},
					}); err != nil {
						finish()
						return
					}
				}
			}
			// A pure-hosted turn already carries the model's synthesis for the
			// searches it just ran: the Responses call iterates search rounds
			// server-side and returns the concluding text in the same payload.
			// Re-prompting with identical history (no tool results pair with
			// hosted calls) makes the model repeat that summary verbatim, so
			// settle once the text is substantive and only continue for thin
			// preambles still awaiting synthesis.
			if len(calls) == 0 && len(server) > 0 && serverTurnAnswered(assistant) {
				if err := emit(agentcore.TurnEndEvent{Message: assistant}); err != nil {
					finish()
					return
				}
				if afterTurn(ctx, agentCtx, &cfg, true, emit, tel) {
					finish()
					return
				}
				break // exit inner loop → follow-ups / natural end
			}
			// An empty local batch reports vacuous allTerminate=true; guard it
			// so a server-only turn continues the loop instead of finishing.
			var toolResults []agentcore.ToolResultMessage
			allTerminate := false
			if len(calls) > 0 {
				toolResults, allTerminate = agenttool.ExecuteToolCalls(toolCtx, cfg.Batch, calls, emitFrom)
			}
			if needFirstTodo && len(calls) == 1 && calls[0].Name == "todo" && len(toolResults) == 1 && !toolResults[0].IsError {
				if tool, ok := cfg.Batch.Registry.Get("todo"); ok {
					if todo, ok := tool.(*agenttool.TodoTool); ok && todo.Store != nil && len(todo.Store.Snapshot()) > 0 {
						needFirstTodo = false
					}
				}
			}
			if needFirstTodo && len(calls) == 1 && calls[0].Name == "todo" {
				// Invalid or refused todo calls must not create an infinite retry loop.
				todoGateRefusals++
			}
			for i := range toolResults {
				if r := redact.Default(); r != nil {
					if m, ok := r.Message(redact.SeamToolOutput, toolResults[i]).(agentcore.ToolResultMessage); ok {
						toolResults[i] = m
					}
				}
				agentCtx.Messages = append(agentCtx.Messages, toolResults[i])
			}
			// Tool results are in the context: checkpoint so a crash after a long
			// tool batch does not discard its output.
			checkpoint(false)
			if err := emit(agentcore.TurnEndEvent{Message: assistant, ToolResults: toolResults}); err != nil {
				finish()
				return
			}
			if needFirstTodo && todoGateRefusals >= 2 {
				finish()
				return
			}
			if allTerminate {
				// All tools terminated, or a trusted frontend handoff requires
				// the run to settle before it can establish the local session.
				finish()
				return
			}
			if afterTurn(ctx, agentCtx, &cfg, true, emit, tel) {
				finish()
				return
			}
			// Feed the tool results back into the next turn.
		}

		// Inner loop settled: consult follow-up messages.
		if cfg.GetFollowUpMessages != nil {
			if follow := cfg.GetFollowUpMessages(ctx, agentCtx); len(follow) > 0 {
				agentCtx.Messages = append(agentCtx.Messages, redactMessages(redact.SeamUserPrompt, follow)...)
				continue // outer loop with the follow-ups as new input
			}
		}
		// Stop hook: the run is about to end naturally. A hook may block the end
		// and force a continuation, feeding its guidance back as the next input
		// (US-008/009, FR-10). The consecutive-block counter and force-stop limit
		// (FR-12) live in the decorator behind OnStop, so this seam stays simple.
		if cfg.OnStop != nil {
			if dec := cfg.OnStop(ctx, agentCtx); dec != nil && dec.Block {
				if dec.Guidance != "" {
					guidance := dec.Guidance
					if r := redact.Default(); r != nil {
						guidance = r.Text(redact.SeamUserPrompt, "", guidance)
					}
					agentCtx.Messages = append(agentCtx.Messages, agentcore.UserMessage{
						RoleField: agentcore.RoleUser,
						Content:   agentcore.ContentList{agentcore.NewTextContent(guidance)},
					})
				}
				continue // outer loop: keep the run alive
			}
		}
		if cfg.FirstTurnNudge && !nudged && !acted && ctx.Err() == nil && firstTurnPreamble(agentCtx.Messages) {
			nudged = true
			guidance := firstTurnNudgeGuidance()
			if needFirstTodo {
				guidance = agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: agentcore.ContentList{agentcore.NewTextContent(
					"If this request needs tools, briefly explain the approach and call todo first, alone. If a concrete decision or authorization is needed, ask instead; otherwise answer directly if no tools are needed.")}}
			}
			agentCtx.Messages = append(agentCtx.Messages, guidance)
			checkpoint(false)
			continue
		}
		break
	}

	finish()
}

// afterTurn runs the per-turn hooks after a turn_end. When hadToolExecution is
// true it first pulls getSteeringMessages and injects them before the next turn
// (pi per-turn semantics). It then applies prepareNextTurn, runs auto-compaction
// when the context has outgrown its window, and finally consults
// shouldStopAfterTurn, returning true when the run should end.
func afterTurn(ctx context.Context, agentCtx *agentcore.AgentContext, cfg *RunConfig, hadToolExecution bool, emit func(agentcore.AgentEvent) error, tel *telemetry) (stop bool) {
	if hadToolExecution && cfg.GetSteeringMessages != nil {
		if steer := cfg.GetSteeringMessages(ctx); len(steer) > 0 {
			agentCtx.Messages = append(agentCtx.Messages, redactMessages(redact.SeamUserPrompt, steer)...)
		}
	}
	if cfg.PrepareNextTurn != nil {
		if upd := cfg.PrepareNextTurn(ctx, agentCtx); upd != nil {
			applyTurnUpdate(agentCtx, cfg, upd)
		}
	}
	maybeAutoCompact(ctx, agentCtx, cfg, emit, tel)
	// Refresh the budget the next turn's reminder and tools will read; this also
	// reflects a compaction that just shrank the context.
	observeBudget(cfg.Budget, agentCtx)
	if cfg.ContextWindow > 0 {
		tokens := compaction.EstimateContextTokens(agentCtx.Messages).Tokens
		// Publish the mid-run usage figure at every turn boundary so a front-end
		// can refresh its context gauge while a long run is still in flight,
		// rather than waiting for the run-end telemetry summary (parity with
		// Codex's per-sampling-step TokenCount event). Emitted after compaction
		// so it reflects the context the next turn will actually send.
		_ = emit(agentcore.ContextUsageEvent{Tokens: tokens, Window: cfg.ContextWindow})
		// Record the latest context-utilization ratio once the turn has settled
		// (after any compaction), so the telemetry summary reports the current
		// used/window figure. This runs even when auto-compaction is disabled so
		// utilization is still observable whenever the context window is known.
		if tel != nil {
			tel.recordContext(tokens, cfg.ContextWindow)
		}
	}
	if cfg.ShouldStopAfterTurn != nil {
		return cfg.ShouldStopAfterTurn(ctx, agentCtx)
	}
	return false
}

// observeBudget records the conversation's estimated size in the run's budget
// state. It is a cheap O(messages) estimate, refreshed at each turn boundary and
// before each tool batch.
func observeBudget(budget *contextbudget.State, agentCtx *agentcore.AgentContext) {
	if budget == nil {
		return
	}
	budget.Observe(compaction.EstimateContextTokens(agentCtx.Messages).Tokens)
}

// maybeAutoCompact checks whether the context has outgrown its usable window —
// or whether the model asked for a fresh window via new_context — and, if so,
// compacts it in place and emits a CompactionEvent. Compaction is a no-op when
// disabled, when the context window is unknown (<= 0), or when usage is under
// threshold and no rollover was requested. A compaction failure is non-fatal:
// the original context is preserved and a CompactionEvent carrying ErrorMessage
// is emitted so the failure is observable without aborting the run (US-004).
func maybeAutoCompact(ctx context.Context, agentCtx *agentcore.AgentContext, cfg *RunConfig, emit func(agentcore.AgentEvent) error, tel *telemetry) {
	requested := cfg.Budget.TakeRolloverRequest()
	if !cfg.Compaction.Enabled || cfg.ContextWindow <= 0 {
		return
	}
	before := compaction.EstimateContextTokens(agentCtx.Messages).Tokens
	// Record pre-compaction utilization so the ratio reflects the peak that
	// triggered (or nearly triggered) compaction even when the summary is read
	// mid-run. afterTurn overwrites it with the post-settle figure.
	if tel != nil {
		tel.recordContext(before, cfg.ContextWindow)
	}
	if !requested && !compaction.ShouldCompact(before, cfg.ContextWindow, cfg.Compaction) {
		return
	}
	reason := "threshold"
	if requested {
		reason = "requested"
	}
	// Signal the start so a front-end can show an in-progress indicator while the
	// summarization request (an LLM call that blocks the loop) is in flight.
	_ = emit(agentcore.CompactionStartEvent{Reason: reason, TokensBefore: before})
	beforeCount := len(agentCtx.Messages)
	var (
		res      *compaction.CompactionResult
		firstErr error
		attempt  int
		elapsed  time.Duration
	)
	// A summarization request is a provider call, and a transient stream cut or
	// empty completion can make the first one fail. Retry once in place before
	// telling the user compaction failed: the next turn boundary used to be the
	// only retry, which surfaced a scary failure and then a success moments
	// later. Both attempts are logged; only the final outcome reaches the UI.
	for attempt < 2 {
		attempt++
		started := time.Now()
		var err error
		res, err = runCompaction(ctx, agentCtx.Messages, cfg)
		elapsed = time.Since(started)
		if err != nil {
			logCompactionAttempt(cfg, compactionAttemptRecord(cfg, attempt, reason, before, before, 0, beforeCount, elapsed, err))
			if attempt == 1 && shouldRetryCompaction(ctx, err) {
				firstErr = err
				continue
			}
			message := err.Error()
			if firstErr != nil && firstErr.Error() != message {
				message = firstErr.Error() + "; retry: " + message
			}
			_ = emit(agentcore.CompactionEvent{
				Reason:       reason,
				TokensBefore: before,
				TokensAfter:  before,
				KeptCount:    beforeCount,
				ErrorMessage: message,
			})
			return
		}
		if res == nil {
			// Nothing to summarize (cut point left no prefix); leave context as-is.
			rec := compactionAttemptRecord(cfg, attempt, reason, before, before, 0, beforeCount, elapsed, nil)
			rec.Skipped = true
			logCompactionAttempt(cfg, rec)
			return
		}
		break
	}
	rebuilt, err := CommitCompaction(ctx, agentCtx.Messages, res, cfg)
	if err != nil {
		logCompactionAttempt(cfg, compactionAttemptRecord(cfg, attempt, reason, before, before, 0, beforeCount, elapsed, err))
		_ = emit(agentcore.CompactionEvent{
			Reason: reason, TokensBefore: before, TokensAfter: before, KeptCount: beforeCount, ErrorMessage: err.Error(),
		})
		return
	}
	summarized := len(agentCtx.Messages) - (len(rebuilt) - 1)
	agentCtx.Messages = rebuilt
	if cfg.Checkpoint != nil {
		cfg.Checkpoint(ctx, agentCtx, true)
	}
	after := compaction.EstimateContextTokens(rebuilt).Tokens
	logCompactionAttempt(cfg, compactionAttemptRecord(cfg, attempt, reason, before, after, summarized, len(rebuilt)-1, elapsed, nil))
	_ = emit(agentcore.CompactionEvent{
		Reason:          reason,
		TokensBefore:    before,
		TokensAfter:     after,
		SummarizedCount: summarized,
		KeptCount:       len(rebuilt) - 1,
	})
}

// shouldRetryCompaction reports whether a failed auto-compaction attempt is
// worth one immediate retry. A cancelled run is never retried: the user asked to
// stop, and the failure is the cancellation. Everything else is retried once,
// because the summary is a provider call whose failures (stream cut, timeout,
// empty completion) are commonly transient; a deterministic failure simply logs
// two attempts and reports the second one.
func shouldRetryCompaction(ctx context.Context, err error) bool {
	if err == nil || ctx.Err() != nil {
		return false
	}
	return !errors.Is(err, context.Canceled)
}

// compactionAttemptRecord fills the fields shared by the success and failure
// records. Error is nil on success (and on a skipped compaction).
func compactionAttemptRecord(cfg *RunConfig, attempt int, reason string, before, after, summarized, kept int, elapsed time.Duration, err error) CompactionAttempt {
	rec := CompactionAttempt{
		Timestamp:     time.Now().UTC(),
		Attempt:       attempt,
		Reason:        reason,
		SessionID:     cfg.SessionID,
		Model:         cfg.Model,
		Provider:      cfg.Provider,
		ContextWindow: cfg.ContextWindow,
		TokensBefore:  before,
		TokensAfter:   after,
		Summarized:    summarized,
		Kept:          kept,
		DurationMS:    elapsed.Milliseconds(),
	}
	if err != nil {
		rec.Error = err.Error()
	}
	return rec
}

func logCompactionAttempt(cfg *RunConfig, attempt CompactionAttempt) {
	if cfg.CompactionLog != nil {
		cfg.CompactionLog(attempt)
	}
}

// runCompaction invokes compaction.Compact with the loop's summarization config,
// falling back to the primary Stream/Model when the summary-specific fields are
// unset. Compact derives the cut point from the settings and the window they have
// to fit in.
func runCompaction(ctx context.Context, msgs agentcore.MessageList, cfg *RunConfig) (*compaction.CompactionResult, error) {
	stream := cfg.SummaryStream
	if stream == nil {
		stream = cfg.Stream
	}
	model := cfg.SummaryModel
	if model.ID == "" {
		model = provider.Model{Provider: cfg.Provider, ID: cfg.Model, ContextWindow: cfg.ContextWindow}
	}
	// Resolve the API key the same way the primary turn does (dynamic key wins,
	// static APIKey is the fallback) so the summarization stream authenticates
	// against auth-requiring providers instead of failing with "missing API key".
	key := cfg.APIKey
	if cfg.GetAPIKey != nil {
		if dyn := cfg.GetAPIKey(ctx, cfg.Provider); dyn != "" {
			key = dyn
		}
	}
	scfg := provider.StreamConfig{APIKey: key, ThinkingLevel: cfg.ThinkingLevel}
	// Carry the session id exactly as the main turn does (see the turn loop
	// above). opencode's Responses gateway refuses a request without
	// x-opencode-session with 400 MissingSessionID — it cannot route the call
	// efficiently — so a compaction that omitted it failed on every attempt,
	// and only compaction did: the main turn, the reviewer and the sub-agent
	// paths all pass it.
	sid := cfg.SessionID
	if sid == "" && strings.HasPrefix(cfg.Provider, "opencode") {
		sid = processSessionID()
	}
	scfg.Extra = provider.WithSessionExtra(scfg.Extra, sid)
	return compaction.CompactContext(ctx, stream, model, msgs, cfg.Compaction, cfg.ContextWindow, scfg)
}

// CommitCompaction is shared by automatic and manual compaction. It returns a
// new window only after the transcript marker has been persisted. The scoped
// Markdown checkpoint is a best-effort memory artifact, not a resume source.
func CommitCompaction(ctx context.Context, msgs agentcore.MessageList, res *compaction.CompactionResult, cfg *RunConfig) (agentcore.MessageList, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if res == nil || res.FirstKeptIndex <= 0 || res.FirstKeptIndex >= len(msgs) || res.KeptCount != len(msgs)-res.FirstKeptIndex {
		return nil, fmt.Errorf("compaction: invalid retained tail")
	}
	rebuilt := res.RebuildContext(msgs, nowMillis())
	if cfg.PersistCompaction != nil {
		if err := cfg.PersistCompaction(msgs, rebuilt[0].(agentcore.CompactionMessage)); err != nil {
			return nil, fmt.Errorf("persist compaction: %w", err)
		}
	}
	writeCompactionCheckpoint(ctx, msgs, res, cfg)
	return rebuilt, nil
}

// redactMessages applies the process redactor to a message list. A nil
// redactor (tests, redaction off) returns the list unchanged.
func redactMessages(seam redact.Seam, msgs agentcore.MessageList) agentcore.MessageList {
	if r := redact.Default(); r != nil {
		return r.Messages(seam, msgs)
	}
	return msgs
}

// writeCompactionCheckpoint persists the just-produced compaction summary as a
// session-scoped note for explicit memory lookup and /memory diagnostics. Resume
// uses the JSONL marker instead. This is a no-op unless persistence is wired
// (MemoryRoot and SessionID both set) — which is how memory.enabled=false keeps
// the whole subsystem inert. It reuses res.Summary (no extra summarization call)
// via BuildCheckpoint, tagging the checkpoint with the compaction cut point as
// its watermark. All failures are non-fatal: they are logged to stderr and the
// run continues on the compacted context (WriteCheckpoint's log-and-continue
// contract).
func writeCompactionCheckpoint(ctx context.Context, msgs agentcore.MessageList, res *compaction.CompactionResult, cfg *RunConfig) {
	if cfg.MemoryRoot == "" || cfg.SessionID == "" || res == nil {
		return
	}
	watermark := res.FirstKeptIndex
	if watermark < 0 {
		watermark = 0
	}
	if watermark > len(msgs) {
		watermark = len(msgs)
	}
	// summarize returns the summary the compaction already computed, so
	// BuildCheckpoint records an honest CoveredMessages count without a second
	// LLM round-trip.
	summarize := func(context.Context, []agentcore.Message) (string, error) {
		return res.Summary, nil
	}
	cp, err := BuildCheckpoint(ctx, msgs[:watermark], watermark, time.Now(), summarize)
	if err != nil {
		fmt.Fprintf(os.Stderr, "golder: checkpoint: build for session %s: %v\n", cfg.SessionID, err)
		return
	}
	if err := WriteCheckpoint(cfg.SessionID, cfg.MemoryRoot, cp); err != nil {
		fmt.Fprintf(os.Stderr, "golder: checkpoint: write for session %s: %v\n", cfg.SessionID, err)
	}
}

// applyTurnUpdate applies a non-nil TurnUpdate to the mutable loop state: any
// set field replaces the current context / config value for the next turn.
func applyTurnUpdate(agentCtx *agentcore.AgentContext, cfg *RunConfig, upd *TurnUpdate) {
	if upd.Messages != nil {
		agentCtx.Messages = redactMessages(redact.SeamUserPrompt, *upd.Messages)
	}
	if upd.SystemPrompt != nil {
		systemPrompt := *upd.SystemPrompt
		if r := redact.Default(); r != nil {
			systemPrompt = r.Text(redact.SeamSession, "", systemPrompt)
		}
		agentCtx.SystemPrompt = systemPrompt
	}
	if upd.Tools != nil {
		agentCtx.Tools = *upd.Tools
	}
	if upd.Model != nil {
		cfg.Model = *upd.Model
	}
	if upd.ThinkingLevel != nil {
		cfg.ThinkingLevel = *upd.ThinkingLevel
	}
}

// failToolCallsFromTruncatedMessage produces an error tool-result message for
// stallContinueMax is how many times the loop asks a stalled model to carry on
// before it stops the run. Two: the first continuation recovers the common shape
// — a model that spent its whole response reasoning and then ended the turn — and
// a second stall in a row says the model is not going to finish this turn, which
// a third nudge would not change (the same reasoning as the provider's
// empty-completion retry budget, and as streamResumeMax for a cut stream).
const stallContinueMax = 2

// unfinishedContinueMax bounds how many times a settled turn may be sent back
// solely because the model's todo list still lists open work. Two matches the
// stall budget: the first continuation recovers the common "narrated the next
// step instead of taking it" shape, and a second identical settle says another
// nudge would not change the outcome.
const unfinishedContinueMax = 2

// firstTurnPreambleMaxRunes bounds what counts as a preamble rather than an
// answer. A real answer to a real request is normally longer than a couple of
// sentences; "I'll inspect the config next" is not. The limit is deliberately
// generous so a terse but complete reply ("Done — tests pass.") is still nudged
// at most once, which is harmless, while a full answer is left alone.
const firstTurnPreambleMaxRunes = 200

// firstTurnPreamble reports whether the run's last assistant turn looks like a
// preamble to work rather than its result: short, non-empty, not a question
// back to the person, and phrased as an intention to act. A question means the
// model is waiting on a decision only the user can make, which must never be
// second-guessed. The intention marker is what keeps an ordinary short answer
// ("Yes, that works", "Done — tests pass") from buying an extra turn: only a
// "I'll now..." / "接下来..." sentence is a preamble.
func firstTurnPreamble(msgs agentcore.MessageList) bool {
	last := agentcore.LastAssistantOf(msgs)
	if last == nil {
		return false
	}
	text := strings.TrimSpace(agentcore.ContentToText(last.Content))
	if text == "" {
		return false
	}
	if strings.HasSuffix(text, "?") || strings.HasSuffix(text, "？") {
		return false
	}
	if len([]rune(text)) >= firstTurnPreambleMaxRunes {
		return false
	}
	return hasIntentMarker(text)
}

// intentMarkers are the phrasings that announce an action instead of reporting
// one. Matched case-insensitively over the whole short answer.
var intentMarkers = []string{
	"i'll ", "i will ", "i'm going to ", "i am going to ", "let me ",
	"next, i", "next i", "now i'll", "now i will",
	"接下来", "下一步", "我将", "我会", "让我", "先看一下", "先检查",
}

func hasIntentMarker(text string) bool {
	lower := strings.ToLower(text)
	for _, marker := range intentMarkers {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	return false
}

// firstTurnNudgeGuidance is the one-shot continuation fed back when a run
// settles without ever calling a tool. It offers both honest exits — act now,
// or say plainly that the answer is complete — so it cannot trap a run whose
// answer really was final.
func firstTurnNudgeGuidance() agentcore.UserMessage {
	return agentcore.UserMessage{
		RoleField: agentcore.RoleUser,
		Content: agentcore.ContentList{agentcore.NewTextContent(
			"This run has not used a single tool. If the request needs any work — one read, search, " +
				"edit or command — do it now instead of describing it: call the next tool. Do not " +
				"restate the plan. If the answer above is already complete, say so in one line and " +
				"stop. If you are waiting on a decision only the user can make, state the question " +
				"plainly and stop.")},
	}
}

// unfinishedWorkContinuation is fed back when a tool-free turn ended with open
// todo items. It names the actual mistake (stopping after a progress report)
// because the model's own view of the turn looks complete.
func unfinishedWorkContinuation() agentcore.UserMessage {
	return agentcore.UserMessage{
		RoleField: agentcore.RoleUser,
		Content: agentcore.ContentList{agentcore.NewTextContent(
			"Your todo list still has unfinished items, so this task is not complete. Do not stop after " +
				"describing the next step. Call the next tool now and continue working until every item is " +
				"completed. Mark each item completed as you finish it. Only stop to ask the user when a real " +
				"either/or decision needs their answer, or to report a concrete blocker.")},
	}
}

// stallContinuation is the message the loop feeds back when a turn produced only
// reasoning. It says what was wrong with the previous turn, because the model
// cannot see that its reasoning never became an answer — from its side the work
// looked finished.
func stallContinuation() agentcore.UserMessage {
	return agentcore.UserMessage{
		RoleField: agentcore.RoleUser,
		Content: agentcore.ContentList{agentcore.NewTextContent(
			"Continue the current task. Your previous turn contained only reasoning — no answer and no " +
				"tool call — so nothing reached the user. Do not restate the plan or re-read anything you " +
				"already read. Use the latest tool result and either answer now or make the single next " +
				"tool call. If something blocks you, name it and stop.")},
	}
}

// failToolCallsFromTruncatedMessage produces an error tool-result message for
// every tool call in a truncated (stopReason=length) assistant message, telling
// the model the response was cut off and to resend. The results are appended to
// the context and returned. Mirrors pi's failToolCallsFromTruncatedMessage.
func failToolCallsFromTruncatedMessage(agentCtx *agentcore.AgentContext, assistant agentcore.AssistantMessage) []agentcore.ToolResultMessage {
	calls := assistant.ToolCalls()
	if len(calls) == 0 {
		return nil
	}
	results := make([]agentcore.ToolResultMessage, 0, len(calls))
	for _, c := range calls {
		results = append(results, agentcore.ToolResultMessage{
			RoleField:  agentcore.RoleToolResult,
			ToolCallID: c.ID,
			ToolName:   c.Name,
			Content: agentcore.ContentList{agentcore.NewTextContent(
				"The previous response was truncated because it hit the output token limit, " +
					"so this tool call was not executed. Please send a shorter response and retry.")},
			IsError: true,
		})
	}
	for _, r := range results {
		agentCtx.Messages = append(agentCtx.Messages, r)
	}
	return results
}

// isInitialTodo refuses an empty list or a mixed batch before dispatch. A real
// todo still goes through the normal tool validation and authorization path.
func isInitialTodo(calls []agentcore.AgentToolCall) bool {
	if len(calls) != 1 || calls[0].Name != "todo" {
		return false
	}
	var args struct {
		Todos []json.RawMessage `json:"todos"`
	}
	return json.Unmarshal(calls[0].Arguments, &args) == nil && len(args.Todos) > 0
}

// toAgentToolCalls converts the assistant message's ToolCallContent blocks into
// the loop-level AgentToolCall view executeToolCalls consumes. Server-executed
// calls are filtered out: the provider already ran them, so sending them to the
// local registry would only produce "unknown tool" failures.
func toAgentToolCalls(blocks []agentcore.ToolCallContent) []agentcore.AgentToolCall {
	calls := make([]agentcore.AgentToolCall, 0, len(blocks))
	for _, b := range blocks {
		if b.IsServer() {
			continue
		}
		calls = append(calls, agentcore.AgentToolCall{ID: b.ID, Name: b.Name, Arguments: b.Arguments})
	}
	return calls
}

// serverToolCalls returns the provider-executed calls of a message for
// display-only eventing (tool cards without execution).
func serverToolCalls(blocks []agentcore.ToolCallContent) []agentcore.ToolCallContent {
	var out []agentcore.ToolCallContent
	for _, b := range blocks {
		if b.IsServer() {
			out = append(out, b)
		}
	}
	return out
}

// serverAnsweredRunes is the text size above which a pure-hosted turn counts
// as already synthesized: a thin preamble (tens of runes) still needs the
// follow-up turn to produce the answer, while a full summary (hundreds of
// runes) repeated next turn would read as a duplicate.
const serverAnsweredRunes = 200

// serverTurnAnswered reports whether a pure-hosted assistant turn already
// carries substantive text. Rune-counted so CJK summaries are measured fairly.
func serverTurnAnswered(msg agentcore.AssistantMessage) bool {
	return len([]rune(agentcore.ContentToText(msg.Content))) >= serverAnsweredRunes
}

// serverCallSummary renders one line describing a hosted call for its display
// card (e.g. the web_search query). Arguments decode best-effort; undecodable
// args fall back to the bare tool name.
func serverCallSummary(c agentcore.ToolCallContent) string {
	var args map[string]any
	if len(c.Arguments) > 0 {
		_ = json.Unmarshal(c.Arguments, &args)
	}
	if q, _ := args["query"].(string); strings.TrimSpace(q) != "" {
		return c.Name + "(" + strings.TrimSpace(q) + ")"
	}
	return c.Name
}
