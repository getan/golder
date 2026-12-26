package judge

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"unicode/utf8"

	"github.com/getan/golder/internal/agentcore"
	"github.com/getan/golder/internal/permissions"
)

// The real loop snapshots the current assistant message before executing its
// tool calls. Its as-yet-unpaired call must not hide the previous failure.
func withCurrentEscalation(msgs agentcore.MessageList, args json.RawMessage) agentcore.MessageList {
	return append(msgs, agentcore.AssistantMessage{RoleField: agentcore.RoleAssistant, Content: agentcore.ContentList{
		agentcore.NewToolCallContent("current-call", "bash", args),
	}})
}

func backgroundFailureMessages(command, output string, code int) agentcore.MessageList {
	previous, _ := json.Marshal(map[string]any{"command": command})
	return agentcore.MessageList{
		agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: agentcore.ContentList{agentcore.NewTextContent("run the requested command")}},
		agentcore.AssistantMessage{RoleField: agentcore.RoleAssistant, Content: agentcore.ContentList{
			agentcore.NewToolCallContent("background-call", "bash", previous),
		}},
		agentcore.ToolResultMessage{RoleField: agentcore.RoleToolResult, ToolCallID: "background-call", ToolName: "bash",
			Content: agentcore.ContentList{agentcore.NewTextContent("started")},
			Details: map[string]any{"envelope": "sandbox", "status": "running", "bash_id": "bash_7"}},
		agentcore.AssistantMessage{RoleField: agentcore.RoleAssistant, Content: agentcore.ContentList{
			agentcore.NewToolCallContent("poll-call", "write_stdin", json.RawMessage(`{"bash_id":"bash_7"}`)),
		}},
		agentcore.ToolResultMessage{RoleField: agentcore.RoleToolResult, ToolCallID: "poll-call", ToolName: "write_stdin",
			Content: agentcore.ContentList{agentcore.NewTextContent(output)},
			Details: map[string]any{"status": "exited", "bash_id": "bash_7", "exitCode": code}},
	}
}

