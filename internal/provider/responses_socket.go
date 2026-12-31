package provider

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/getan/golder/internal/agentcore"
	"github.com/openai/openai-go/responses"
)

type responseEvents interface {
	Next() bool
	Current() responses.ResponseStreamEventUnion
	Err() error
	Close() error
}

// One exclusive lane per resolved driver. Concurrent calls take SSE instead
// of waiting behind another turn. Never retain a prompt, token or tool result
// in the idle lane: only the server id and hashes of the expected next prefix.
type responseSocket struct {
	mu                         sync.Mutex
	conn                       *websocket.Conn
	route                      *http.Client
	identity, settings, prefix [32]byte
	previous                   string
	count                      int
	timer                      *time.Timer
	created                    time.Time
	backoff                    time.Time
}

func (s *responseSocket) reset() {
	if s.timer != nil {
		s.timer.Stop()
		s.timer = nil
	}
	if s.conn != nil {
		s.conn.CloseNow()
		s.conn = nil
	}
	s.route = nil
	s.previous = ""
	s.count = 0
}

type socketEvents struct {
	ctx                                           context.Context
	lane                                          *responseSocket
	params                                        responses.ResponseNewParams
	provider                                      string
	hosted, incremental, received, complete, keep bool
	current                                       responses.ResponseStreamEventUnion
	err                                           error
	deadline                                      time.Time
}

var errPreviousMissing = errors.New("responses: previous response unavailable")

// Intentionally not a retryable transport error. Once a write begins the
// server may have executed a hosted tool even if no frames reached us.
var errSocketUncertain = errors.New("responses: WebSocket interrupted after submission; result unknown, not replayed")

func digestJSON(v any) ([32]byte, error) {
	b, err := json.Marshal(v)
	return sha256.Sum256(b), err
}

func (d *responsesDriver) socketEnabled() bool {
	if os.Getenv("GOLDER_RESPONSES_WS") != "1" || streamTunedProvider(d.name) || len(d.clientOpts) != 0 {
		return false
	}
	base := strings.TrimRight(d.baseURL, "/")
	return base == openAIAPI || endpointOptIn("GOLDER_WS_ENDPOINTS", base)
}

