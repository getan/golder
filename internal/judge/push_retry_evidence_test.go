package judge

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/getan/golder/internal/agentcore"
	"github.com/getan/golder/internal/permissions"
)

func unifiedPushRetryAttempt(args json.RawMessage, cwd string, msgs agentcore.MessageList) (priorBashAttempt, bool) {
	attempt := latestPriorBashAttempt("bash", args, cwd, msgs)
	return attempt, attempt.GitPush && canReReviewEscalation(attempt)
}

func TestUnifiedPushRetryEvidenceRequiresMatchingFailedSandboxCall(t *testing.T) {
	command := "git -C ../annotation-workbench push origin main"
	args := func(cmd string, escaped bool) json.RawMessage {
		data, err := json.Marshal(map[string]any{"command": cmd, "sandbox_permissions": map[bool]string{true: "require_escalated", false: ""}[escaped]})
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	call := func(cmd string, escaped bool) agentcore.Message {
		return agentcore.AssistantMessage{RoleField: agentcore.RoleAssistant, Content: agentcore.ContentList{agentcore.NewToolCallContent("call-1", "bash", args(cmd, escaped))}}
	}
	result := func(envelope string, failed bool) agentcore.Message {
		return agentcore.ToolResultMessage{RoleField: agentcore.RoleToolResult, ToolCallID: "call-1", ToolName: "bash", IsError: failed, Details: map[string]any{"envelope": envelope, "exitCode": 128}}
	}
	for _, tc := range []struct {
		name string
		msgs agentcore.MessageList
		want bool
	}{
		{"matched", agentcore.MessageList{call(command, false), result("sandbox", true)}, true},
		{"different command", agentcore.MessageList{call("git push origin other", false), result("sandbox", true)}, false},
		{"bare failure", agentcore.MessageList{call(command, false), result("bare", true)}, false},
		{"prior escape", agentcore.MessageList{call(command, true), result("sandbox", true)}, false},
		{"success", agentcore.MessageList{call(command, false), result("sandbox", false)}, false},
		{"unpaired", agentcore.MessageList{result("sandbox", true)}, false},
		{"missing exit status", agentcore.MessageList{call(command, false), agentcore.ToolResultMessage{RoleField: agentcore.RoleToolResult, ToolCallID: "call-1", ToolName: "bash", IsError: true, Details: map[string]any{"envelope": "sandbox"}}}, false},
		{"new user turn", agentcore.MessageList{call(command, false), result("sandbox", true), agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: agentcore.ContentList{agentcore.NewTextContent("再试一次")}}}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cwd := t.TempDir()
			current := args(command, true)
			attempt, got := unifiedPushRetryAttempt(current, cwd, tc.msgs)
			if got != tc.want {
				t.Fatalf("attempt=%+v, want eligible=%t", attempt, tc.want)
			}
			if got && !strings.Contains(priorEscalationEvidence(context.Background(), "bash", current, cwd, tc.msgs), "not a grant") {
				t.Fatal("evidence must not authorize an escape")
			}
		})
	}
}

func TestContainedPushRetryDoesNotRepeatTheSandboxedPush(t *testing.T) {
	repo := gitFactRepo(t)
	gitFactCommand(t, repo, "remote", "add", "origin", "https://example.com/team/repo.git")
	previous := json.RawMessage(`{"command":"git push origin main","network":"on"}`)
	current := json.RawMessage(`{"command":"git push origin main","network":"on","sandbox_permissions":"require_escalated","justification":"retry outside"}`)
	msgs := agentcore.MessageList{
		agentcore.AssistantMessage{RoleField: agentcore.RoleAssistant, Content: agentcore.ContentList{agentcore.NewToolCallContent("old", "bash", previous)}},
		agentcore.ToolResultMessage{RoleField: agentcore.RoleToolResult, ToolName: "bash", ToolCallID: "old", IsError: true, Details: map[string]any{"envelope": "sandbox", "exitCode": 128}},
	}
	ctx := agentcore.WithMessageSnapshot(context.Background(), msgs)
	reviewer := NewLLMJudge(nil, repo, true)
	state := reviewer.reviewState(ctx, "bash", current, msgs)
	if !strings.Contains(state, "failure_kind=git_push_nonzero") || !strings.Contains(state, "evidence only; not a grant") {
		t.Fatalf("reviewer did not receive the structured retry evidence: %s", state)
	}
	gate := ConsentGate(ConsentOpts{
		Mode: permissions.New(permissions.Auto), Cwd: repo,
		Classifier: consentClassifier{v: Verdict{Level: Contain, Network: true}},
		Sandboxed:  func(string) bool { return true },
	})
	decision := gate(ctx, agentcore.AgentToolCall{ID: "retry", Name: "bash", Arguments: current})
	if decision == nil || !decision.Block {
		t.Fatalf("denied outside retry must not rerun in sandbox: %+v", decision)
	}
	approved := ConsentGate(ConsentOpts{
		Mode: permissions.New(permissions.Auto), Cwd: repo,
		Classifier: consentClassifier{v: Verdict{Level: Confirm, Network: true}},
		Sandboxed:  func(string) bool { return true },
	})
	decision = approved(ctx, agentcore.AgentToolCall{ID: "retry-approved", Name: "bash", Arguments: current})
	if decision == nil || decision.Block || !decision.Direct || !decision.Network {
		t.Fatalf("approved retry must run outside with network: %+v", decision)
	}
}