func TestObservedFailureGetsOneContextualReReviewBeforeExecution(t *testing.T) {
	tests := []struct {
		name       string
		command    string
		output     string
		background bool
		push       bool
		ptyStart   bool
	}{
		{name: "sandbox denial", command: "go test ./example", output: "cache: operation not permitted"},
		{name: "ordinary nonzero failure", command: "go test ./example", output: "test process exited with an error"},
		{name: "PTY startup", command: "interactive-test", output: "failed to create PTY: operation not permitted", ptyStart: true},
		{name: "background sandbox denial", command: "go test ./background", output: "cache: permission denied", background: true},
		{name: "push nonzero without denial marker", command: "git push origin feature", output: "fatal: transport failed", push: true},
		{name: "background push nonzero", command: "git push origin feature", output: "fatal: transport failed", push: true, background: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cwd := t.TempDir()
			if tc.push {
				cwd = gitFactRepo(t)
				gitFactCommand(t, cwd, "remote", "add", "origin", "https://example.invalid/team/repo.git")
			}
			raw := map[string]any{"command": tc.command, "sandbox_permissions": "require_escalated", "justification": "needed for the requested task"}
			if tc.push {
				raw["network"] = "on"
			}
			args, err := json.Marshal(raw)
			if err != nil {
				t.Fatal(err)
			}
			msgs := failedSandboxMessages(tc.command, tc.output)
			if tc.background {
				msgs = backgroundFailureMessages(tc.command, tc.output, 128)
			} else if tc.ptyStart || tc.push || tc.name == "ordinary nonzero failure" {
				result := msgs[2].(agentcore.ToolResultMessage)
				if tc.ptyStart {
					result.Details = map[string]any{"ptyUnavailable": true, "commandStarted": false, "intendedEnvelope": "sandbox"}
				} else {
					result.Details = map[string]any{"envelope": "sandbox", "exitCode": 128}
				}
				msgs[2] = result
			}
			msgs = withCurrentEscalation(msgs, args)
			var prompts []string
			var contextual []bool
			review := func(ctx context.Context, _, userPrompt string) (string, error) {
				prompts = append(prompts, userPrompt)
				contextual = append(contextual, EscalationReReview(ctx))
				if len(prompts) == 1 {
					return `{"level":"contain","risk":"medium","authorization":"high","rationale":"initially keep isolated","network":"allow"}`, nil
				}
				return `{"level":"confirm","risk":"low","authorization":"high","rationale":"bounded retry after failure","network":"allow"}`, nil
			}
			gate := ConsentGate(ConsentOpts{
				Mode: permissions.New(permissions.Auto), Cwd: cwd, Classifier: NewLLMJudge(review, cwd, true),
				Escalation: NewEscalationMemo(), Sandboxed: func(string) bool { return true },
				Confirm: func(context.Context, ConsentRequest) ConsentAnswer {
					t.Fatal("ordinary re-review must not prompt the user")
					return ConsentAnswer{}
				},
			})
			ctx := agentcore.WithMessageSnapshot(context.Background(), msgs)
			decision := gate(ctx, agentcore.AgentToolCall{ID: "current-call", Name: "bash", Arguments: args})
			if decision == nil || decision.Block || !decision.Direct || decision.Sandbox || tc.push && !decision.Network {
				t.Fatalf("decision = %+v, want one reviewed direct grant", decision)
			}
			if tc.push && decision.ExecutionBinding == "" {
				t.Fatal("reviewed Git push lost its destination and hook binding")
			}
			if tc.push {
				if err := VerifyExecutionBinding(ctx, "bash", args, cwd, decision.ExecutionBinding); err != nil {
					t.Fatalf("unchanged Git binding: %v", err)
				}
				gitFactCommand(t, cwd, "remote", "set-url", "origin", "https://other.invalid/team/repo.git")
				if err := VerifyExecutionBinding(ctx, "bash", args, cwd, decision.ExecutionBinding); err == nil {
					t.Fatal("changed Git destination retained the reviewed execution binding")
				}
			}
			if len(prompts) != 2 || contextual[0] || !contextual[1] {
				t.Fatalf("review count/route = %d %v, want ordinary then contextual", len(prompts), contextual)
			}
			for _, want := range []string{tc.output, "prior reviewer decision for this request: contain", "retry_round: 2", "evidence only; not a grant"} {
				if !strings.Contains(prompts[1], want) {
					t.Errorf("second review missing %q:\n%s", want, prompts[1])
				}
			}
			if tc.push && !strings.Contains(prompts[1], "failure_kind=git_push_nonzero") {
				t.Fatalf("push failure was not classified by the unified evidence: %s", prompts[1])
			}
			if (tc.push || tc.name == "ordinary nonzero failure") && strings.Contains(prompts[1], "sandbox_denied=true") {
				t.Fatalf("nonzero exit was misrepresented as a proven sandbox denial: %s", prompts[1])
			}
		})
	}
}

func TestAutomaticReReviewStopsAfterSecondRefusal(t *testing.T) {
	cwd := t.TempDir()
	command := "go test ./example"
	args := escalationArgsJSON(t, command, "requires the denied cache")
	msgs := withCurrentEscalation(failedSandboxMessages(command, "cache: operation not permitted"), args)
	classifier := &countingConsentClassifier{v: Verdict{Level: Contain, Source: "llm", Reasons: []string{"keep isolated"}}}
	gate := ConsentGate(ConsentOpts{
		Mode: permissions.New(permissions.Auto), Cwd: cwd, Classifier: classifier,
		Escalation: NewEscalationMemo(), Sandboxed: func(string) bool { return true },
		Confirm: func(context.Context, ConsentRequest) ConsentAnswer {
			t.Fatal("ordinary containment must not prompt the user")
			return ConsentAnswer{}
		},
	})
	ctx := agentcore.WithMessageSnapshot(context.Background(), msgs)
	call := agentcore.AgentToolCall{ID: "current-call", Name: "bash", Arguments: args}
	for i := 0; i < 2; i++ {
		decision := gate(ctx, call)
		if decision == nil || !decision.Block || decision.Direct || decision.Sandbox {
			t.Fatalf("request %d = %+v, want a block without execution", i+1, decision)
		}
		if decision.Content != nil && strings.Contains(agentcore.ContentToText(*decision.Content), "/permissions to ask") {
			t.Fatalf("automatic refusal still suggests a mode switch: %s", agentcore.ContentToText(*decision.Content))
		}
	}
	if classifier.calls != 2 {
		t.Fatalf("review calls = %d, want exactly two total", classifier.calls)
	}
}

