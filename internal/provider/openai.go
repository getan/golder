// This file implements the OpenAI-compatible streaming decoder (US-009): a
// stateful Decoder (see transport.go) for the OpenAI Chat Completions SSE
// stream, which is also the wire format spoken by most third-party gateways
// (OpenRouter, Groq, together, local servers, …). Selecting the base URL is a
// transport concern (NewRequest builds the *http.Request), so this decoder is
// base-URL agnostic and reused across every OpenAI-compatible provider.
//
// OpenAI streams a sequence of chat.completion.chunk objects:
//
//	{"choices":[{"delta":{"role":"assistant"}}]}                 → first chunk
//	{"choices":[{"delta":{"content":"Hel"}}]}                    → text delta
//	{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_1",
//	    "function":{"name":"f","arguments":"{\"a\":"}}}]}]}       → tool-call delta
//	{"choices":[{"finish_reason":"tool_calls"}]}                 → stop reason
//	{"usage":{"prompt_tokens":10,"completion_tokens":5}}         → final usage
//	[DONE]                                                        → transport-level
//
// Per the dual failure model (FR-13) the decoder never panics: malformed
// payloads surface as a returned error which the transport turns into a
// terminal StreamErrorEvent.
package provider

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/getan/golder/internal/agentcore"
)

// openaiToolCall accumulates one streamed tool call, keyed by its delta index.
// id/name arrive once (usually in the first fragment); arguments accumulate.
type openaiToolCall struct {
	id   string
	name string
	args strings.Builder
}

// OpenAIDecoder is the stateful SSE decoder for the OpenAI Chat Completions API
// and compatible gateways. It implements the transport Decoder interface and is
// not safe for concurrent use — the transport drives it from one goroutine.
type OpenAIDecoder struct {
	text      strings.Builder
	thinking  strings.Builder // reasoning_content / reasoning stream (if any)
	toolCalls map[int]*openaiToolCall
	toolOrder []int // tool-call indices in first-seen order

	responseID    string
	responseModel string
	legacyCallID  string
	inputTokens   int
	outputTokens  int
	cachedTokens  *int
	stopReason    string // mapped golder stop reason (empty until finish_reason)
	done          bool
}

// NewOpenAIDecoder builds a fresh decoder for one streamed response.
func NewOpenAIDecoder() *OpenAIDecoder {
	return &OpenAIDecoder{toolCalls: make(map[int]*openaiToolCall)}
}

// Terminal reports whether the response's own end marker has been decoded: a
// chunk carrying finish_reason. A transport error after that point lost HTTP
// framing, not answer content, so the transport finishes the stream normally.
func (d *OpenAIDecoder) Terminal() bool { return d.done || d.stopReason != "" }

// DoneOnMarker reports that [DONE] ends the Chat wire. The SSE reader consumes
// the marker before Decode, so the transport asks the decoder whether to end the
// stream there instead of waiting for the server to close.
func (d *OpenAIDecoder) DoneOnMarker() bool { return true }

