package agenttool

import (
	"context"
	"encoding/json"
	"fmt"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/getan/golder/internal/agentcore"
	"github.com/getan/golder/internal/judge"
	"github.com/getan/golder/internal/permissions"
	"github.com/getan/golder/internal/redact"
	"github.com/getan/golder/internal/seatbelt"
)

func TestUnstartedRetryRequiresEverySafetyBoundary(t *testing.T) {
	ctx := context.Background()
	executionCtx := agentcore.WithAuthorizationDecision(ctx, agentcore.AuthorizationDecision{
		Mode: "auto", Reason: "reviewer_contained", EscapeRequested: true,
	})
	decision := &agentcore.BeforeToolCallDecision{
		Direct:        true,
		Authorization: &agentcore.AuthorizationDecision{Mode: "auto", EscapeRequested: true, EscapeGranted: true},
	}
	args := json.RawMessage(`{"command":"interactive-test","tty":true,"sandbox_permissions":"require_escalated"}`)
	result := agentcore.AgentToolResult{IsError: true, Details: map[string]any{
		"ptyUnavailable": true, "commandStarted": false, "intendedEnvelope": "sandbox",
	}}
	tool := &BashTool{Permissions: permissions.New(permissions.Auto)}
	if !canRetryUnstarted(ctx, executionCtx, ToolExecutorConfig{}, tool, args, result, true, decision) {
		t.Fatal("proven unstarted call with an exact reviewed decision was rejected")
	}
	for _, tc := range []struct {
		name   string
		mutate func(*agentcore.AgentToolResult, *agentcore.BeforeToolCallDecision)
	}{
		{"started", func(r *agentcore.AgentToolResult, _ *agentcore.BeforeToolCallDecision) {
			r.Details.(map[string]any)["commandStarted"] = true
		}},
		{"no direct grant", func(_ *agentcore.AgentToolResult, d *agentcore.BeforeToolCallDecision) {
			d.Direct = false
		}},
		{"contained decision", func(_ *agentcore.AgentToolResult, d *agentcore.BeforeToolCallDecision) {
			d.Sandbox = true
		}},
		{"missing authorization", func(_ *agentcore.AgentToolResult, d *agentcore.BeforeToolCallDecision) {
			d.Authorization = nil
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := agentcore.AgentToolResult{IsError: true, Details: map[string]any{
				"ptyUnavailable": true, "commandStarted": false, "intendedEnvelope": "sandbox",
			}}
			d := *decision
			tc.mutate(&r, &d)
			if canRetryUnstarted(ctx, executionCtx, ToolExecutorConfig{}, tool, args, r, true, &d) {
				t.Fatal("unsafe retry was admitted")
			}
		})
	}
}

func TestReviewedUnstartedRetryPreservesErrorAndDispatchesOnce(t *testing.T) {
	previousRedactor := redact.Default()
	redact.SetDefault(nil)
	t.Cleanup(func() { redact.SetDefault(previousRedactor) })

	ctx := context.Background()
	executionCtx := agentcore.WithAuthorizationDecision(ctx, agentcore.AuthorizationDecision{
		Mode: "auto", Reason: "reviewer_contained", EscapeRequested: true,
	})
	decision := &agentcore.BeforeToolCallDecision{
		Direct: true, Network: true, ExecutionBinding: "bound",
		Authorization: &agentcore.AuthorizationDecision{Mode: "auto", EscapeRequested: true, EscapeGranted: true},
	}
	args := json.RawMessage(`{"command":"interactive-test","tty":true,"network":"on","sandbox_permissions":"require_escalated"}`)
	result := agentcore.AgentToolResult{IsError: true, Details: map[string]any{
		"ptyUnavailable": true, "commandStarted": false, "intendedEnvelope": "sandbox",
	}}
	tool := &BashTool{Permissions: permissions.New(permissions.Auto)}
	cfg := ToolExecutorConfig{ContainedReReview: func(context.Context, agentcore.AgentToolCall, agentcore.AgentToolResult, bool) *agentcore.ContainedReReview {
		return &agentcore.ContainedReReview{Note: "reviewed", Retry: decision}
	}}
	calls := 0
	dispatch := func(ctx context.Context, _ agentcore.AgentTool, _ agentcore.AgentToolCall, got json.RawMessage, _ agentcore.EmitFunc) (agentcore.AgentToolResult, error, bool) {
		calls++
		if !agentcore.DirectGrantedFromContext(ctx) || !agentcore.NetworkGrantedFromContext(ctx) ||
			agentcore.ExecutionBindingFromContext(ctx) != "bound" || string(got) != string(args) {
			t.Fatalf("retry lost its exact reviewed envelope: args=%s", got)
		}
		// isError=true with a nil raw error is the shape of a pre-start refusal.
		return agentcore.AgentToolResult{
			IsError: true,
			Content: agentcore.ContentList{agentcore.NewTextContent("outside failure")},
		}, nil, true
	}
	call := agentcore.AgentToolCall{ID: "one", Name: "bash", Arguments: args}
	got, isError := reviewContainedResultWith(ctx, executionCtx, cfg, tool, call, args, result, true, nil, dispatch)
	if calls != 1 || !isError || !got.IsError || !strings.Contains(agentcore.ContentToText(got.Content), "not automatically repeated") {
		t.Fatalf("calls=%d error=%t result=%+v", calls, isError, got)
	}
}

