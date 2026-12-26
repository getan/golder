package judge

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/getan/golder/internal/agentcore"
	"github.com/getan/golder/internal/permissions"
)

// The original background process starts before a new user message but its
// exact, non-interactive completion is observed after that message.
func crossTurnSandboxFailure(t *testing.T, cwd string) (json.RawMessage, agentcore.MessageList) {
	t.Helper()
	previous := json.RawMessage(`{"command":"go test ./...","yield_time_ms":1000,"sandbox_permissions":"require_escalated","justification":"initial review"}`)
	current := json.RawMessage(`{"command":"go test ./...","yield_time_ms":1000,"sandbox_permissions":"require_escalated","justification":"review the observed failure"}`)
	msgs := agentcore.MessageList{
		agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: agentcore.ContentList{agentcore.NewTextContent("run tests")}},
		agentcore.AssistantMessage{RoleField: agentcore.RoleAssistant, Content: agentcore.ContentList{agentcore.NewToolCallContent("launch", "bash", previous)}},
		agentcore.ToolResultMessage{RoleField: agentcore.RoleToolResult, ToolCallID: "launch", ToolName: "bash", Details: map[string]any{
			"status": "running", "bash_id": "bash_7", "execution_id": "exec-A", "cwd": cwd, "envelope": "sandbox", "tty": false,
		}},
		agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: agentcore.ContentList{agentcore.NewTextContent("finish the requested release")}},
		agentcore.AssistantMessage{RoleField: agentcore.RoleAssistant, Content: agentcore.ContentList{agentcore.NewToolCallContent("poll", "write_stdin", json.RawMessage(`{"bash_id":"bash_7"}`))}},
		agentcore.ToolResultMessage{RoleField: agentcore.RoleToolResult, ToolCallID: "poll", ToolName: "write_stdin", Content: agentcore.ContentList{agentcore.NewTextContent("mkdir /tmp/test: operation not permitted")}, Details: map[string]any{
			"status": "exited", "bash_id": "bash_7", "execution_id": "exec-A", "cwd": cwd, "envelope": "sandbox", "tty": false,
			"exitCode": 1, "sandboxDenied": true, "timedOut": false, "interrupted": false,
		}},
	}
	return current, withCurrentEscalation(msgs, current)
}

func TestCrossTurnBackgroundFailureIsEvidenceForBoundedReview(t *testing.T) {
	cwd := t.TempDir()
	args, msgs := crossTurnSandboxFailure(t, cwd)
	attempt := latestPriorBashAttempt("bash", args, cwd, msgs)
	if !attempt.Found || !attempt.CrossTurn || !attempt.Escalated || !attempt.SandboxDenied || !canReReviewEscalation(attempt) {
		t.Fatalf("attempt = %+v, want a matched cross-turn failure", attempt)
	}
	var reviews int
	review := func(ctx context.Context, _, prompt string) (string, error) {
		reviews++
		if !strings.Contains(prompt, "operation not permitted") || !strings.Contains(prompt, "evidence only; not a grant") {
			t.Fatalf("review %d lost the failure or its evidence-only boundary: %s", reviews, prompt)
		}
		if reviews == 1 {
			return `{"level":"contain","risk":"medium","rationale":"initial containment"}`, nil
		}
		if !EscalationReReview(ctx) {
			t.Fatal("second review was not contextual")
		}
		return `{"level":"confirm","risk":"low","rationale":"bounded reviewed retry"}`, nil
	}
	gate := ConsentGate(ConsentOpts{
		Mode: permissions.New(permissions.Auto), Cwd: cwd, Classifier: NewLLMJudge(review, cwd, true),
		Escalation: NewEscalationMemo(), Sandboxed: func(string) bool { return true },
		Confirm: func(context.Context, ConsentRequest) ConsentAnswer {
			t.Fatal("ordinary re-review must not become a user approval")
			return ConsentAnswer{}
		},
	})
	dec := gate(agentcore.WithMessageSnapshot(context.Background(), msgs), agentcore.AgentToolCall{ID: "current-call", Name: "bash", Arguments: args})
	if dec == nil || dec.Block || !dec.Direct || reviews != 2 {
		t.Fatalf("decision = %+v, reviews=%d; want exactly one bounded two-review decision", dec, reviews)
	}
}

