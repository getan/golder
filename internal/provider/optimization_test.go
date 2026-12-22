package provider

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/klauspost/compress/zstd"

	"github.com/getan/golder/internal/agentcore"
)

func runOptimized(t *testing.T, p Provider, req CompletionRequest) (agentcore.AssistantMessage, *RequestTrace) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	trace := NewRequestTrace(p.Name(), req.Model)
	stream, err := p.StreamCompletion(WithRequestTrace(ctx, trace), req)
	if err != nil {
		t.Fatal(err)
	}
	return drain(t, stream), trace
}

func optimizationRequest() CompletionRequest {
	return CompletionRequest{Model: "gpt-test", Context: LlmContext{Messages: agentcore.MessageList{userMsg("ask")}}, Config: StreamConfig{APIKey: "test-only", Extra: WithSessionExtra(nil, "test-session")}}
}

func TestOptimizationWires(t *testing.T) {
	t.Setenv("GOLDER_REQUEST_COMPRESSION", "auto")
	t.Setenv("GOLDER_UPLINK_MBPS", "1")
	t.Setenv("GOLDER_SERVICE_TIER", "priority")
	t.Setenv("GOLDER_RESPONSES_WS", "0")
	t.Setenv("GOLDER_MESSAGES_CACHE_ENDPOINTS", "")
	for _, wire := range WirePriority {
		t.Run(string(wire), func(t *testing.T) {
			var calls atomic.Int32
			want := "gzip"
			if wire == WireResponses {
				want = "zstd"
			}
			var original []byte
			var mu sync.Mutex
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				n := calls.Add(1)
				body, err := io.ReadAll(r.Body)
				if err != nil {
					t.Error(err)
					return
				}
				enc := r.Header.Get("Content-Encoding")
				if n == 1 {
					if enc != want {
						t.Errorf("encoding %q want %q (%d bytes)", enc, want, len(body))
						w.WriteHeader(400)
						return
					}
					if enc == "gzip" {
						z, e := gzip.NewReader(bytes.NewReader(body))
						if e != nil {
							t.Error(e)
							return
						}
						defer z.Close()
						original, err = io.ReadAll(z)
					} else {
						z, e := zstd.NewReader(nil)
						if e != nil {
							t.Error(e)
							return
						}
						defer z.Close()
						original, err = z.DecodeAll(body, nil)
					}
					if err != nil {
						t.Error(err)
					}
					w.WriteHeader(http.StatusUnsupportedMediaType)
					return
				}
				if n != 2 || enc != "" || !bytes.Equal(original, body) {
					t.Errorf("unexpected replay n=%d encoding=%q", n, enc)
				}
				var fields map[string]any
				if json.Unmarshal(body, &fields) != nil {
					t.Error("invalid request JSON")
				}
				if (fields["service_tier"] == "priority") != (wire == WireChat || wire == WireResponses) {
					t.Error("wrong service tier gate")
				}
				if (fields["prompt_cache_retention"] == "24h") != (wire == WireChat || wire == WireResponses) {
					t.Error("wrong retention gate")
				}
				if bytes.Contains(body, []byte("cache_control")) {
					t.Error("unverified gateway received ephemeral breakpoint")
				}
				w.Header().Set("Content-Type", "text/event-stream")
				send := func(data string) { fmt.Fprintf(w, "data: %s\n\n", data) }
				switch wire {
				case WireResponses:
					send(`{"type":"response.created","response":{"id":"id"}}`)
					send(deltaFrame("ok"))
					send(strings.Replace(completedFrame("ok", "id", "gpt-test", 11, 2), `"cached_tokens":0`, `"cached_tokens":4`, 1))
				case WireMessages:
					send(`{"type":"message_start","message":{"usage":{"input_tokens":7,"cache_read_input_tokens":4}}}`)
					send(`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":"ok"}}`)
					send(`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":2}}`)
					send(`{"type":"message_stop"}`)
				case WireChat:
					send(`{"choices":[{"delta":{"content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":11,"completion_tokens":2,"prompt_tokens_details":{"cached_tokens":4}}}`)
					send("[DONE]")
				case WireGemini:
					send(`{"candidates":[{"content":{"parts":[{"text":"ok"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":11,"cachedContentTokenCount":4,"candidatesTokenCount":2}}`)
				}
			}))
			defer srv.Close()
			t.Setenv("GOLDER_TIER_ENDPOINTS", srv.URL)
			t.Setenv("GOLDER_CACHE_24H_ENDPOINTS", srv.URL)
			t.Setenv("GOLDER_"+strings.ToUpper(want)+"_ENDPOINTS", srv.URL)
			var p Provider
			switch wire {
			case WireChat:
				p = NewOpenAICompatibleProvider(srv.URL, nil)
			case WireResponses:
				p = NewOpenAIResponsesProvider("openai", srv.URL, nil)
			case WireMessages:
				p = NewAnthropicProvider(srv.URL, nil)
			case WireGemini:
				p = NewGeminiProtocolProvider("google", srv.URL, AuthBearer, nil)
			}
			r := optimizationRequest()
			r.Context.SystemPrompt = strings.Repeat("compress me ", 16000)
			msg, tr := runOptimized(t, p, r)
			if msg.Usage == nil || msg.Usage.InputTokens+msg.Usage.CacheReadTokens != 11 || calls.Load() != 2 {
				t.Fatalf("usage=%+v requests=%d err=%s", msg.Usage, calls.Load(), msg.ErrorMessage)
			}
			line := tr.String()
			for _, part := range []string{"attempts=2", "route=direct", "cache=hit", "cache_read=4", "output_tokens=2", "http=HTTP/1.1"} {
				if !strings.Contains(line, part) {
					t.Errorf("missing %s: %s", part, line)
				}
			}
			if tr.FirstTokenAt.IsZero() || tr.FirstSSEAt.IsZero() || tr.network.wrote.IsZero() || tr.network.got.IsZero() || tr.RequestBytes < 32<<10 {
				t.Errorf("missing phase: %s", line)
			}
		})
	}
}

