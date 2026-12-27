package provider

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestGolderGatewayProviderSession(t *testing.T) {
	if GolderGatewayProvider != "golder-gateway" {
		t.Fatalf("provider ID = %q, want golder-gateway", GolderGatewayProvider)
	}
	spec, ok := LookupProviderSpec(GolderGatewayProvider)
	if !ok || spec.DisplayName != "Golder Gateway" || spec.SessionHeader != GolderSessionHeader {
		t.Fatalf("Golder Gateway provider = %+v, found=%t", spec, ok)
	}
	if len(spec.EnvVars) != 1 || spec.EnvVars[0] != "GOLDER_GATEWAY_API_KEY" {
		t.Fatalf("Golder Gateway credential variables = %v", spec.EnvVars)
	}
	if _, exists := LookupProviderSpec("golder"); exists {
		t.Fatal("ambiguous golder provider name must not be registered")
	}
	if got := ProviderNameForDisplay(DisplayProviderName(spec.Name)); got != spec.Name {
		t.Fatalf("display name round trip = %q, want %q", got, spec.Name)
	}
	if got := DisplayProviderName("openai"); got != "openai" {
		t.Fatalf("other provider label changed: %q", got)
	}

	first := SessionHeaderValue(GolderGatewayProvider, map[string]any{ExtraSessionID: "conversation-1"})
	want := fmt.Sprintf("%s%x", GolderSessionPrefix, sha256.Sum256([]byte("conversation-1")))
	if first != want || first != SessionHeaderValue(GolderGatewayProvider, map[string]any{ExtraSessionID: "conversation-1"}) {
		t.Fatalf("Golder conversation header is not stable: %q", first)
	}
	if first == SessionHeaderValue(GolderGatewayProvider, map[string]any{ExtraSessionID: "conversation-2"}) {
		t.Fatal("different conversations share a header")
	}
	fallback := SessionHeaderValue(GolderGatewayProvider, nil)
	if fallback != SessionHeaderValue(GolderGatewayProvider, nil) || !strings.HasPrefix(fallback, GolderSessionPrefix) {
		t.Fatalf("auxiliary fallback is not process-stable: %q", fallback)
	}
	if _, err := uuid.Parse(golderProcessSessionID()); err != nil {
		t.Fatalf("auxiliary fallback seed is not a UUID: %v", err)
	}
}

func TestGolderGatewayClientVersionMarker(t *testing.T) {
	previous := golderClientVersion.Load()
	t.Cleanup(func() { golderClientVersion.Store(previous) })
	for _, tc := range []struct{ version, want string }{
		{"v1.2.3-beta+7", "golder-gateway/1; version=v1.2.3-beta+7"},
		{"dev/local build:123", "golder-gateway/1; version=dev/local build:123"},
		{"bad\r\nheader", "golder-gateway/1; version=dev"},
		{strings.Repeat("x", 129), "golder-gateway/1; version=dev"},
		{"", "golder-gateway/1; version=dev"},
	} {
		SetGolderClientVersion(tc.version)
		if got := GolderClientHeaderValue(GolderGatewayProvider); got != tc.want {
			t.Errorf("version %q = %q, want %q", tc.version, got, tc.want)
		}
		if got := GolderClientHeaderValue("openai"); got != "" {
			t.Errorf("other provider received a Golder marker: %q", got)
		}
	}
}

