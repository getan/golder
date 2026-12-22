package provider

import (
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/getan/golder/internal/agentcore"
	"github.com/getan/golder/internal/diagtrace"
)

// RequestTrace is a lightweight, per-request latency and prompt-cache record.
// It is deliberately structural: no URLs, prompts, or credentials are stored.
// A trace may be attached to a context with WithRequestTrace and is populated
// by the transport and runtime. Emit writes one summary line when
// GOLDER_REQUEST_TRACE is enabled and also records it in diagtrace when active.
type RequestTrace struct {
	mu sync.Mutex

	Start    time.Time
	Provider string
	Model    string

	RequestBuiltAt  time.Time
	ConnectStartAt  time.Time
	HeadersAt       time.Time
	FirstSSEAt      time.Time
	FirstTokenAt    time.Time
	DoneAt          time.Time
	Attempts        int
	RequestBytes    int64
	HTTPProto       string
	Failed          bool
	WarmHit         bool
	CacheReadTokens int
	CacheWrite      int
	InputTokens     int
	OutputTokens    int

	PrefixFingerprint string
	SystemChars       int
	ToolCount         int
	MessageCount      int

	network       networkTiming
	cacheReported bool
	finalized     bool
	staticPrefix  string
	firstDelivery time.Time
	emitted       bool
}

type requestTraceKey struct{}

func RequestTracing() bool { return requestTraceEnabled() || diagtrace.Enabled() }

// Finish uses the outer loop's verdict, not the outcome of an individual
// transport attempt. A retry or wire switch may have recovered that failure.
func (t *RequestTrace) Finish(msg agentcore.AssistantMessage, err error) {
	if t == nil {
		return
	}
	t.mu.Lock()
	t.DoneAt = time.Now()
	t.finalized = true
	t.Failed = err != nil || msg.StopReason == agentcore.StopReasonError || msg.StopReason == agentcore.StopReasonAborted || msg.StopReason == ""
	t.observeUsageLocked(msg.Usage)
	t.mu.Unlock()
	t.Emit()
}

func (t *RequestTrace) Delivered(ev StreamEvent) bool {
	if t == nil || !streamEventsProgress([]StreamEvent{ev}) {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.firstDelivery = time.Now()
	if t.FirstTokenAt.IsZero() {
		t.FirstTokenAt = t.firstDelivery
	}
	return true
}

func (t *RequestTrace) Prompt(llm LlmContext) {
	if t == nil {
		return
	}
	full := PromptFingerprint(llm.SystemPrompt, llm.Tools)
	static := full
	if llm.SystemPromptStatic != "" && llm.SystemPromptStatic != llm.SystemPrompt {
		static = PromptFingerprint(llm.SystemPromptStatic, llm.Tools)
	}
	t.mu.Lock()
	t.staticPrefix = static
	t.mu.Unlock()
	t.SetPromptSummary(len(llm.SystemPrompt), len(llm.Tools), len(llm.Messages), full)
}

// NewRequestTrace starts a trace at the current instant. The runtime creates
// it before context shaping so build_ms covers the local work before the HTTP
// request is handed to the transport.
func NewRequestTrace(providerName, model string) *RequestTrace {
	return &RequestTrace{Start: time.Now(), Provider: providerName, Model: model}
}

// WithRequestTrace attaches trace to ctx.
func WithRequestTrace(ctx context.Context, trace *RequestTrace) context.Context {
	if trace == nil {
		return ctx
	}
	return context.WithValue(ctx, requestTraceKey{}, trace)
}

// RequestTraceFromContext returns the request trace carried by ctx, if any.
func RequestTraceFromContext(ctx context.Context) *RequestTrace {
	if ctx == nil {
		return nil
	}
	trace, _ := ctx.Value(requestTraceKey{}).(*RequestTrace)
	return trace
}

// SetPromptSummary records stable-prefix diagnostics without retaining prompt
// text. Identical system/tool inputs produce the same fingerprint across turns,
// making accidental prefix churn visible in the trace.
func (t *RequestTrace) SetPromptSummary(systemChars, toolCount, messageCount int, fingerprint string) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.SystemChars = systemChars
	t.ToolCount = toolCount
	t.MessageCount = messageCount
	t.PrefixFingerprint = fingerprint
}

// PromptFingerprint hashes the ordered system prompt and tool schemas. It is
// only a cache-stability diagnostic; it never leaves the process as content.
func PromptFingerprint(systemPrompt string, tools []agentcore.AgentTool) string {
	h := sha256.New()
	h.Write([]byte(systemPrompt))
	for _, tool := range tools {
		h.Write([]byte{0})
		h.Write([]byte(tool.Name()))
		h.Write([]byte{0})
		h.Write([]byte(tool.Description()))
		h.Write([]byte{0})
		h.Write(tool.Schema())
	}
	sum := h.Sum(nil)
	return fmt.Sprintf("%x", sum[:8])
}

// MarkHeaders records acceptance of response headers for the final attempt.
func (t *RequestTrace) MarkHeaders(at time.Time, proto string) {
	if t == nil {
		return
	}
	t.mu.Lock()
	t.HeadersAt = at
	t.HTTPProto = proto
	t.mu.Unlock()
}

// MarkFirstSSE records the first non-DONE payload handed to the decoder.
func (t *RequestTrace) MarkFirstSSE(at time.Time) {
	if t == nil {
		return
	}
	t.mu.Lock()
	if t.FirstSSEAt.IsZero() {
		t.FirstSSEAt = at
	}
	t.mu.Unlock()
}

