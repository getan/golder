// This file implements the shared transport driver (US-007 support): a
// provider-agnostic layer that turns an HTTP request into a stream of
// StreamEvents. Each provider degenerates to a stateful Decoder; the transport
// owns HTTP + SSE line parsing + retry + dual watchdogs + the dual failure
// model.
//
// The design mirrors pi's providerio: the transport never returns a runtime
// failure as a Go error once streaming has begun — it rides the stream as a
// terminal StreamErrorEvent. Only the earliest "cannot build the stream" case
// (bad request construction) is a returned error.
package provider

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/getan/golder/internal/agentcore"
)

// StreamEvent is the transport-level alias for AssistantMessageEvent. Decoders
// produce these; the transport forwards them onto the stream. (Decision #25:
// reuse AssistantMessageEvent rather than a parallel event type.)
type StreamEvent = AssistantMessageEvent

// Decoder is the per-provider stateful SSE payload decoder. The transport calls
// Decode for every complete SSE data payload (one event's worth of bytes) and
// Finish once the stream ends so the decoder can flush any buffered terminal
// event.
type Decoder interface {
	// Decode turns one SSE data payload into zero or more StreamEvents. A
	// returned error is treated as a runtime stream failure (terminal error
	// event), never a panic.
	Decode(payload []byte) ([]StreamEvent, error)
	// Finish flushes any trailing state, returning a final batch of events.
	Finish() ([]StreamEvent, error)
}

// terminalDecoder is implemented by decoders that can report the wire's own end
// marker: a Chat finish_reason, an Anthropic message_delta stop_reason or
// message_stop, a Gemini finishReason. A transport error after that marker lost
// HTTP framing, not answer content, so the transport finishes the stream
// normally instead of reporting a cut. A decoder that cannot tell stays silent
// and keeps the old behaviour.
type terminalDecoder interface {
	Terminal() bool
}

// doneMarkerDecoder is implemented by wires whose stream ends with a
// transport-level marker the decoder never receives: [DONE] on the Chat wire is
// consumed by the SSE reader before Decode. Such a decoder opts into the
// transport ending the stream at the marker instead of waiting for the server to
// close the connection (a gateway that keeps the socket open after [DONE] would
// otherwise trip the idle watchdog on a complete answer).
type doneMarkerDecoder interface {
	DoneOnMarker() bool
}

// decoderTerminal reports whether dec has decoded its wire's end marker.
func decoderTerminal(dec Decoder) bool {
	td, ok := dec.(terminalDecoder)
	return ok && td.Terminal()
}

// defaultIdleTimeout is the watchdog idle window; GOLDER_STREAM_IDLE_TIMEOUT (a
// Go duration string, e.g. "3m") overrides it. Ninety seconds is long enough for
// a slow request to emit its first event and short enough that a silent gateway
// does not look like a hang; five minutes was neither.
const defaultIdleTimeout = 90 * time.Second

const (
	// defaultMaxConnectRetries bounds connect-only retries when TransportConfig
	// leaves MaxConnectRetries at zero.
	defaultMaxConnectRetries = 2
	// statusTooManyRequestsCF (529) is Cloudflare's "site overloaded" status,
	// which some upstreams also emit; treated as retryable alongside 429/503.
	statusTooManyRequestsCF = 529
	// stallFactor slackens the content-stall watchdog relative to the idle
	// window (stall = idle × stallFactor) so a slow-but-progressing stream is not
	// killed by the stall guard.
	stallFactor = 1.2
	// errorBodyLimit bounds how many bytes of an upstream error body are read
	// into the returned error message.
	errorBodyLimit = 4096
)

// idleTimeout resolves the configured idle watchdog window.
func idleTimeout() time.Duration {
	if v := os.Getenv("GOLDER_STREAM_IDLE_TIMEOUT"); v != "" {
		if d, err := time.ParseDuration(v); err == nil && d > 0 {
			return d
		}
	}
	return defaultIdleTimeout
}

