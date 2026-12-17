package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/getan/golder/internal/agentcore"
)

// TestDefaultIdleTimeoutIsNinetySeconds pins the wait a person sees before a
// silent gateway is declared cut. Five minutes read as a hang; ninety seconds is
// short enough to retry inside a coffee sip, long enough for a slow request to
// emit its first event.
func TestDefaultIdleTimeoutIsNinetySeconds(t *testing.T) {
	t.Setenv("GOLDER_STREAM_IDLE_TIMEOUT", "")
	if got := idleTimeout(); got != 90*time.Second {
		t.Fatalf("idleTimeout() = %s, want 90s", got)
	}
}

// nopDecoder accepts each framed payload and produces nothing; the keep-alive
// test never sends a payload, so it only has to satisfy the interface.
type nopDecoder struct{}

func (nopDecoder) Decode([]byte) ([]StreamEvent, error) { return nil, nil }
func (nopDecoder) Finish() ([]StreamEvent, error)       { return nil, nil }

// sseKeepAliveBody emits SSE comments forever: bytes keep arriving, so the idle
// watchdog is satisfied, but no data frame is ever produced. This is the shape a
// gateway uses when it holds a request open without working on it.
type sseKeepAliveBody struct {
	closed chan struct{}
	once   bool
}

func newSSEKeepAliveBody() *sseKeepAliveBody {
	return &sseKeepAliveBody{closed: make(chan struct{})}
}

func (b *sseKeepAliveBody) Read(p []byte) (int, error) {
	select {
	case <-b.closed:
		return 0, io.EOF
	case <-time.After(5 * time.Millisecond):
	}
	return copy(p, ": keep-alive\n\n"), nil
}

func (b *sseKeepAliveBody) Close() error {
	if !b.once {
		b.once = true
		close(b.closed)
	}
	return nil
}

// prefixedKeepAliveBody emits an initial SSE prefix, then keep-alive comments
// forever: enough to hold the connection open exactly as the commandcode gateway
// did while its model was still prefilling the compaction summary.
type prefixedKeepAliveBody struct {
	prefix *strings.Reader
	keep   *sseKeepAliveBody
}

func newPrefixedKeepAliveBody(prefix string) *prefixedKeepAliveBody {
	return &prefixedKeepAliveBody{prefix: strings.NewReader(prefix), keep: newSSEKeepAliveBody()}
}

func (b *prefixedKeepAliveBody) Read(p []byte) (int, error) {
	if b.prefix.Len() > 0 {
		return b.prefix.Read(p)
	}
	return b.keep.Read(p)
}

func (b *prefixedKeepAliveBody) Close() error { return b.keep.Close() }

func TestRequestTimeoutOverridesDefaults(t *testing.T) {
	t.Setenv("GOLDER_STREAM_IDLE_TIMEOUT", "10s")
	t.Setenv("GOLDER_STREAM_FIRST_CONTENT_TIMEOUT", "20s")

	ctx := withStreamTimeouts(context.Background(), StreamTimeouts{
		Idle:         2 * time.Minute,
		FirstContent: 3 * time.Minute,
		ContentStall: 4 * time.Minute,
	})
	if got := idleTimeoutFor(ctx); got != 2*time.Minute {
		t.Errorf("idleTimeoutFor = %s, want 2m", got)
	}
	if got := firstContentTimeout(ctx); got != 3*time.Minute {
		t.Errorf("firstContentTimeout = %s, want 3m", got)
	}
	if got := stallTimeoutFor(ctx); got != 4*time.Minute {
		t.Errorf("stallTimeoutFor = %s, want 4m", got)
	}

	partial := withStreamTimeouts(context.Background(), StreamTimeouts{Idle: 30 * time.Second})
	if got := idleTimeoutFor(partial); got != 30*time.Second {
		t.Errorf("partial idle override = %s, want 30s", got)
	}
	wantStall := time.Duration(float64(30*time.Second) * stallFactor)
	if got := stallTimeoutFor(partial); got != wantStall {
		t.Errorf("derived stall for partial override = %s, want %s", got, wantStall)
	}
	if got := firstContentTimeout(partial); got != 20*time.Second {
		t.Errorf("first content for partial override = %s, want env 20s", got)
	}
}

