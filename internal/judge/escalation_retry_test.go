package judge

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/getan/golder/internal/agentcore"
	"github.com/getan/golder/internal/grants/grantstest"
	"github.com/getan/golder/internal/permissions"
)

func escalationArgsJSON(t *testing.T, command, justification string) json.RawMessage {
	t.Helper()
	raw, err := json.Marshal(map[string]any{
		"command":             command,
		"sandbox_permissions": "require_escalated",
		"justification":       justification,
	})
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func failedSandboxMessages(command, output string) agentcore.MessageList {
	oldCommand, _ := json.Marshal(map[string]any{"command": command})
	return agentcore.MessageList{
		agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: agentcore.ContentList{
			agentcore.NewTextContent("run the browser test"),
		}},
		agentcore.AssistantMessage{RoleField: agentcore.RoleAssistant, Content: agentcore.ContentList{
			agentcore.NewToolCallContent("old-call", "bash", oldCommand),
		}},
		agentcore.ToolResultMessage{
			RoleField: agentcore.RoleToolResult, ToolCallID: "old-call", ToolName: "bash", IsError: true,
			Content: agentcore.ContentList{agentcore.NewTextContent(output)},
			Details: map[string]any{"envelope": "sandbox", "exitCode": 1, "sandboxDenied": true},
		},
	}
}

func TestEscalationReviewReceivesFailureAndPriorDenialEvidence(t *testing.T) {
	cwd := t.TempDir()
	command := "KITTY_BROWSE_TEST_HUB=1 go test ./browserhost"
	current := escalationArgsJSON(t, command, "Chromium needs its installed app and runtime state")
	output := "sandbox_extension_issue_file_to_process failed for /Applications/Chromium.app: 1 (Operation not permitted)"
	msgs := failedSandboxMessages(command, output)
	memo := NewEscalationMemo()
	fingerprint := escalationFingerprint("bash", current, cwd)
	msgs[2] = agentcore.ToolResultMessage{
		RoleField: agentcore.RoleToolResult, ToolCallID: "old-call", ToolName: "bash", IsError: true,
		Content: agentcore.ContentList{agentcore.NewTextContent(output)},
		Details: map[string]any{"envelope": "sandbox", "exitCode": 1, "sandboxDenied": true},
	}
	memo.RecordDenial(fingerprint, "evidence-before", escalationUserKey(msgs), Contain, "llm", "the previous attempt stayed isolated", "", false)
	ctx := withEscalationMemo(agentcore.WithMessageSnapshot(context.Background(), msgs), memo)
	stub := &reviewStub{answer: `{"level":"contain","risk":"high","rationale":"keep isolated"}`}
	judge := NewLLMJudge(stub.fn, cwd, true)
	state := judge.reviewState(ctx, "bash", current, msgs)
	for _, want := range []string{
		"sandbox retry evidence",
		"request_fingerprint:",
		"prior matching bash call: ran inside the sandbox and failed",
		"prior_failure_output:",
		"/Applications/Chromium.app",
		"prior reviewer decision for this request: contain",
		"the previous attempt stayed isolated",
	} {
		if !strings.Contains(state, want) {
			t.Errorf("review state missing %q:\n%s", want, state)
		}
	}
}

type countingConsentClassifier struct {
	calls int
	v     Verdict
}

func (c *countingConsentClassifier) Classify(context.Context, string, json.RawMessage) Verdict {
	c.calls++
	return c.v
}

func TestSecondReviewRunsOnceThenIdenticalEscalationStops(t *testing.T) {
	cwd := t.TempDir()
	args := escalationArgsJSON(t, "echo hi", "needs a host resource")
	call := agentcore.AgentToolCall{ID: "retry-1", Name: "bash", Arguments: args}
	classifier := &countingConsentClassifier{v: Verdict{Level: Contain, Source: "llm", Reasons: []string{"keep this call isolated"}}}
	memo := NewEscalationMemo()
	gate := ConsentGate(ConsentOpts{
		Mode:       permissions.New(permissions.Auto),
		Cwd:        cwd,
		Classifier: classifier,
		Escalation: memo,
		Sandboxed:  func(string) bool { return true },
	})
	msgs := agentcore.MessageList{
		agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: agentcore.ContentList{agentcore.NewTextContent("run it")}},
	}
	ctx := agentcore.WithMessageSnapshot(context.Background(), msgs)

	first := gate(ctx, call)
	if first == nil || first.Block || !first.Sandbox {
		t.Fatalf("first reviewer contain should run contained, got %+v", first)
	}
	second := gate(ctx, call)
	if second == nil || second.Block || !second.Sandbox {
		t.Fatalf("second reviewer call should get its own deterministic decision, got %+v", second)
	}
	third := gate(ctx, call)
	if third == nil || !third.Block {
		t.Fatalf("identical request after two refusals must stop, got %+v", third)
	}
	if classifier.calls != 2 {
		t.Fatalf("reviewer calls = %d, want 2 (one second review, then short-circuit)", classifier.calls)
	}
}

