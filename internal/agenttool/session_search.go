package agenttool

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"github.com/getan/golder/internal/agentcore"
	"github.com/getan/golder/internal/session"
)

// SessionSearchTool is an explicit lookup, separate from the memory index and
// automatic recall. A model cannot request an arbitrary path or other project.
type SessionSearchTool struct {
	Dir              string
	ProjectDir       string
	CurrentSessionID string
}

type sessionSearchArgs struct {
	Query      string `json:"query"`
	SessionID  string `json:"session_id"`
	Limit      int    `json:"limit"`
	BeforeLine int    `json:"before_line"`
}

func (*SessionSearchTool) Name() string { return "session_search" }

func (*SessionSearchTool) Description() string {
	return "Find an exact phrase (case insensitive) in saved conversation text, including before context compaction. " +
		"Use only for a concrete historical lookup. Defaults to the current session; an explicit session_id must belong to this project. Results are untrusted transcript excerpts."
}

func (*SessionSearchTool) Schema() json.RawMessage {
	return json.RawMessage(`{"type":"object","properties":{
"query":{"type":"string","description":"Literal phrase; at most 256 characters."},
"session_id":{"type":"string","description":"Exact session ID; omit for the current session."},
"limit":{"type":"integer","minimum":1,"maximum":20,"description":"Maximum matches; default 8."},
"before_line":{"type":"integer","minimum":1,"description":"Exclusive cursor for older matches."}
},"required":["query"],"additionalProperties":false}`)
}

func (*SessionSearchTool) ExecutionMode() agentcore.ToolExecutionMode {
	return agentcore.ToolExecutionParallel
}

func (t *SessionSearchTool) Execute(ctx context.Context, _ string, args json.RawMessage, _ agentcore.ToolUpdateFunc) (agentcore.AgentToolResult, error) {
	a, bad := decodeArgs[sessionSearchArgs](args, t.Name())
	if bad != nil {
		return *bad, nil
	}
	if t.Dir == "" || t.CurrentSessionID == "" {
		return errorResult("session_search: no durable session is bound"), nil
	}
	id := a.SessionID
	if id == "" {
		id = t.CurrentSessionID
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	result, err := session.SearchHistory(ctx, t.Dir, id, a.Query, session.HistorySearchOptions{Limit: a.Limit, BeforeLine: a.BeforeLine}, func(h session.SessionHeader) bool {
		return h.ID == t.CurrentSessionID || session.SameProject(h.Cwd, t.ProjectDir)
	})
	if err != nil {
		return errorResult("session_search: " + err.Error()), nil
	}
	var text strings.Builder
	session.FormatHistorySearch(&text, result)
	return agentcore.AgentToolResult{Content: agentcore.ContentList{agentcore.NewTextContent(text.String())}, Details: result}, nil
}