func TestSameBatchDoesNotDispatchDuplicateEscalationRetries(t *testing.T) {
	cwd := t.TempDir()
	command := "go test ./example"
	firstArgs := escalationArgsJSON(t, command, "needs the denied cache")
	secondArgs := escalationArgsJSON(t, command, "same request, reworded")
	msgs := failedSandboxMessages(command, "cache: operation not permitted")
	msgs = append(msgs, agentcore.AssistantMessage{RoleField: agentcore.RoleAssistant, Content: agentcore.ContentList{
		agentcore.NewToolCallContent("retry-a", "bash", firstArgs),
		agentcore.NewToolCallContent("retry-b", "bash", secondArgs),
	}})
	var reviews atomic.Int32
	review := func(context.Context, string, string) (string, error) {
		if reviews.Add(1) == 1 {
			return `{"level":"contain","risk":"medium","rationale":"initially isolated"}`, nil
		}
		return `{"level":"confirm","risk":"low","rationale":"bounded retry"}`, nil
	}
	gate := ConsentGate(ConsentOpts{
		Mode: permissions.New(permissions.Auto), Cwd: cwd, Classifier: NewLLMJudge(review, cwd, true),
		Escalation: NewEscalationMemo(), Sandboxed: func(string) bool { return true },
	})
	ctx := agentcore.WithMessageSnapshot(context.Background(), msgs)
	type answer struct {
		id       string
		decision *agentcore.BeforeToolCallDecision
	}
	answers := make(chan answer, 2)
	for _, call := range []agentcore.AgentToolCall{
		{ID: "retry-a", Name: "bash", Arguments: firstArgs},
		{ID: "retry-b", Name: "bash", Arguments: secondArgs},
	} {
		go func() { answers <- answer{call.ID, gate(ctx, call)} }()
	}
	for range 2 {
		got := <-answers
		if got.decision == nil {
			t.Fatalf("%s has no decision", got.id)
		}
		if got.id == "retry-a" && (got.decision.Block || !got.decision.Direct) {
			t.Fatalf("first retry was not approved: %+v", got.decision)
		}
		if got.id == "retry-b" && (!got.decision.Block || got.decision.Direct) {
			t.Fatalf("duplicate retry was not blocked: %+v", got.decision)
		}
	}
	if got := reviews.Load(); got != 2 {
		t.Fatalf("review count = %d, want exactly two for one retry", got)
	}
}

func TestAutomaticReReviewFailureDoesNotAuthorizeExecution(t *testing.T) {
	cwd := t.TempDir()
	command := "go test ./example"
	args := escalationArgsJSON(t, command, "requires the denied cache")
	msgs := withCurrentEscalation(failedSandboxMessages(command, "cache: operation not permitted"), args)
	reviews := 0
	review := func(context.Context, string, string) (string, error) {
		reviews++
		if reviews == 1 {
			return `{"level":"contain","risk":"medium","rationale":"keep isolated"}`, nil
		}
		return "", errors.New("review unavailable")
	}
	gate := ConsentGate(ConsentOpts{
		Mode: permissions.New(permissions.Auto), Cwd: cwd, Classifier: NewLLMJudge(review, cwd, true),
		Escalation: NewEscalationMemo(), Sandboxed: func(string) bool { return true },
	})
	decision := gate(agentcore.WithMessageSnapshot(context.Background(), msgs), agentcore.AgentToolCall{ID: "current-call", Name: "bash", Arguments: args})
	if reviews != 2 || decision == nil || !decision.Block || decision.Direct {
		t.Fatalf("failed second review = %+v, reviews=%d", decision, reviews)
	}
}

func TestAutomaticEscalationDoesNotReplayUnknownOrFailedOutsideExecution(t *testing.T) {
	cwd := t.TempDir()
	command := "git push origin feature"
	args := escalationArgsJSON(t, command, "retry the requested push")
	for _, tc := range []struct {
		name    string
		details map[string]any
	}{
		{"still running in sandbox", map[string]any{"envelope": "sandbox", "status": "running", "bash_id": "bash_7"}},
		{"still running outside", map[string]any{"envelope": "bare", "status": "running", "bash_id": "bash_7"}},
		{"no exit status", map[string]any{"envelope": "sandbox"}},
		{"outside command failed", map[string]any{"envelope": "bare", "exitCode": 128}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			msgs := failedSandboxMessages(command, "failure")
			result := msgs[2].(agentcore.ToolResultMessage)
			result.Details = tc.details
			msgs[2] = result
			msgs = withCurrentEscalation(msgs, args)
			classifier := &countingConsentClassifier{v: Verdict{Level: Confirm, Source: "llm"}}
			gate := ConsentGate(ConsentOpts{
				Mode: permissions.New(permissions.Auto), Cwd: cwd, Classifier: classifier,
				Escalation: NewEscalationMemo(), Sandboxed: func(string) bool { return true },
			})
			decision := gate(agentcore.WithMessageSnapshot(context.Background(), msgs), agentcore.AgentToolCall{ID: "current-call", Name: "bash", Arguments: args})
			if decision == nil || !decision.Block || decision.Direct || classifier.calls != 0 {
				t.Fatalf("decision=%+v reviews=%d, want stop before review/execution", decision, classifier.calls)
			}
		})
	}
}

