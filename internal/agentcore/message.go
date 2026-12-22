package agentcore

import (
	"crypto/rand"
	"encoding/json"
	"fmt"
)

// Message roles, matching pi's wire format.
const (
	RoleUser       = "user"
	RoleAssistant  = "assistant"
	RoleToolResult = "toolResult"
	// RoleCompaction marks a compaction checkpoint persisted inline in the
	// message list: it replaces the history summarized before it (pi's
	// "compactionSummary"). It is not sent to the model verbatim; the LLM
	// conversion turns it into a user text block.
	RoleCompaction = "compaction"
)

// Message is the sealed interface implemented by the three message roles.
// AgentMessage (the loop's message abstraction) is simply Message: custom
// message kinds implement the same interface and convertToLlm filters out any
// that are not LLM-bound. This deliberately replaces pi's declaration merging,
// which has no Go equivalent.
type Message interface {
	isMessage()
	// Role returns the discriminant ("user" | "assistant" | "toolResult").
	Role() string
}

// AgentMessage is the loop-level message type. It is the same as Message; the
// alias documents intent at call sites that deal with the loop rather than raw
// LLM messages.
type AgentMessage = Message

// Usage reports token accounting for an assistant response.
type Usage struct {
	InputTokens  int `json:"inputTokens"`
	OutputTokens int `json:"outputTokens"`
	// CacheReadTokens / CacheWriteTokens are prompt-cache accounting from
	// Anthropic-wire providers, whose input_tokens counts only the uncached
	// remainder. OpenAI-wire providers fold cache hits into InputTokens, so
	// their decoders leave these zero; context accounting adds them on top.
	CacheReadTokens  int `json:"cacheReadTokens,omitempty"`
	CacheWriteTokens int `json:"cacheWriteTokens,omitempty"`
	// IncludedCacheTokens is the cached subset of InputTokens on inclusive
	// wires. Never add it to the context budget. CacheReported distinguishes
	// an explicit zero from a gateway which omitted the metric.
	IncludedCacheTokens int  `json:"includedCacheTokens,omitempty"`
	CacheReported       bool `json:"cacheReported,omitempty"`
}

// UserMessage is input from the user. Content is restricted at construction to
// text/image blocks (runtime constraint, not a separate interface).
type UserMessage struct {
	RoleField string      `json:"role"`
	Content   ContentList `json:"content"`
	Timestamp int64       `json:"timestamp"`
	// InputID identifies an actual frontend submission, not a synthetic user-role
	// message. It survives session replay and does not go on the provider wire.
	InputID string           `json:"inputId,omitempty"`
	Skill   *SkillInvocation `json:"skill,omitempty"`
	// Synthetic marks a user-role message injected by the runtime (early-stop
	// continuations, reminders, goal follow-ups) instead of typed by the person.
	// Transcript replay hides these so a resumed session shows only real user
	// turns.
	Synthetic bool `json:"synthetic,omitempty"`
}

// NewUserInput marks text or images submitted by a person to a durable session.
func NewUserInput(content ContentList) UserMessage {
	return UserMessage{RoleField: RoleUser, Content: content, InputID: rand.Text()}
}

func (UserMessage) isMessage()     {}
func (m UserMessage) Role() string { return RoleUser }

