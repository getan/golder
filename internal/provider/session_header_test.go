package provider

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/openai/openai-go/option"
)

func TestSessionHeaderName(t *testing.T) {
	cases := []struct {
		name string
		want string
	}{
		{"opencode-go", OpencodeSessionHeader},
		{"opencode-zen", OpencodeSessionHeader},
		{" OpenCode-Go ", OpencodeSessionHeader},
		{"commandcode", CommandCodeSessionHeader},
		{"command-code", CommandCodeSessionHeader},
		{" CommandCode ", CommandCodeSessionHeader},
		{"openai", ""},
		{"anthropic", ""},
		{"", ""},
	}
	for _, c := range cases {
		if got := SessionHeaderName(c.name); got != c.want {
			t.Errorf("SessionHeaderName(%q) = %q, want %q", c.name, got, c.want)
		}
	}
}

func drainHeaderStream(t *testing.T, stream *AssistantMessageEventStream) {
	t.Helper()
	for range stream.Events() {
	}
}

func TestCommandCodeChatSessionHeader(t *testing.T) {
	var gotHeader, gotOpencodeHeader string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHeader = r.Header.Get(CommandCodeSessionHeader)
		gotOpencodeHeader = r.Header.Get(OpencodeSessionHeader)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"))
	}))
	defer srv.Close()

	d := &openAICompatDriver{name: "commandcode", baseURL: srv.URL, models: []Model{{Provider: "commandcode", ID: "m"}}}
	run := func(extra map[string]any) {
		stream, err := d.StreamCompletion(context.Background(), CompletionRequest{
			Model:  "m",
			Config: StreamConfig{APIKey: "k", Extra: extra},
		})
		if err != nil {
			t.Fatalf("stream: %v", err)
		}
		drainHeaderStream(t, stream)
	}

	run(map[string]any{ExtraSessionID: "conv-1"})
	if gotHeader != "conv-1" {
		t.Errorf("CommandCode-Session-Id = %q, want conv-1", gotHeader)
	}
	if gotOpencodeHeader != "" {
		t.Errorf("x-opencode-session = %q, want empty for Command Code", gotOpencodeHeader)
	}

	run(nil)
	if gotHeader != ProcessSessionID() {
		t.Errorf("fallback CommandCode-Session-Id = %q, want %q", gotHeader, ProcessSessionID())
	}
}

func TestCommandCodeAnthropicSessionHeader(t *testing.T) {
	var gotHeader string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHeader = r.Header.Get(CommandCodeSessionHeader)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(anthropicToolUseSSE))
	}))
	defer srv.Close()

	p := NewAnthropicProtocolProvider("commandcode", srv.URL, AuthXAPIKey, []Model{{Provider: "commandcode", ID: "m"}})
	run := func(extra map[string]any) {
		stream, err := p.StreamCompletion(context.Background(), CompletionRequest{
			Model:  "m",
			Config: StreamConfig{APIKey: "k", Extra: extra},
		})
		if err != nil {
			t.Fatalf("stream: %v", err)
		}
		drainHeaderStream(t, stream)
	}

	run(map[string]any{ExtraSessionID: "conv-2"})
	if gotHeader != "conv-2" {
		t.Errorf("CommandCode-Session-Id = %q, want conv-2", gotHeader)
	}

	run(nil)
	if gotHeader != ProcessSessionID() {
		t.Errorf("fallback CommandCode-Session-Id = %q, want %q", gotHeader, ProcessSessionID())
	}
}

func TestCommandCodeResponsesSessionHeader(t *testing.T) {
	var gotHeader, gotOpencodeHeader string
	rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		gotHeader = r.Header.Get(CommandCodeSessionHeader)
		gotOpencodeHeader = r.Header.Get(OpencodeSessionHeader)
		return sseResponse(completedFrame("hi", "resp-1", "m", 1, 1)), nil
	})
	d := NewOpenAIResponsesProvider("commandcode", "https://example.test/v1", nil)
	d.clientOpts = []option.RequestOption{
		option.WithHTTPClient(&http.Client{Transport: rt}),
	}
	run := func(extra map[string]any) {
		stream, err := d.StreamCompletion(context.Background(), CompletionRequest{
			Model:  "m",
			Config: StreamConfig{APIKey: "test-key", Extra: extra},
		})
		if err != nil {
			t.Fatalf("responses stream: %v", err)
		}
		drainHeaderStream(t, stream)
	}

	run(map[string]any{ExtraSessionID: "conv-3"})
	if gotHeader != "conv-3" {
		t.Errorf("CommandCode-Session-Id = %q, want conv-3", gotHeader)
	}
	if gotOpencodeHeader != "" {
		t.Errorf("x-opencode-session = %q, want empty for Command Code", gotOpencodeHeader)
	}

	run(nil)
	if gotHeader != ProcessSessionID() {
		t.Errorf("fallback CommandCode-Session-Id = %q, want %q", gotHeader, ProcessSessionID())
	}
}

func TestProbeWireCarriesProviderSessionHeader(t *testing.T) {
	for _, tc := range []struct {
		provider string
		header   string
	}{
		{"commandcode", CommandCodeSessionHeader},
		{"opencode-go", OpencodeSessionHeader},
	} {
		t.Run(tc.provider, func(t *testing.T) {
			var gotHeader string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				gotHeader = r.Header.Get(tc.header)
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"object":"response","id":"resp_1"}`))
			}))
			defer srv.Close()

			got, err := probeWire(context.Background(), tc.provider, nil, srv.URL, "", "m", []Wire{WireResponses}, time.Second)
			if err != nil {
				t.Fatalf("probeWire: %v", err)
			}
			if got != WireResponses {
				t.Errorf("probeWire = %q, want responses", got)
			}
			if gotHeader != ProcessSessionID() {
				t.Errorf("%s = %q, want %q", tc.header, gotHeader, ProcessSessionID())
			}
		})
	}
}

func TestFetchProviderModelsCarriesProviderSessionHeader(t *testing.T) {
	for _, tc := range []struct {
		provider string
		header   string
	}{
		{"commandcode", CommandCodeSessionHeader},
		{"opencode-go", OpencodeSessionHeader},
	} {
		t.Run(tc.provider, func(t *testing.T) {
			var gotHeader string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				gotHeader = r.Header.Get(tc.header)
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"data":[{"id":"m1"}]}`))
			}))
			defer srv.Close()

			ids, err := FetchProviderModels(context.Background(), tc.provider, srv.URL, "openai", "")
			if err != nil {
				t.Fatalf("FetchProviderModels: %v", err)
			}
			if len(ids) != 1 || ids[0] != "m1" {
				t.Errorf("ids = %v, want [m1]", ids)
			}
			if gotHeader != ProcessSessionID() {
				t.Errorf("%s = %q, want %q", tc.header, gotHeader, ProcessSessionID())
			}
		})
	}
}
