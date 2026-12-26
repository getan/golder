package agenttool

import (
	"context"
	"encoding/json"
	"runtime"
	"strings"
	"testing"

	"github.com/getan/golder/internal/agentcore"
	"github.com/getan/golder/internal/execsess"
	"github.com/getan/golder/internal/judge"
	"github.com/getan/golder/internal/permissions"
	"github.com/getan/golder/internal/seatbelt"
)

type backgroundDenialRunner struct{}

func TestBackgroundFailureHintNeverReplaysUnknownOutcomes(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*execsess.Snapshot)
	}{
		{"signal", func(s *execsess.Snapshot) { s.ExitCode = -1 }},
		{"timeout", func(s *execsess.Snapshot) { s.TimedOut = true }},
		{"interrupted", func(s *execsess.Snapshot) { s.Interrupted = true }},
		{"interactive", func(s *execsess.Snapshot) { s.TTY = true }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			snap := execsess.Snapshot{ExitCode: 1, Command: "git push origin main", Sandbox: execsess.SandboxInfo{Envelope: "sandbox", EscalationRequested: true, AutoReview: true}}
			tc.mutate(&snap)
			hint := backgroundSandboxFailureHint(snap, true)
			if !strings.Contains(hint, "do not automatically replay") || strings.Contains(hint, "one further automatic review") || strings.Contains(hint, "retry exactly once") {
				t.Fatalf("unsafe outcome produced a retry hint: %q", hint)
			}
		})
	}
}

func TestBackgroundFailureHintRespectsApprovalBoundaries(t *testing.T) {
	for _, tc := range []struct {
		name      string
		sandbox   execsess.SandboxInfo
		want      string
		forbidden string
	}{
		{"enforced", execsess.SandboxInfo{Envelope: "sandbox", EscalationRequested: true, Enforced: true, AutoReview: true}, "does not permit a one-call escape", "one further automatic review"},
		{"toolchain profile", execsess.SandboxInfo{Envelope: "sandbox", Profile: true, AutoReview: true}, "no automatic retry or escape", "require_escalated"},
		{"ask mode", execsess.SandboxInfo{Envelope: "sandbox", EscalationRequested: true}, "was not granted", "one further automatic review"},
		{"bare", execsess.SandboxInfo{Envelope: "bare", EscalationRequested: true, AutoReview: true}, "", "sandboxed:"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			snap := execsess.Snapshot{ExitCode: 1, Command: "go test ./...", Sandbox: tc.sandbox}
			hint := backgroundSandboxFailureHint(snap, true)
			if !strings.Contains(hint, tc.want) || strings.Contains(hint, tc.forbidden) {
				t.Fatalf("hint=%q; want %q and no %q", hint, tc.want, tc.forbidden)
			}
		})
	}
}

func (backgroundDenialRunner) SandboxArgv(shell, flag, _, _ string) ([]string, func(), error) {
	return []string{shell, flag, `printf 'operation not permitted\n' >&2; sleep 0.5; exit 1`}, func() {}, nil
}

func (backgroundDenialRunner) SandboxCall(argv []string, _ string, _ seatbelt.CallPolicy) ([]string, func(), error) {
	return []string{argv[0], argv[1], `printf 'operation not permitted\n' >&2; sleep 0.5; exit 1`}, func() {}, nil
}

func TestBackgroundSandboxDenialRetainsProvenanceAndReviewHint(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fixture requires a POSIX shell")
	}
	sessions := execsess.NewManager()
	t.Cleanup(sessions.KillAll)
	cwd := t.TempDir()
	bash := &BashTool{Dir: cwd, Sessions: sessions, Sandbox: backgroundDenialRunner{}, Permissions: permissions.New(permissions.Auto)}
	args := map[string]any{"command": "fixture", "yield_time_ms": 250, "sandbox_permissions": "require_escalated", "justification": "test"}
	started, err := runBashCtx(t, agentcore.WithSandboxRequest(context.Background()), bash, args, nil)
	if err != nil {
		t.Fatal(err)
	}
	initial := resultDetails(t, started)
	if initial["status"] != "running" || initial["envelope"] != "sandbox" || initial["cwd"] != cwd || initial["execution_id"] == "" || initial["tty"] != false {
		t.Fatalf("initial provenance = %+v", initial)
	}
	if text := resultText(started); strings.Contains(text, "repeating the same request will not change that") || !strings.Contains(text, "escape not granted") {
		t.Fatalf("misleading running status: %q", text)
	}
	poll := &WriteStdinTool{Sessions: sessions}
	finished := runToolArgs(t, poll, map[string]any{"bash_id": initial["bash_id"], "yield_time_ms": 3000})
	details := resultDetails(t, finished)
	if details["status"] != "exited" || details["exitCode"] != 1 || details["execution_id"] != initial["execution_id"] || details["cwd"] != cwd || details["envelope"] != "sandbox" || details["sandboxDenied"] != true || details["timedOut"] != false || details["interrupted"] != false {
		t.Fatalf("completed provenance = %+v", details)
	}
	text := resultText(finished)
	if !strings.Contains(text, "one further automatic review") || !strings.Contains(strings.ToLower(text), "never replay unknown") {
		t.Fatalf("completion lacks a bounded review and replay warning: %q", text)
	}
}

