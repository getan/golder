package agenttool

import (
	"context"
	"encoding/json"
	"net"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"

	"github.com/getan/golder/internal/agentcore"
	"github.com/getan/golder/internal/execsess"
	"github.com/getan/golder/internal/resourceguard"
)

type admissionFunc func(context.Context, resourceguard.Scope) (execsess.LaunchGuard, error)

func (f admissionFunc) Acquire(ctx context.Context, scope resourceguard.Scope) (execsess.LaunchGuard, error) {
	return f(ctx, scope)
}

func TestRemoteResourceAdmissionRejectsNonUnixConnections(t *testing.T) {
	a, b := net.Pipe()
	defer b.Close()
	admission := RemoteResourceAdmission{Token: "private-token", Dial: func(context.Context) (net.Conn, error) { return a, nil }}
	if _, err := admission.Acquire(t.Context(), resourceguard.Scope{}); err == nil {
		t.Fatal("unauthenticated transport was accepted")
	}
}

func TestBashDescriptionExplainsEnabledResourceGuard(t *testing.T) {
	SetDefaultResourceAdmission(admissionFunc(func(context.Context, resourceguard.Scope) (execsess.LaunchGuard, error) {
		return &admissionGuard{}, nil
	}))
	t.Cleanup(func() { SetDefaultResourceAdmission(nil) })
	description := (&BashTool{}).Description()
	if !strings.Contains(description, "shared resource guard") || !strings.Contains(description, "never automatic replay") {
		t.Fatalf("missing resource guard guidance: %s", description)
	}
}

type admissionGuard struct {
	stopped   atomic.Int32
	attached  atomic.Int32
	completed atomic.Int32
}

func (g *admissionGuard) AttachPID(context.Context, int) error {
	g.attached.Add(1)
	return nil
}
func (*admissionGuard) Release(_ context.Context, start func() error) error { return start() }
func (g *admissionGuard) Complete(context.Context) resourceguard.Outcome {
	g.completed.Add(1)
	return resourceguard.Outcome{}
}
func (g *admissionGuard) Stop(context.Context, resourceguard.Event) resourceguard.Outcome {
	g.stopped.Add(1)
	return resourceguard.Outcome{}
}

func TestResourceAdmissionPrecedesGateAndReleasesOnDenial(t *testing.T) {
	guard := &admissionGuard{}
	var acquired bool
	tool := execTool{name: "bash", run: func(context.Context, string, json.RawMessage, agentcore.ToolUpdateFunc) (agentcore.AgentToolResult, error) {
		t.Fatal("denied tool ran")
		return agentcore.AgentToolResult{}, nil
	}}
	cfg := newExecCfg(t, tool)
	cfg.ResourceAdmission = admissionFunc(func(context.Context, resourceguard.Scope) (execsess.LaunchGuard, error) {
		acquired = true
		return guard, nil
	})
	cfg.BeforeToolCall = func(context.Context, agentcore.AgentToolCall) *agentcore.BeforeToolCallDecision {
		if !acquired {
			t.Fatal("security gate ran before resource admission")
		}
		return &agentcore.BeforeToolCallDecision{Block: true}
	}
	result, _ := executeToolCall(t.Context(), cfg, agentcore.AgentToolCall{ID: "call", Name: "bash", Arguments: json.RawMessage(`{}`)}, nil)
	if !result.IsError || guard.stopped.Load() != 1 {
		t.Fatalf("denial = %+v, stops=%d", result, guard.stopped.Load())
	}
}

func TestResourceAdmissionFailureReportsCommandNotStarted(t *testing.T) {
	tool := execTool{name: "bash", run: func(context.Context, string, json.RawMessage, agentcore.ToolUpdateFunc) (agentcore.AgentToolResult, error) {
		t.Fatal("command ran after admission failed")
		return agentcore.AgentToolResult{}, nil
	}}
	cfg := newExecCfg(t, tool)
	cfg.ResourceAdmission = admissionFunc(func(context.Context, resourceguard.Scope) (execsess.LaunchGuard, error) {
		return nil, resourceguard.ErrInvalidConfig
	})
	cfg.BeforeToolCall = func(context.Context, agentcore.AgentToolCall) *agentcore.BeforeToolCallDecision {
		t.Fatal("security gate ran after admission failed")
		return nil
	}
	result, _ := executeToolCall(t.Context(), cfg, agentcore.AgentToolCall{ID: "call", Name: "bash", Arguments: json.RawMessage(`{}`)}, nil)
	text := agentcore.ContentToText(result.Content)
	if !result.IsError || !strings.Contains(text, "command was not started") || !strings.Contains(text, "guardian reservation state may need inspection") {
		t.Fatalf("admission failure = %+v text=%q", result, text)
	}
}

func TestGuardedBashIsNeverRetriedAfterTransientError(t *testing.T) {
	guard := &admissionGuard{}
	var attempts int
	tool := execTool{name: "bash", run: func(context.Context, string, json.RawMessage, agentcore.ToolUpdateFunc) (agentcore.AgentToolResult, error) {
		attempts++
		return agentcore.AgentToolResult{}, syscall.ETIMEDOUT
	}}
	cfg := newExecCfg(t, tool)
	cfg.ResourceAdmission = admissionFunc(func(context.Context, resourceguard.Scope) (execsess.LaunchGuard, error) { return guard, nil })
	result, _ := executeToolCall(t.Context(), cfg, agentcore.AgentToolCall{ID: "call", Name: "bash", Arguments: json.RawMessage(`{}`)}, nil)
	if !result.IsError || attempts != 1 || guard.stopped.Load() != 1 {
		t.Fatalf("result=%+v attempts=%d stops=%d", result, attempts, guard.stopped.Load())
	}
}