// stallTimeout is the content-stall window: the idle window slackened by
// stallFactor. It is derived in one place because both watchdogs — the
// transport's own and the SDK path's (see sse_guard.go) — must agree, and
// because the sentence a cut stream prints quotes it (see streamfail.go).
func stallTimeout() time.Duration {
	return time.Duration(float64(idleTimeout()) * stallFactor)
}

// TransportConfig configures a single StreamRequest run.
type TransportConfig struct {
	// Client is the HTTP client; defaults to http.DefaultClient when nil.
	Client *http.Client
	// NewRequest builds a fresh *http.Request for each connection attempt. It is
	// called once per connect (initial + reconnects) so retries never replay a
	// consumed body — the caller owns idempotent request construction.
	NewRequest func(ctx context.Context) (*http.Request, error)
	// Decoder converts SSE payloads to StreamEvents (required).
	Decoder Decoder
	// RetryBody, when non-nil, is consulted once for a 4xx rejection with the
	// upstream status and response body: returning true re-issues the request,
	// which the caller has corrected (its NewRequest closure reads whatever body
	// it now points at). It exists for a model newer than the provider catalog:
	// the gateway answers 400 naming the body shape it accepts, and one
	// re-issued request is cheaper than a failed turn — and than blocking a run
	// on a catalog fetch.
	RetryBody func(status int, body []byte) bool
	// MaxConnectRetries bounds connect-only retries (default 2).
	MaxConnectRetries int
}

// StreamRequest runs cfg as a transport stream. Per the dual failure model it
// returns an error only when the very first request cannot be built or the
// initial connection can never be established; every runtime failure once
// streaming begins rides the returned stream as a terminal StreamErrorEvent.
func StreamRequest(ctx context.Context, cfg TransportConfig) (*AssistantMessageEventStream, error) {
	if cfg.NewRequest == nil {
		return nil, errors.New("transport: NewRequest is required")
	}
	if cfg.Decoder == nil {
		return nil, errors.New("transport: Decoder is required")
	}
	client := cfg.Client
	if client == nil {
		client = http.DefaultClient
	}
	maxRetries := cfg.MaxConnectRetries
	if maxRetries == 0 {
		maxRetries = defaultMaxConnectRetries
	}

	// Connect once up front so a "cannot even build the stream" failure surfaces
	// as a returned error (the only early-error case per FR-13).
	resp, err := connect(ctx, client, cfg.NewRequest, maxRetries, cfg.RetryBody)
	if err != nil {
		return nil, err
	}

	stream := NewAssistantMessageEventStream(0)
	go pump(ctx, stream, resp, cfg.Decoder)
	return stream, nil
}