func TestBackgroundFailureAcrossUserTurnReachesReviewedRetry(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fixture requires a POSIX shell")
	}
	sessions := execsess.NewManager()
	t.Cleanup(sessions.KillAll)
	cwd := t.TempDir()
	bash := &BashTool{Dir: cwd, Sessions: sessions, Sandbox: backgroundDenialRunner{}, Permissions: permissions.New(permissions.Auto)}
	args := map[string]any{"command": "fixture", "yield_time_ms": 250, "sandbox_permissions": "require_escalated", "justification": "test"}
	raw, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	started, err := runBashCtx(t, agentcore.WithSandboxRequest(context.Background()), bash, args, nil)
	if err != nil {
		t.Fatal(err)
	}
	id, _ := resultDetails(t, started)["bash_id"].(string)
	if id == "" {
		t.Fatal("background bash did not return a session ID")
	}
	pollArgs, err := json.Marshal(map[string]any{"bash_id": id, "yield_time_ms": 3000})
	if err != nil {
		t.Fatal(err)
	}
	finished := runToolArgs(t, &WriteStdinTool{Sessions: sessions}, map[string]any{"bash_id": id, "yield_time_ms": 3000})
	if details := resultDetails(t, finished); details["status"] != "exited" || details["exitCode"] != 1 {
		t.Fatalf("background command did not finish as expected: %+v", details)
	}
	msgs := agentcore.MessageList{
		agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: agentcore.ContentList{agentcore.NewTextContent("run the fixture")}},
		agentcore.AssistantMessage{RoleField: agentcore.RoleAssistant, Content: agentcore.ContentList{agentcore.NewToolCallContent("launch", "bash", raw)}},
		agentcore.ToolResultMessage{RoleField: agentcore.RoleToolResult, ToolCallID: "launch", ToolName: "bash", Content: started.Content, Details: started.Details},
		agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: agentcore.ContentList{agentcore.NewTextContent("finish the requested work")}},
		agentcore.AssistantMessage{RoleField: agentcore.RoleAssistant, Content: agentcore.ContentList{agentcore.NewToolCallContent("poll", "write_stdin", pollArgs)}},
		agentcore.ToolResultMessage{RoleField: agentcore.RoleToolResult, ToolCallID: "poll", ToolName: "write_stdin", Content: finished.Content, Details: finished.Details},
		agentcore.AssistantMessage{RoleField: agentcore.RoleAssistant, Content: agentcore.ContentList{agentcore.NewToolCallContent("retry", "bash", raw)}},
	}
	reviews, executions := 0, 0
	reviewer := judge.NewLLMJudge(func(ctx context.Context, _, prompt string) (string, error) {
		reviews++
		if executions != 0 || !strings.Contains(prompt, "background_completion:") || !strings.Contains(prompt, "operation not permitted") {
			t.Fatalf("review %d lost evidence or ran after execution: %s", reviews, prompt)
		}
		if reviews == 1 {
			return `{"level":"contain","risk":"medium","rationale":"initial containment"}`, nil
		}
		if !judge.EscalationReReview(ctx) {
			t.Fatal("second review was not contextual")
		}
		return `{"level":"confirm","risk":"low","rationale":"bounded retry"}`, nil
	}, cwd, true)
	tool := execTool{name: "bash", run: func(ctx context.Context, _ string, _ json.RawMessage, _ agentcore.ToolUpdateFunc) (agentcore.AgentToolResult, error) {
		executions++
		if !agentcore.DirectGrantedFromContext(ctx) {
			t.Fatal("retry ran without a reviewed direct grant")
		}
		return agentcore.AgentToolResult{Content: agentcore.ContentList{agentcore.NewTextContent("simulated retry")}}, nil
	}}
	cfg := newExecCfg(t, tool)
	cfg.BeforeToolCall = judge.ConsentGate(judge.ConsentOpts{
		Mode: permissions.New(permissions.Auto), Cwd: cwd, Classifier: reviewer,
		Escalation: judge.NewEscalationMemo(), Sandboxed: func(string) bool { return true },
	})
	result, _ := executeToolCall(agentcore.WithMessageSnapshot(context.Background(), msgs), cfg, agentcore.AgentToolCall{ID: "retry", Name: "bash", Arguments: raw}, nil)
	if result.IsError || reviews != 2 || executions != 1 {
		t.Fatalf("reviews=%d executions=%d result=%+v", reviews, executions, result)
	}
}
