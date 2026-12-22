package provider

import (
	"os"
	"strings"
)

// systemPromptDynamicMarker separates the stable base instruction from the
// environment/project-instruction suffix assembled by BuildSystemPrompt.
const systemPromptDynamicMarker = "\n\nEnvironment:\n"

// SplitSystemPrompt splits a full system prompt into a cacheable static prefix
// and a dynamic suffix. The concatenation of the two parts is exactly full, so
// providers that do not use prompt caching keep sending the original string.
func SplitSystemPrompt(full string) (static, dynamic string) {
	if full == "" {
		return "", ""
	}
	if idx := strings.Index(full, systemPromptDynamicMarker); idx > 0 {
		return full[:idx], full[idx:]
	}
	return full, ""
}

// Extended retention is independent of routing and response storage. It can
// change data handling, so require an explicit root even for first-party APIs.
func cacheRetention(base string) string {
	if endpointOptIn("GOLDER_CACHE_24H_ENDPOINTS", base) {
		return "24h"
	}
	return ""
}

// Only native Anthropic and explicitly selected Messages gateways get blocks.
func anthropicPromptCacheEnabled(providerName, baseURL string) bool {
	spec, ok := LookupProviderSpec(providerName)
	return os.Getenv("GOLDER_PROMPT_CACHE") != "0" &&
		((ok && spec.PromptCacheControl && strings.TrimRight(baseURL, "/") == spec.DefaultBaseURL) ||
			endpointOptIn("GOLDER_MESSAGES_CACHE_ENDPOINTS", baseURL))
}

func anthropicCacheControl() map[string]any {
	return map[string]any{"type": "ephemeral"}
}

// anthropicSystemBlocks renders the system field as content blocks. The static
// prefix gets the breakpoint; the dynamic environment/instructions suffix stays
// a separate, still-ordered block. A rolling message breakpoint below covers
// the full request prefix during multi-turn conversations.
func anthropicSystemBlocks(req CompletionRequest) any {
	full := req.Context.SystemPrompt
	static := req.Context.SystemPromptStatic
	dynamic := req.Context.SystemPromptDynamic
	if static == "" || static+dynamic != full {
		static, dynamic = SplitSystemPrompt(full)
	}
	blocks := make([]map[string]any, 0, 2)
	if static != "" {
		blocks = append(blocks, map[string]any{
			"type":          "text",
			"text":          static,
			"cache_control": anthropicCacheControl(),
		})
	}
	if dynamic != "" {
		blocks = append(blocks, map[string]any{"type": "text", "text": dynamic})
	}
	if len(blocks) == 0 {
		return full
	}
	return blocks
}

// applyAnthropicMessageCacheControl puts one rolling cache breakpoint on the
// latest cacheable content block. Earlier turn prefixes are then reusable when
// the next request repeats the same system, tools, and message prefix.
func applyAnthropicMessageCacheControl(msgs []map[string]any) {
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i] == nil {
			continue
		}
		switch content := msgs[i]["content"].(type) {
		case string:
			if strings.TrimSpace(content) == "" {
				continue
			}
			msgs[i]["content"] = []map[string]any{{
				"type":          "text",
				"text":          content,
				"cache_control": anthropicCacheControl(),
			}}
			return
		case []map[string]any:
			for j := len(content) - 1; j >= 0; j-- {
				block := content[j]
				if block == nil {
					continue
				}
				kind, _ := block["type"].(string)
				switch kind {
				case "text", "tool_result":
					block["cache_control"] = anthropicCacheControl()
					return
				}
			}
		}
	}
}