// AssistantMessage is a model response. Content may hold text/thinking/toolCall
// blocks. StopReason follows pi's set (end_turn/tool_use/length/error/aborted).
type AssistantMessage struct {
	RoleField    string      `json:"role"`
	Content      ContentList `json:"content"`
	API          string      `json:"api,omitempty"`
	Provider     string      `json:"provider,omitempty"`
	Model        string      `json:"model,omitempty"`
	Usage        *Usage      `json:"usage,omitempty"`
	StopReason   string      `json:"stopReason,omitempty"`
	ErrorMessage string      `json:"errorMessage,omitempty"`
	Timestamp    int64       `json:"timestamp"`

	// Optional diagnostics, kept for cross-provider replay/observability.
	ResponseModel string `json:"responseModel,omitempty"`
	ResponseID    string `json:"responseId,omitempty"`
	// ReasoningItems preserves the provider's opaque Responses reasoning items
	// for a stateless continuation. OpenCode Go/DeepSeek requires its original
	// reasoning/thinking before replayed function calls; the UI's ThinkingContent is
	// NOT a replacement for this protocol data. Only the Responses driver reads
	// these items, and only when replaying to the same provider and requested
	// model (the gateway's ResponseModel diagnostic may be a different alias).
	ReasoningItems []json.RawMessage `json:"reasoningItems,omitempty"`

	// Completed-turn footer metadata. These describe the run the assistant
	// message ended, not the model response itself; session replay uses them to
	// restore the "Worked for ..." footer after resume. Zero values mean an older
	// session (or a run that did not produce a footer).
	TurnDurationMS  int64 `json:"turnDurationMs,omitempty"`
	TurnHadWork     bool  `json:"turnHadWork,omitempty"`
	TurnCompletedAt int64 `json:"turnCompletedAt,omitempty"`
	// TurnStats is the completed run's normalized token, cache, throughput and
	// cost accounting. It lets a resumed transcript restore the end-of-run
	// summary footer; nil marks an older session or an incomplete run.
	TurnStats *TurnStats `json:"turnStats,omitempty"`
}

// TurnStats is the completed-run accounting attached to the final assistant
// message. Token counts are normalized across provider cache conventions:
// InputTokens includes cache reads and writes, with cached components broken out
// separately. GenerationMS is the summed model-response time (not tool time)
// used to derive tokens per second.
type TurnStats struct {
	DurationMS          int64   `json:"durationMs,omitempty"`
	GenerationMS        int64   `json:"generationMs,omitempty"`
	InputTokens         int     `json:"inputTokens,omitempty"`
	UncachedInputTokens int     `json:"uncachedInputTokens,omitempty"`
	OutputTokens        int     `json:"outputTokens,omitempty"`
	CacheReadTokens     int     `json:"cacheReadTokens,omitempty"`
	CacheWriteTokens    int     `json:"cacheWriteTokens,omitempty"`
	CacheReported       bool    `json:"cacheReported,omitempty"`
	CostUSD             float64 `json:"costUsd,omitempty"`
	CostKnown           bool    `json:"costKnown,omitempty"`
}

func (AssistantMessage) isMessage()     {}
func (m AssistantMessage) Role() string { return RoleAssistant }

// ToolCalls returns the tool call blocks in this assistant message, in order.
func (m AssistantMessage) ToolCalls() []ToolCallContent {
	var calls []ToolCallContent
	for _, c := range m.Content {
		if tc, ok := c.(ToolCallContent); ok {
			calls = append(calls, tc)
		}
	}
	return calls
}

// ToolResultMessage carries the outcome of executing a single tool call.
// Content is restricted to text/image blocks at construction.
type ToolResultMessage struct {
	RoleField  string      `json:"role"`
	ToolCallID string      `json:"toolCallId"`
	ToolName   string      `json:"toolName"`
	Content    ContentList `json:"content"`
	Details    any         `json:"details,omitempty"`
	IsError    bool        `json:"isError"`
	Timestamp  int64       `json:"timestamp"`
}

func (ToolResultMessage) isMessage()     {}
func (m ToolResultMessage) Role() string { return RoleToolResult }