// MarkFirstToken records the first payload with real text, thinking, or tool
// output. Lifecycle and metadata frames intentionally do not mark this phase.
func (t *RequestTrace) MarkFirstToken(at time.Time) {
	if t == nil {
		return
	}
	t.mu.Lock()
	if t.FirstTokenAt.IsZero() {
		t.FirstTokenAt = at
	}
	t.mu.Unlock()
}

// MarkDone records the end of the transport pump.
func (t *RequestTrace) MarkDone(at time.Time) {
	if t == nil {
		return
	}
	t.mu.Lock()
	if !t.finalized {
		t.DoneAt = at
	}
	t.mu.Unlock()
}

// MarkWarmHit records that the request adopted a prewarmed connection.
func (t *RequestTrace) MarkWarmHit() {
	if t == nil {
		return
	}
	t.mu.Lock()
	t.WarmHit = true
	t.mu.Unlock()
}

// MarkFailed marks the request as ending in an error or abort. No error text is
// retained, so upstream bodies and URL query strings cannot leak into a trace.
func (t *RequestTrace) MarkFailed() {
	if t == nil {
		return
	}
	t.mu.Lock()
	if !t.finalized {
		t.Failed = true
	}
	t.mu.Unlock()
}

// ObserveEvents captures provider usage and cache accounting from terminal
// events. It is safe to call for every decoded payload.
func (t *RequestTrace) ObserveEvents(events []StreamEvent) {
	if t == nil || len(events) == 0 {
		return
	}
	for _, ev := range events {
		switch e := ev.(type) {
		case StreamDoneEvent:
			t.mu.Lock()
			if !t.finalized {
				t.Failed = false
				t.observeUsageLocked(e.Message.Usage)
			}
			t.mu.Unlock()
		case StreamErrorEvent:
			t.MarkFailed()
		}
	}
}

func (t *RequestTrace) observeUsageLocked(u *agentcore.Usage) {
	if u == nil {
		u = &agentcore.Usage{}
	}
	t.InputTokens = u.InputTokens
	t.OutputTokens = u.OutputTokens
	t.cacheReported = u.CacheReported
	t.CacheReadTokens = u.CacheReadTokens + u.IncludedCacheTokens
	t.CacheWrite = u.CacheWriteTokens
}

// String renders the trace as a single line. It is deterministic and contains
// no prompt text, endpoint URL, or credential.
func (t *RequestTrace) String() string {
	if t == nil {
		return ""
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.formatLocked(time.Now())
}

func (t *RequestTrace) formatLocked(now time.Time) string {
	done := t.DoneAt
	if done.IsZero() {
		done = now
	}
	status := "ok"
	if t.Failed {
		status = "error"
	}
	cacheState := "unknown"
	switch {
	case t.CacheReadTokens > 0:
		cacheState = "hit"
	case t.CacheWrite > 0:
		cacheState = "write"
	case t.cacheReported:
		cacheState = "miss"
	}
	prewarmState := "unknown"
	if t.network.reused {
		prewarmState = "pooled"
	} else if t.WarmHit {
		prewarmState = "hit"
	} else if !t.network.got.IsZero() {
		prewarmState = "miss"
	}
	return fmt.Sprintf(
		"golder: request-trace provider=%s model=%s status=%s total_ms=%d build_ms=%d headers_ms=%d first_sse_ms=%d first_token_ms=%d request_bytes=%d attempts=%d http=%s prewarm=%s cache=%s cache_read=%d cache_write=%d input_tokens=%d output_tokens=%d prefix=%s system_chars=%d tools=%d messages=%d",
		traceLabel(t.Provider),
		traceLabel(t.Model),
		status,
		msBetween(t.Start, done),
		msBetween(t.Start, t.RequestBuiltAt),
		msBetween(t.ConnectStartAt, t.HeadersAt),
		msBetween(t.Start, t.FirstSSEAt),
		msBetween(t.Start, t.FirstTokenAt),
		t.RequestBytes,
		t.Attempts,
		t.HTTPProto,
		prewarmState,
		cacheState,
		t.CacheReadTokens,
		t.CacheWrite,
		t.InputTokens,
		t.OutputTokens,
		t.PrefixFingerprint,
		t.SystemChars,
		t.ToolCount,
		t.MessageCount,
	) + t.network.summary(t.Start) + fmt.Sprintf(" static_prefix=%s first_delivery_ms=%d", t.staticPrefix, msBetween(t.Start, t.firstDelivery))
}

// Emit writes one trace line at most once. It is thereafter always recorded in
// diagtrace; the stderr line is gated by GOLDER_REQUEST_TRACE so normal TUI
// runs stay quiet.
func (t *RequestTrace) Emit() {
	if t == nil {
		return
	}
	t.mu.Lock()
	if t.emitted {
		t.mu.Unlock()
		return
	}
	t.emitted = true
	line := t.formatLocked(time.Now())
	t.mu.Unlock()

	if requestTraceEnabled() {
		fmt.Fprintln(os.Stderr, line)
	}
	diagtrace.Event("request-trace", "%s", line)
}

func requestTraceEnabled() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("GOLDER_REQUEST_TRACE"))) {
	case "", "0", "false", "off", "no":
		return false
	default:
		return true
	}
}

func msBetween(from, to time.Time) int64 {
	if from.IsZero() || to.IsZero() {
		return -1
	}
	return to.Sub(from).Milliseconds()
}
