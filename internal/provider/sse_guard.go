package provider

// SSE stream guard: the SDK path's frame filter and its watchdogs.
//
// The Responses driver streams through openai-go's ssestream decoder, which
// reads the HTTP body itself. That leaves two jobs to a wrapper around the body:
//
//  1. Frame filtering. The decoder dispatches an event on EVERY blank line —
//     including a blank line that terminates nothing: a leading blank, a
//     keep-alive, an empty `data:` field, or one extra newline after the last
//     event. The dispatch then carries empty Data, and the SDK runs
//     json.Unmarshal on it, which fails with Go's error for empty input:
//     "unexpected end of JSON input". Seen live against a third-party Responses
//     relay: runs died with an empty assistant message and exactly that text,
//     several times in one session, while other attempts on the same model
//     succeeded — the signature of noise at stream start, not of a bad request.
//     golder's own SSE transport is already immune (transport.go's flush returns
//     early when the payload buffer is empty), so only the SDK path needs this.
//
//  2. Watchdogs. golder's own transport watches its reads for an idle stream and
//     for a stream that stops producing while keep-alives keep it alive; the SDK
//     path had no such guard, so a gateway that accepted the request and then
//     went silent left the turn hanging with no timeout, no error, and no way
//     out but Ctrl+C. Because this wrapper is what frames the body into SSE
//     lines, it can apply both windows with exactly the semantics the transport
//     uses (same knob, same numbers — see idleTimeout/stallTimeout).
//
// The frame filter must stay byte-exact for everything it keeps: a frame WITH
// content is left untouched, because a blank line is what separates two events
// and removing the wrong one would merge them into one undecodable payload.
//
// Reading happens on a goroutine because a deadline cannot interrupt a blocking
// read; Read selects over the framed lines and the two windows, and a timeout
// closes the body, which is what unblocks the reader.

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
)

// sseContentType is the media type whose bodies are guarded.
const sseContentType = "text/event-stream"

// guardChunkBuf is how many framed lines the reader may run ahead of Read.
const guardChunkBuf = 32

// sseGuardTransport guards SSE response bodies.
type sseGuardTransport struct{ base http.RoundTripper }

func (t *sseGuardTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	base := t.base
	if base == nil {
		base = http.DefaultTransport
	}
	resp, err := base.RoundTrip(req)
	if err != nil || resp == nil || resp.Body == nil {
		return resp, err
	}
	if !strings.HasPrefix(strings.ToLower(resp.Header.Get("Content-Type")), sseContentType) {
		return resp, nil
	}
	resp.Body = newSSEStreamGuard(req.Context(), resp.Body)
	return resp, nil
}

// guardSSEFrames returns a copy of c whose transport guards SSE bodies. The
// client is copied so the caller's (shared, cached) client keeps its own
// transport: only the SDK's Responses streaming sees the guard.
func guardSSEFrames(c *http.Client) *http.Client {
	if c == nil {
		return nil
	}
	out := *c
	out.Transport = &sseGuardTransport{base: c.Transport}
	return &out
}

// guardChunk is one framed line, or the reader's terminal error.
type guardChunk struct {
	data    []byte
	content bool
	err     error
}

// sseStreamGuard frames an SSE body into lines, drops the frames that carry no
// content, and enforces the idle and content-stall windows on the way.
type sseStreamGuard struct {
	r     io.ReadCloser
	idle  time.Duration
	stall time.Duration

	chunks chan guardChunk
	// done stops the reader goroutine when Read gives up, so a body nobody reads
	// anymore cannot leak it.
	done chan struct{}
	once sync.Once

	// out holds classified bytes pending delivery to Read.
	out []byte
	// err is stashed once the reader is done, so buffered bytes are delivered
	// before the error that ends them.
	err error

	timer       *time.Timer
	lastByte    time.Time
	lastContent time.Time

	// started anchors the first-token budget, and gotContent flips the guard from
	// that budget to the inter-chunk one: a cold prefill may legitimately take
	// minutes, a stall after output began may not.
	started    time.Time
	gotContent bool
	first      time.Duration
	phase      string
	// seen is written by the reader goroutine and read when a watchdog fires, so
	// every access goes through seenMu: the counters are cheap, and a torn read
	// here would put a wrong number in the failure sentence.
	seenMu sync.Mutex
	seen   StreamEvidence
}

func newSSEStreamGuard(ctx context.Context, r io.ReadCloser) *sseStreamGuard {
	now := time.Now()
	g := &sseStreamGuard{
		r:           r,
		idle:        idleTimeoutFor(ctx),
		stall:       stallTimeoutFor(ctx),
		first:       firstContentTimeout(ctx),
		phase:       StreamPhaseFirstToken,
		chunks:      make(chan guardChunk, guardChunkBuf),
		done:        make(chan struct{}),
		timer:       time.NewTimer(time.Hour),
		lastByte:    now,
		lastContent: now,
		started:     now,
		seen:        StreamEvidence{LastFrame: "none"},
	}
	g.timer.Stop()
	go g.read()
	return g
}

func (g *sseStreamGuard) Read(p []byte) (int, error) {
	for {
		if len(g.out) > 0 {
			n := copy(p, g.out)
			g.out = g.out[n:]
			return n, nil
		}
		if g.err != nil {
			return 0, g.err
		}
		if len(p) == 0 {
			return 0, nil
		}
		if err := g.fill(); err != nil {
			g.err = err
			return 0, err
		}
	}
}

