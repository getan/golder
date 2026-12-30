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

func TestSwarmReviewIsCoordinatorDecisionAndAskStillGatesMutations(t *testing.T) {
	h := &countingSwarmHandler{}
	tool := &SwarmTool{}
	mode := permissions.New(permissions.Auto)
	tool.Bind(h, mode)
	review := json.RawMessage(`{"action":"review","taskId":"t","attempt":1,"instance":"one","verdict":"approve"}`)
	changed := json.RawMessage(`{"action":"review","taskId":"t","attempt":1,"instance":"two","verdict":"approve"}`)
	if tool.RequiresOperatorConfirmationFor(review) {
		t.Fatal("review requested operator confirmation in auto mode")
	}
	if _, err := tool.Execute(t.Context(), "call", review, nil); err != nil || h.calls != 1 {
		t.Fatalf("review calls=%d err=%v", h.calls, err)
	}
	if _, err := tool.Execute(t.Context(), "call-2", changed, nil); err != nil || h.calls != 2 {
		t.Fatalf("second review calls=%d err=%v", h.calls, err)
	}
	mode.Set(permissions.Ask)
	if tool.RequiresOperatorConfirmationFor(json.RawMessage(`{"action":"status"}`)) ||
		tool.RequiresOperatorConfirmationFor(review) ||
		!tool.RequiresOperatorConfirmationFor(json.RawMessage(`{"action":"spawn"}`)) {
		t.Fatal("ask mode did not distinguish reads from mutations")
	}
	if _, err := tool.Execute(t.Context(), "review-ask", review, nil); err != nil || h.calls != 3 {
		t.Fatalf("ask-mode review calls=%d err=%v", h.calls, err)
	}
	if _, err := tool.Execute(t.Context(), "spawn", json.RawMessage(`{"action":"spawn"}`), nil); err == nil {
		t.Fatal("ask-mode spawn succeeded without confirmation")
	}
	// Keep the confirmation helper exercised for the permission-gated actions.
	confirmed := agentcore.WithOperatorConfirmation(t.Context(), "spawn-confirmed", tool.Name(), json.RawMessage(`{"action":"spawn"}`))
	if _, err := tool.Execute(confirmed, "spawn-confirmed", json.RawMessage(`{"action":"spawn"}`), nil); err != nil || h.calls != 4 {
		t.Fatalf("confirmed spawn calls=%d err=%v", h.calls, err)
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

func TestSwarmBoardPlanPermissionSemantics(t *testing.T) {
	h := &countingSwarmHandler{}
	tool := &SwarmTool{}
	mode := permissions.New(permissions.Auto)
	tool.Bind(h, mode)
	plain := json.RawMessage(`{"action":"board_post","text":"coordination note"}`)
	mention := json.RawMessage(`{"action":"board_post","text":"@api please check"}`)
	humanMention := json.RawMessage(`{"action":"board_post","text":"@you review this"}`)
	plan := json.RawMessage(`{"action":"plan_set","plan":"{}"}`)
	clear := json.RawMessage(`{"action":"plan_clear"}`)
	read := json.RawMessage(`{"action":"board_read"}`)
	for _, raw := range []json.RawMessage{plain, mention, humanMention, plan, clear, read} {
		if tool.RequiresOperatorConfirmationFor(raw) {
			t.Fatalf("auto mode requested confirmation for %s", raw)
		}
	}

	mode.Set(permissions.ReadOnly)
	for _, raw := range []json.RawMessage{plain, plan, clear} {
		result, err := tool.Execute(t.Context(), "ro-"+string(raw), raw, nil)
		if err != nil || !result.IsError || h.calls != 0 {
			t.Fatalf("read-only write %s = %+v, %v; calls=%d", raw, result, err, h.calls)
		}
	}
	result, err := tool.Execute(t.Context(), "ro-read", read, nil)
	if err != nil || result.IsError || h.calls != 1 {
		t.Fatalf("read-only board_read = %+v, %v; calls=%d", result, err, h.calls)
	}

	mode.Set(permissions.Ask)
	if tool.RequiresOperatorConfirmationFor(plain) || tool.RequiresOperatorConfirmationFor(humanMention) ||
		tool.RequiresOperatorConfirmationFor(plan) || tool.RequiresOperatorConfirmationFor(clear) || tool.RequiresOperatorConfirmationFor(read) {
		t.Fatal("ask mode over-gated coordination actions without worker mention")
	}
	if !tool.RequiresOperatorConfirmationFor(mention) {
		t.Fatal("ask mode did not gate board_post that steers a worker")
	}
	if _, err := tool.Execute(t.Context(), "ask-mention", mention, nil); err == nil || h.calls != 1 {
		t.Fatalf("ask unconfirmed mention err=%v calls=%d", err, h.calls)
	}
	confirmed := agentcore.WithOperatorConfirmation(t.Context(), "ask-mention-confirmed", tool.Name(), mention)
	if _, err := tool.Execute(confirmed, "ask-mention-confirmed", mention, nil); err != nil || h.calls != 2 {
		t.Fatalf("confirmed mention err=%v calls=%d", err, h.calls)
	}
	if _, err := tool.Execute(t.Context(), "ask-plain", plain, nil); err != nil || h.calls != 3 {
		t.Fatalf("ask plain board_post err=%v calls=%d", err, h.calls)
	}
}
