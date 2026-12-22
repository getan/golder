package provider

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/getan/golder/internal/agentcore"
)

func TestSplitSystemPromptPreservesFullText(t *testing.T) {
	full := "base instructions\n\nEnvironment:\n- OS: test"
	static, dynamic := SplitSystemPrompt(full)
	if static != "base instructions" {
		t.Fatalf("static = %q", static)
	}
	if dynamic != "\n\nEnvironment:\n- OS: test" {
		t.Fatalf("dynamic = %q", dynamic)
	}
	if static+dynamic != full {
		t.Fatalf("split does not reconstruct the full prompt: %q + %q", static, dynamic)
	}
	if s, d := SplitSystemPrompt("plain prompt"); s != "plain prompt" || d != "" {
		t.Fatalf("unsplit prompt = (%q, %q)", s, d)
	}
	if s, d := SplitSystemPrompt(""); s != "" || d != "" {
		t.Fatalf("empty prompt = (%q, %q)", s, d)
	}
}

func TestAnthropicPromptCacheControlGatedByProvider(t *testing.T) {
	full := "base instructions\n\nEnvironment:\n- Date: 2026-01-01"
	req := CompletionRequest{
		Model: "claude-x",
		Context: LlmContext{
			SystemPrompt:        full,
			SystemPromptStatic:  "base instructions",
			SystemPromptDynamic: "\n\nEnvironment:\n- Date: 2026-01-01",
			Messages: agentcore.MessageList{
				agentcore.UserMessage{
					RoleField: agentcore.RoleUser,
					Content:   agentcore.ContentList{agentcore.NewTextContent("hello")},
				},
			},
		},
	}

	body, err := encodeAnthropicRequest("anthropic", req, nil)
	if err != nil {
		t.Fatalf("encode native anthropic: %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(body, &decoded); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	blocks, ok := decoded["system"].([]any)
	if !ok || len(blocks) != 2 {
		t.Fatalf("native system = %#v, want two ordered content blocks", decoded["system"])
	}
	first, _ := blocks[0].(map[string]any)
	if first["type"] != "text" || first["text"] != "base instructions" {
		t.Fatalf("first system block = %#v", first)
	}
	control, _ := first["cache_control"].(map[string]any)
	if control["type"] != "ephemeral" {
		t.Fatalf("first system cache_control = %#v", first["cache_control"])
	}
	second, _ := blocks[1].(map[string]any)
	if second["text"] != "\n\nEnvironment:\n- Date: 2026-01-01" {
		t.Fatalf("second system block = %#v", second)
	}
	if _, ok := second["cache_control"]; ok {
		t.Fatalf("dynamic system block should not carry a second breakpoint: %#v", second)
	}

	msgs, _ := decoded["messages"].([]any)
	if len(msgs) != 1 {
		t.Fatalf("messages = %#v", decoded["messages"])
	}
	msg, _ := msgs[0].(map[string]any)
	content, _ := msg["content"].([]any)
	if len(content) != 1 {
		t.Fatalf("cached user content = %#v", msg["content"])
	}
	textBlock, _ := content[0].(map[string]any)
	if textBlock["text"] != "hello" {
		t.Fatalf("cached user text = %#v", textBlock)
	}
	msgControl, _ := textBlock["cache_control"].(map[string]any)
	if msgControl["type"] != "ephemeral" {
		t.Fatalf("rolling message cache_control = %#v", textBlock["cache_control"])
	}

	for _, providerName := range []string{"", "bedrock", "opencode-go"} {
		plainBody, err := encodeAnthropicRequest(providerName, req, nil)
		if err != nil {
			t.Fatalf("encode %q: %v", providerName, err)
		}
		var plain map[string]any
		if err := json.Unmarshal(plainBody, &plain); err != nil {
			t.Fatalf("unmarshal %q: %v", providerName, err)
		}
		if plain["system"] != full {
			t.Fatalf("%q system = %#v, want plain string", providerName, plain["system"])
		}
		if strings.Contains(string(plainBody), "cache_control") {
			t.Fatalf("%q unexpectedly received cache_control: %s", providerName, plainBody)
		}
	}
}

func TestAnthropicPromptCacheControlOnToolResult(t *testing.T) {
	req := CompletionRequest{
		Model: "claude-x",
		Context: LlmContext{
			SystemPrompt: "sys",
			Messages: agentcore.MessageList{
				agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: agentcore.ContentList{agentcore.NewTextContent("run")}},
				agentcore.ToolResultMessage{
					RoleField:  agentcore.RoleToolResult,
					ToolCallID: "call_1",
					ToolName:   "read",
					Content:    agentcore.ContentList{agentcore.NewTextContent("file body")},
				},
			},
		},
	}
	body, err := encodeAnthropicRequest("anthropic", req, nil)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(body, &decoded); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	msgs, _ := decoded["messages"].([]any)
	last, _ := msgs[len(msgs)-1].(map[string]any)
	blocks, _ := last["content"].([]any)
	toolResult, _ := blocks[0].(map[string]any)
	control, _ := toolResult["cache_control"].(map[string]any)
	if control["type"] != "ephemeral" {
		t.Fatalf("tool_result cache_control = %#v", toolResult["cache_control"])
	}
}