// fill waits for the next surviving chunk within both windows.
func (g *sseStreamGuard) fill() error {
	wait := g.idle - time.Since(g.lastByte)
	content := g.stall - time.Since(g.lastContent)
	if !g.gotContent {
		// Before the first content frame the budget is measured from the request,
		// not from the last content: nothing has produced yet.
		content = g.first - time.Since(g.started)
	}
	if content < wait {
		wait = content
	}
	if wait <= 0 {
		return g.timeout()
	}
	resetTimer(g.timer, wait)
	select {
	case c, ok := <-g.chunks:
		if !ok {
			return io.EOF
		}
		if c.err != nil {
			return c.err
		}
		g.lastByte = time.Now()
		if c.content {
			g.lastContent = g.lastByte
			g.seen.Frames++
			g.gotContent = true
			g.phase = StreamPhaseStream
		}
		g.out = append(g.out, c.data...)
		return nil
	case <-g.timer.C:
		return g.timeout()
	}
}

// timeout names the window that expired and stops the reader. The sentinel is
// what streamfail.go classifies, so the SDK path and the transport report the
// same failure in the same words.
func (g *sseStreamGuard) timeout() error {
	g.stop()
	window := g.stall
	if !g.gotContent {
		window = g.first
	}
	g.seenMu.Lock()
	seen := g.seen
	g.seenMu.Unlock()
	if time.Since(g.lastByte) >= g.idle {
		return watchdogError(errStreamIdle, g.phase, g.idle, seen)
	}
	return watchdogError(errStreamStall, g.phase, window, seen)
}

// stop closes done and the body so the reader goroutine unblocks and exits. It
// is idempotent, and Close uses it too.
func (g *sseStreamGuard) stop() {
	g.once.Do(func() {
		close(g.done)
		_ = g.r.Close()
	})
}

func (g *sseStreamGuard) Close() error {
	g.stop()
	return nil
}

// read frames the body into SSE lines and hands the survivors over. It runs on
// its own goroutine because a deadline cannot interrupt a blocking read.
func (g *sseStreamGuard) read() {
	defer close(g.chunks)
	br := bufio.NewReader(g.r)
	var dataBuf bytes.Buffer
	haveData := false
	for {
		line, err := br.ReadBytes('\n')
		if len(line) > 0 {
			g.seenMu.Lock()
			g.seen.Bytes += int64(len(line))
			trimmed := bytes.TrimRight(line, "\r\n")
			switch {
			case len(bytes.TrimSpace(trimmed)) == 0:
				g.seen.LastFrame = "blank"
			case bytes.HasPrefix(bytes.TrimLeft(trimmed, " \t"), []byte(":")):
				g.seen.KeepAlives++
				g.seen.LastFrame = "comment"
			case bytes.HasPrefix(bytes.TrimLeft(trimmed, " \t"), []byte("data:")):
				g.seen.LastFrame = "data"
			default:
				g.seen.LastFrame = "event"
			}
			g.seenMu.Unlock()

			if len(bytes.TrimSpace(trimmed)) == 0 {
				if haveData {
					payload := append([]byte(nil), dataBuf.Bytes()...)
					dataBuf.Reset()
					haveData = false
					if !g.send(guardChunk{data: line, content: responsesEventProgress(payload)}) {
						return
					}
				}
			} else {
				haveData = appendSSEDataLine(&dataBuf, trimmed, haveData)
				if !g.send(guardChunk{data: line}) {
					return
				}
			}
		}
		if err != nil {
			g.send(guardChunk{err: err})
			return
		}
	}
}

// send delivers a chunk unless the guard has already stopped reading.
func (g *sseStreamGuard) send(c guardChunk) bool {
	select {
	case g.chunks <- c:
		return true
	case <-g.done:
		return false
	}
}

// appendSSEDataLine accumulates one data field for the frame currently being
// assembled. have reports whether a non-whitespace data value has arrived for
// this frame; it stays true across continuation lines and is reset by the
// caller at dispatch.
func appendSSEDataLine(buf *bytes.Buffer, line []byte, have bool) bool {
	name, value, ok := bytes.Cut(bytes.TrimLeft(line, " \t"), []byte(":"))
	value = bytes.TrimSpace(value)
	if !ok || string(name) != "data" || len(value) == 0 {
		return have
	}
	if have {
		buf.WriteByte('\n')
	}
	buf.Write(value)
	return true
}

// responsesEventProgress reports whether one Responses SSE payload carries real
// model progress. response.created and response.in_progress are lifecycle
// frames sent as soon as the request is accepted; counting either as output
// moved the watchdog into the shorter inter-chunk phase while the model was
// still doing a long prefill. Delta/done events for text, reasoning summaries
// and tool-call arguments are actual progress.
func responsesEventProgress(payload []byte) bool {
	var ev struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(payload, &ev); err != nil {
		return false
	}
	switch ev.Type {
	case "response.output_text.delta",
		"response.reasoning_summary_text.delta",
		"response.function_call_arguments.delta",
		"response.output_text.done",
		"response.reasoning_summary_text.done",
		"response.function_call_arguments.done",
		"response.output_item.done":
		return true
	default:
		return false
	}
}
