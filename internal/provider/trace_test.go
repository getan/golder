package provider

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/getan/golder/internal/agentcore"
)

type traceTestDecoder struct{}

func (traceTestDecoder) Decode(payload []byte) ([]StreamEvent, error) {
	switch string(payload) {
	case "meta":
		return []StreamEvent{StreamStartEvent{Partial: agentcore.AssistantMessage{RoleField: agentcore.RoleAssistant}}}, nil
	case "token":
		return []StreamEvent{StreamTextEvent{Partial: agentcore.AssistantMessage{
			RoleField: agentcore.RoleAssistant,
			Content:   agentcore.ContentList{agentcore.NewTextContent("hello")},
		}}}, nil
	case "done":
		return []StreamEvent{StreamDoneEvent{Message: agentcore.AssistantMessage{
			RoleField:  agentcore.RoleAssistant,
			StopReason: agentcore.StopReasonEndTurn,
			Usage: &agentcore.Usage{
				InputTokens:      7,
				OutputTokens:     5,
				CacheReadTokens:  321,
				CacheWriteTokens: 12,
			},
		}}}, nil
	default:
		return nil, nil
	}
}

func (traceTestDecoder) Finish() ([]StreamEvent, error) { return nil, nil }

func TestRequestTraceRecordsTransportPhasesAndUsage(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher, _ := w.(http.Flusher)
		fmt.Fprint(w, "data: meta\n\n")
		if flusher != nil {
			flusher.Flush()
		}
		time.Sleep(25 * time.Millisecond)
		fmt.Fprint(w, "data: token\n\ndata: done\n\n")
		if flusher != nil {
			flusher.Flush()
		}
	}))
	defer srv.Close()

	trace := NewRequestTrace("test-provider", "test-model")
	trace.SetPromptSummary(123, 2, 3, "abc12345")
	ctx := WithRequestTrace(context.Background(), trace)
	body := `{"body":"bytes"}`
	stream, err := StreamRequest(ctx, TransportConfig{
		Client: srv.Client(),
		NewRequest: func(ctx context.Context) (*http.Request, error) {
			return http.NewRequestWithContext(ctx, http.MethodPost, srv.URL, strings.NewReader(body))
		},
		Decoder: traceTestDecoder{},
	})
	if err != nil {
		t.Fatalf("StreamRequest: %v", err)
	}
	var textEvents int
	for ev := range stream.Events() {
		if _, ok := ev.(StreamTextEvent); ok {
			textEvents++
		}
	}
	if textEvents != 1 {
		t.Fatalf("text events = %d, want 1", textEvents)
	}

	if trace.RequestBuiltAt.IsZero() || trace.ConnectStartAt.IsZero() || trace.HeadersAt.IsZero() {
		t.Fatalf("missing request/connect/header timestamps: %+v", trace)
	}
	if trace.FirstSSEAt.IsZero() || trace.FirstTokenAt.IsZero() || trace.DoneAt.IsZero() {
		t.Fatalf("missing SSE/token/done timestamps: %+v", trace)
	}
	if !trace.FirstSSEAt.Before(trace.FirstTokenAt) {
		t.Fatalf("first SSE %v is not before first token %v", trace.FirstSSEAt, trace.FirstTokenAt)
	}
	if trace.Attempts != 1 {
		t.Fatalf("attempts = %d, want 1", trace.Attempts)
	}
	if trace.RequestBytes != int64(len(body)) {
		t.Fatalf("request bytes = %d, want %d", trace.RequestBytes, len(body))
	}
	if trace.HTTPProto == "" {
		t.Fatal("HTTP protocol was not recorded")
	}
	if trace.CacheReadTokens != 321 || trace.CacheWrite != 12 || trace.InputTokens != 7 || trace.OutputTokens != 5 {
		t.Fatalf("usage = read:%d write:%d input:%d output:%d", trace.CacheReadTokens, trace.CacheWrite, trace.InputTokens, trace.OutputTokens)
	}
	if trace.Failed {
		t.Fatal("trace marked failed on a successful stream")
	}

	line := trace.String()
	for _, want := range []string{
		"golder: request-trace provider=test-provider model=test-model status=ok",
		"request_bytes=16",
		"attempts=1",
		"cache=hit",
		"cache_read=321",
		"cache_write=12",
		"prefix=abc12345",
		"system_chars=123",
		"tools=2",
		"messages=3",
	} {
		if !strings.Contains(line, want) {
			t.Errorf("trace line %q missing %q", line, want)
		}
	}
	if strings.Contains(line, srv.URL) {
		t.Fatalf("trace line leaked server URL: %q", line)
	}
}

func TestRequestTraceMarksFailureWithoutErrorText(t *testing.T) {
	trace := NewRequestTrace("test-provider", "test-model")
	trace.MarkFailed()
	line := trace.String()
	if !strings.Contains(line, "status=error") {
		t.Fatalf("trace line %q missing error status", line)
	}
	if strings.Contains(line, "http://") || strings.Contains(line, "https://") {
		t.Fatalf("trace line leaked a URL: %q", line)
	}
}