func TestSameTurnContainedBackgroundFailureGetsOneFurtherReview(t *testing.T) {
	cwd := t.TempDir()
	args, msgs := crossTurnSandboxFailure(t, cwd)
	msgs = append(msgs[:3], msgs[4:]...)
	var reviews int
	reviewer := NewLLMJudge(func(ctx context.Context, _, prompt string) (string, error) {
		reviews++
		if reviews == 1 {
			return `{"level":"contain","risk":"medium","rationale":"initial containment"}`, nil
		}
		if !EscalationReReview(ctx) || !strings.Contains(prompt, "operation not permitted") {
			t.Fatalf("second review lacked the completed failure: %s", prompt)
		}
		return `{"level":"confirm","risk":"low","rationale":"bounded retry"}`, nil
	}, cwd, true)
	gate := ConsentGate(ConsentOpts{
		Mode: permissions.New(permissions.Auto), Cwd: cwd, Classifier: reviewer,
		Escalation: NewEscalationMemo(), Sandboxed: func(string) bool { return true },
	})
	first := gate(agentcore.WithMessageSnapshot(context.Background(), msgs[:1]), agentcore.AgentToolCall{ID: "first", Name: "bash", Arguments: args})
	if first == nil || first.Block || !first.Sandbox || first.Direct {
		t.Fatalf("initial request was not contained: %+v", first)
	}
	second := gate(agentcore.WithMessageSnapshot(context.Background(), msgs), agentcore.AgentToolCall{ID: "current-call", Name: "bash", Arguments: args})
	if second == nil || second.Block || !second.Direct || reviews != 2 {
		t.Fatalf("completed failure did not receive one further review: decision=%+v reviews=%d", second, reviews)
	}
}

func TestCrossTurnEvidenceDoesNotBypassAReviewerRefusal(t *testing.T) {
	cwd := t.TempDir()
	args, msgs := crossTurnSandboxFailure(t, cwd)
	classifier := &countingConsentClassifier{v: Verdict{Level: Contain, Source: "llm", Reasons: []string{"keep isolated"}}}
	gate := ConsentGate(ConsentOpts{
		Mode: permissions.New(permissions.Auto), Cwd: cwd, Classifier: classifier,
		Escalation: NewEscalationMemo(), Sandboxed: func(string) bool { return true },
		Confirm: func(context.Context, ConsentRequest) ConsentAnswer {
			t.Fatal("ordinary containment must not become a user approval")
			return ConsentAnswer{}
		},
	})
	dec := gate(agentcore.WithMessageSnapshot(context.Background(), msgs), agentcore.AgentToolCall{ID: "current-call", Name: "bash", Arguments: args})
	if dec == nil || !dec.Block || dec.Direct || classifier.calls != 2 {
		t.Fatalf("decision = %+v, reviews=%d; want a block after two reviews", dec, classifier.calls)
	}
}

func TestCrossTurnEvidenceDoesNotOverrideUserDecline(t *testing.T) {
	cwd := t.TempDir()
	args, msgs := crossTurnSandboxFailure(t, cwd)
	memo := NewEscalationMemo()
	memo.RecordUserDecline(escalationFingerprint("bash", args, cwd), escalationEvidenceKey("bash", args, cwd, msgs), escalationUserKey(msgs))
	classifier := &countingConsentClassifier{v: Verdict{Level: Confirm, Source: "llm"}}
	gate := ConsentGate(ConsentOpts{
		Mode: permissions.New(permissions.Auto), Cwd: cwd, Classifier: classifier,
		Escalation: memo, Sandboxed: func(string) bool { return true },
		Confirm: func(context.Context, ConsentRequest) ConsentAnswer {
			t.Fatal("a declined approval was asked again")
			return ConsentAnswer{}
		},
	})
	dec := gate(agentcore.WithMessageSnapshot(context.Background(), msgs), agentcore.AgentToolCall{ID: "current-call", Name: "bash", Arguments: args})
	if dec == nil || !dec.Block || dec.Direct || classifier.calls != 0 {
		t.Fatalf("decision = %+v, reviews=%d; user decline must be final", dec, classifier.calls)
	}
}

