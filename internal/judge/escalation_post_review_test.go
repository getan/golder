package judge

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/getan/golder/internal/agentcore"
	"github.com/getan/golder/internal/execobserve"
	"github.com/getan/golder/internal/permissions"
)

func postReviewFixture(t *testing.T, classifier Classifier) (context.Context, ConsentOpts, agentcore.BeforeToolCallFunc, agentcore.AgentToolCall) {
	return postReviewFixtureWithTTY(t, classifier, false)
}

func postReviewFixtureWithTTY(t *testing.T, classifier Classifier, tty bool) (context.Context, ConsentOpts, agentcore.BeforeToolCallFunc, agentcore.AgentToolCall) {
	t.Helper()
	cwd := t.TempDir()
	opts := ConsentOpts{Mode: permissions.New(permissions.Auto), Cwd: cwd, Classifier: classifier, Escalation: NewEscalationMemo(), Sandboxed: func(string) bool { return true }}
	gate := ConsentGate(opts)
	args := escalationArgsJSON(t, "inspect-processes", "inspect requested processes")
	if tty {
		var values map[string]any
		if err := json.Unmarshal(args, &values); err != nil {
			t.Fatal(err)
		}
		values["tty"] = true
		args, _ = json.Marshal(values)
	}
	call := agentcore.AgentToolCall{ID: "initial", Name: "bash", Arguments: args}
	msgs := agentcore.MessageList{agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: agentcore.ContentList{agentcore.NewTextContent("inspect the processes")}}}
	ctx := agentcore.WithMessageSnapshot(t.Context(), msgs)
	decision := gate(ctx, call)
	if decision == nil || decision.Block || !decision.Sandbox || decision.Authorization == nil {
		t.Fatalf("initial containment=%+v", decision)
	}
	ctx = agentcore.WithAuthorizationDecision(ctx, *decision.Authorization)
	return ctx, opts, gate, call
}

func containedFailureResult(cwd string) agentcore.AgentToolResult {
	obs := execobserve.Observation{Version: 1, ExecutionID: "exec-1", Cwd: cwd, Envelope: "sandbox", State: "exited", ExitCode: 1, Diagnostic: "operation_not_permitted"}
	return agentcore.AgentToolResult{Content: agentcore.ContentList{agentcore.NewTextContent("operation not permitted")}, Details: map[string]any{"envelope": "sandbox", "exitCode": 1, "cwd": cwd, "sandboxDenied": true, execobserve.DetailKey: obs}, IsError: true}
}

func TestCompletedContainmentAutomaticallyReviewsWithoutReplayGrant(t *testing.T) {
	classifier := &sequenceConsentClassifier{verdicts: []Verdict{
		{Level: Contain, Source: "llm", Reasons: []string{"first review"}},
		{Level: Confirm, Source: "llm", Reasons: []string{"the request is bounded"}},
	}}
	ctx, opts, gate, call := postReviewFixture(t, classifier)
	result := containedFailureResult(opts.Cwd)
	review := ReviewContainedOutcome(ctx, opts, gate, call, result, true, false)
	if review == nil || review.Retry != nil || !strings.Contains(review.Note, "no capability was granted") || classifier.calls != 2 {
		t.Fatalf("post review=%+v calls=%d", review, classifier.calls)
	}
	if again := ReviewContainedOutcome(ctx, opts, gate, call, result, true, false); again != nil || classifier.calls != 2 {
		t.Fatalf("same outcome was reviewed twice: %+v calls=%d", again, classifier.calls)
	}
	msgs := append(agentcore.MessageList(nil), agentcore.MessageSnapshotFromContext(ctx)...)
	msgs = append(msgs,
		agentcore.AssistantMessage{RoleField: agentcore.RoleAssistant, Content: agentcore.ContentList{agentcore.NewToolCallContent(call.ID, call.Name, call.Arguments)}},
		agentcore.ToolResultMessage{RoleField: agentcore.RoleToolResult, ToolCallID: call.ID, ToolName: call.Name, Content: result.Content, Details: result.Details, IsError: true})
	decision := gate(agentcore.WithMessageSnapshot(ctx, msgs), agentcore.AgentToolCall{ID: "retry", Name: call.Name, Arguments: call.Arguments})
	if decision == nil || !decision.Block || decision.Direct || classifier.calls != 2 {
		t.Fatalf("completed command was replay-authorized: decision=%+v calls=%d", decision, classifier.calls)
	}
}

func TestSuccessfulPipelineDiagnosticGetsReviewOnly(t *testing.T) {
	classifier := &sequenceConsentClassifier{verdicts: []Verdict{{Level: Contain, Source: "llm"}, {Level: Confirm, Source: "llm"}}}
	ctx, opts, gate, call := postReviewFixture(t, classifier)
	result := containedFailureResult(opts.Cwd)
	result.IsError = false
	details := result.Details.(map[string]any)
	details["exitCode"] = 0
	delete(details, "sandboxDenied")
	obs := details[execobserve.DetailKey].(execobserve.Observation)
	obs.ExitCode = 0
	details[execobserve.DetailKey] = obs
	review := ReviewContainedOutcome(ctx, opts, gate, call, result, false, false)
	if review == nil || review.Retry != nil || !strings.Contains(review.Note, "no capability was granted") || classifier.calls != 2 {
		t.Fatalf("zero-exit diagnostic became a replay: review=%+v calls=%d", review, classifier.calls)
	}
}

