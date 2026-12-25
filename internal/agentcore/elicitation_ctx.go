package agentcore

import (
	"context"
	"encoding/json"
)

// ElicitationRequest is a server-initiated question from an extension (MCP
// elicitation/create) asked while its tool call is in flight. Message, URL and
// RequestedSchema come from the extension and are untrusted data, never host
// instructions.
//
// Answering an elicitation is UI input for that one request only: it grants no
// sandbox capability, operator confirmation or policy approval. Those stay
// with the host's own trust/permission gates.
type ElicitationRequest struct {
	// Source is the host-derived label of the extension that asked, such as
	// "mcp:x". It is filled by the extension host, not by the server.
	Source string
	// Tool is the tool call waiting on the answer, such as "x_post".
	Tool string
	// Message is the question text shown to the person.
	Message string
	// Mode is "form" (default) or "url".
	Mode string
	// URL is the elicitation URL for mode "url".
	URL string
	// RequestedSchema is the optional form schema advertised by the extension.
	RequestedSchema json.RawMessage
}

// ElicitationAnswer is the person's response, mapped to the MCP ElicitResult.
// Action is "accept", "decline" or "cancel".
type ElicitationAnswer struct {
	Action  string
	Content map[string]any
}

// ElicitationFunc puts an extension's elicitation request to the interactive
// user and blocks until they answer. Returning an error means nobody answered
// (for example a non-interactive run); the extension then falls back to its
// own confirmation flow.
type ElicitationFunc func(ctx context.Context, req ElicitationRequest) (ElicitationAnswer, error)

type elicitationKey struct{}

// WithElicitation attaches the host's interactive elicitation handler to ctx.
// The tool executor publishes it for every tool call so an extension's MCP
// client can route elicitation/create to the person watching the run.
func WithElicitation(ctx context.Context, fn ElicitationFunc) context.Context {
	if fn == nil {
		return ctx
	}
	return context.WithValue(ctx, elicitationKey{}, fn)
}

// ElicitationFromContext returns the elicitation handler published for this
// call, or nil when the run has no interactive user.
func ElicitationFromContext(ctx context.Context) ElicitationFunc {
	fn, _ := ctx.Value(elicitationKey{}).(ElicitationFunc)
	return fn
}