func TestGolderGatewayChatAndResponsesHeaders(t *testing.T) {
	t.Setenv("GOLDER_WIRE_PROBE", "off")
	t.Setenv("GOLDER_PROXY", "")
	type observed struct {
		path, session, authorization, client string
		body                                 map[string]any
	}
	requests := make(chan observed, 2)
	roundTrip := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		requests <- observed{r.URL.Path, r.Header.Get(GolderSessionHeader), r.Header.Get("Authorization"), r.Header.Get(GolderClientHeader), body}
		if strings.HasSuffix(r.URL.Path, "/responses") {
			return sseResponse(completedFrame("ok", "resp-1", "m", 1, 1)), nil
		}
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/event-stream"}},
			Body: io.NopCloser(strings.NewReader("data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"))}, nil
	})
	clientCacheMu.Lock()
	previous, existed := clientCache["direct"]
	clientCache["direct"] = &http.Client{Transport: roundTrip}
	clientCacheMu.Unlock()
	t.Cleanup(func() {
		clientCacheMu.Lock()
		defer clientCacheMu.Unlock()
		if existed {
			clientCache["direct"] = previous
		} else {
			delete(clientCache, "direct")
		}
	})

	for _, protocol := range []string{ProtocolOpenAI, ProtocolOpenAIResponses} {
		p, _, err := ResolveNamedProvider(GolderGatewayProvider, "m", "https://gateway.example/v1", protocol, func(string) string { return "" })
		if err != nil {
			t.Fatalf("%s resolve: %v", protocol, err)
		}
		stream, err := p.StreamCompletion(context.Background(), CompletionRequest{
			Model: "m", Config: StreamConfig{APIKey: "test-key", Extra: map[string]any{ExtraSessionID: "conversation-1"}},
		})
		if err != nil {
			t.Fatalf("%s stream: %v", protocol, err)
		}
		for range stream.Events() {
		}
		var got observed
		select {
		case got = <-requests:
		case <-time.After(time.Second):
			t.Fatalf("%s did not issue a request", protocol)
		}
		wantSession := fmt.Sprintf("%s%x", GolderSessionPrefix, sha256.Sum256([]byte("conversation-1")))
		if got.session != wantSession || got.authorization != "Bearer test-key" || got.client != GolderClientHeaderValue(GolderGatewayProvider) {
			t.Fatalf("%s headers: session=%q authorization=%q client=%q", protocol, got.session, got.authorization, got.client)
		}
		if _, present := got.body["prompt_cache_key"]; present {
			t.Fatalf("%s sent an unscoped prompt cache key", protocol)
		}
	}
}

func TestGolderGatewayDiscoveryAndProbeHeaders(t *testing.T) {
	t.Setenv("GOLDER_PROXY", "")
	observed := make(chan *http.Request, 2)
	roundTrip := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		observed <- r.Clone(context.Background())
		if r.Method == http.MethodGet {
			return jsonResponse(http.StatusOK, `{"data":[{"id":"m"}]}`), nil
		}
		return jsonResponse(http.StatusOK, `{"id":"chat_1","choices":[{"message":{"content":"ok"}}]}`), nil
	})
	clientCacheMu.Lock()
	previous, existed := clientCache["direct"]
	clientCache["direct"] = &http.Client{Transport: roundTrip}
	clientCacheMu.Unlock()
	t.Cleanup(func() {
		clientCacheMu.Lock()
		defer clientCacheMu.Unlock()
		if existed {
			clientCache["direct"] = previous
		} else {
			delete(clientCache, "direct")
		}
	})

	ids, err := FetchProviderModels(context.Background(), GolderGatewayProvider, "https://gateway.example/v1", ProtocolOpenAI, "test-key")
	if err != nil || len(ids) != 1 || ids[0] != "m" {
		t.Fatalf("model discovery = %v, %v", ids, err)
	}
	_, err = probeWire(context.Background(), GolderGatewayProvider, &http.Client{Transport: roundTrip}, "https://gateway.example/v1", "test-key", "m", []Wire{WireChat}, time.Second)
	if err != nil {
		t.Fatalf("wire probe: %v", err)
	}
	for i := 0; i < 2; i++ {
		req := <-observed
		if req.Header.Get(GolderClientHeader) != GolderClientHeaderValue(GolderGatewayProvider) ||
			!strings.HasPrefix(req.Header.Get(GolderSessionHeader), GolderSessionPrefix) ||
			len(req.Header.Get(GolderSessionHeader)) != len(GolderSessionPrefix)+64 {
			t.Fatalf("%s %s missing valid Golder headers: %v", req.Method, req.URL.Path, req.Header)
		}
	}
}
