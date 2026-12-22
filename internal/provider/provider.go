// This file defines the provider streaming abstraction (US-003/US-007 base):
// the StreamFn contract, the per-delta AssistantMessageEvent set, and the
// AssistantMessageEventStream (a specialization of EventStream) that a provider
// pushes deltas onto while yielding a final AssistantMessage.
//
// Contract (FR-13): a StreamFn never expresses a request failure by returning
// an error. Runtime failures are encoded as an error event plus a terminal
// assistant message (stopReason=error/aborted + errorMessage). The returned
// error is reserved for the earliest "could not even build the stream" case.
package provider

import (
	"context"
	"time"

	"github.com/getan/golder/internal/agentcore"
)

// AssistantMessageEvent is the sealed interface for provider stream deltas. The
// loop dispatches on EventKind; the raw event is also surfaced to consumers via
// MessageUpdateEvent.AssistantMessageEvent.
type AssistantMessageEvent interface {
	isAssistantMessageEvent()
	// EventKind returns the delta discriminant.
	EventKind() string
}

// AssistantMessageEvent kinds.
const (
	StreamEventStart    = "start"
	StreamEventText     = "text"
	StreamEventThinking = "thinking"
	StreamEventToolCall = "toolcall"
	StreamEventDone     = "done"
	StreamEventError    = "error"
	StreamEventNotice   = "notice"
)

// StreamStartEvent carries the initial (usually empty) partial message.
type StreamStartEvent struct{ Partial agentcore.AssistantMessage }

// StreamTextEvent carries the partial message after a text delta.
type StreamTextEvent struct{ Partial agentcore.AssistantMessage }

// StreamThinkingEvent carries the partial after a thinking delta.
type StreamThinkingEvent struct{ Partial agentcore.AssistantMessage }

// StreamToolCallEvent carries the partial after a tool-call delta.
type StreamToolCallEvent struct{ Partial agentcore.AssistantMessage }

// StreamDoneEvent is the terminal success event; Message is the final response.
type StreamDoneEvent struct{ Message agentcore.AssistantMessage }

// StreamErrorEvent is the terminal failure event; Message carries the terminal
// assistant message (stopReason=error/aborted + errorMessage).
type StreamErrorEvent struct {
	Message agentcore.AssistantMessage
	Err     error
}

// StreamNoticeEvent is a non-terminal progress note from the provider layer —
// something the user should see while the run continues, without becoming part
// of the assistant message. Today it carries the cut-stream retry: which
// provider was cut, why, and that a second attempt is starting. It is emitted
// by the retry wrapper itself (streamretry.go), not by a driver.
type StreamNoticeEvent struct {
	// Kind is the notice family; StreamNoticeRetry is the only one today.
	Kind string
	// Provider names the gateway whose stream was cut.
	Provider string
	// Reason is the cut kind: "idle", "stall", "truncated", or "silent".
	Reason string
	// Window is the watchdog window that expired, for idle/stall; zero
	// otherwise.
	Window time.Duration
	// Attempt is the 1-based retry about to start, and MaxAttempts the budget it
	// is counting against; both are zero for notices that are not a retry.
	Attempt     int
	MaxAttempts int
	// Detail carries the watchdog's evidence ("12 keep-alives, last line: comment"),
	// so a front-end can show why the wait is happening without opening the log.
	Detail string
}

// StreamNoticeRetry is the notice kind for a stream that is being re-issued.
const StreamNoticeRetry = "retry"

func (StreamStartEvent) isAssistantMessageEvent()    {}
func (StreamTextEvent) isAssistantMessageEvent()     {}
func (StreamThinkingEvent) isAssistantMessageEvent() {}
func (StreamToolCallEvent) isAssistantMessageEvent() {}
func (StreamDoneEvent) isAssistantMessageEvent()     {}
func (StreamErrorEvent) isAssistantMessageEvent()    {}
func (StreamNoticeEvent) isAssistantMessageEvent()   {}

func (StreamStartEvent) EventKind() string    { return StreamEventStart }
func (StreamTextEvent) EventKind() string     { return StreamEventText }
func (StreamThinkingEvent) EventKind() string { return StreamEventThinking }
func (StreamToolCallEvent) EventKind() string { return StreamEventToolCall }
func (StreamDoneEvent) EventKind() string     { return StreamEventDone }
func (StreamErrorEvent) EventKind() string    { return StreamEventError }
func (StreamNoticeEvent) EventKind() string   { return StreamEventNotice }

// AssistantMessageEventStream is the provider-level stream: deltas of type
// AssistantMessageEvent with a final AssistantMessage result. isComplete fires
// on done/error; extractResult takes the terminal event's message.
type AssistantMessageEventStream = agentcore.EventStream[AssistantMessageEvent, agentcore.AssistantMessage]

// NewAssistantMessageEventStream builds a provider stream wired with the
// done/error completion callbacks.
func NewAssistantMessageEventStream(buffer int) *AssistantMessageEventStream {
	s := agentcore.NewEventStream[AssistantMessageEvent, agentcore.AssistantMessage](buffer)
	s.IsComplete = func(e AssistantMessageEvent) bool {
		k := e.EventKind()
		return k == StreamEventDone || k == StreamEventError
	}
	s.ExtractResult = func(e AssistantMessageEvent) agentcore.AssistantMessage {
		switch ev := e.(type) {
		case StreamDoneEvent:
			return ev.Message
		case StreamErrorEvent:
			return ev.Message
		default:
			return agentcore.AssistantMessage{}
		}
	}
	return s
}

// LlmContext is the shaped request handed to a StreamFn: the system prompt, the
// LLM-bound messages (UI-only messages already filtered), and the tools.
type LlmContext struct {
	SystemPrompt string
	// SystemPromptStatic and SystemPromptDynamic are an optional split of
	// SystemPrompt. SystemPrompt always carries the complete text; providers
	// that support prefix caching may send the two parts as ordered blocks.
	SystemPromptStatic  string
	SystemPromptDynamic string
	Messages            agentcore.MessageList
	Tools               []agentcore.AgentTool
}

// StreamTimeouts overrides the stream watchdog windows for one request. Zero
// fields keep the process environment/default windows. Request overrides take
// precedence over the environment; they exist for unusually large requests such
// as a compaction summary, whose cold prefill can legitimately be much slower
// than an ordinary turn without any connection problem.
type StreamTimeouts struct {
	// Idle bounds silence on the wire. Any bytes, keep-alive comments included,
	// reset it; it is not a limit on how long a model may think.
	Idle time.Duration
	// FirstContent bounds the wait from request start until the model produces
	// real output (not just lifecycle frames or keep-alives).
	FirstContent time.Duration
	// ContentStall bounds a pause after real output has started. Text, thinking
	// and tool-call deltas count as progress; keep-alives and lifecycle frames
	// do not.
	ContentStall time.Duration
}

// StreamConfig carries per-request settings for a StreamFn.
type StreamConfig struct {
	APIKey        string
	ThinkingLevel agentcore.ThinkingLevel
	// Extra holds provider-specific options; opaque to the loop.
	Extra map[string]any
	// Timeouts overrides watchdog budgets for this request. Zero fields use the
	// process defaults (and GOLDER_STREAM_* overrides).
	Timeouts StreamTimeouts
}

// StreamFn produces a provider stream for a model + shaped context. Per the
// contract it returns an error only for early "cannot build the stream"
// failures; all runtime failures ride the returned stream as error events.
type StreamFn func(ctx context.Context, model string, llm LlmContext, cfg StreamConfig) (*AssistantMessageEventStream, error)
