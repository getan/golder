package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/getan/golder/internal/agentcore"
	"github.com/getan/golder/internal/agenttool"
	"github.com/getan/golder/internal/execsess"
	"github.com/getan/golder/internal/provider"
	"github.com/getan/golder/internal/resourceguard"
)

func TestSubagentPropagatesResourceScopeToChildTools(t *testing.T) {
	child := &fauxProvider{name: "faux-child", models: []provider.Model{{Provider: "faux-child", ID: "child"}},
		turns: []fauxTurn{toolCallTurn("call-1", "probe", `{}`), textTurn("done")}}
	var observed resourceguard.Scope
	probe := execTool{name: "probe", mode: agentcore.ToolExecutionParallel,
		run: func(ctx context.Context, _ string, _ json.RawMessage, _ agentcore.ToolUpdateFunc) (agentcore.AgentToolResult, error) {
			observed, _ = resourceguard.ScopeFromContext(ctx)
			return agentcore.AgentToolResult{Content: agentcore.ContentList{agentcore.NewTextContent("ok")}}, nil
		}}
	sub := NewSubAgentTool(SubAgentSpec{Name: "task", NewRunConfig: func() RunConfig { return newFauxRunCfg(child, probe) }})
	parent := resourceguard.NewScope(t.Context(), resourceguard.ScopeMain)
	ctx := resourceguard.WithScope(t.Context(), parent)
	if _, err := sub.Execute(ctx, "task-call", json.RawMessage(`{"prompt":"go"}`), nil); err != nil {
		t.Fatal(err)
	}
	if observed.ID == "" || observed.ID == parent.ID || observed.ParentID != parent.ID || observed.Kind != resourceguard.ScopeSubagent {
		t.Fatalf("child scope = %+v, parent = %+v", observed, parent)
	}
}

func TestProcessSubagentCarriesResourceScopeAsMetadata(t *testing.T) {
	sub := NewSubAgentTool(SubAgentSpec{Name: "task", Isolation: SubAgentIsolationProcess, Process: SubAgentProcessConfig{Model: "faux"}})
	var observed *resourceguard.Scope
	sub.processCall = func(_ context.Context, _ SubAgentProcessConfig, params SubAgentRunParams) (string, error) {
		observed = params.ResourceScope
		return "done", nil
	}
	parent := resourceguard.NewScope(t.Context(), resourceguard.ScopeMain)
	ctx := resourceguard.WithScope(t.Context(), parent)
	if _, err := sub.Execute(ctx, "task-call", json.RawMessage(`{"prompt":"go"}`), nil); err != nil {
		t.Fatal(err)
	}
	if observed == nil || observed.ID == "" || observed.ParentID != parent.ID || observed.Kind != resourceguard.ScopeSubagent {
		t.Fatalf("child scope = %+v, parent = %+v", observed, parent)
	}
}

func TestRootRunSharesResourceScopeAcrossToolCalls(t *testing.T) {
	child := &fauxProvider{name: "faux", models: []provider.Model{{Provider: "faux", ID: "model"}},
		turns: []fauxTurn{toolCallTurn("first", "probe", `{}`), toolCallTurn("second", "probe", `{}`), textTurn("done")}}
	var observed []resourceguard.Scope
	probe := execTool{name: "probe", mode: agentcore.ToolExecutionParallel,
		run: func(ctx context.Context, _ string, _ json.RawMessage, _ agentcore.ToolUpdateFunc) (agentcore.AgentToolResult, error) {
			scope, _ := resourceguard.ScopeFromContext(ctx)
			observed = append(observed, scope)
			return agentcore.AgentToolResult{Content: agentcore.ContentList{agentcore.NewTextContent("ok")}}, nil
		}}
	agent := &agentcore.AgentContext{Messages: agentcore.MessageList{agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: agentcore.ContentList{agentcore.NewTextContent("go")}}}}
	collectStream(t, agentLoop(t.Context(), agent, newFauxRunCfg(child, probe)))
	if len(observed) != 2 || observed[0].ID == "" || observed[0] != observed[1] || observed[0].Kind != resourceguard.ScopeMain {
		t.Fatalf("tool scopes = %+v", observed)
	}
}

type denyingResourceAdmission struct{ calls atomic.Int32 }

func (a *denyingResourceAdmission) Acquire(context.Context, resourceguard.Scope) (execsess.LaunchGuard, error) {
	a.calls.Add(1)
	return nil, errors.New("resource admission denied")
}

