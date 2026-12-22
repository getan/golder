package runtime

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/getan/golder/internal/agentcore"
	"github.com/getan/golder/internal/agenttool"
	"github.com/getan/golder/internal/provider"
)

type deferredTestTool struct {
	name   string
	desc   string
	schema string
}

func (t deferredTestTool) Name() string        { return t.name }
func (t deferredTestTool) Description() string { return t.desc }
func (t deferredTestTool) Schema() json.RawMessage {
	if t.schema == "" {
		return json.RawMessage(`{"type":"object"}`)
	}
	return json.RawMessage(t.schema)
}
func (t deferredTestTool) ExecutionMode() agentcore.ToolExecutionMode {
	return agentcore.ToolExecutionParallel
}
func (t deferredTestTool) Execute(context.Context, string, json.RawMessage, agentcore.ToolUpdateFunc) (agentcore.AgentToolResult, error) {
	return agentcore.AgentToolResult{}, nil
}

func toolNames(tools []agentcore.AgentTool) []string {
	names := make([]string, 0, len(tools))
	for _, tool := range tools {
		names = append(names, tool.Name())
	}
	return names
}

func TestRequestToolsDefersOptionalSchemasAndKeepsOrderStable(t *testing.T) {
	ctx := &agentcore.AgentContext{Tools: []agentcore.AgentTool{
		deferredTestTool{name: "read", desc: "read"},
		deferredTestTool{name: "browser", desc: "browser"},
		deferredTestTool{name: "websearch", desc: "search"},
	}}
	got := requestTools(ctx)
	if names := strings.Join(toolNames(got), ","); names != "load_tools,read" {
		t.Fatalf("request tools = %q, want load_tools,read", names)
	}
	loadTools, ok := got[0].(loadToolsTool)
	if !ok {
		t.Fatalf("first tool = %T, want loadToolsTool", got[0])
	}
	if desc := loadTools.Description(); !strings.Contains(desc, "browser") || !strings.Contains(desc, "websearch") {
		t.Fatalf("load_tools description does not list deferred names: %q", desc)
	}
	// Repeated requests must keep the same ordered tool prefix.
	first := strings.Join(toolNames(requestTools(ctx)), ",")
	second := strings.Join(toolNames(requestTools(ctx)), ",")
	if first != second {
		t.Fatalf("tool order changed between requests: %q vs %q", first, second)
	}
	if provider.PromptFingerprint("prompt", requestTools(ctx)) != provider.PromptFingerprint("prompt", requestTools(ctx)) {
		t.Fatal("prompt fingerprint changed without tool changes")
	}
}

func TestLoadToolsActivatesSchemasAndRejectsUnknownNamesAtomically(t *testing.T) {
	ctx := &agentcore.AgentContext{Tools: []agentcore.AgentTool{
		deferredTestTool{name: "read", desc: "read"},
		deferredTestTool{name: "browser", desc: "browser"},
		deferredTestTool{name: "websearch", desc: "search"},
	}}
	bad := executeLoadToolsCall(context.Background(), ctx, agentcore.AgentToolCall{
		ID: "bad", Name: loadToolsName, Arguments: json.RawMessage(`{"names":["browser","missing"]}`),
	}, nil)
	if !bad.IsError || !strings.Contains(textContentOf(bad.Content), "unknown tool") {
		t.Fatalf("invalid load_tools result = %+v", bad)
	}
	if ctx.ActivatedTools["browser"] {
		t.Fatal("invalid batch partially activated browser")
	}

	var events []agentcore.AgentEvent
	emit := func(_ context.Context, ev agentcore.AgentEvent) error {
		events = append(events, ev)
		return nil
	}
	ok := executeLoadToolsCall(context.Background(), ctx, agentcore.AgentToolCall{
		ID: "ok", Name: loadToolsName, Arguments: json.RawMessage(`{"names":["browser"]}`),
	}, emit)
	if ok.IsError || !strings.Contains(textContentOf(ok.Content), "Loaded tool schemas: browser") {
		t.Fatalf("valid load_tools result = %+v", ok)
	}
	if len(events) != 2 {
		t.Fatalf("load_tools events = %d, want start/end", len(events))
	}
	got := requestTools(ctx)
	names := strings.Join(toolNames(got), ",")
	if names != "browser,load_tools,read" {
		// load_tools remains while websearch is still deferred; browser is now active.
		t.Fatalf("request tools after loading browser = %q", names)
	}
}