func TestOptimizationSocket(t *testing.T) {
	for _, mode := range []string{"continue", "changed", "missing", "cut", "unsupported", "account"} {
		t.Run(mode, func(t *testing.T) {
			var upgrades, posts, writes atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPost {
					posts.Add(1)
					var body map[string]any
					if json.NewDecoder(r.Body).Decode(&body) != nil || body["previous_response_id"] != nil || body["store"] != false {
						t.Error("bad SSE fallback")
					}
					if body["prompt_cache_retention"] != "24h" {
						t.Error("fallback changed cache retention")
					}
					if items, _ := body["input"].([]any); mode == "missing" && len(items) != 3 {
						t.Error("lost replay history")
					}
					w.Header().Set("Content-Type", "text/event-stream")
					fmt.Fprintf(w, "data: %s\n\n", completedFrame("ok", "sse", "gpt-test", 5, 1))
					return
				}
				upgrades.Add(1)
				if mode == "unsupported" {
					w.WriteHeader(404)
					return
				}
				c, err := websocket.Accept(w, r, nil)
				if err != nil {
					t.Error(err)
					return
				}
				defer c.CloseNow()
				for {
					_, b, err := c.Read(r.Context())
					if err != nil {
						return
					}
					n := writes.Add(1)
					var frame struct {
						Type      string            `json:"type"`
						Previous  string            `json:"previous_response_id"`
						Input     []json.RawMessage `json:"input"`
						Retention string            `json:"prompt_cache_retention"`
					}
					if json.Unmarshal(b, &frame) != nil || frame.Type != "response.create" || frame.Retention != "24h" {
						t.Error("invalid WS request")
					}
					if mode == "cut" {
						return
					}
					if n == 2 {
						if mode == "changed" || mode == "account" {
							if frame.Previous != "" || len(frame.Input) != 3 {
								t.Error("unsafe incremental request")
							}
						} else if frame.Previous != "id1" || len(frame.Input) != 1 {
							t.Errorf("not incremental: %s", b)
						}
						if mode == "missing" {
							c.Write(r.Context(), websocket.MessageText, []byte(`{"type":"error","error":{"code":"previous_response_not_found"}}`))
							return
						}
					}
					for _, f := range []string{deltaFrame("ok"), completedFrame("ok", fmt.Sprintf("id%d", n), "gpt-test", 5, 1)} {
						if err = c.Write(r.Context(), websocket.MessageText, []byte(f)); err != nil {
							return
						}
					}
				}
			}))
			defer srv.Close()
			t.Setenv("GOLDER_RESPONSES_WS", "1")
			t.Setenv("GOLDER_WS_ENDPOINTS", srv.URL)
			t.Setenv("GOLDER_CACHE_24H_ENDPOINTS", srv.URL)
			d := NewOpenAIResponsesProvider("openai", srv.URL, nil)
			defer func() { d.socket.mu.Lock(); defer d.socket.mu.Unlock(); d.socket.reset() }()
			p := withStreamRetry(d, WireResponses)
			req := optimizationRequest()
			msg, trace := runOptimized(t, p, req)
			if mode == "cut" {
				if msg.StopReason != agentcore.StopReasonError || posts.Load() != 0 || writes.Load() != 1 {
					t.Errorf("unknown submission replayed: %+v", msg)
				}
				return
			}
			if msg.StopReason != agentcore.StopReasonEndTurn {
				t.Fatal(msg.ErrorMessage)
			}
			if mode != "unsupported" && trace.HTTPProto != "websocket" {
				t.Fatal(trace.String())
			}
			req.Context.Messages = append(req.Context.Messages, msg, userMsg("more"))
			if mode == "changed" {
				req.Context.Messages[0] = userMsg("edited")
			}
			if mode == "account" {
				req.Config.APIKey = "other-test"
			}
			msg, _ = runOptimized(t, p, req)
			if msg.StopReason != agentcore.StopReasonEndTurn {
				t.Fatal(msg.ErrorMessage)
			}
			wantUp, wantPosts := int32(1), int32(0)
			switch mode {
			case "account":
				wantUp = 2
			case "missing":
				wantPosts = 1
			case "unsupported":
				wantPosts = 2
			}
			if upgrades.Load() != wantUp || posts.Load() != wantPosts {
				t.Errorf("upgrades=%d posts=%d", upgrades.Load(), posts.Load())
			}
		})
	}
}

func TestOptimizationPrewarmRace(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	started := make(chan struct{})
	var count atomic.Int32
	d := newWarmDialer(nil, nil)
	key := warmKey{addr: ln.Addr().String()}
	d.base.ControlContext = func(ctx context.Context, network, address string, _ syscall.RawConn) error {
		if count.Add(1) == 1 {
			close(started)
			<-ctx.Done()
			return ctx.Err()
		}
		return nil
	}
	d.Warm(t.Context(), key)
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("warm did not start")
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	c, err := d.DialContext(ctx, "tcp", key.addr)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	d.Warm(ctx, key)
	if count.Load() != 2 {
		t.Error("unexpected duplicate dial")
	}
}