func TestSubagentInheritsResourceAdmission(t *testing.T) {
	admission := &denyingResourceAdmission{}
	child := &fauxProvider{name: "child", models: []provider.Model{{Provider: "child", ID: "child"}},
		turns: []fauxTurn{toolCallTurn("child-call", "bash", `{}`), textTurn("child done")}}
	var ran atomic.Bool
	probe := execTool{name: "bash", run: func(context.Context, string, json.RawMessage, agentcore.ToolUpdateFunc) (agentcore.AgentToolResult, error) {
		ran.Store(true)
		return agentcore.AgentToolResult{}, nil
	}}
	sub := NewSubAgentTool(SubAgentSpec{Name: "task", NewRunConfig: func() RunConfig { return newFauxRunCfg(child, probe) }})
	parent := &fauxProvider{name: "parent", models: []provider.Model{{Provider: "parent", ID: "parent"}},
		turns: []fauxTurn{toolCallTurn("task-call", "task", `{"prompt":"go"}`), textTurn("parent done")}}
	cfg := newFauxRunCfg(parent, sub)
	cfg.Batch.ResourceAdmission = admission
	agent := &agentcore.AgentContext{Messages: agentcore.MessageList{agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: agentcore.ContentList{agentcore.NewTextContent("go")}}}}
	_, messages := collectStream(t, agentLoop(t.Context(), agent, cfg))
	if admission.calls.Load() != 1 || ran.Load() {
		t.Fatalf("admission calls=%d child ran=%t", admission.calls.Load(), ran.Load())
	}
	if child.callCount() != 1 || parent.callCount() != 2 {
		t.Fatalf("child turns=%d parent turns=%d", child.callCount(), parent.callCount())
	}
	for _, message := range messages {
		if result, ok := message.(agentcore.ToolResultMessage); ok && result.ToolCallID == "task-call" {
			if !result.IsError || !strings.Contains(agentcore.ContentToText(result.Content), "resource_unavailable") {
				t.Fatalf("resource failure was hidden from parent: %+v", result)
			}
			return
		}
	}
	t.Fatal("parent did not receive a subagent tool result")
}

func TestProcessSubagentFailsClosedWithoutSharedSupervisor(t *testing.T) {
	admission := &denyingResourceAdmission{}
	var launched atomic.Bool
	sub := NewSubAgentTool(SubAgentSpec{Name: "task", Isolation: SubAgentIsolationProcess, Process: SubAgentProcessConfig{Model: "faux"}})
	sub.processCall = func(context.Context, SubAgentProcessConfig, SubAgentRunParams) (string, error) {
		launched.Store(true)
		return "done", nil
	}
	parent := &fauxProvider{name: "parent", models: []provider.Model{{Provider: "parent", ID: "parent"}},
		turns: []fauxTurn{toolCallTurn("task-call", "task", `{"prompt":"go"}`), textTurn("parent done")}}
	cfg := newFauxRunCfg(parent, sub)
	cfg.Batch.ResourceAdmission = admission
	agent := &agentcore.AgentContext{Messages: agentcore.MessageList{agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: agentcore.ContentList{agentcore.NewTextContent("go")}}}}
	collectStream(t, agentLoop(t.Context(), agent, cfg))
	if launched.Load() {
		t.Fatal("unprotected process subagent was launched")
	}
}

func TestResourceStopLatchStopsDerivedRunsBeforeAnotherModelTurn(t *testing.T) {
	admission := &denyingResourceAdmission{}
	child := &fauxProvider{name: "child", models: []provider.Model{{Provider: "child", ID: "child"}},
		turns: []fauxTurn{toolCallTurn("child-call", "bash", `{}`), textTurn("must not be requested")}}
	probe := execTool{name: "bash", run: func(context.Context, string, json.RawMessage, agentcore.ToolUpdateFunc) (agentcore.AgentToolResult, error) {
		t.Fatal("denied command ran")
		return agentcore.AgentToolResult{}, nil
	}}
	sub := NewSubAgentTool(SubAgentSpec{Name: "task", NewRunConfig: func() RunConfig { return newFauxRunCfg(child, probe) }})
	parent := &fauxProvider{name: "parent", models: []provider.Model{{Provider: "parent", ID: "parent"}},
		turns: []fauxTurn{toolCallTurn("task-call", "task", `{"prompt":"go"}`), textTurn("must not be requested")}}
	cfg := newFauxRunCfg(parent, sub)
	cfg.Batch.ResourceAdmission = admission
	agent := &agentcore.AgentContext{Messages: agentcore.MessageList{agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: agentcore.ContentList{agentcore.NewTextContent("go")}}}}
	latch := &agenttool.ResourceStopLatch{}
	ctx := agenttool.WithResourceStopLatch(t.Context(), latch)
	collectStream(t, agentLoop(ctx, agent, cfg))
	if latch.Code() != "resource_unavailable" || child.callCount() != 1 || parent.callCount() != 1 {
		t.Fatalf("stop=%q child turns=%d parent turns=%d", latch.Code(), child.callCount(), parent.callCount())
	}
}

func TestRootRunUsesApplicationResourceAdmission(t *testing.T) {
	admission := &denyingResourceAdmission{}
	agenttool.SetDefaultResourceAdmission(admission)
	t.Cleanup(func() { agenttool.SetDefaultResourceAdmission(nil) })
	var ran atomic.Bool
	probe := execTool{name: "bash", run: func(context.Context, string, json.RawMessage, agentcore.ToolUpdateFunc) (agentcore.AgentToolResult, error) {
		ran.Store(true)
		return agentcore.AgentToolResult{}, nil
	}}
	provider := &fauxProvider{name: "parent", models: []provider.Model{{Provider: "parent", ID: "parent"}},
		turns: []fauxTurn{toolCallTurn("call", "bash", `{}`), textTurn("done")}}
	agent := &agentcore.AgentContext{Messages: agentcore.MessageList{agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: agentcore.ContentList{agentcore.NewTextContent("go")}}}}
	collectStream(t, agentLoop(t.Context(), agent, newFauxRunCfg(provider, probe)))
	if admission.calls.Load() != 1 || ran.Load() {
		t.Fatalf("default admission calls=%d command ran=%t", admission.calls.Load(), ran.Load())
	}
}