func TestUnifiedPushRetryEvidenceIgnoresSyntheticUserMessage(t *testing.T) {
	current := json.RawMessage(`{"command":"git push origin dev-getan","sandbox_permissions":"require_escalated","justification":"retry"}`)
	msgs := agentcore.MessageList{
		agentcore.AssistantMessage{RoleField: agentcore.RoleAssistant, Content: agentcore.ContentList{agentcore.NewToolCallContent("call-1", "bash", json.RawMessage(`{"command":"git push origin dev-getan"}`))}},
		agentcore.ToolResultMessage{RoleField: agentcore.RoleToolResult, ToolCallID: "call-1", ToolName: "bash", IsError: true, Details: map[string]any{"envelope": "sandbox", "exitCode": 128}},
		agentcore.UserMessage{RoleField: agentcore.RoleUser, Synthetic: true, Content: agentcore.ContentList{agentcore.NewTextContent("runtime continuation")}},
	}
	if _, ok := unifiedPushRetryAttempt(current, t.TempDir(), msgs); !ok {
		t.Fatal("synthetic runtime continuation erased the prior failed push evidence")
	}
	msgs = append(msgs, agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: agentcore.ContentList{agentcore.NewTextContent("retry it")}})
	if attempt, ok := unifiedPushRetryAttempt(current, t.TempDir(), msgs); ok {
		t.Fatalf("a real new user turn kept stale push evidence: %+v", attempt)
	}
}

func TestUnifiedPushRetryEvidenceMatchesEquivalentPushTarget(t *testing.T) {
	cwd := t.TempDir()
	previous := json.RawMessage(`{"command":"git push origin dev-getan"}`)
	current := func(command string) json.RawMessage {
		raw, err := json.Marshal(map[string]any{
			"command":             command,
			"sandbox_permissions": "require_escalated",
			"justification":       "retry",
		})
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	msgs := agentcore.MessageList{
		agentcore.AssistantMessage{RoleField: agentcore.RoleAssistant, Content: agentcore.ContentList{agentcore.NewToolCallContent("call-1", "bash", previous)}},
		agentcore.ToolResultMessage{RoleField: agentcore.RoleToolResult, ToolCallID: "call-1", ToolName: "bash", IsError: true, Details: map[string]any{"envelope": "sandbox", "exitCode": 128}},
	}
	for _, tc := range []struct {
		name    string
		command string
		want    bool
	}{
		{"same", "git push origin dev-getan", true},
		{"short set upstream flag", "git push -u origin dev-getan", true},
		{"long set upstream flag", "git push --set-upstream origin dev-getan", true},
		{"different branch", "git push origin main", false},
		{"different remote", "git push upstream dev-getan", false},
		{"different repo", "git -C ../other push origin dev-getan", false},
		{"destructive flag needs exact", "git push --force origin dev-getan", false},
		{"dry run is a different effect", "git push --dry-run origin dev-getan", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			attempt, got := unifiedPushRetryAttempt(current(tc.command), cwd, msgs)
			if got != tc.want {
				t.Fatalf("attempt=%+v, want eligible=%t", attempt, tc.want)
			}
		})
	}
}

