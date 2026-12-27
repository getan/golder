package agenttool

import (
	"context"
	"encoding/json"
	"sync/atomic"
	"testing"
	"time"

	"github.com/getan/golder/internal/agentcore"
	"github.com/getan/golder/internal/execsess"
	"github.com/getan/golder/internal/resourceguard"
)

func TestResourceStopLatchRequiresTrustedStructuredEvidence(t *testing.T) {
	latch := &ResourceStopLatch{}
	ctx := WithResourceStopLatch(t.Context(), latch)
	result := agentcore.AgentToolResult{Details: map[string]any{"code": "resource_exceeded"}}
	spoof := execTool{name: "bash", run: func(context.Context, string, json.RawMessage, agentcore.ToolUpdateFunc) (agentcore.AgentToolResult, error) {
		return result, nil
	}}
	noteResourceStop(ctx, spoof, result, true)
	if latch.Code() != "" {
		t.Fatal("an unrelated tool spoofed trusted resource evidence")
	}
	noteResourceStop(ctx, &BashTool{}, result, false)
	if latch.Code() != "" {
		t.Fatal("successful output became a resource stop")
	}
	noteResourceStop(ctx, &BashTool{}, result, true)
	if latch.Code() != "resource_exceeded" {
		t.Fatalf("resource code = %q", latch.Code())
	}
	noteResourceStop(ctx, &WriteStdinTool{}, agentcore.AgentToolResult{Details: map[string]any{"resource": map[string]any{"code": "cleanup_incomplete"}}}, true)
	if latch.Code() != "cleanup_incomplete" || !ResourceStopRequested(ctx) {
		t.Fatalf("cleanup evidence = %q", latch.Code())
	}
}

func TestResourceStopCancelsQueuedAdmission(t *testing.T) {
	latch := &ResourceStopLatch{}
	ctx := WithResourceStopLatch(t.Context(), latch)
	entered := make(chan struct{})
	var ran atomic.Bool
	tool := execTool{name: "bash", run: func(context.Context, string, json.RawMessage, agentcore.ToolUpdateFunc) (agentcore.AgentToolResult, error) {
		ran.Store(true)
		return agentcore.AgentToolResult{}, nil
	}}
	cfg := newExecCfg(t, tool)
	cfg.ResourceAdmission = admissionFunc(func(ctx context.Context, _ resourceguard.Scope) (execsess.LaunchGuard, error) {
		close(entered)
		<-ctx.Done()
		return nil, ctx.Err()
	})
	done := make(chan agentcore.ToolResultMessage, 1)
	go func() {
		result, _ := executeToolCall(ctx, cfg, agentcore.AgentToolCall{ID: "call", Name: "bash", Arguments: json.RawMessage(`{}`)}, nil)
		done <- result
	}()
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("admission was not reached")
	}
	markResourceStop(ctx, "resource_exceeded")
	select {
	case result := <-done:
		if !result.IsError || ran.Load() || latch.Code() != "resource_exceeded" {
			t.Fatalf("result=%+v ran=%t code=%q", result, ran.Load(), latch.Code())
		}
	case <-time.After(time.Second):
		t.Fatal("queued admission did not stop")
	}
}

func TestResourceStopDuringGateDoesNotStartCommand(t *testing.T) {
	latch := &ResourceStopLatch{}
	ctx := WithResourceStopLatch(t.Context(), latch)
	guard := &admissionGuard{}
	entered, proceed := make(chan struct{}), make(chan struct{})
	var ran atomic.Bool
	tool := execTool{name: "bash", run: func(context.Context, string, json.RawMessage, agentcore.ToolUpdateFunc) (agentcore.AgentToolResult, error) {
		ran.Store(true)
		return agentcore.AgentToolResult{}, nil
	}}
	cfg := newExecCfg(t, tool)
	cfg.ResourceAdmission = admissionFunc(func(context.Context, resourceguard.Scope) (execsess.LaunchGuard, error) { return guard, nil })
	cfg.BeforeToolCall = func(context.Context, agentcore.AgentToolCall) *agentcore.BeforeToolCallDecision {
		close(entered)
		<-proceed
		return nil
	}
	done := make(chan agentcore.ToolResultMessage, 1)
	go func() {
		result, _ := executeToolCall(ctx, cfg, agentcore.AgentToolCall{ID: "call", Name: "bash", Arguments: json.RawMessage(`{}`)}, nil)
		done <- result
	}()
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("security gate was not reached")
	}
	markResourceStop(ctx, "resource_exceeded")
	close(proceed)
	select {
	case result := <-done:
		if !result.IsError || ran.Load() || guard.stopped.Load() != 1 {
			t.Fatalf("result=%+v ran=%t guard stops=%d", result, ran.Load(), guard.stopped.Load())
		}
	case <-time.After(time.Second):
		t.Fatal("stopped call did not finish")
	}
}
