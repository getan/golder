package agenttool

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"testing"

	"github.com/getan/golder/internal/agentcore"
	"github.com/getan/golder/internal/judge"
	"github.com/getan/golder/internal/permissions"
)

func escalationPushRepo(t *testing.T) string {
	t.Helper()
	repo := t.TempDir()
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	for _, args := range [][]string{{"init", "-q"}, {"remote", "add", "origin", "https://example.invalid/team/repo.git"}} {
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, output)
		}
	}
	return repo
}

// Exercise the real executor/gate handoff with a fake bash tool: the first
// containment verdict must not cause an intervening command execution.
func TestEscalationReReviewDispatchesAtMostOneApprovedCommand(t *testing.T) {
	for _, tc := range []struct {
		name    string
		command string
		push    bool
		approve bool
	}{
		{"test approved", "go test ./example", false, true},
		{"test refused", "go test ./example", false, false},
		{"push approved", "git push origin feature", true, true},
		{"push refused", "git push origin feature", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cwd := t.TempDir()
			if tc.push {
				cwd = escalationPushRepo(t)
			}
			previous, _ := json.Marshal(map[string]any{"command": tc.command})
			currentArgs := map[string]any{"command": tc.command, "sandbox_permissions": "require_escalated", "justification": "requested task"}
			if tc.push {
				currentArgs["network"] = "on"
			}
			current, _ := json.Marshal(currentArgs)
			details := map[string]any{"envelope": "sandbox", "exitCode": 1, "sandboxDenied": true}
			if tc.push {
				details = map[string]any{"envelope": "sandbox", "exitCode": 128}
			}
			msgs := agentcore.MessageList{
				agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: agentcore.ContentList{agentcore.NewTextContent("run the command")}},
				agentcore.AssistantMessage{RoleField: agentcore.RoleAssistant, Content: agentcore.ContentList{agentcore.NewToolCallContent("old", "bash", previous)}},
				agentcore.ToolResultMessage{RoleField: agentcore.RoleToolResult, ToolCallID: "old", ToolName: "bash", IsError: true,
					Content: agentcore.ContentList{agentcore.NewTextContent("failed")}, Details: details},
				agentcore.AssistantMessage{RoleField: agentcore.RoleAssistant, Content: agentcore.ContentList{agentcore.NewToolCallContent("retry", "bash", current)}},
			}
			reviews, executions := 0, 0
			reviewer := judge.NewLLMJudge(func(context.Context, string, string) (string, error) {
				reviews++
				if executions != 0 {
					t.Fatal("a command ran before both reviews completed")
				}
				if reviews == 2 && tc.approve {
					return `{"level":"confirm","risk":"low","rationale":"bounded retry","network":"allow"}`, nil
				}
				return `{"level":"contain","risk":"medium","rationale":"keep isolated","network":"allow"}`, nil
			}, cwd, true)
			tool := execTool{name: "bash", run: func(ctx context.Context, _ string, _ json.RawMessage, _ agentcore.ToolUpdateFunc) (agentcore.AgentToolResult, error) {
				executions++
				if !agentcore.DirectGrantedFromContext(ctx) || tc.push && (!agentcore.NetworkGrantedFromContext(ctx) || agentcore.ExecutionBindingFromContext(ctx) == "") {
					t.Fatal("executor did not receive the reviewed direct/network grants and Git binding")
				}
				return agentcore.AgentToolResult{Content: agentcore.ContentList{agentcore.NewTextContent("simulated command")}}, nil
			}}
			cfg := newExecCfg(t, tool)
			cfg.BeforeToolCall = judge.ConsentGate(judge.ConsentOpts{
				Mode: permissions.New(permissions.Auto), Cwd: cwd, Classifier: reviewer,
				Escalation: judge.NewEscalationMemo(), Sandboxed: func(string) bool { return true },
			})
			ctx := agentcore.WithMessageSnapshot(context.Background(), msgs)
			result, _ := executeToolCall(ctx, cfg, agentcore.AgentToolCall{ID: "retry", Name: "bash", Arguments: current}, nil)
			wantRuns := 0
			if tc.approve {
				wantRuns = 1
			}
			if reviews != 2 || executions != wantRuns || result.IsError == tc.approve {
				t.Fatalf("reviews=%d executions=%d result=%+v; want reviews=2 executions=%d", reviews, executions, result, wantRuns)
			}
		})
	}
}