// connect performs the initial connection with retry. It only retries when the
// server explicitly signals a retryable condition (429/503/529); it never
// replays a consumed stream, so retrying at connect time is always safe.
func connect(ctx context.Context, client *http.Client, newReq func(context.Context) (*http.Request, error), maxRetries int, retryBody func(status int, body []byte) bool) (*http.Response, error) {
	var lastErr error
	// retried guards the body correction below to a single re-issue per stream:
	// the loop's attempt budget is for transport conditions.
	var retried bool
	for attempt := 0; attempt <= maxRetries; attempt++ {
		req, err := newReq(ctx)
		if err != nil {
			return nil, fmt.Errorf("transport: build request: %w", err)
		}
		resp, err := client.Do(req)
		if err != nil {
			lastErr = classifyTransportError(err)
			if !isRetryableNetErr(err) || attempt == maxRetries {
				return nil, lastErr
			}
			if !sleepBackoff(ctx, attempt, 0) {
				return nil, ctx.Err()
			}
			continue
		}
		if resp.StatusCode == http.StatusTooManyRequests ||
			resp.StatusCode == http.StatusServiceUnavailable ||
			resp.StatusCode == statusTooManyRequestsCF {
			wait := retryAfter(resp.Header)
			resp.Body.Close()
			lastErr = fmt.Errorf("transport: upstream %d", resp.StatusCode)
			if attempt == maxRetries {
				return nil, lastErr
			}
			if !sleepBackoff(ctx, attempt, wait) {
				return nil, ctx.Err()
			}
			continue
		}
		if resp.StatusCode >= 400 {
			body, _ := io.ReadAll(io.LimitReader(resp.Body, errorBodyLimit))
			resp.Body.Close()
			if !retried && attempt < maxRetries && retryBody != nil && retryBody(resp.StatusCode, body) {
				retried = true
				lastErr = fmt.Errorf("transport: upstream %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
				continue
			}
			return nil, fmt.Errorf("transport: upstream %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
		}
		return resp, nil
	}
	return nil, lastErr
}

// streamEventsProgress reports whether decoded events carry actual model
// output. Lifecycle/start frames, metadata and usage-only payloads decode to no
// progress event and therefore must not reset the content-stall watchdog.
func streamEventsProgress(events []StreamEvent) bool {
	for _, ev := range events {
		switch e := ev.(type) {
		case StreamTextEvent:
			if e.Partial.HasVisibleOutput() {
				return true
			}
		case StreamThinkingEvent:
			if e.Partial.HasThinking() {
				return true
			}
		case StreamToolCallEvent:
			if len(e.Partial.ToolCalls()) > 0 {
				return true
			}
		}
	}
	return false
}

// pump drives the SSE read loop with dual watchdogs, decoding payloads and
// forwarding events onto the stream. All runtime failures become a terminal
// error event; pump always closes the stream.
func pump(ctx context.Context, stream *AssistantMessageEventStream, resp *http.Response, dec Decoder) {
	defer stream.Close()
	defer resp.Body.Close()

	idle := idleTimeoutFor(ctx)
	// content-stall watchdog defaults to slightly slacker than idle
	// (idle × stallFactor) so a slow but progressing stream is not killed by
	// the stall guard; a request-level summary budget can override it.
	stall := stallTimeoutFor(ctx)
	// Before the first content frame the budget is the first-token window, not the
	// inter-chunk one: a cold prefill or a long silent think is legitimate, and
	// cutting it at the same mark as a mid-stream hang was the false positive this
	// phase split fixes. The budget widens on each retry (see firstContentTimeout).
	first := firstContentTimeout(ctx)

	// The watchdog fires by cancelling a derived context; reads race against it.
	watchCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	// done stops the reader goroutine so it never blocks on a send after pump
	// returns (watchdog / abort paths), avoiding a goroutine leak.
	done := make(chan struct{})
	defer close(done)
	lines := make(chan string)
	readErr := make(chan error, 1)
	go readLines(resp.Body, lines, readErr, done)

	var dataBuf strings.Builder
	idleTimer := time.NewTimer(idle)
	contentTimer := time.NewTimer(first)
	defer idleTimer.Stop()
	defer contentTimer.Stop()

	// What the guard has seen, so a failure can say whether bytes were arriving.
	phase := StreamPhaseFirstToken
	seen := StreamEvidence{LastFrame: "none"}

	emit := func(events []StreamEvent) bool {
		for _, ev := range events {
			if err := stream.Emit(watchCtx, ev); err != nil {
				return false
			}
		}
		return true
	}

	fail := func(msg string, err error) {
		stream.Emit(context.Background(), StreamErrorEvent{
			Message: agentcore.AssistantMessage{
				RoleField:    agentcore.RoleAssistant,
				StopReason:   agentcore.StopReasonError,
				ErrorMessage: msg,
			},
			Err: err,
		})
	}
	// abort reports a stream its caller cancelled. The stop reason is aborted
	// rather than error on purpose: an interrupt is the user's own action, and
	// filing it under error made every front-end print an error line for it
	// ("error: stream aborted" in the transcript, plus an error-flavored turn
	// end) — the wording that made Ctrl+C feel broken rather than responsive.
	abort := func() {
		stream.Emit(context.Background(), StreamErrorEvent{
			Message: agentcore.AssistantMessage{
				RoleField:  agentcore.RoleAssistant,
				StopReason: agentcore.StopReasonAborted,
			},
			Err: context.Canceled,
		})
	}

	// sawDone records the Chat wire's transport-level terminator. It is not a
	// payload, so the decoder never sees it; the loop ends the stream when the
	// decoder says [DONE] ends its wire (see doneMarkerDecoder).
	sawDone := false

	// decodeBuffered flushes the accumulated data field into the decoder. It does
	// not decide what a failure means: a malformed frame at an event boundary is
	// the wire's real answer, while one left behind by a cut connection is just
	// the unfinished tail (see the read-error branch).
	decodeBuffered := func() (events []StreamEvent, produced bool, err error) {
		if dataBuf.Len() == 0 {
			return nil, false, nil
		}
		payload := dataBuf.String()
		dataBuf.Reset()
		if payload == "[DONE]" {
			sawDone = true
			return nil, false, nil
		}
		events, err = dec.Decode([]byte(payload))
		if err != nil {
			return nil, false, err
		}
		produced = streamEventsProgress(events)
		if produced {
			seen.Frames++
			// Only real model output ends the first-token phase. A framed
			// metadata/lifecycle event (role, response.created, usage, …) is not
			// progress and must not move the watchdog into the shorter
			// inter-chunk window while a long prefill is still running.
			phase = StreamPhaseStream
			resetTimer(contentTimer, stall)
		}
		return events, produced, nil
	}

	// flushPayload is decodeBuffered with the normal failure handling: a payload
	// the decoder rejects at a frame boundary ends the stream. Only a real
	// output event may reset the stall window: an SSE keep-alive is a comment, a
	// metadata frame carries no model output, and a blank line after only
	// event:/id:/comment fields frames nothing — letting those reset the stall
	// timer is how a gateway that says "I'm alive" forever without producing
	// anything defeats the very watchdog meant to catch it.
	flushPayload := func() (ok, produced bool) {
		events, produced, err := decodeBuffered()
		if err != nil {
			fail("decode error: "+err.Error(), err)
			return false, false
		}
		return emit(events), produced
	}

	// finishStream flushes the decoder's terminal event and ends the pump. A
	// clean EOF and a transport failure that arrived after the wire's own end
	// marker both leave through here.
	finishStream := func() {
		finalEvents, err := dec.Finish()
		if err != nil {
			fail("finish error: "+err.Error(), err)
			return
		}
		emit(finalEvents)
	}

	// doneMarker reports whether [DONE] terminates this decoder's wire.
	doneMarker := func() bool {
		dm, ok := dec.(doneMarkerDecoder)
		return ok && dm.DoneOnMarker()
	}

	for {
		select {
		case <-ctx.Done():
			abort()
			return
		case <-idleTimer.C:
			fail("idle timeout: no data received",
				watchdogError(errStreamIdle, phase, idle, seen))
			return
		case <-contentTimer.C:
			window := stall
			if phase == StreamPhaseFirstToken {
				window = first
			}
			fail("content stall timeout", watchdogError(errStreamStall, phase, window, seen))
			return
		case err := <-readErr:
			if err != nil && !errors.Is(err, io.EOF) {
				// A transport failure is only a cut when the answer was not
				// already complete. The wire's end marker may sit in a payload
				// whose blank-line terminator never arrived, so try the buffered
				// data before deciding. A half-written trailing line is expected
				// on this path and must not mask a complete answer.
				events, _, derr := decodeBuffered()
				if derr == nil && !emit(events) {
					return
				}
				if decoderTerminal(dec) || (sawDone && doneMarker()) {
					finishStream()
					return
				}
				fail("read error: "+classifyTransportError(err).Error(), err)
				return
			}
			// Clean EOF: flush any buffered payload, then finish the decoder.
			if ok, _ := flushPayload(); !ok {
				return
			}
			finishStream()
			return
		case line, ok := <-lines:
			if !ok {
				continue
			}
			seen.Bytes += int64(len(line))
			// Any byte resets the idle watchdog; a flushed event resets stall.
			resetTimer(idleTimer, idle)
			line = strings.TrimRight(line, "\r\n")
			switch {
			case line == "":
				seen.LastFrame = "blank"
				// Blank line = event boundary: flush accumulated data.
				// A keep-alive or an event: without data field is not progress;
				// only a framed payload resets the content window, which
				// flushPayload already did.
				if ok, _ := flushPayload(); !ok {
					return
				}
				if sawDone && doneMarker() {
					finishStream()
					return
				}
			case strings.HasPrefix(line, ":"):
				seen.KeepAlives++
				seen.LastFrame = "comment"
				// Comment / keep-alive: ignore payload. The idle timer already saw
				// the bytes; the stall timer deliberately stays armed because no
				// output was framed.
			case strings.HasPrefix(line, "data:"):
				seen.LastFrame = "data"
				dataBuf.WriteString(strings.TrimSpace(strings.TrimPrefix(line, "data:")))
			default:
				seen.LastFrame = "event"
				// Non-data field (event:, id:, etc.) — ignored for our decoders.
			}
		}
	}
}

// readLines reads the body line by line, pushing each onto lines and the final
// error (io.EOF on clean close) onto readErr. It stops promptly when done is
// closed so pump can return on a watchdog/abort without leaking this goroutine.
func readLines(r io.Reader, lines chan<- string, readErr chan<- error, done <-chan struct{}) {
	br := bufio.NewReader(r)
	for {
		line, err := br.ReadString('\n')
		if line != "" {
			select {
			case lines <- line:
			case <-done:
				return
			}
		}
		if err != nil {
			select {
			case readErr <- err:
			case <-done:
			}
			return
		}
	}
}

// resetTimer stops and re-arms t to fire after d.
func resetTimer(t *time.Timer, d time.Duration) {
	if !t.Stop() {
		select {
		case <-t.C:
		default:
		}
	}
	t.Reset(d)
}

// Sentinel errors for watchdog classification.
var (
	errStreamIdle       = errors.New("stream idle timeout")
	errStreamStall      = errors.New("stream content stall")
	errStreamNoTerminal = errors.New("stream ended without a terminal event")
)

// retryAfter parses a Retry-After header (seconds or HTTP-date), returning 0
// when absent/unparseable.
func retryAfter(h http.Header) time.Duration {
	v := h.Get("Retry-After")
	if v == "" {
		return 0
	}
	if secs, err := strconv.Atoi(v); err == nil && secs >= 0 {
		return time.Duration(secs) * time.Second
	}
	if t, err := http.ParseTime(v); err == nil {
		if d := time.Until(t); d > 0 {
			return d
		}
	}
	return 0
}

// sleepBackoff waits for the retry delay (Retry-After if given, else
// exponential), honoring ctx cancellation. Returns false if ctx was cancelled.
func sleepBackoff(ctx context.Context, attempt int, retryAfter time.Duration) bool {
	d := retryAfter
	if d == 0 {
		d = time.Duration(1<<uint(attempt)) * time.Second
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// isRetryableNetErr reports whether a client.Do error is a transient network
// condition worth reconnecting for. A connection that dies before any response
// byte is safe to re-issue — nothing was streamed, and NewRequest rebuilds the
// request — so the connect loop covers EOF and the other pre-response failures,
// not only timeouts. See isConnectFailure for the classification.
func isRetryableNetErr(err error) bool {
	if isConnectFailure(err) {
		return true
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		return netErr.Timeout()
	}
	return false
}

// classifyTransportError maps a low-level error to a typed, descriptive error
// using net.Error / errors.Is classification.
func classifyTransportError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, io.ErrUnexpectedEOF) {
		// A body that ends before the response does is a dropped connection, not
		// a protocol problem; name it (see streamtrunc.go) instead of reporting
		// the reader's bare "unexpected EOF".
		return fmt.Errorf("transport: stream truncated (connection closed mid-response): %w", err)
	}
	if errors.Is(err, context.Canceled) {
		return fmt.Errorf("transport: canceled: %w", err)
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("transport: deadline exceeded: %w", err)
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		if netErr.Timeout() {
			return fmt.Errorf("transport: network timeout: %w", err)
		}
		return fmt.Errorf("transport: network error: %w", err)
	}
	return fmt.Errorf("transport: %w", err)
}