func TestUnstartedPTYMayUseOneActualGateDecision(t *testing.T) {
	classifier := &sequenceConsentClassifier{verdicts: []Verdict{
		{Level: Contain, Source: "llm"},
		{Level: Confirm, Source: "llm"},
	}}
	ctx, opts, gate, call := postReviewFixtureWithTTY(t, classifier, true)
	result := agentcore.AgentToolResult{IsError: true, Content: agentcore.ContentList{agentcore.NewTextContent("PTY unavailable")}, Details: map[string]any{"ptyUnavailable": true, "commandStarted": false, "intendedEnvelope": "sandbox"}}
	review := ReviewContainedOutcome(ctx, opts, gate, call, result, true, false)
	if review == nil || review.Retry == nil || review.Retry.Block || !review.Retry.Direct || classifier.calls != 2 {
		t.Fatalf("unstarted review=%+v calls=%d", review, classifier.calls)
	}
}

func TestGuardedUnstartedPTYNeverGetsAutomaticRetry(t *testing.T) {
	classifier := &sequenceConsentClassifier{verdicts: []Verdict{{Level: Contain, Source: "llm"}, {Level: Confirm, Source: "llm"}}}
	ctx, opts, gate, call := postReviewFixtureWithTTY(t, classifier, true)
	result := agentcore.AgentToolResult{IsError: true, Details: map[string]any{"ptyUnavailable": true, "commandStarted": false, "intendedEnvelope": "sandbox"}}
	review := ReviewContainedOutcome(ctx, opts, gate, call, result, true, true)
	if review == nil || review.Retry != nil || classifier.calls != 2 {
		t.Fatalf("guarded cleanup uncertainty authorized retry: %+v calls=%d", review, classifier.calls)
	}
}

func TestContainedPostReviewIgnoresUnsafeOutcomes(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*agentcore.AgentToolResult)
	}{
		{"success", func(r *agentcore.AgentToolResult) { r.IsError = false }},
		{"resource cleanup", func(r *agentcore.AgentToolResult) { r.Details.(map[string]any)["code"] = "cleanup_incomplete" }},
		{"timeout", func(r *agentcore.AgentToolResult) {
			o := r.Details.(map[string]any)[execobserve.DetailKey].(execobserve.Observation)
			o.TimedOut = true
			r.Details.(map[string]any)[execobserve.DetailKey] = o
		}},
		{"interactive", func(r *agentcore.AgentToolResult) {
			o := r.Details.(map[string]any)[execobserve.DetailKey].(execobserve.Observation)
			o.TTY = true
			r.Details.(map[string]any)[execobserve.DetailKey] = o
		}},
		{"unknown observation", func(r *agentcore.AgentToolResult) { delete(r.Details.(map[string]any), execobserve.DetailKey) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			classifier := &countingConsentClassifier{v: Verdict{Level: Contain, Source: "llm"}}
			ctx, opts, gate, call := postReviewFixture(t, classifier)
			result := containedFailureResult(opts.Cwd)
			tc.mutate(&result)
			if review := ReviewContainedOutcome(ctx, opts, gate, call, result, result.IsError, false); review != nil || classifier.calls != 1 {
				t.Fatalf("unsafe outcome reviewed: %+v calls=%d", review, classifier.calls)
			}
		})
	}
}

type blockingPostClassifier struct {
	calls   atomic.Int32
	entered chan struct{}
	release chan struct{}
}

func (c *blockingPostClassifier) Classify(context.Context, string, json.RawMessage) Verdict {
	if c.calls.Add(1) == 1 {
		return Verdict{Level: Contain, Source: "llm"}
	}
	close(c.entered)
	<-c.release
	return Verdict{Level: Contain, Source: "llm"}
}

func TestContainedPostReviewClaimsOnlyOneConcurrentReview(t *testing.T) {
	classifier := &blockingPostClassifier{entered: make(chan struct{}), release: make(chan struct{})}
	ctx, opts, gate, call := postReviewFixture(t, classifier)
	result := containedFailureResult(opts.Cwd)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() { defer wg.Done(); ReviewContainedOutcome(ctx, opts, gate, call, result, true, false) }()
	<-classifier.entered
	if got := ReviewContainedOutcome(ctx, opts, gate, call, result, true, false); got != nil {
		t.Fatalf("concurrent review was not suppressed: %+v", got)
	}
	close(classifier.release)
	wg.Wait()
	if classifier.calls.Load() != 2 {
		t.Fatalf("reviews=%d, want first plus exactly one post-review", classifier.calls.Load())
	}
}

