package managerworker

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/getan/golder/internal/agentcore"
	"github.com/getan/golder/internal/manager"
	"github.com/getan/golder/internal/permissions"
	"github.com/getan/golder/internal/redact"
)

func TestBoardPostToolIsAvailableInReadAndWriteScopes(t *testing.T) {
	for _, mode := range []string{"read", "write"} {
		tools := scopedTools([]agentcore.AgentTool{&boardPostTool{}}, manager.WriteScope{Mode: mode})
		if len(tools) != 1 || tools[0].Name() != "board_post" {
			t.Fatalf("mode %q scoped tools = %+v", mode, tools)
		}
	}
}

func TestWorkerBoardPostMentionRequiresConfirmationInAskMode(t *testing.T) {
	r, err := redact.New(redact.Config{Mode: redact.Redact})
	if err != nil {
		t.Fatal(err)
	}
	redact.SetDefault(r)
	t.Cleanup(func() { redact.SetDefault(nil) })
	w := &worker{}
	w.current = manager.Task{ID: "task-1", Attempt: 1, WorkerInstance: "instance-1"}
	w.env.Permissions = permissions.New(permissions.Ask)
	tool := &boardPostTool{worker: w}
	result, err := tool.Execute(context.Background(), "", json.RawMessage(`{"text":"@api please check this"}`), nil)
	if err == nil || !strings.Contains(err.Error(), "operator confirmation") {
		t.Fatalf("mention result=%+v err=%v, want operator confirmation error", result, err)
	}
}