func (s *responseSocket) open(ctx context.Context, d *responsesDriver, route *http.Client, req CompletionRequest, params responses.ResponseNewParams, hosted bool) responseEvents {
	if !d.socketEnabled() || route == nil || ctx.Err() != nil {
		return nil
	}
	base := strings.TrimRight(d.baseURL, "/")
	sid := requestSessionID(req.Config.Extra)
	tr, ok := route.Transport.(*http.Transport)
	if sid == "" || !ok || tr.DisableKeepAlives || !s.mu.TryLock() {
		return nil
	}
	// Until ownership transfers to socketEvents.Close, every exit unlocks here.
	leased := false
	defer func() {
		if !leased {
			s.mu.Unlock()
		}
	}()
	if time.Now().Before(s.backoff) {
		return nil
	}
	head := http.Header{}
	if key := strings.TrimSpace(req.Config.APIKey); key != "" {
		head.Set("Authorization", "Bearer "+key)
	}
	applyGolderClientHeader(head, d.name)
	if name := SessionHeaderName(d.name); name != "" {
		head.Set(name, SessionHeaderValue(d.name, req.Config.Extra))
	}
	if base == openAIAPI {
		if org := os.Getenv("OPENAI_ORG_ID"); org != "" {
			head.Set("OpenAI-Organization", org)
		}
		if project := os.Getenv("OPENAI_PROJECT_ID"); project != "" {
			head.Set("OpenAI-Project", project)
		}
	}
	identity, err := digestJSON([]any{base, d.name, req.Model, sid, params.ServiceTier, head})
	if err != nil {
		return nil
	}
	settings := params
	settings.Input = responses.ResponseNewParamsInputUnion{}
	shape, err := digestJSON(settings)
	if err != nil {
		return nil
	}
	if s.route != route || s.identity != identity || s.settings != shape || time.Since(s.created) > 50*time.Minute {
		s.reset()
	}
	input := params.Input.OfInputItemList
	create := params
	continued := false
	if s.previous != "" && s.count > 0 && len(input) > s.count {
		// Require both transcript provenance and exact wire input. Compaction,
		// edits, different reminders or redaction force a full request.
		for i := len(req.Context.Messages) - 1; i >= 0; i-- {
			if a, ok := req.Context.Messages[i].(agentcore.AssistantMessage); ok {
				h, e := digestJSON(input[:s.count])
				continued = e == nil && h == s.prefix && a.ResponseID == s.previous && a.Provider == d.name && a.Model == req.Model
				break
			}
		}
	}
	if continued {
		create.Input.OfInputItemList = input[s.count:]
	}
	data, err := json.Marshal(create)
	if err != nil {
		return nil
	}
	var frame map[string]json.RawMessage
	if json.Unmarshal(data, &frame) != nil || frame == nil {
		return nil
	}
	frame["type"] = json.RawMessage(`"response.create"`)
	frame["store"] = json.RawMessage(`false`)
	delete(frame, "stream")
	if continued {
		frame["previous_response_id"], _ = json.Marshal(s.previous)
	}
	payload, err := json.Marshal(frame)
	if err != nil {
		return nil
	}
	if s.timer != nil {
		s.timer.Stop()
		s.timer = nil
	}
	reused := s.conn != nil
	trace := RequestTraceFromContext(ctx)
	start := time.Now()
	if s.conn == nil {
		// Use exactly the resolved proxy, but force HTTP/1.1 Upgrade, not
		// the SSE transport's h2 ALPN. Never redirect authentication headers.
		transport := tr.Clone()
		transport.DialTLSContext = nil
		transport.Protocols = new(http.Protocols)
		transport.Protocols.SetHTTP1(true)
		client := *route
		client.Transport = transport
		client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
		u, _ := url.Parse(base + "/responses")
		if u.Scheme == "https" {
			u.Scheme = "wss"
		} else {
			u.Scheme = "ws"
		}
		dialCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		conn, resp, err := websocket.Dial(dialCtx, u.String(), &websocket.DialOptions{HTTPClient: &client, HTTPHeader: head})
		cancel()
		if err != nil {
			if resp != nil && resp.Body != nil {
				resp.Body.Close()
			}
			transport.CloseIdleConnections()
			if ctx.Err() == nil {
				s.backoff = time.Now().Add(time.Minute)
			}
			return nil // no response.create was sent
		}
		conn.SetReadLimit(32 << 20)
		s.conn, s.route, s.identity, s.settings, s.created = conn, route, identity, shape, time.Now()
	}
	got := time.Now()
	e := &socketEvents{ctx: ctx, lane: s, params: params, provider: d.name, hosted: hosted, incremental: continued}
	leased = true
	writeCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	err = s.conn.Write(writeCtx, websocket.MessageText, payload)
	cancel()
	if err != nil {
		e.fail()
	}
	e.deadline = time.Now().Add(firstContentTimeout(ctx))
	if trace != nil {
		trace.mu.Lock()
		trace.Attempts++
		if trace.RequestBuiltAt.IsZero() {
			trace.RequestBuiltAt, trace.RequestBytes = start, int64(len(payload))
		}
		trace.HTTPProto = "websocket"
		trace.ConnectStartAt, trace.HeadersAt = start, time.Time{}
		trace.network = networkTiming{start: start, got: got, reused: reused, route: "direct", wireBytes: int64(len(payload)), encoding: "identity"}
		if tr.Proxy != nil {
			trace.network.route = "proxy"
		}
		if err == nil {
			trace.network.wrote = time.Now()
		}
		trace.mu.Unlock()
	}
	return e
}

