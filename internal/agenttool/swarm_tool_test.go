package agenttool

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/getan/golder/internal/agentcore"
	"github.com/getan/golder/internal/permissions"
)

type countingSwarmHandler struct{ calls int }

func (h *countingSwarmHandler) CallSwarm(context.Context, json.RawMessage) (any, error) {
	h.calls++
	return map[string]bool{"ok": true}, nil
}

func TestSwarmRequiresExactConfirmationForReviewAndAskMutations(t *testing.T) {
	h := &countingSwarmHandler{}
	tool := &SwarmTool{}
	mode := permissions.New(permissions.Auto)
	tool.Bind(h, mode)
	review := json.RawMessage(`{"action":"review","taskId":"t","attempt":1,"instance":"one","verdict":"approve"}`)
	changed := json.RawMessage(`{"action":"review","taskId":"t","attempt":1,"instance":"two","verdict":"approve"}`)
	confirmed := agentcore.WithOperatorConfirmation(t.Context(), "call", tool.Name(), review)
	if _, err := tool.Execute(t.Context(), "call", review, nil); err == nil {
		t.Fatal("review succeeded without human confirmation")
	}
	if _, err := tool.Execute(confirmed, "call", changed, nil); err == nil {
		t.Fatal("confirmation for another worker instance was accepted")
	}
	if _, err := tool.Execute(confirmed, "call", review, nil); err != nil || h.calls != 1 {
		t.Fatalf("confirmed review calls=%d err=%v", h.calls, err)
	}
	mode.Set(permissions.Ask)
	if tool.RequiresOperatorConfirmationFor(json.RawMessage(`{"action":"status"}`)) || !tool.RequiresOperatorConfirmationFor(json.RawMessage(`{"action":"spawn"}`)) {
		t.Fatal("ask mode did not distinguish reads from mutations")
	}
	if _, err := tool.Execute(t.Context(), "spawn", json.RawMessage(`{"action":"spawn"}`), nil); err == nil {
		t.Fatal("ask-mode spawn succeeded without confirmation")
	}
}

func TestSwarmReadOnlyAndUnboundToolFailClosed(t *testing.T) {
	tool := &SwarmTool{}
	result, err := tool.Execute(t.Context(), "one", json.RawMessage(`{"action":"spawn"}`), nil)
	if err != nil || !result.IsError {
		t.Fatalf("unbound tool = %+v, %v", result, err)
	}
	h := &countingSwarmHandler{}
	tool.Bind(h, permissions.New(permissions.ReadOnly))
	result, err = tool.Execute(t.Context(), "two", json.RawMessage(`{"action":"stop"}`), nil)
	if err != nil || !result.IsError || h.calls != 0 {
		t.Fatalf("read-only mutation = %+v, %v; calls=%d", result, err, h.calls)
	}
	result, err = tool.Execute(t.Context(), "three", json.RawMessage(`{"action":"status"}`), nil)
	if err != nil || result.IsError || h.calls != 1 {
		t.Fatalf("read-only status = %+v, %v; calls=%d", result, err, h.calls)
	}
}