func TestPushRetryMatchingDistinguishesDryRunEffects(t *testing.T) {
	cwd := t.TempDir()
	for _, tc := range []struct {
		previous string
		current  string
		want     bool
	}{
		{"git push --dry-run origin main", "git push origin main", false},
		{"git push origin main", "git push -n origin main", false},
		{"git push -n origin main", "git push --dry-run origin main", true},
	} {
		if got := samePushAttempt(tc.previous, tc.current, cwd); got != tc.want {
			t.Errorf("samePushAttempt(%q, %q) = %t, want %t", tc.previous, tc.current, got, tc.want)
		}
	}
}

func TestUnifiedPushRetryEvidenceRecognizesBackgroundSandboxFailure(t *testing.T) {
	cwd := t.TempDir()
	current := json.RawMessage(`{"command":"git push origin dev-getan","sandbox_permissions":"require_escalated","justification":"retry"}`)
	bashCall := agentcore.AssistantMessage{RoleField: agentcore.RoleAssistant, Content: agentcore.ContentList{
		agentcore.NewToolCallContent("call-bg", "bash", json.RawMessage(`{"command":"git push origin dev-getan","network":"on","yield_time_ms":1000}`)),
	}}
	pollCall := agentcore.AssistantMessage{RoleField: agentcore.RoleAssistant, Content: agentcore.ContentList{
		agentcore.NewToolCallContent("poll-1", "write_stdin", json.RawMessage(`{"bash_id":"bash_7"}`)),
	}}
	bashResult := func(envelope, status, bashID string, isError bool, code any) agentcore.ToolResultMessage {
		details := map[string]any{"bash_id": bashID, "status": status}
		if envelope != "" {
			details["envelope"] = envelope
		}
		if code != nil {
			details["exitCode"] = code
		}
		return agentcore.ToolResultMessage{RoleField: agentcore.RoleToolResult, ToolCallID: "call-bg", ToolName: "bash", IsError: isError, Details: details}
	}
	pollResult := func(bashID, status string, code any) agentcore.ToolResultMessage {
		details := map[string]any{"bash_id": bashID, "status": status}
		if code != nil {
			details["exitCode"] = code
		}
		return agentcore.ToolResultMessage{RoleField: agentcore.RoleToolResult, ToolCallID: "poll-1", ToolName: "write_stdin", Details: details}
	}
	background := func(envelope, bashStatus, bashID, pollStatus, pollID string, pollCode any, isError bool) agentcore.MessageList {
		return agentcore.MessageList{
			bashCall,
			bashResult(envelope, bashStatus, bashID, isError, nil),
			pollCall,
			pollResult(pollID, pollStatus, pollCode),
		}
	}
	tests := []struct {
		name string
		msgs agentcore.MessageList
		want bool
	}{
		{"background exited non-zero", background("sandbox", "running", "bash_7", "exited", "bash_7", 128, false), true},
		{"background still running", background("sandbox", "running", "bash_7", "running", "bash_7", nil, false), false},
		{"background exited zero", background("sandbox", "running", "bash_7", "exited", "bash_7", 0, false), false},
		{"background bare envelope", background("bare", "running", "bash_7", "exited", "bash_7", 128, false), false},
		{"background different session", background("sandbox", "running", "bash_7", "exited", "bash_8", 128, false), false},
		{"background new user turn", append(background("sandbox", "running", "bash_7", "exited", "bash_7", 128, false), agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: agentcore.ContentList{agentcore.NewTextContent("retry it")}}), false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			attempt, got := unifiedPushRetryAttempt(current, cwd, tc.msgs)
			if got != tc.want {
				t.Fatalf("attempt=%+v, want eligible=%t", attempt, tc.want)
			}
			if got && !strings.Contains(priorEscalationEvidence(context.Background(), "bash", current, cwd, tc.msgs), "not a grant") {
				t.Fatal("evidence must not authorize an escape")
			}
		})
	}
}

func TestReviewPromptPrioritizesBoundPushFacts(t *testing.T) {
	prompt := reviewSystemPrompt("en")
	for _, want := range []string{
		"do not also require a prior failed contained push",
		"pre_push_hook_not_bound",
		"plaintext_http_remote",
		"Git SSH, HTTPS, or plaintext-HTTP push",
		"Git HTTPS or HTTP push",
		"git remote set-url <remote> https://<host>/<path>.git",
	} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("reviewer prompt missing %q", want)
		}
	}
}