func TestNewUserTurnCanAuthorizeAnotherOutsideAttempt(t *testing.T) {
	cwd := t.TempDir()
	command := "go test ./example"
	args := escalationArgsJSON(t, command, "the user requested another attempt")
	msgs := failedSandboxMessages(command, "outside command failed")
	result := msgs[2].(agentcore.ToolResultMessage)
	result.Details = map[string]any{"envelope": "bare", "exitCode": 1}
	msgs[2] = result
	msgs = append(msgs, agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: agentcore.ContentList{agentcore.NewTextContent("run that exact command again")}})
	msgs = withCurrentEscalation(msgs, args)
	classifier := &countingConsentClassifier{v: Verdict{Level: Confirm, Source: "llm"}}
	gate := ConsentGate(ConsentOpts{
		Mode: permissions.New(permissions.Auto), Cwd: cwd, Classifier: classifier,
		Escalation: NewEscalationMemo(), Sandboxed: func(string) bool { return true },
	})
	decision := gate(agentcore.WithMessageSnapshot(context.Background(), msgs), agentcore.AgentToolCall{ID: "current-call", Name: "bash", Arguments: args})
	if decision == nil || decision.Block || !decision.Direct || classifier.calls != 1 {
		t.Fatalf("new user turn decision=%+v reviews=%d, want a fresh reviewed decision", decision, classifier.calls)
	}
}

func TestAutomaticReReviewNeverBypassesStaticCredentialFloor(t *testing.T) {
	cwd := t.TempDir()
	command := "cat ~/.ssh/id_rsa"
	args := escalationArgsJSON(t, command, "access denied")
	msgs := withCurrentEscalation(failedSandboxMessages(command, "permission denied"), args)
	classifier := &countingConsentClassifier{v: Verdict{Level: Confirm, Source: "llm"}}
	gate := ConsentGate(ConsentOpts{
		Mode: permissions.New(permissions.Auto), Cwd: cwd, Classifier: classifier,
		Escalation: NewEscalationMemo(), Sandboxed: func(string) bool { return true },
	})
	decision := gate(agentcore.WithMessageSnapshot(context.Background(), msgs), agentcore.AgentToolCall{ID: "current-call", Name: "bash", Arguments: args})
	if decision == nil || !decision.Block || decision.Direct || classifier.calls != 0 {
		t.Fatalf("credential floor was bypassed: decision=%+v reviews=%d", decision, classifier.calls)
	}
}

func TestReviewEvidenceDoesNotInventACompletedFailure(t *testing.T) {
	cwd := t.TempDir()
	args := escalationArgsJSON(t, "go test ./example", "test")
	msgs := agentcore.MessageList{agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: agentcore.ContentList{agentcore.NewTextContent("run it")}}}
	memo := NewEscalationMemo()
	memo.RecordDenial(escalationFingerprint("bash", args, cwd), "old", escalationUserKey(msgs), Contain, "llm", "keep isolated", "", false)
	ctx := withEscalationMemo(context.Background(), memo)
	evidence := priorEscalationEvidence(ctx, "bash", args, cwd, msgs)
	if !strings.Contains(evidence, "no matching completed sandbox failure is established") || strings.Contains(evidence, "same command already failed inside the sandbox") {
		t.Fatalf("review evidence invented a prior failure: %s", evidence)
	}
	msgs = append(msgs, agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: agentcore.ContentList{agentcore.NewTextContent("try again")}})
	if evidence = priorEscalationEvidence(ctx, "bash", args, cwd, msgs); strings.Contains(evidence, "prior reviewer decision") {
		t.Fatalf("review evidence leaked a decision from a previous user turn: %s", evidence)
	}
}