func TestUnstartedRetryRejectsArgumentsChangedDuringReview(t *testing.T) {
	ctx := context.Background()
	executionCtx := agentcore.WithAuthorizationDecision(ctx, agentcore.AuthorizationDecision{
		Mode: "auto", Reason: "reviewer_contained", EscapeRequested: true,
	})
	decision := &agentcore.BeforeToolCallDecision{
		Direct:        true,
		Authorization: &agentcore.AuthorizationDecision{Mode: "auto", EscapeRequested: true, EscapeGranted: true},
	}
	args := json.RawMessage(`{"command":"interactive-test","tty":true,"sandbox_permissions":"require_escalated"}`)
	result := agentcore.AgentToolResult{IsError: true, Details: map[string]any{
		"ptyUnavailable": true, "commandStarted": false, "intendedEnvelope": "sandbox",
	}}
	cfg := ToolExecutorConfig{ContainedReReview: func(_ context.Context, call agentcore.AgentToolCall, _ agentcore.AgentToolResult, _ bool) *agentcore.ContainedReReview {
		call.Arguments[0] = 'x'
		return &agentcore.ContainedReReview{Note: "reviewed", Retry: decision}
	}}
	called := false
	dispatch := func(context.Context, agentcore.AgentTool, agentcore.AgentToolCall, json.RawMessage, agentcore.EmitFunc) (agentcore.AgentToolResult, error, bool) {
		called = true
		return agentcore.AgentToolResult{}, nil, false
	}
	call := agentcore.AgentToolCall{ID: "one", Name: "bash", Arguments: args}
	got, isError := reviewContainedResultWith(ctx, executionCtx, cfg, &BashTool{Permissions: permissions.New(permissions.Auto)}, call, args, result, true, nil, dispatch)
	if called || !isError || !strings.Contains(agentcore.ContentToText(got.Content), "retry was not dispatched") {
		t.Fatalf("changed arguments dispatched: called=%t error=%t result=%+v", called, isError, got)
	}
}

func TestCompletedContainedOutcomeReviewNeverDispatchesAgain(t *testing.T) {
	ctx := context.Background()
	executionCtx := agentcore.WithAuthorizationDecision(ctx, agentcore.AuthorizationDecision{
		Mode: "auto", Reason: "reviewer_contained", EscapeRequested: true,
	})
	args := json.RawMessage(`{"command":"inspect-processes","sandbox_permissions":"require_escalated"}`)
	result := agentcore.AgentToolResult{IsError: true}
	cfg := ToolExecutorConfig{ContainedReReview: func(context.Context, agentcore.AgentToolCall, agentcore.AgentToolResult, bool) *agentcore.ContainedReReview {
		return &agentcore.ContainedReReview{Note: "reviewed only"}
	}}
	called := false
	dispatch := func(context.Context, agentcore.AgentTool, agentcore.AgentToolCall, json.RawMessage, agentcore.EmitFunc) (agentcore.AgentToolResult, error, bool) {
		called = true
		return agentcore.AgentToolResult{}, nil, false
	}
	call := agentcore.AgentToolCall{ID: "one", Name: "bash", Arguments: args}
	got, isError := reviewContainedResultWith(ctx, executionCtx, cfg, &BashTool{Permissions: permissions.New(permissions.Auto)}, call, args, result, true, nil, dispatch)
	if called || !isError || !strings.Contains(agentcore.ContentToText(got.Content), "reviewed only") {
		t.Fatalf("completed command was replayed: called=%t error=%t result=%+v", called, isError, got)
	}
}