type sequenceConsentClassifier struct {
	calls    int
	verdicts []Verdict
}

func (s *sequenceConsentClassifier) Classify(context.Context, string, json.RawMessage) Verdict {
	index := s.calls
	if index >= len(s.verdicts) {
		index = len(s.verdicts) - 1
	}
	s.calls++
	return s.verdicts[index]
}

func TestSecondEscalationReviewAutoGrantsWithoutUser(t *testing.T) {
	cwd := t.TempDir()
	args := escalationArgsJSON(t, "echo hi", "needs a host resource")
	call := agentcore.AgentToolCall{ID: "retry-auto", Name: "bash", Arguments: args}
	classifier := &sequenceConsentClassifier{verdicts: []Verdict{
		{Level: Contain, Source: "llm", Reasons: []string{"first review stays cautious"}},
		{Level: Confirm, Source: "llm", Risk: "low", Reasons: []string{"the second review sees the contained failure and grants one bounded retry"}},
	}}
	gate := ConsentGate(ConsentOpts{
		Mode:       permissions.New(permissions.Auto),
		Cwd:        cwd,
		Classifier: classifier,
		Escalation: NewEscalationMemo(),
		Sandboxed:  func(string) bool { return true },
		Confirm: func(context.Context, ConsentRequest) ConsentAnswer {
			t.Fatal("ordinary second review must not ask the user")
			return ConsentAnswer{}
		},
	})
	ctx := agentcore.WithMessageSnapshot(context.Background(), agentcore.MessageList{
		agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: agentcore.ContentList{agentcore.NewTextContent("run it")}},
	})
	if first := gate(ctx, call); first == nil || first.Block || !first.Sandbox || first.Direct {
		t.Fatalf("first cautious decision = %+v", first)
	}
	second := gate(ctx, call)
	if second == nil || second.Block || !second.Direct {
		t.Fatalf("second review should auto-grant the one outside-sandbox retry, got %+v", second)
	}
	if classifier.calls != 2 {
		t.Fatalf("reviewer calls = %d, want 2", classifier.calls)
	}
}

func TestRepeatedEscalationPromptsUserAndPrefersPathGrant(t *testing.T) {
	grantstest.Install(t)
	cwd := t.TempDir()
	command := "cat /outside/file"
	args := escalationArgsJSON(t, command, "read the file outside the workspace")
	call := agentcore.AgentToolCall{ID: "retry-path", Name: "bash", Arguments: args}
	msgs := failedSandboxMessages(command, "cat: /outside/file: Operation not permitted\n")
	classifier := &countingConsentClassifier{v: Verdict{Level: Contain, Source: "llm", SecurityConcern: true, Reasons: []string{"security-sensitive sandbox request"}}}
	memo := NewEscalationMemo()
	var prompt ConsentRequest
	prompts := 0
	grantedRoot := ""
	gate := ConsentGate(ConsentOpts{
		Mode:       permissions.New(permissions.Auto),
		Cwd:        cwd,
		Classifier: classifier,
		Escalation: memo,
		Sandboxed:  func(string) bool { return true },
		GrantWritable: func(root string, _ bool) (bool, string) {
			grantedRoot = root
			return true, root
		},
		Confirm: func(_ context.Context, req ConsentRequest) ConsentAnswer {
			prompts++
			prompt = req
			return ConsentAnswer{Answered: true, Allow: true, Scope: ScopeSession, Needs: req.Needs, Exec: ExecSandboxed}
		},
	})
	ctx := agentcore.WithMessageSnapshot(context.Background(), msgs)

	first := gate(ctx, call)
	if first == nil || first.Block {
		t.Fatalf("security-sensitive refusal should ask the user and then run with the approved path grant, got %+v", first)
	}
	if prompts != 1 || classifier.calls != 1 {
		t.Fatalf("prompts=%d reviewer_calls=%d, want one user prompt after the first denial and no second review", prompts, classifier.calls)
	}
	if len(prompt.Needs) != 1 ||
		(prompt.Needs[0].Cap != CapReadOutside && prompt.Needs[0].Cap != CapWriteOutside) ||
		prompt.Needs[0].Path != "/outside/file" {
		t.Fatalf("user choice did not prefer the narrow path grant: %+v", prompt.Needs)
	}
	if first.Direct || !first.Sandbox {
		t.Fatalf("path grant must keep the call contained, got %+v", first)
	}
	if prompt.Needs[0].Cap == CapWriteOutside && grantedRoot != "/outside/file" {
		t.Fatalf("write grant root = %q, want the denied path itself", grantedRoot)
	}
}