func TestStreamEventsProgressOnlyCountsRealOutput(t *testing.T) {
	text := StreamTextEvent{Partial: agentcore.AssistantMessage{
		Content: agentcore.ContentList{agentcore.NewTextContent("hello")},
	}}
	thinking := StreamThinkingEvent{Partial: agentcore.AssistantMessage{
		Content: agentcore.ContentList{agentcore.NewThinkingContent("hmm")},
	}}
	call := StreamToolCallEvent{Partial: agentcore.AssistantMessage{
		Content: agentcore.ContentList{agentcore.NewToolCallContent("t1", "read", json.RawMessage(`{}`))},
	}}
	if streamEventsProgress(nil) {
		t.Error("nil events must not count as output progress")
	}
	if streamEventsProgress([]StreamEvent{StreamStartEvent{}}) {
		t.Error("a start frame must not count as output progress")
	}
	if streamEventsProgress([]StreamEvent{StreamDoneEvent{}}) {
		t.Error("a done frame must not count as output progress")
	}
	for name, ev := range map[string]StreamEvent{"text": text, "thinking": thinking, "tool call": call} {
		if !streamEventsProgress([]StreamEvent{ev}) {
			t.Errorf("%s event must count as output progress", name)
		}
	}
}

// TestTransportMetadataFrameDoesNotStartOutputPhase: a framed payload that
// decodes to no model output must not move the watchdog into the shorter
// inter-chunk phase. The commandcode compaction failure was exactly this shape:
// two lifecycle frames, then keep-alives for >1m48s while the model was still
// prefilling.
func TestTransportMetadataFrameDoesNotStartOutputPhase(t *testing.T) {
	t.Setenv("GOLDER_STREAM_IDLE_TIMEOUT", "20ms")
	t.Setenv("GOLDER_STREAM_FIRST_CONTENT_TIMEOUT", "80ms")
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
		Body:       newPrefixedKeepAliveBody("data: {\"kind\":\"metadata\"}\n\n"),
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	stream := NewAssistantMessageEventStream(0)
	go pump(ctx, stream, resp, nopDecoder{})

	var got *StreamWatchdogError
	for ev := range stream.Events() {
		if se, ok := ev.(StreamErrorEvent); ok {
			errors.As(se.Err, &got)
		}
	}
	if got == nil || !errors.Is(got.Sink, errStreamStall) {
		t.Fatalf("watchdog error = %v, want errStreamStall", got)
	}
	if got.Phase != StreamPhaseFirstToken {
		t.Errorf("watchdog phase = %q, want %q (metadata is not output)", got.Phase, StreamPhaseFirstToken)
	}
	if got.Window != 80*time.Millisecond {
		t.Errorf("watchdog window = %s, want first-content 80ms", got.Window)
	}
}

// TestTransportStallIgnoresKeepAlives pins the difference between the two
// watchdogs on the Chat/Messages/Gemini wires: keep-alive comments may reset the
// idle window (they prove the socket is alive) but must not reset the
// content-stall window (they prove nothing was produced). Resetting stall on
// every blank line let a keep-alive-happy gateway hold a turn open forever.
func TestTransportStallIgnoresKeepAlives(t *testing.T) {
	t.Setenv("GOLDER_STREAM_IDLE_TIMEOUT", "50ms")
	t.Setenv("GOLDER_STREAM_FIRST_CONTENT_TIMEOUT", "120ms")
	body := newSSEKeepAliveBody()
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
		Body:       body,
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	stream := NewAssistantMessageEventStream(0)
	go pump(ctx, stream, resp, nopDecoder{})

	var got error
	for ev := range stream.Events() {
		if se, ok := ev.(StreamErrorEvent); ok {
			got = se.Err
		}
	}
	if !errors.Is(got, errStreamStall) {
		t.Fatalf("watchdog error = %v, want errStreamStall (keep-alives must not reset stall)", got)
	}
	// The keep-alive-only body never produced a frame, so the first-token phase is
	// the one that expired and the sentence describes that phase.
	rendered := streamCutError("opencode-go", got).Error()
	for _, want := range []string{"no answer started", "0 content frames", "keep-alives"} {
		if !strings.Contains(rendered, want) {
			t.Errorf("streamCutError = %q, want %q", rendered, want)
		}
	}
	if msg, _ := stream.Result(context.Background()); msg.StopReason != agentcore.StopReasonError {
		t.Errorf("stop reason = %q, want error", msg.StopReason)
	}
}