// openaiChunk is the streamed chat.completion.chunk envelope.
type openaiChunk struct {
	ID      string `json:"id"`
	Model   string `json:"model"`
	Choices []struct {
		Delta struct {
			Content string `json:"content"`
			// ReasoningContent carries the model's reasoning/thinking stream on the
			// OpenAI wire (DeepSeek-R1, Kimi, and other reasoning models put their
			// chain-of-thought here). Some gateways name it "reasoning" instead, so
			// both are accepted; without this field the thinking stream is silently
			// dropped from the response and from history.
			ReasoningContent string            `json:"reasoning_content"`
			Reasoning        string            `json:"reasoning"`
			ToolCalls        []openaiToolDelta `json:"tool_calls"`
			// FunctionCall is the legacy single-call shape some gateways still
			// emit when they were built against the pre-tool_calls API. Without
			// this field the call is dropped while the reasoning block survives,
			// which looks like a model that thought and then did nothing.
			FunctionCall *openaiFunctionCallDelta `json:"function_call"`
		} `json:"delta"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
	Usage *struct {
		PromptTokens     int `json:"prompt_tokens"`
		CompletionTokens int `json:"completion_tokens"`
		Details          struct {
			Cached *int `json:"cached_tokens"`
		} `json:"prompt_tokens_details"`
		CacheHit *int `json:"prompt_cache_hit_tokens"`
	} `json:"usage"`
	// Some gateways surface an error object inline on the stream.
	Error *struct {
		Message string `json:"message"`
		Type    string `json:"type"`
		Code    string `json:"code"`
	} `json:"error"`
}

type openaiToolDelta struct {
	Index    int    `json:"index"`
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

type openaiFunctionCallDelta struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

// Decode turns one OpenAI SSE data payload into zero or more StreamEvents.
func (d *OpenAIDecoder) Decode(payload []byte) ([]StreamEvent, error) {
	var chunk openaiChunk
	if err := json.Unmarshal(payload, &chunk); err != nil {
		return nil, fmt.Errorf("openai: parse chunk: %w", err)
	}
	if chunk.Error != nil {
		msg := "openai stream error"
		if chunk.Error.Type != "" {
			msg = "openai " + chunk.Error.Type
		}
		if chunk.Error.Message != "" {
			msg += ": " + chunk.Error.Message
		}
		code := chunk.Error.Code
		if code == "" {
			code = chunk.Error.Type
		}
		return nil, newUpstreamStreamError(code, msg)
	}

	if chunk.ID != "" {
		d.responseID = chunk.ID
	}
	if chunk.Model != "" {
		d.responseModel = chunk.Model
	}
	if chunk.Usage != nil {
		d.inputTokens = chunk.Usage.PromptTokens
		d.outputTokens = chunk.Usage.CompletionTokens
		if n := chunk.Usage.Details.Cached; n != nil {
			d.cachedTokens = n
		} else if chunk.Usage.CacheHit != nil {
			d.cachedTokens = chunk.Usage.CacheHit
		}
	}

	var events []StreamEvent
	for _, choice := range chunk.Choices {
		// Reasoning stream (DeepSeek-R1 / Kimi / …): reasoning_content is the
		// common field; a few gateways use "reasoning". Accumulate whichever is set.
		if r := choice.Delta.ReasoningContent; r != "" {
			d.thinking.WriteString(r)
			events = append(events, StreamThinkingEvent{Partial: d.partial()})
		} else if r := choice.Delta.Reasoning; r != "" {
			d.thinking.WriteString(r)
			events = append(events, StreamThinkingEvent{Partial: d.partial()})
		}
		if choice.Delta.Content != "" {
			d.text.WriteString(choice.Delta.Content)
			events = append(events, StreamTextEvent{Partial: d.partial()})
		}
		for _, tc := range choice.Delta.ToolCalls {
			d.applyToolDelta(tc)
			events = append(events, StreamToolCallEvent{Partial: d.partial()})
		}
		if fc := choice.Delta.FunctionCall; fc != nil && (fc.Name != "" || fc.Arguments != "") {
			d.applyLegacyFunctionCall(fc)
			events = append(events, StreamToolCallEvent{Partial: d.partial()})
		}
		if choice.FinishReason != "" {
			d.stopReason = mapOpenAIFinishReason(choice.FinishReason)
		}
	}
	return events, nil
}

// Finish flushes a terminal done event if the stream ended without an explicit
// terminator, so a partial response is still delivered rather than lost.
func (d *OpenAIDecoder) Finish() ([]StreamEvent, error) {
	if d.done {
		return nil, nil
	}
	return d.finishDone(), nil
}

// applyToolDelta merges one tool-call fragment into the accumulated state.
func (d *OpenAIDecoder) applyToolDelta(tc openaiToolDelta) {
	call := d.toolCalls[tc.Index]
	// Some gateways omit index (always 0) even for parallel calls. A fragment
	// carrying a different non-empty id is a new call, not a continuation of the
	// one already stored at this index.
	if call != nil && tc.ID != "" && call.id != "" && tc.ID != call.id {
		next := -1
		for index := range d.toolCalls {
			next = max(next, index)
		}
		tc.Index = next + 1
		call = nil
	}
	if call == nil {
		call = &openaiToolCall{}
		d.toolCalls[tc.Index] = call
		d.toolOrder = append(d.toolOrder, tc.Index)
	}
	if tc.ID != "" {
		call.id = tc.ID
	}
	if tc.Function.Name != "" {
		call.name = tc.Function.Name
	}
	call.args.WriteString(tc.Function.Arguments)
}

// applyLegacyFunctionCall accumulates the pre-tool_calls function_call delta.
// The wire carries no id, so one stable synthetic id is minted per response; a
// per-response identity keeps the paired tool result unique in history.
func (d *OpenAIDecoder) applyLegacyFunctionCall(fc *openaiFunctionCallDelta) {
	if d.legacyCallID == "" {
		d.legacyCallID = "call_legacy_" + d.responseID
		if d.responseID == "" {
			// The wire gave us nothing to key on; a per-response unique id keeps
			// the paired tool result distinct in history.
			d.legacyCallID = fmt.Sprintf("call_legacy_%d", time.Now().UnixNano())
		}
	}
	call := d.toolCalls[0]
	if call == nil || (call.id != "" && call.id != d.legacyCallID) {
		call = &openaiToolCall{id: d.legacyCallID}
		d.toolCalls[0] = call
		d.toolOrder = append(d.toolOrder, 0)
	}
	if fc.Name != "" {
		call.name = fc.Name
	}
	call.args.WriteString(fc.Arguments)
}

// finishDone builds the terminal assistant message and marks the decoder done.
func (d *OpenAIDecoder) finishDone() []StreamEvent {
	if d.done {
		return nil
	}
	d.done = true
	msg := d.partial()
	if msg.StopReason == "" {
		msg.StopReason = agentcore.StopReasonEndTurn
	}
	return []StreamEvent{StreamDoneEvent{Message: msg}}
}

// partial materializes the accumulated state into an AssistantMessage: the text
// block first (if any), then tool-call blocks in first-seen index order.
func (d *OpenAIDecoder) partial() agentcore.AssistantMessage {
	msg := agentcore.AssistantMessage{
		RoleField:     agentcore.RoleAssistant,
		API:           "openai",
		Provider:      "openai",
		StopReason:    d.stopReason,
		ResponseID:    d.responseID,
		ResponseModel: d.responseModel,
	}
	if d.inputTokens != 0 || d.outputTokens != 0 || d.cachedTokens != nil {
		msg.Usage = &agentcore.Usage{InputTokens: d.inputTokens, OutputTokens: d.outputTokens}
		if d.cachedTokens != nil {
			msg.Usage.CacheReported = true
			msg.Usage.IncludedCacheTokens = *d.cachedTokens
		}
	}
	if d.thinking.Len() > 0 {
		msg.Content = append(msg.Content, agentcore.NewThinkingContent(d.thinking.String()))
	}
	if d.text.Len() > 0 {
		msg.Content = append(msg.Content, agentcore.NewTextContent(d.text.String()))
	}

	idx := make([]int, len(d.toolOrder))
	copy(idx, d.toolOrder)
	sort.Ints(idx)
	for _, i := range idx {
		call := d.toolCalls[i]
		if call == nil {
			continue
		}
		args := json.RawMessage(strings.TrimSpace(call.args.String()))
		if len(args) == 0 {
			args = json.RawMessage("{}")
		}
		msg.Content = append(msg.Content, agentcore.NewToolCallContent(call.id, call.name, args))
	}
	return msg
}

// mapOpenAIFinishReason maps an OpenAI finish_reason to the golder StopReason set.
// Unknown reasons default to end_turn (a natural, non-error stop).
func mapOpenAIFinishReason(reason string) string {
	switch reason {
	case "length":
		return agentcore.StopReasonLength
	case "tool_calls", "function_call":
		return agentcore.StopReasonToolUse
	case "stop":
		return agentcore.StopReasonEndTurn
	default:
		return agentcore.StopReasonEndTurn
	}
}