type countedContainedRunner struct {
	calls atomic.Int32
	code  int
}

func (r *countedContainedRunner) SandboxArgv(shell, flag, _, _ string) ([]string, func(), error) {
	r.calls.Add(1)
	return []string{shell, flag, fmt.Sprintf(`printf 'operation not permitted\n' >&2; exit %d`, r.code)}, func() {}, nil
}

func (r *countedContainedRunner) SandboxCall(argv []string, _ string, _ seatbelt.CallPolicy) ([]string, func(), error) {
	r.calls.Add(1)
	return []string{argv[0], argv[1], fmt.Sprintf(`printf 'operation not permitted\n' >&2; exit %d`, r.code)}, func() {}, nil
}

func TestContainedOutcomeAutomaticallyReviewsWithoutDispatchingAgain(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fixture requires a POSIX shell")
	}
	for _, code := range []int{0, 1} {
		t.Run(fmt.Sprintf("exit-%d", code), func(t *testing.T) {
			cwd := t.TempDir()
			var reviews int
			reviewer := judge.NewLLMJudge(func(ctx context.Context, _, prompt string) (string, error) {
				reviews++
				if reviews == 1 {
					return `{"level":"contain","risk":"low","rationale":"keep isolated"}`, nil
				}
				if !judge.EscalationReReview(ctx) || !strings.Contains(prompt, "output_pattern=operation_not_permitted") || !strings.Contains(prompt, "retry_round: 2") {
					t.Fatalf("second review lacks actual outcome: %s", prompt)
				}
				return `{"level":"confirm","risk":"low","rationale":"bounded request"}`, nil
			}, cwd, true)
			mode := permissions.New(permissions.Auto)
			opts := judge.ConsentOpts{Mode: mode, Cwd: cwd, Classifier: reviewer, Escalation: judge.NewEscalationMemo(), Sandboxed: func(string) bool { return true }}
			gate := judge.ConsentGate(opts)
			runner := &countedContainedRunner{code: code}
			tool := &BashTool{Dir: cwd, Sandbox: runner, Permissions: mode}
			cfg := newExecCfg(t, tool)
			cfg.BeforeToolCall = gate
			cfg.ContainedReReview = func(ctx context.Context, call agentcore.AgentToolCall, result agentcore.AgentToolResult, isError bool) *agentcore.ContainedReReview {
				return judge.ReviewContainedOutcome(ctx, opts, gate, call, result, isError)
			}
			args, _ := json.Marshal(map[string]any{
				"command": `ps -axo pid | awk '{print}'`, "sandbox_permissions": "require_escalated",
				"justification": "inspect process roles",
			})
			call := agentcore.AgentToolCall{ID: "one", Name: "bash", Arguments: args}
			msgs := agentcore.MessageList{agentcore.UserMessage{
				RoleField: agentcore.RoleUser,
				Content:   agentcore.ContentList{agentcore.NewTextContent("inspect the processes")},
			}}
			result, _ := executeToolCall(agentcore.WithMessageSnapshot(t.Context(), msgs), cfg, call, nil)
			if reviews != 2 || runner.calls.Load() != 1 || result.IsError != (code != 0) {
				t.Fatalf("reviews=%d executions=%d result=%+v", reviews, runner.calls.Load(), result)
			}
			if text := agentcore.ContentToText(result.Content); !strings.Contains(text, "automatic re-review completed") || !strings.Contains(text, "no command was replayed") {
				t.Fatalf("result hid the review or invented a replay: %s", text)
			}
		})
	}
}