func TestFailureEvidenceRetainsTheEndOfLongOutput(t *testing.T) {
	cwd := t.TempDir()
	command := "go test ./example"
	args := escalationArgsJSON(t, command, "needs the test resource")
	output := "build started\n" + strings.Repeat("测试", 1200) + "\nfinal error: operation not permitted"
	for _, background := range []bool{false, true} {
		msgs := failedSandboxMessages(command, output)
		if background {
			msgs = backgroundFailureMessages(command, output, 1)
		}
		msgs = withCurrentEscalation(msgs, args)
		evidence := priorEscalationEvidence(context.Background(), "bash", args, cwd, msgs)
		if !strings.Contains(evidence, "build started") || !strings.Contains(evidence, "final error: operation not permitted") {
			t.Fatalf("background=%t: failure excerpt lost its head or tail: %s", background, evidence)
		}
		if !utf8.ValidString(evidence) {
			t.Fatalf("background=%t: failure excerpt split a UTF-8 rune", background)
		}
	}
}

func TestBackgroundFailureBypassesContainedSearchShortcut(t *testing.T) {
	cwd := t.TempDir()
	if err := os.Mkdir(filepath.Join(cwd, "internal"), 0o755); err != nil {
		t.Fatal(err)
	}
	command := "rg -n pattern internal"
	args := escalationArgsJSON(t, command, "the previous search failed")
	msgs := withCurrentEscalation(backgroundFailureMessages(command, "operation not permitted", 1), args)
	classifier := &sequenceConsentClassifier{verdicts: []Verdict{
		{Level: Contain, Source: "llm", Reasons: []string{"initially isolated"}},
		{Level: Confirm, Source: "llm", Reasons: []string{"reviewed after failure"}},
	}}
	gate := ConsentGate(ConsentOpts{
		Mode: permissions.New(permissions.Auto), Cwd: cwd, Classifier: classifier,
		Escalation: NewEscalationMemo(), Sandboxed: func(string) bool { return true },
	})
	decision := gate(agentcore.WithMessageSnapshot(context.Background(), msgs), agentcore.AgentToolCall{ID: "current-call", Name: "bash", Arguments: args})
	if decision == nil || decision.Block || !decision.Direct || classifier.calls != 2 {
		t.Fatalf("background failure took the local contained shortcut: decision=%+v reviews=%d", decision, classifier.calls)
	}
}

func TestAutomaticReReviewRespectsAskAndEnforcedModes(t *testing.T) {
	cwd := t.TempDir()
	command := "go test ./example"
	args := escalationArgsJSON(t, command, "requires the denied cache")
	msgs := withCurrentEscalation(failedSandboxMessages(command, "cache: operation not permitted"), args)
	call := agentcore.AgentToolCall{ID: "current-call", Name: "bash", Arguments: args}
	ctx := agentcore.WithMessageSnapshot(context.Background(), msgs)
	t.Run("ask requires the person", func(t *testing.T) {
		classifier := &countingConsentClassifier{v: Verdict{Level: Contain, Source: "llm"}}
		questions := 0
		gate := ConsentGate(ConsentOpts{
			Mode: permissions.New(permissions.Ask), Cwd: cwd, Classifier: classifier,
			Escalation: NewEscalationMemo(), Sandboxed: func(string) bool { return true },
			Confirm: func(_ context.Context, req ConsentRequest) ConsentAnswer {
				questions++
				return ConsentAnswer{Answered: true, Allow: true, Scope: ScopeOnce, Needs: req.Needs, Exec: ExecUnconfined}
			},
		})
		decision := gate(ctx, call)
		if decision == nil || decision.Block || !decision.Direct || classifier.calls != 1 || questions != 1 {
			t.Fatalf("ask decision=%+v reviews=%d questions=%d", decision, classifier.calls, questions)
		}
	})
	t.Run("enforced sandbox cannot escape", func(t *testing.T) {
		classifier := &countingConsentClassifier{v: Verdict{Level: Contain, Source: "llm"}}
		gate := ConsentGate(ConsentOpts{
			Mode: permissions.New(permissions.Auto), Cwd: cwd, Classifier: classifier, Enforce: true,
			Escalation: NewEscalationMemo(), Sandboxed: func(string) bool { return true },
		})
		decision := gate(ctx, call)
		if decision == nil || !decision.Block || decision.Direct || classifier.calls != 1 {
			t.Fatalf("enforced decision=%+v reviews=%d", decision, classifier.calls)
		}
	})
}
