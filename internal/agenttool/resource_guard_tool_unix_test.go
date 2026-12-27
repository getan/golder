//go:build darwin || linux

package agenttool

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/getan/golder/internal/agentcore"
	"github.com/getan/golder/internal/resourceguard"
)

func TestResourceGuardRecoveryNeedsExactHumanConfirmation(t *testing.T) {
	root := filepath.Join(t.TempDir(), "guard")
	j, err := resourceguard.OpenJournal(root)
	if err != nil {
		t.Fatal(err)
	}
	if err := j.Begin(); err != nil {
		t.Fatal(err)
	}
	j.Close()
	tool := &ResourceGuardTool{root: root}
	prepared, err := tool.PrepareCall(t.Context(), json.RawMessage(`{"action":"recover"}`))
	if err != nil || !tool.RequiresOperatorConfirmationFor(prepared) || !strings.Contains(string(prepared), resourceguard.RecoveryWarning) {
		t.Fatalf("prepared=%s err=%v", prepared, err)
	}
	if _, err := tool.PrepareCall(t.Context(), json.RawMessage(`{"action":"recover","marker_identity":"forged"}`)); err == nil {
		t.Fatal("caller supplied its own target binding")
	}
	for _, ctx := range []context.Context{
		context.Background(),
		agentcore.WithOperatorConfirmation(context.Background(), "other", tool.Name(), prepared),
		agentcore.WithPolicyApproval(context.Background(), "one", tool.Name(), prepared),
		agentcore.WithSandboxRequest(agentcore.WithOperatorConfirmation(context.Background(), "one", tool.Name(), prepared)),
	} {
		result, err := tool.Execute(ctx, "one", prepared, nil)
		if err != nil || !result.IsError {
			t.Fatalf("unapproved recovery=%+v err=%v", result, err)
		}
		if _, err := os.Lstat(filepath.Join(root, "active")); err != nil {
			t.Fatalf("unapproved call changed marker: %v", err)
		}
	}
	ctx := agentcore.WithOperatorConfirmation(context.Background(), "one", tool.Name(), prepared)
	result, err := tool.Execute(ctx, "one", prepared, nil)
	if err != nil || result.IsError {
		t.Fatalf("approved recovery=%+v err=%v", result, err)
	}
	if _, err := os.Lstat(filepath.Join(root, "active")); !os.IsNotExist(err) {
		t.Fatalf("approved marker still exists: %v", err)
	}
}

func TestResourceGuardExecutorBindsApprovalToPreparedMarker(t *testing.T) {
	root := filepath.Join(t.TempDir(), "guard")
	createMarker := func() {
		t.Helper()
		j, err := resourceguard.OpenJournal(root)
		if err != nil {
			t.Fatal(err)
		}
		if err := j.Begin(); err != nil {
			t.Fatal(err)
		}
		j.Close()
	}
	createMarker()
	tool := &ResourceGuardTool{root: root}
	cfg := newExecCfg(t, tool)
	approved := false
	cfg.BeforeToolCall = func(_ context.Context, call agentcore.AgentToolCall) *agentcore.BeforeToolCallDecision {
		if !call.RequireOperatorConfirmation || !strings.Contains(string(call.Arguments), resourceguard.RecoveryWarning) {
			t.Fatalf("approval omitted human requirement or warning: %+v", call)
		}
		return &agentcore.BeforeToolCallDecision{OperatorConfirmed: approved}
	}
	call := agentcore.AgentToolCall{ID: "recover", Name: tool.Name(), Arguments: json.RawMessage(`{"action":"recover"}`)}
	result, _ := executeToolCall(t.Context(), cfg, call, nil)
	if !result.IsError {
		t.Fatal("executor allowed recovery without a human confirmation")
	}
	if _, err := os.Lstat(filepath.Join(root, "active")); err != nil {
		t.Fatalf("unapproved marker changed: %v", err)
	}
	approved = true
	cfg.BeforeToolCall = func(_ context.Context, call agentcore.AgentToolCall) *agentcore.BeforeToolCallDecision {
		if !call.RequireOperatorConfirmation || !strings.Contains(string(call.Arguments), resourceguard.RecoveryWarning) {
			t.Fatalf("missing prepared recovery facts: %+v", call)
		}
		if err := os.Remove(filepath.Join(root, "active")); err != nil {
			t.Fatal(err)
		}
		createMarker() // simulate another guardian generation during the dialog
		return &agentcore.BeforeToolCallDecision{OperatorConfirmed: approved}
	}
	result, _ = executeToolCall(t.Context(), cfg, call, nil)
	if !result.IsError {
		t.Fatal("approval for an earlier marker cleared its replacement")
	}
	if _, err := os.Lstat(filepath.Join(root, "active")); err != nil {
		t.Fatalf("replacement marker changed: %v", err)
	}
}