func TestDeferredToolsSeedFromHistory(t *testing.T) {
	ctx := &agentcore.AgentContext{
		Tools: []agentcore.AgentTool{
			deferredTestTool{name: "read", desc: "read"},
			deferredTestTool{name: "browser", desc: "browser"},
			deferredTestTool{name: "websearch", desc: "search"},
		},
		Messages: agentcore.MessageList{
			agentcore.AssistantMessage{RoleField: agentcore.RoleAssistant, Content: agentcore.ContentList{
				agentcore.NewToolCallContent("c1", "browser", json.RawMessage(`{}`)),
				agentcore.NewToolCallContent("c2", loadToolsName, json.RawMessage(`{"names":["websearch"]}`)),
			}},
		},
	}
	got := requestTools(ctx)
	if names := strings.Join(toolNames(got), ","); names != "browser,read,websearch" {
		t.Fatalf("history-seeded tools = %q, want browser,read,websearch", names)
	}
	if !ctx.DeferredToolsSeeded {
		t.Fatal("history seed flag was not set")
	}
}

func TestRunLoopInterceptsLoadTools(t *testing.T) {
	p := &fauxProvider{
		name:   "faux",
		models: []provider.Model{{Provider: "faux", ID: "faux"}},
		turns: []fauxTurn{
			toolCallTurn("load-1", loadToolsName, `{"names":["browser"]}`),
			textTurn("done"),
		},
	}
	cfg := newFauxRunCfg(p,
		deferredTestTool{name: "read", desc: "read"},
		deferredTestTool{name: "browser", desc: "browser"},
	)
	ctx := &agentcore.AgentContext{Tools: cfg.Batch.Registry.List(), Messages: agentcore.MessageList{
		agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: agentcore.ContentList{agentcore.NewTextContent("start")}},
	}}
	_, msgs := collectStream(t, agentLoop(context.Background(), ctx, cfg))
	if p.callCount() != 2 {
		t.Fatalf("provider calls = %d, want 2", p.callCount())
	}
	if got := strings.Join(toolNames(p.requestAt(0).Context.Tools), ","); got != "load_tools,read" {
		t.Fatalf("first request tools = %q, want load_tools,read", got)
	}
	if got := strings.Join(toolNames(p.requestAt(1).Context.Tools), ","); got != "browser,read" {
		t.Fatalf("second request tools = %q, want browser,read", got)
	}
	if !ctx.ActivatedTools["browser"] {
		t.Fatal("load_tools did not activate browser")
	}
	foundResult := false
	for _, msg := range msgs {
		if tr, ok := msg.(agentcore.ToolResultMessage); ok && tr.ToolCallID == "load-1" {
			foundResult = true
			if tr.IsError || !strings.Contains(textContentOf(tr.Content), "Loaded tool schemas: browser") {
				t.Fatalf("load_tools tool result = %+v", tr)
			}
		}
	}
	if !foundResult {
		t.Fatal("load_tools result was not appended to the conversation")
	}
}

func TestLoadToolsDoesNotSuppressComputerHandoff(t *testing.T) {
	t.Setenv("GOLDER_SANDBOX", "off")
	requested := false
	computer := &agenttool.ComputerRequestTool{Request: func(context.Context, string) error {
		requested = true
		return nil
	}}
	p := &fauxProvider{turns: []fauxTurn{
		multiToolCallTurn(
			agentcore.NewToolCallContent("load", loadToolsName, json.RawMessage(`{"names":["browser"]}`)),
			agentcore.NewToolCallContent("desktop", "computer_request", json.RawMessage(`{"application":"Calculator"}`)),
		),
		textTurn("should not run"),
	}}
	cfg := newFauxRunCfg(p, computer, deferredTestTool{name: "browser"})
	ctx := &agentcore.AgentContext{Tools: cfg.Batch.Registry.List(), Messages: agentcore.MessageList{
		agentcore.NewUserInput(agentcore.ContentList{agentcore.NewTextContent("start")}),
	}}
	_, _ = collectStream(t, agentLoop(context.Background(), ctx, cfg))
	if !requested || p.callCount() != 1 {
		t.Fatalf("desktop handoff did not settle run: requested=%t provider calls=%d", requested, p.callCount())
	}
}