func (e *socketEvents) fail() {
	e.err = e.ctx.Err()
	if e.err == nil {
		e.err = errSocketUncertain
	}
}

func (e *socketEvents) Next() bool {
	if e.complete || e.err != nil {
		return false
	}
	ctx, cancel := context.WithDeadline(e.ctx, minTime(e.deadline, time.Now().Add(idleTimeoutFor(e.ctx))))
	kind, b, err := e.lane.conn.Read(ctx)
	cancel()
	e.current = responses.ResponseStreamEventUnion{}
	if err != nil || kind != websocket.MessageText || json.Unmarshal(b, &e.current) != nil {
		e.fail()
		return false
	}
	if !e.received {
		if t := RequestTraceFromContext(e.ctx); t != nil {
			t.mu.Lock()
			t.network.firstByte = time.Now()
			t.mu.Unlock()
		}
	}
	switch e.current.Type {
	case "response.completed":
		e.complete = true
	case "response.incomplete":
		e.err = socketIncompleteEventError(e.current)
		return false
	case "error":
		var envelope struct {
			Error struct {
				Code string `json:"code"`
			} `json:"error"`
		}
		_ = json.Unmarshal(b, &envelope)
		if e.incremental && !e.received && (e.current.Code == "previous_response_not_found" || envelope.Error.Code == "previous_response_not_found") {
			e.err = errPreviousMissing
		} else {
			e.err = socketErrorEventError(e.current, b)
		}
		return false
	case "response.failed":
		e.err = socketFailedEventError(e.current)
		return false
	}
	e.received = true
	if responsesEventProgress(b) {
		e.deadline = time.Now().Add(stallTimeoutFor(e.ctx))
	}
	return true
}

func socketIncompleteEventError(ev responses.ResponseStreamEventUnion) error {
	if incomplete, ok := ev.AsAny().(responses.ResponseIncompleteEvent); ok {
		return incompleteResponseError(incomplete.Response)
	}
	return errors.New("responses: incomplete WebSocket response")
}

func socketFailedEventError(ev responses.ResponseStreamEventUnion) error {
	if failed, ok := ev.AsAny().(responses.ResponseFailedEvent); ok {
		return failedResponseError(failed.Response)
	}
	return errors.New("responses: WebSocket response failed")
}

func socketErrorEventError(ev responses.ResponseStreamEventUnion, raw []byte) error {
	var envelope struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	_ = json.Unmarshal(raw, &envelope)
	code := strings.TrimSpace(ev.Code)
	if code == "" {
		code = strings.TrimSpace(envelope.Error.Code)
	}
	message := strings.TrimSpace(ev.Message)
	if message == "" {
		message = strings.TrimSpace(envelope.Error.Message)
	}
	text := "response error"
	if code != "" {
		text += ": " + code
	}
	if message != "" {
		text += ": " + message
	}
	return newUpstreamStreamError(code, text)
}

func minTime(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}
func (e *socketEvents) Current() responses.ResponseStreamEventUnion { return e.current }
func (e *socketEvents) Err() error                                  { return e.err }

func (e *socketEvents) commit(msg agentcore.AssistantMessage) {
	if !e.complete || e.ctx.Err() != nil || msg.ResponseID == "" {
		return
	}
	items := e.params.Input.OfInputItemList
	items = appendInputItems(items[:len(items):len(items)], msg, e.hosted, e.provider, msg.Model, e.params.Reasoning.Effort != "")
	h, err := digestJSON(items)
	if err != nil {
		return
	}
	e.lane.prefix, e.lane.count, e.lane.previous = h, len(items), msg.ResponseID
	e.keep = true
}

func (e *socketEvents) Close() error {
	s := e.lane
	defer s.mu.Unlock()
	if !e.keep {
		s.reset()
		return nil
	}
	var timer *time.Timer
	timer = time.AfterFunc(90*time.Second, func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.timer == timer {
			s.reset()
		}
	})
	s.timer = timer
	return nil
}