func TestPresentationAndDefaultChangesCannotBypassUserDecline(t *testing.T) {
	for _, tc := range []struct{ name, args string }{
		{"yield", `{"command":"go test ./...","yield_time_ms":2000,"sandbox_permissions":"require_escalated","justification":"same request"}`},
		{"escape spelling", `{"command":"go test ./...","yield_time_ms":1000,"sandbox_permissions":" REQUIRE_ESCALATED ","justification":"same request"}`},
		{"explicit defaults", `{"command":"go test ./...","yield_time_ms":1000,"sandbox_permissions":"require_escalated","tty":false,"network":"off","profile":"","timeout_ms":0}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cwd := t.TempDir()
			args, msgs := crossTurnSandboxFailure(t, cwd)
			memo := NewEscalationMemo()
			memo.RecordUserDecline(escalationFingerprint("bash", args, cwd), escalationEvidenceKey("bash", args, cwd, msgs), escalationUserKey(msgs))
			classifier := &countingConsentClassifier{v: Verdict{Level: Confirm, Source: "llm"}}
			gate := ConsentGate(ConsentOpts{
				Mode: permissions.New(permissions.Auto), Cwd: cwd, Classifier: classifier,
				Escalation: memo, Sandboxed: func(string) bool { return true },
				Confirm: func(context.Context, ConsentRequest) ConsentAnswer {
					t.Fatal("a no-op argument change repeated a declined approval")
					return ConsentAnswer{}
				},
			})
			dec := gate(agentcore.WithMessageSnapshot(context.Background(), msgs), agentcore.AgentToolCall{ID: "current-call", Name: "bash", Arguments: json.RawMessage(tc.args)})
			if dec == nil || !dec.Block || dec.Direct || classifier.calls != 0 {
				t.Fatalf("no-op argument change bypassed the user decline: decision=%+v reviews=%d", dec, classifier.calls)
			}
		})
	}
}

func TestEscalationIdentityPreservesEffectfulOptions(t *testing.T) {
	cwd := t.TempDir()
	base := json.RawMessage(`{"command":"go test ./...","sandbox_permissions":"require_escalated"}`)
	want := escalationFingerprint("bash", base, cwd)
	for _, args := range []string{
		`{"command":"go test ./...","sandbox_permissions":"require_escalated","network":"on"}`,
		`{"command":"go test ./...","sandbox_permissions":"require_escalated","tty":true}`,
		`{"command":"go test ./...","sandbox_permissions":"require_escalated","timeout_ms":1000}`,
		`{"command":"go test ./...","sandbox_permissions":"require_escalated","profile":"go"}`,
		`{"command":"go test ./...","sandbox_permissions":"require_escalated","future_option":"value"}`,
	} {
		if escalationFingerprint("bash", json.RawMessage(args), cwd) == want {
			t.Errorf("effectful or unknown option was lost from identity: %s", args)
		}
	}
}

func TestCrossTurnCapabilityApprovalWaitsForDedicatedDialog(t *testing.T) {
	cwd := t.TempDir()
	args, msgs := crossTurnSandboxFailure(t, cwd)
	entered := make(chan struct{})
	answer := make(chan struct{})
	gate := ConsentGate(ConsentOpts{
		Mode: permissions.New(permissions.Ask), Cwd: cwd,
		Classifier: &countingConsentClassifier{v: Verdict{Level: Confirm, Source: "llm"}},
		Escalation: NewEscalationMemo(), Sandboxed: func(string) bool { return true },
		Confirm: func(ctx context.Context, req ConsentRequest) ConsentAnswer {
			close(entered)
			select {
			case <-answer:
				return ConsentAnswer{Answered: true, Allow: true, Scope: ScopeOnce, Needs: req.Needs, Exec: ExecUnconfined}
			case <-ctx.Done():
				return ConsentAnswer{}
			}
		},
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	result := make(chan *agentcore.BeforeToolCallDecision, 1)
	go func() {
		result <- gate(agentcore.WithMessageSnapshot(ctx, msgs), agentcore.AgentToolCall{ID: "current-call", Name: "bash", Arguments: args})
	}()
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal("capability approval dialog was not presented")
	}
	select {
	case dec := <-result:
		t.Fatalf("capability decision completed before the person answered: %+v", dec)
	default:
	}
	close(answer)
	select {
	case dec := <-result:
		if dec == nil || dec.Block || !dec.Direct {
			t.Fatalf("approved capability did not resume the request: %+v", dec)
		}
	case <-ctx.Done():
		t.Fatal("request did not continue after approval")
	}
}

func TestChoiceAnswerDoesNotGrantSandboxCapability(t *testing.T) {
	cwd := t.TempDir()
	args := json.RawMessage(`{"command":"go test ./...","sandbox_permissions":"require_escalated","justification":"run tests"}`)
	msgs := agentcore.MessageList{
		agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: agentcore.ContentList{agentcore.NewTextContent("run tests")}},
		agentcore.AssistantMessage{RoleField: agentcore.RoleAssistant, Content: agentcore.ContentList{agentcore.NewToolCallContent("choice", "ask_user", json.RawMessage(`{"question":"Which approach?","options":[{"label":"Proceed"},{"label":"Stop"}]}`))}},
		agentcore.ToolResultMessage{RoleField: agentcore.RoleToolResult, ToolCallID: "choice", ToolName: "ask_user", Content: agentcore.ContentList{agentcore.NewTextContent("Proceed")}},
		agentcore.AssistantMessage{RoleField: agentcore.RoleAssistant, Content: agentcore.ContentList{agentcore.NewToolCallContent("current-call", "bash", args)}},
	}
	approvals := 0
	gate := ConsentGate(ConsentOpts{
		Mode: permissions.New(permissions.Ask), Cwd: cwd,
		Classifier: &countingConsentClassifier{v: Verdict{Level: Confirm, Source: "llm"}},
		Sandboxed:  func(string) bool { return true },
		Confirm: func(context.Context, ConsentRequest) ConsentAnswer {
			approvals++
			return ConsentAnswer{Answered: true, Allow: false}
		},
	})
	dec := gate(agentcore.WithMessageSnapshot(context.Background(), msgs), agentcore.AgentToolCall{ID: "current-call", Name: "bash", Arguments: args})
	if dec == nil || !dec.Block || dec.Direct || approvals != 1 {
		t.Fatalf("choice answer bypassed the capability dialog: decision=%+v approvals=%d", dec, approvals)
	}
}

func TestCrossTurnBackgroundAllowsDifferentPollYield(t *testing.T) {
	cwd := t.TempDir()
	_, msgs := crossTurnSandboxFailure(t, cwd)
	args := json.RawMessage(`{"command":"go test ./...","yield_time_ms":2000,"sandbox_permissions":"require_escalated","justification":"review the observed failure"}`)
	if attempt := latestPriorBashAttempt("bash", args, cwd, msgs); !attempt.CrossTurn || !canReReviewEscalation(attempt) {
		t.Fatalf("poll-only yield change lost the matching failure: %+v", attempt)
	}
}

func TestCrossTurnBackgroundEvidenceRejectsUnsafeOrUnmatchedResults(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(agentcore.MessageList)
	}{
		{"different execution", func(m agentcore.MessageList) {
			m[5].(agentcore.ToolResultMessage).Details.(map[string]any)["execution_id"] = "exec-B"
		}},
		{"missing execution identity", func(m agentcore.MessageList) {
			delete(m[2].(agentcore.ToolResultMessage).Details.(map[string]any), "execution_id")
		}},
		{"different working directory", func(m agentcore.MessageList) {
			m[2].(agentcore.ToolResultMessage).Details.(map[string]any)["cwd"] = "/different"
		}},
		{"different timeout", func(m agentcore.MessageList) {
			m[1] = agentcore.AssistantMessage{RoleField: agentcore.RoleAssistant, Content: agentcore.ContentList{agentcore.NewToolCallContent("launch", "bash", json.RawMessage(`{"command":"go test ./...","yield_time_ms":1000,"timeout_ms":50}`))}}
		}},
		{"different shell handle", func(m agentcore.MessageList) {
			m[5].(agentcore.ToolResultMessage).Details.(map[string]any)["bash_id"] = "bash_8"
		}},
		{"no completed exit", func(m agentcore.MessageList) {
			m[5].(agentcore.ToolResultMessage).Details.(map[string]any)["status"] = "running"
		}},
		{"success", func(m agentcore.MessageList) {
			m[5].(agentcore.ToolResultMessage).Details.(map[string]any)["exitCode"] = 0
		}},
		{"timeout", func(m agentcore.MessageList) {
			m[5].(agentcore.ToolResultMessage).Details.(map[string]any)["timedOut"] = true
		}},
		{"interrupted", func(m agentcore.MessageList) {
			m[5].(agentcore.ToolResultMessage).Details.(map[string]any)["interrupted"] = true
		}},
		{"interactive", func(m agentcore.MessageList) {
			m[2].(agentcore.ToolResultMessage).Details.(map[string]any)["tty"] = true
		}},
		{"no sandbox denial", func(m agentcore.MessageList) {
			m[5].(agentcore.ToolResultMessage).Details.(map[string]any)["sandboxDenied"] = false
		}},
		{"outside sandbox", func(m agentcore.MessageList) {
			m[2].(agentcore.ToolResultMessage).Details.(map[string]any)["envelope"] = "bare"
		}},
		{"different command", func(m agentcore.MessageList) {
			m[1] = agentcore.AssistantMessage{RoleField: agentcore.RoleAssistant, Content: agentcore.ContentList{agentcore.NewToolCallContent("launch", "bash", json.RawMessage(`{"command":"go test ./other","yield_time_ms":1000}`))}}
		}},
		{"interactive input", func(m agentcore.MessageList) {
			m[4] = agentcore.AssistantMessage{RoleField: agentcore.RoleAssistant, Content: agentcore.ContentList{agentcore.NewToolCallContent("poll", "write_stdin", json.RawMessage(`{"bash_id":"bash_7","chars":"yes\n"}`))}}
		}},
		{"unpaired poll", func(m agentcore.MessageList) {
			m[5].(agentcore.ToolResultMessage).Details.(map[string]any)["execution_id"] = ""
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cwd := t.TempDir()
			args, msgs := crossTurnSandboxFailure(t, cwd)
			tc.mutate(msgs)
			if attempt := latestPriorBashAttempt("bash", args, cwd, msgs); canReReviewEscalation(attempt) {
				t.Fatalf("unsafe result became re-review evidence: %+v", attempt)
			}
		})
	}
}

func TestCrossTurnFailureAlreadyObservedBeforeNewUserIsStale(t *testing.T) {
	cwd := t.TempDir()
	args, msgs := crossTurnSandboxFailure(t, cwd)
	msgs[3], msgs[4], msgs[5] = msgs[4], msgs[5], msgs[3]
	if attempt := latestPriorBashAttempt("bash", args, cwd, msgs); attempt.Found || attempt.Unknown || attempt.OutsideFailed {
		t.Fatalf("already-observed result leaked into the new turn: %+v", attempt)
	}
}

func TestCrossTurnCompletedInteractiveAttemptDoesNotBlockFreshTurn(t *testing.T) {
	for _, kind := range []string{"tty", "input"} {
		t.Run(kind, func(t *testing.T) {
			cwd := t.TempDir()
			args, msgs := crossTurnSandboxFailure(t, cwd)
			if kind == "tty" {
				msgs[2].(agentcore.ToolResultMessage).Details.(map[string]any)["tty"] = true
				msgs[5].(agentcore.ToolResultMessage).Details.(map[string]any)["tty"] = true
			} else {
				msgs[4] = agentcore.AssistantMessage{RoleField: agentcore.RoleAssistant, Content: agentcore.ContentList{agentcore.NewToolCallContent("poll", "write_stdin", json.RawMessage(`{"bash_id":"bash_7","chars":"yes\n"}`))}}
			}
			msgs[3], msgs[4], msgs[5] = msgs[4], msgs[5], msgs[3]
			if attempt := latestPriorBashAttempt("bash", args, cwd, msgs); attempt.Found || attempt.Unknown || attempt.OutsideFailed {
				t.Fatalf("completed earlier interactive session blocked the fresh turn: %+v", attempt)
			}
		})
	}
}

func TestSameTurnBackgroundInterruptedOutcomeCannotBeRetried(t *testing.T) {
	for _, field := range []string{"timedOut", "interrupted", "tty"} {
		t.Run(field, func(t *testing.T) {
			cwd := t.TempDir()
			args, msgs := crossTurnSandboxFailure(t, cwd)
			msgs[5].(agentcore.ToolResultMessage).Details.(map[string]any)[field] = true
			msgs = append(msgs[:3], msgs[4:]...)
			attempt := latestPriorBashAttempt("bash", args, cwd, msgs)
			if !attempt.Unknown || attempt.Found || canReReviewEscalation(attempt) {
				t.Fatalf("%s outcome was not blocked as unknown: %+v", field, attempt)
			}
		})
	}
}

func TestCrossTurnBackgroundFailureNeverCrossesCompaction(t *testing.T) {
	cwd := t.TempDir()
	args, msgs := crossTurnSandboxFailure(t, cwd)
	msgs = append(msgs[:3], append(agentcore.MessageList{agentcore.CompactionMessage{}}, msgs[3:]...)...)
	if attempt := latestPriorBashAttempt("bash", args, cwd, msgs); canReReviewEscalation(attempt) {
		t.Fatalf("crossed compaction: %+v", attempt)
	}
}
