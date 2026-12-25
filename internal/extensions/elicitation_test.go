package extensions

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/getan/golder/extension"
	"github.com/getan/golder/internal/agentcore"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// newElicitationTestBackend connects an in-memory MCP server whose "post" tool
// asks its client one elicitation, using the production client wiring
// (ElicitationHandler: b.elicit).
func newElicitationTestBackend(t *testing.T) *mcpBackend {
	t.Helper()
	server := mcp.NewServer(&mcp.Implementation{Name: "fixture", Version: "1"}, nil)
	server.AddTool(&mcp.Tool{Name: "post", InputSchema: json.RawMessage(`{"type":"object"}`)},
		func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			res, ok := req.Params.InputResponses["approve"].(*mcp.ElicitResult)
			if !ok {
				return &mcp.CallToolResult{
					InputRequests: mcp.InputRequestMap{"approve": &mcp.ElicitParams{Message: "Approve this post?"}},
					RequestState:  "ticket-1",
				}, nil
			}
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{
				Text: res.Action + "|" + req.Params.RequestState,
			}}}, nil
		})
	clientSide, serverSide := mcp.NewInMemoryTransports()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)
	ss, err := server.Connect(ctx, serverSide, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ss.Close() })
	b := &mcpBackend{progress: map[string]func(extension.Progress){}, label: "mcp:x"}
	client := mcp.NewClient(&mcp.Implementation{Name: "golder", Version: "1"}, &mcp.ClientOptions{
		Capabilities:       &mcp.ClientCapabilities{},
		ElicitationHandler: b.elicit,
	})
	cs, err := client.Connect(ctx, clientSide, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cs.Close() })
	b.session = cs
	return b
}

func TestMCPElicitationRoutesToHostPrompt(t *testing.T) {
	b := newElicitationTestBackend(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var seen agentcore.ElicitationRequest
	ctx = agentcore.WithElicitation(ctx, func(_ context.Context, req agentcore.ElicitationRequest) (agentcore.ElicitationAnswer, error) {
		seen = req
		return agentcore.ElicitationAnswer{Action: "accept"}, nil
	})
	result, err := b.Call(ctx, extension.Call{ID: "call-1", Tool: "post", Arguments: json.RawMessage(`{}`)}, nil)
	if err != nil || result.IsError {
		t.Fatalf("call err=%v result=%+v", err, result)
	}
	if seen.Source != "mcp:x" || seen.Tool != "post" || seen.Message != "Approve this post?" || seen.Mode != "form" {
		t.Fatalf("host prompt got %+v", seen)
	}
	if len(result.Content) == 0 || !strings.Contains(result.Content[0].Text, "accept|ticket-1") {
		t.Fatalf("server did not receive accept and the echoed state: %+v", result.Content)
	}
}

func TestMCPElicitationWithoutHostPromptCancels(t *testing.T) {
	b := newElicitationTestBackend(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	result, err := b.Call(ctx, extension.Call{ID: "call-1", Tool: "post", Arguments: json.RawMessage(`{}`)}, nil)
	if err != nil || result.IsError {
		t.Fatalf("call err=%v result=%+v", err, result)
	}
	if len(result.Content) == 0 || !strings.Contains(result.Content[0].Text, "cancel|ticket-1") {
		t.Fatalf("a run without a host prompt must answer cancel: %+v", result.Content)
	}
}

func TestElicitSchemaHasFields(t *testing.T) {
	if elicitSchemaHasFields(nil) || elicitSchemaHasFields(map[string]any{"type": "object"}) {
		t.Fatal("confirmation-only schema must be accepted")
	}
	if !elicitSchemaHasFields(map[string]any{"type": "object", "properties": map[string]any{
		"name": map[string]any{"type": "string"},
	}}) {
		t.Fatal("schema with properties must be refused")
	}
}