// TestStreamTimeoutResolutionHonorsContentStall pins the single precedence
// rule: request override > environment > default. An explicit ContentStall is
// never overwritten by the idle-derived value.
func TestStreamTimeoutResolutionHonorsContentStall(t *testing.T) {
	t.Setenv("GOLDER_STREAM_IDLE_TIMEOUT", "10s")
	t.Setenv("GOLDER_STREAM_FIRST_CONTENT_TIMEOUT", "20s")
	t.Setenv("GOLDER_STREAM_CONTENT_STALL_TIMEOUT", "45s")

	if got := stallTimeoutFor(context.Background()); got != 45*time.Second {
		t.Errorf("env content stall = %s, want 45s", got)
	}
	reqIdle := withStreamTimeouts(context.Background(), StreamTimeouts{Idle: 2 * time.Minute})
	if got := stallTimeoutFor(reqIdle); got != 45*time.Second {
		t.Errorf("stall with request Idle and env ContentStall = %s, want 45s", got)
	}
	reqBoth := withStreamTimeouts(context.Background(), StreamTimeouts{
		Idle:         2 * time.Minute,
		ContentStall: time.Minute,
	})
	if got := stallTimeoutFor(reqBoth); got != time.Minute {
		t.Errorf("request ContentStall = %s, want 1m", got)
	}

	t.Setenv("GOLDER_STREAM_CONTENT_STALL_TIMEOUT", "not-a-duration")
	derived := withStreamTimeouts(context.Background(), StreamTimeouts{Idle: 2 * time.Minute})
	want := time.Duration(float64(2*time.Minute) * stallFactor)
	if got := stallTimeoutFor(derived); got != want {
		t.Errorf("derived stall = %s, want %s", got, want)
	}
}

// thinkingProgressDecoder turns each framed {"thinking":"..."} payload into a
// real StreamThinkingEvent, the way a reasoning model's wire does.
type thinkingProgressDecoder struct{}

func (thinkingProgressDecoder) Decode(payload []byte) ([]StreamEvent, error) {
	var frame struct {
		Thinking string `json:"thinking"`
	}
	if err := json.Unmarshal(payload, &frame); err != nil {
		return nil, err
	}
	if frame.Thinking == "" {
		return nil, nil
	}
	return []StreamEvent{StreamThinkingEvent{Partial: agentcore.AssistantMessage{
		RoleField: agentcore.RoleAssistant,
		Content:   agentcore.ContentList{agentcore.NewThinkingContent(frame.Thinking)},
	}}}, nil
}

func (thinkingProgressDecoder) Finish() ([]StreamEvent, error) { return nil, nil }

// TestTransportThinkingProgressResetsWatchdogs: a reasoning stream that keeps
// producing thinking deltas for longer than both the idle and first-content
// windows is making progress, not stalling. Only a wire that actually goes
// quiet (or stops producing real output) may trip the watchdogs.
func TestTransportThinkingProgressResetsWatchdogs(t *testing.T) {
	t.Setenv("GOLDER_STREAM_IDLE_TIMEOUT", "300ms")
	t.Setenv("GOLDER_STREAM_FIRST_CONTENT_TIMEOUT", "350ms")
	t.Setenv("GOLDER_STREAM_CONTENT_STALL_TIMEOUT", "")

	const (
		frames = 20
		gap    = 20 * time.Millisecond
	)
	pr, pw := io.Pipe()
	go func() {
		defer pw.Close()
		for i := 0; i < frames; i++ {
			if _, err := fmt.Fprintf(pw, "data: {\"thinking\":\"step %d\"}\n\n", i); err != nil {
				return
			}
			time.Sleep(gap)
		}
	}()
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
		Body:       pr,
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	stream := NewAssistantMessageEventStream(0)
	go pump(ctx, stream, resp, thinkingProgressDecoder{})

	thinkingEvents := 0
	for ev := range stream.Events() {
		switch e := ev.(type) {
		case StreamThinkingEvent:
			thinkingEvents++
		case StreamErrorEvent:
			t.Fatalf("thinking progress tripped the watchdog: %v", e.Err)
		}
	}
	if thinkingEvents != frames {
		t.Fatalf("thinking events = %d, want %d", thinkingEvents, frames)
	}
}
