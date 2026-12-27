package provider

import (
	"crypto/sha256"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
)

// OpencodeSessionHeader carries the client session id to opencode's Zen
// endpoints. The Go endpoint (modelList "lite") rejects requests without it
// (400 MissingSessionID: "cannot be routed efficiently"), using the value for
// sticky upstream routing. The full Zen endpoint tolerates its absence.
const OpencodeSessionHeader = "x-opencode-session"

// CommandCodeSessionHeader carries the per-conversation session id to Command
// Code's Provider API. Starting 2026-12-23T00:00:00Z, GOAT/Pro/Max requests to
// /chat/completions, /responses and /messages without it fail with 400
// session_id_required. One stable printable-ASCII value per conversation (up
// to 256 chars) is accepted.
const CommandCodeSessionHeader = "CommandCode-Session-Id"

// OpenRouterSessionHeader is OpenRouter's official sticky-routing and session
// grouping header. Its docs describe body session_id as equivalent, but the
// header works on both Chat Completions and Responses with one mechanism.
const OpenRouterSessionHeader = "x-session-id"

// GolderSessionHeader and GolderSessionPrefix identify a conversation to the
// Golder gateway. The prefix selects gateway session scoping; it is not an
// authentication credential or proof of client identity.
const GolderSessionHeader = "X-Session-Id"
const GolderSessionPrefix = "golder-v1:"

// AzureSessionHeader is the Microsoft Foundry / Azure OpenAI opaque
// conversation identifier for session affinity; prompt caching also uses
// prompt_cache_key in the Chat Completions body.
const AzureSessionHeader = "x-ms-session-id"

// ExtraSessionID is the StreamConfig.Extra key carrying the golder session id
// (see RunConfig.SessionID) from the loop to the provider drivers. It is
// opaque to every other layer.
const ExtraSessionID = "session_id"

// SessionHeaderName returns the session-affinity header a provider expects, or
// "" when it has no such contract. Built-in providers declare the header in the
// registry; opencode's own client gates on
// model.providerID.startsWith("opencode"), which remains the fallback for
// synthetic or renamed opencode provider ids.
func SessionHeaderName(providerName string) string {
	name := strings.ToLower(strings.TrimSpace(providerName))
	if spec, ok := LookupProviderSpec(name); ok && spec.SessionHeader != "" {
		return spec.SessionHeader
	}
	switch {
	case strings.HasPrefix(name, "opencode"):
		return OpencodeSessionHeader
	case name == "command-code":
		return CommandCodeSessionHeader
	default:
		return ""
	}
}

// promptCacheKeyEnabled reports whether the provider's Chat Completions API
// officially accepts prompt_cache_key. Registry gating keeps strict
// OpenAI-compatible endpoints that reject unknown fields untouched.
func promptCacheKeyEnabled(providerName string) bool {
	name := strings.ToLower(strings.TrimSpace(providerName))
	spec, ok := LookupProviderSpec(name)
	return ok && spec.PromptCacheKey
}

// SessionHeaderValue returns the value for a provider's session header. An
// explicit conversation id in extra always wins. A direct caller without one
// uses a stable process fallback; Golder Gateway uses a random fallback and
// formats its conversation id for the gateway's public protocol. Providers
// without a session-header contract return "".
func SessionHeaderValue(providerName string, extra map[string]any) string {
	if SessionHeaderName(providerName) == "" {
		return ""
	}
	if strings.EqualFold(strings.TrimSpace(providerName), GolderGatewayProvider) {
		sid := requestSessionID(extra)
		if sid == "" {
			sid = golderProcessSessionID()
		}
		digest := sha256.Sum256([]byte(sid))
		return fmt.Sprintf("%s%x", GolderSessionPrefix, digest)
	}
	if sid := requestSessionID(extra); sid != "" {
		return sid
	}
	return ProcessSessionID()
}

// Auxiliary calls without a conversation use an unguessable process-unique
// fallback rather than sharing PID/timestamp buckets across installations.
var golderProcessSessionID = sync.OnceValue(uuid.NewString)

// requestSessionID returns the session id carried in a StreamConfig.Extra map,
// trimmed, or "" when absent or blank. It is provider-agnostic: opencode
// providers also send the value as the sticky-routing header, and the
// Responses driver uses it as the backend's prompt_cache_key.
func requestSessionID(extra map[string]any) string {
	v, _ := extra[ExtraSessionID].(string)
	return strings.TrimSpace(v)
}

// WithSessionExtra returns a copy of extra carrying the session id under
// ExtraSessionID. It is a no-op (returns extra unchanged) when sid is empty
// or an id is already present, so an explicit value always wins and shared
// maps are never mutated.
func WithSessionExtra(extra map[string]any, sid string) map[string]any {
	sid = strings.TrimSpace(sid)
	if sid == "" {
		return extra
	}
	if v, _ := extra[ExtraSessionID].(string); strings.TrimSpace(v) != "" {
		return extra
	}
	out := make(map[string]any, len(extra)+1)
	for k, v := range extra {
		out[k] = v
	}
	out[ExtraSessionID] = sid
	return out
}

// ProcessSessionID returns a stable per-process session identity for callers
// that need a provider session header but have no real session id (e.g. the
// risk reviewer, a direct auxiliary completion, or a process-isolated
// sub-agent). Sharing one affinity bucket with the process's runs is the
// desired routing behavior there anyway.
var ProcessSessionID = sync.OnceValue(func() string {
	return fmt.Sprintf("golder-%d-%d", os.Getpid(), time.Now().Unix())
})
