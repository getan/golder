package provider

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/openai/openai-go/responses"
)

func decodeSocketEvent(t *testing.T, raw string) responses.ResponseStreamEventUnion {
	t.Helper()
	var ev responses.ResponseStreamEventUnion
	if err := json.Unmarshal([]byte(raw), &ev); err != nil {
		t.Fatalf("unmarshal socket event: %v", err)
	}
	return ev
}

func TestSocketFailedEventErrorUsesUpstreamClassification(t *testing.T) {
	ev := decodeSocketEvent(t, `{"type":"response.failed","sequence_number":1,"response":{"id":"resp-ws","error":{"code":"server_error","message":"upstream exploded"}}}`)
	err := socketFailedEventError(ev)
	if err == nil || !strings.Contains(err.Error(), "server_error") || !isStreamCutErr(err) {
		t.Fatalf("socket failed error = %v, want retryable typed upstream error", err)
	}
}

func TestSocketIncompleteEventErrorIsTerminal(t *testing.T) {
	ev := decodeSocketEvent(t, `{"type":"response.incomplete","sequence_number":2,"response":{"id":"resp-ws-inc","model":"gpt-4o","status":"incomplete","output":[],"incomplete_details":{"reason":"max_output_tokens"}}}`)
	err := socketIncompleteEventError(ev)
	if err == nil || !strings.Contains(err.Error(), "max_output_tokens") || isStreamCutErr(err) {
		t.Fatalf("socket incomplete error = %v, want non-retryable incomplete error", err)
	}
}

func TestSocketErrorEventCarriesRetryableCode(t *testing.T) {
	ev := decodeSocketEvent(t, `{"type":"error","code":"server_error","message":"upstream exploded","param":"","sequence_number":3}`)
	err := socketErrorEventError(ev, []byte(`{"type":"error","code":"server_error","message":"upstream exploded"}`))
	if err == nil || !isStreamCutErr(err) {
		t.Fatalf("socket error event = %v, want retryable typed upstream error", err)
	}
}
