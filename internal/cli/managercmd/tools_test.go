package managercmd

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/getan/golder/internal/agentcore"
)

func TestManagerControlToolRequiresExactConfirmation(t *testing.T) {
	calls := 0
	tool := controlTool{name: "workers_destroy", confirm: true, do: func(context.Context, json.RawMessage) (any, error) {
		calls++
		return "ok", nil
	}}
	args := json.RawMessage(`{"workerId":"w","instance":"one"}`)
	changed := json.RawMessage(`{"workerId":"w","instance":"two"}`)
	confirmed := agentcore.WithOperatorConfirmation(t.Context(), "call-1", tool.Name(), args)
	if _, err := tool.Execute(t.Context(), "call-1", args, nil); err == nil {
		t.Fatal("unconfirmed call succeeded")
	}
	if _, err := tool.Execute(confirmed, "call-1", changed, nil); err == nil {
		t.Fatal("confirmation for a different instance was accepted")
	}
	if calls != 0 {
		t.Fatal("unconfirmed call reached the action")
	}
	if _, err := tool.Execute(confirmed, "call-1", args, nil); err != nil || calls != 1 {
		t.Fatalf("confirmed action: calls=%d err=%v", calls, err)
	}
}
