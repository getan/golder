package provider

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/getan/golder/internal/agentcore"
	"github.com/getan/golder/internal/cli/config"
)

func TestOptimizationProxyPrewarm(t *testing.T) {
	t.Setenv("GOLDER_HOME", t.TempDir())
	t.Setenv("GOLDER_PROXY", "")
	t.Setenv("GOLDER_PREWARM", "1")
	var requests, conns atomic.Int32
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if !r.URL.IsAbs() || r.URL.Host != "relay.invalid" {
			t.Error("not a proxy request")
		}
		io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	}))
	srv.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			conns.Add(1)
		}
	}
	srv.Start()
	defer srv.Close()
	if err := config.SaveProxyConfig(config.ProxyConfig{URL: srv.URL, Providers: []string{"openai"}}); err != nil {
		t.Fatal(err)
	}
	base := "http://relay.invalid/v1"
	p := NewOpenAICompatibleProvider(base, nil)
	PrewarmRoute(t.Context(), p.Name(), base)
	key := warmKey{addr: srv.Listener.Addr().String()}
	transportWarmDialer.mu.Lock()
	entry := transportWarmDialer.entries[key]
	transportWarmDialer.mu.Unlock()
	if entry == nil {
		t.Fatal("did not prewarm proxy hop")
	}
	select {
	case <-entry.ready:
	case <-time.After(time.Second):
		t.Fatal("proxy prewarm stalled")
	}
	if requests.Load() != 0 {
		t.Fatal("prewarm sent an HTTP request")
	}
	_, first := runOptimized(t, p, optimizationRequest())
	PrewarmRoute(t.Context(), p.Name(), base)
	_, second := runOptimized(t, p, optimizationRequest())
	if !strings.Contains(first.String(), "route=proxy") || !strings.Contains(first.String(), "prewarm=hit") || !strings.Contains(second.String(), "prewarm=pooled") || conns.Load() != 1 || requests.Load() != 2 {
		t.Fatalf("first %s; second %s; connections %d requests %d", first, second, conns.Load(), requests.Load())
	}
}

func TestOptimizationCancelledWarm(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	d := newWarmDialer(nil, nil)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	key := warmKey{addr: ln.Addr().String()}
	d.Warm(ctx, key)
	if err := ln.(*net.TCPListener).SetDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatal(err)
	}
	c, err := ln.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	cancel()
	c.SetReadDeadline(time.Now().Add(time.Second))
	if n, err := c.Read(make([]byte, 1)); n != 0 || err != io.EOF {
		t.Fatalf("expected close without data, n=%d err=%v", n, err)
	}
}

func TestOptimizationGatesAndTrace(t *testing.T) {
	base := "https://relay.example/v1"
	t.Setenv("GOLDER_SERVICE_TIER", "priority")
	t.Setenv("GOLDER_REQUEST_COMPRESSION", "auto")
	t.Setenv("GOLDER_PROMPT_CACHE", "1")
	t.Setenv("GOLDER_RESPONSES_WS", "1")
	for _, k := range []string{"TIER", "GZIP", "ZSTD", "WS", "MESSAGES_CACHE", "CACHE_24H"} {
		t.Setenv("GOLDER_"+k+"_ENDPOINTS", base)
	}
	for _, other := range []string{base + "2", base + "?query", "https://relay.example.invalid/v1", "https://user@relay.example/v1"} {
		if cacheRetention(other) != "" || serviceTier(other) != "" || requestEncoding(other, WireChat) != "" || anthropicPromptCacheEnabled("anthropic", other) || NewOpenAIResponsesProvider("openai", other, nil).socketEnabled() {
			t.Fatal("endpoint gate failed", other)
		}
	}
	body, err := encodeChatRequest("openai", optimizationRequest(), openAIAPI)
	if err != nil || strings.Contains(string(body), "prompt_cache_retention") {
		t.Fatalf("unlisted API root must not request extended retention: %v", err)
	}
	if !anthropicPromptCacheEnabled("relay", base) || serviceTier(base) != "priority" {
		t.Fatal("explicit root ignored")
	}
	tr := NewRequestTrace("openai", "https://example.invalid/?secret")
	tr.MarkFailed()
	tr.Finish(agentcore.AssistantMessage{StopReason: agentcore.StopReasonEndTurn, Usage: &agentcore.Usage{InputTokens: 100}}, nil)
	if s := tr.String(); !strings.Contains(s, "cache=unknown") || !strings.Contains(s, "status=ok") || strings.Contains(s, "secret") {
		t.Fatal(s)
	}
	tr = NewRequestTrace("openai", "model")
	tr.ObserveEvents([]StreamEvent{StreamDoneEvent{Message: agentcore.AssistantMessage{Usage: &agentcore.Usage{CacheReported: true}}}})
	if !strings.Contains(tr.String(), "cache=miss") {
		t.Fatal(tr.String())
	}
}