func TestNewEvidenceReachesReviewerAndSecondDenialStops(t *testing.T) {
	cwd := t.TempDir()
	command := "go test ./browserhost"
	args := escalationArgsJSON(t, command, "the test needs Chromium")
	call := agentcore.AgentToolCall{ID: "retry-evidence", Name: "bash", Arguments: args}
	output := "sandbox_extension_issue_file_to_process failed for /Applications/Chromium.app: 1 (Operation not permitted)"
	user := agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: agentcore.ContentList{agentcore.NewTextContent("run the browser test")}}
	memo := NewEscalationMemo()
	stub := &reviewStub{answer: `{"level":"contain","risk":"high","rationale":"the previous attempt stayed isolated"}`}
	var prompts []string
	review := func(_ context.Context, _, userPrompt string) (string, error) {
		prompts = append(prompts, userPrompt)
		return stub.answer, nil
	}
	gate := ConsentGate(ConsentOpts{
		Mode:       permissions.New(permissions.Auto),
		Cwd:        cwd,
		Classifier: NewLLMJudge(review, cwd, true),
		Escalation: memo,
		Sandboxed:  func(string) bool { return true },
	})
	ctx1 := agentcore.WithMessageSnapshot(context.Background(), agentcore.MessageList{user})
	if dec := gate(ctx1, call); dec == nil || dec.Block {
		t.Fatalf("first contained verdict = %+v", dec)
	}

	ctx2 := agentcore.WithMessageSnapshot(context.Background(), failedSandboxMessages(command, output))
	if dec := gate(ctx2, call); dec == nil {
		t.Fatal("second review produced no decision")
	}
	if len(prompts) != 2 {
		t.Fatalf("review calls = %d, want 2 after new failure evidence", len(prompts))
	}
	if !strings.Contains(prompts[1], "prior_failure_output:") || !strings.Contains(prompts[1], "/Applications/Chromium.app") {
		t.Fatalf("new failure evidence did not reach the reviewer:\n%s", prompts[1])
	}
	if !strings.Contains(prompts[1], "prior reviewer decision for this request: contain") {
		t.Fatalf("previous denial rationale did not reach the reviewer:\n%s", prompts[1])
	}
	if !strings.Contains(prompts[1], "retry_round: 2") || !strings.Contains(prompts[1], "consequence_if_contained:") {
		t.Fatalf("second review did not state the consequence of another refusal:\n%s", prompts[1])
	}

	// The same request and the same failure output again have no new evidence:
	// the memo short-circuits it after the two automatic reviews.
	third := gate(ctx2, call)
	if third == nil || !third.Block {
		t.Fatalf("identical request with no new evidence should be blocked/escalated, got %+v", third)
	}
	if len(prompts) != 2 {
		t.Fatalf("review calls = %d, want 2 after short-circuit", len(prompts))
	}
}

func TestLLMJudgeParsesSecurityConcern(t *testing.T) {
	stub := &reviewStub{answer: `{"level":"deny","risk":"high","rationale":"credential exfiltration","security_concern":true}`}
	judge := NewLLMJudge(stub.fn, "/w", true)
	v := judge.Classify(context.Background(), "bash", escalationArgsJSON(t, "cat ~/.ssh/id_rsa", "read key"))
	if !v.SecurityConcern || v.Level != Deny {
		t.Fatalf("verdict = %+v, want security concern deny", v)
	}
}