// CompactionMessage is a summarization checkpoint persisted inline in the
// message list. It stands in for the history compacted before it: Summary is
// the structured checkpoint text and TokensBefore records the estimated context
// size at compaction time (for observability). Details optionally holds the
// file operations extracted from the compacted range. Mirrors pi's
// CompactionSummaryMessage + CompactionEntry.
type CompactionMessage struct {
	RoleField    string `json:"role"`
	Summary      string `json:"summary"`
	TokensBefore int    `json:"tokensBefore,omitempty"`
	// KeptCount is how many messages were retained verbatim after this
	// checkpoint when it was written. Token accounting uses it to know that the
	// usage readings carried by those messages described the pre-compaction
	// request (the summarized prefix plus the tail) and must not be read back as
	// the current context size. 0 (older sessions) means "unknown".
	KeptCount int `json:"keptCount,omitempty"`
	// Details is opaque at this layer (the compaction package owns its shape);
	// kept as raw JSON so agentcore stays free of a compaction dependency.
	Details   json.RawMessage `json:"details,omitempty"`
	Timestamp int64           `json:"timestamp"`
}

func (CompactionMessage) isMessage()     {}
func (m CompactionMessage) Role() string { return RoleCompaction }

// compactionSummaryPrefix / compactionSummarySuffix wrap a compaction summary
// when it is rendered into an LLM user message, matching pi's
// COMPACTION_SUMMARY_PREFIX / COMPACTION_SUMMARY_SUFFIX.
const (
	compactionSummaryPrefix = "The conversation history before this point was compacted into the following summary:\n\n<summary>\n"
	compactionSummarySuffix = "\n</summary>"
)

// AsUserMessage renders a compaction checkpoint as the user text message that
// stands in for the compacted history when building the LLM request. The
// provider encoders call this so a persisted compaction line replays as
// context rather than being dropped.
func (m CompactionMessage) AsUserMessage() UserMessage {
	return UserMessage{
		RoleField: RoleUser,
		Content:   ContentList{NewTextContent(compactionSummaryPrefix + m.Summary + compactionSummarySuffix)},
		Timestamp: m.Timestamp,
	}
}

// StopReason values, matching pi.
const (
	StopReasonEndTurn = "end_turn"
	StopReasonToolUse = "tool_use"
	StopReasonLength  = "length"
	StopReasonError   = "error"
	StopReasonAborted = "aborted"
)

// MessageList is a slice of Message with discriminated JSON (un)marshalling,
// dispatching on the "role" field. Used by AgentContext and session persistence.
type MessageList []Message

// UnmarshalJSON decodes a JSON array of messages, dispatching each element on
// its "role" discriminant.
func (ml *MessageList) UnmarshalJSON(data []byte) error {
	var raws []json.RawMessage
	if err := json.Unmarshal(data, &raws); err != nil {
		return err
	}
	out := make(MessageList, 0, len(raws))
	for i, raw := range raws {
		m, err := decodeMessage(raw)
		if err != nil {
			return fmt.Errorf("message[%d]: %w", i, err)
		}
		out = append(out, m)
	}
	*ml = out
	return nil
}

// decodeMessage peeks at the "role" field and decodes into the matching
// concrete message struct.
func decodeMessage(raw json.RawMessage) (Message, error) {
	var probe struct {
		Role string `json:"role"`
	}
	if err := json.Unmarshal(raw, &probe); err != nil {
		return nil, fmt.Errorf("peek role: %w", err)
	}
	switch probe.Role {
	case RoleUser:
		var m UserMessage
		if err := json.Unmarshal(raw, &m); err != nil {
			return nil, err
		}
		return m, nil
	case RoleAssistant:
		var m AssistantMessage
		if err := json.Unmarshal(raw, &m); err != nil {
			return nil, err
		}
		return m, nil
	case RoleToolResult:
		var m ToolResultMessage
		if err := json.Unmarshal(raw, &m); err != nil {
			return nil, err
		}
		return m, nil
	case RoleCompaction:
		var m CompactionMessage
		if err := json.Unmarshal(raw, &m); err != nil {
			return nil, err
		}
		return m, nil
	case "":
		return nil, fmt.Errorf("missing role discriminant")
	default:
		return nil, fmt.Errorf("unknown role %q", probe.Role)
	}
}
