package agenttool

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/getan/golder/internal/agentcore"
	"github.com/getan/golder/internal/session"
)

func TestSessionSearchToolScope(t *testing.T) {
	st, err := session.NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	project, foreign := t.TempDir(), t.TempDir()
	for id, dir := range map[string]string{"current": project, "earlier": project, "foreign": foreign} {
		if err := st.Save(session.SessionHeader{ID: id, Cwd: dir}, agentcore.MessageList{
			agentcore.NewUserInput(agentcore.ContentList{agentcore.NewTextContent("searchable " + id)}),
		}); err != nil {
			t.Fatal(err)
		}
	}
	tool := &SessionSearchTool{Dir: st.Dir(), ProjectDir: project, CurrentSessionID: "current"}
	for _, tc := range []struct{ id, want string }{{"", "current"}, {"earlier", "earlier"}, {"foreign", ""}, {"../earlier", ""}} {
		args, err := json.Marshal(sessionSearchArgs{Query: "searchable", SessionID: tc.id})
		if err != nil {
			t.Fatal(err)
		}
		result, err := tool.Execute(context.Background(), "test", args, nil)
		text := agentcore.ContentToText(result.Content)
		if err != nil || result.IsError != (tc.want == "") || (tc.want != "" && !strings.Contains(text, "searchable "+tc.want)) || strings.Contains(text, "searchable foreign") {
			t.Fatalf("id %q: got %q, error=%v, %v", tc.id, text, result.IsError, err)
		}
	}
}