func TestBackgroundContainedFailureReviewsOnceWithoutReplay(t *testing.T) {
	classifier := &sequenceConsentClassifier{verdicts: []Verdict{{Level: Contain, Source: "llm"}, {Level: Confirm, Source: "llm"}}}
	ctx, opts, gate, call := postReviewFixture(t, classifier)
	auth, _ := agentcore.AuthorizationFromContext(ctx)
	msgs := append(agentcore.MessageList(nil), agentcore.MessageSnapshotFromContext(ctx)...)
	msgs = append(msgs,
		agentcore.AssistantMessage{RoleField: agentcore.RoleAssistant, Content: agentcore.ContentList{agentcore.NewToolCallContent(call.ID, call.Name, call.Arguments)}},
		agentcore.ToolResultMessage{RoleField: agentcore.RoleToolResult, ToolCallID: call.ID, ToolName: "bash", Details: map[string]any{
			"status": "running", "bash_id": "bash_7", "execution_id": "exec-1", "cwd": opts.Cwd, "envelope": "sandbox", "tty": false, "authorization": auth,
		}})
	obs := execobserve.Observation{Version: 1, ExecutionID: "exec-1", Cwd: opts.Cwd, Envelope: "sandbox", State: "exited", ExitCode: 1, Diagnostic: "permission_denied"}
	result := agentcore.AgentToolResult{Content: agentcore.ContentList{agentcore.NewTextContent("permission denied")}, Details: map[string]any{
		"status": "exited", "bash_id": "bash_7", "execution_id": "exec-1", "cwd": opts.Cwd, "envelope": "sandbox", "tty": false, "timedOut": false, "interrupted": false, "exitCode": 1, execobserve.DetailKey: obs,
	}}
	poll := agentcore.AgentToolCall{ID: "poll", Name: "write_stdin", Arguments: json.RawMessage(`{"bash_id":"bash_7"}`)}
	ctx = agentcore.WithMessageSnapshot(ctx, msgs)
	review := ReviewContainedOutcome(ctx, opts, gate, poll, result, false, false)
	if review == nil || review.Retry != nil || !strings.Contains(review.Note, "no command was replayed") || classifier.calls != 2 {
		t.Fatalf("background review=%+v calls=%d", review, classifier.calls)
	}
	if again := ReviewContainedOutcome(ctx, opts, gate, poll, result, false, false); again != nil || classifier.calls != 2 {
		t.Fatalf("background review repeated: %+v calls=%d", again, classifier.calls)
	}
}

func TestBackgroundContainedReviewRefusesMismatchedOrInteractiveHistory(t *testing.T) {
	for _, mode := range []string{"different-execution", "interactive", "new-user-turn", "unknown-cleanup"} {
		t.Run(mode, func(t *testing.T) {
			classifier := &sequenceConsentClassifier{verdicts: []Verdict{{Level: Contain, Source: "llm"}, {Level: Confirm, Source: "llm"}}}
			ctx, opts, gate, call := postReviewFixture(t, classifier)
			auth, _ := agentcore.AuthorizationFromContext(ctx)
			msgs := append(agentcore.MessageList(nil), agentcore.MessageSnapshotFromContext(ctx)...)
			msgs = append(msgs,
				agentcore.AssistantMessage{RoleField: agentcore.RoleAssistant, Content: agentcore.ContentList{agentcore.NewToolCallContent(call.ID, call.Name, call.Arguments)}},
				agentcore.ToolResultMessage{RoleField: agentcore.RoleToolResult, ToolCallID: call.ID, ToolName: "bash", Details: map[string]any{"status": "running", "bash_id": "bash_7", "execution_id": "exec-1", "cwd": opts.Cwd, "envelope": "sandbox", "tty": false, "authorization": auth}})
			if mode == "interactive" {
				msgs = append(msgs, agentcore.AssistantMessage{RoleField: agentcore.RoleAssistant, Content: agentcore.ContentList{agentcore.NewToolCallContent("input", "write_stdin", json.RawMessage(`{"bash_id":"bash_7","chars":"yes\n"}`))}})
			}
			if mode == "new-user-turn" {
				msgs = append(msgs, agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: agentcore.ContentList{agentcore.NewTextContent("different task")}})
			}
			obs := execobserve.Observation{Version: 1, ExecutionID: "exec-1", Cwd: opts.Cwd, Envelope: "sandbox", State: "exited", ExitCode: 1, Diagnostic: "permission_denied"}
			details := map[string]any{"status": "exited", "bash_id": "bash_7", "execution_id": "exec-1", "cwd": opts.Cwd, "envelope": "sandbox", "tty": false, "timedOut": false, "interrupted": false, "exitCode": 1, execobserve.DetailKey: obs}
			if mode == "different-execution" {
				details["execution_id"] = "exec-2"
			}
			if mode == "unknown-cleanup" {
				details["resource"] = map[string]any{"code": "cleanup_incomplete"}
			}
			poll := agentcore.AgentToolCall{ID: "poll", Name: "write_stdin", Arguments: json.RawMessage(`{"bash_id":"bash_7"}`)}
			result := agentcore.AgentToolResult{Details: details}
			if review := ReviewContainedOutcome(agentcore.WithMessageSnapshot(ctx, msgs), opts, gate, poll, result, false, false); review != nil || classifier.calls != 1 {
				t.Fatalf("unsafe background result reviewed: %+v calls=%d", review, classifier.calls)
			}
		})
	}
}
