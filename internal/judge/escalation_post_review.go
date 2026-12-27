package judge

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"github.com/getan/golder/internal/agentcore"
	"github.com/getan/golder/internal/execobserve"
	"github.com/getan/golder/internal/permissions"
)

type postReviewContextKey struct{}

func withPostReview(ctx context.Context) context.Context {
	return context.WithValue(ctx, postReviewContextKey{}, true)
}

func isPostReview(ctx context.Context) bool {
	value, _ := ctx.Value(postReviewContextKey{}).(bool)
	return value
}

// beginPostReview reserves the sole remaining review before invoking a model.
// Identical concurrent calls cannot both obtain it, and an old user turn never
// carries its decision into a new one.
func (m *EscalationMemo) beginPostReview(fingerprint, userKey, attemptID string) bool {
	if m == nil || fingerprint == "" || attemptID == "" {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	rec, ok := m.records[fingerprint]
	if !ok || rec.UserKey != userKey || rec.Denials != 1 || rec.Level != Contain || rec.UserDeclined || rec.SecurityConcern || rec.PostState != "" {
		return false
	}
	rec.PostState, rec.PostAttemptID, rec.Updated = "pending", attemptID, time.Now()
	m.records[fingerprint] = rec
	return true
}

func (m *EscalationMemo) finishPostReview(fingerprint, userKey, attemptID string, verdict Verdict, noStartGate bool, failureOutput string) string {
	if m == nil {
		return ""
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	rec, ok := m.records[fingerprint]
	if !ok || rec.UserKey != userKey || rec.PostState != "pending" || rec.PostAttemptID != attemptID {
		return "superseded"
	}
	if failureOutput != "" {
		rec.FailureOutput = failureOutputExcerpt(failureOutput)
	}
	if noStartGate {
		// The normal gate may already have recorded the second refusal. A
		// disappeared record means it approved, not that we should recreate it.
		if rec.Denials >= escalationDenyLimit {
			rec.PostState = "denied"
		} else {
			rec.PostState = "unavailable"
		}
	} else if verdict.Failed {
		rec.PostState = "unavailable"
	} else if verdict.Level == Allow || verdict.Level == Confirm {
		if securityEscalation(verdict) {
			rec.PostState, rec.SecurityConcern = "denied", true
			rec.Denials++
			rec.Level, rec.Source, rec.Reason = verdict.Level, verdict.Source, firstReason(verdict)
		} else {
			// This was a review only: a command that ran may have partial
			// effects. Do not save the answer as an execution capability.
			rec.PostState = "inspect_effects"
		}
	} else {
		rec.PostState, rec.SecurityConcern = "denied", securityEscalation(verdict)
		rec.Denials++
		rec.Level, rec.Source, rec.Reason = verdict.Level, verdict.Source, firstReason(verdict)
	}
	rec.Updated = time.Now()
	m.records[fingerprint] = rec
	return rec.PostState
}

// ReviewContainedOutcome performs at most one additional host review after an
// actual contained failure. It never grants or repeats a completed command.
// Only a proven pre-start PTY failure, without a resource reservation, can use
// the normal gate's one-call decision for an immediate retry by the executor.
func ReviewContainedOutcome(ctx context.Context, opts ConsentOpts, gate agentcore.BeforeToolCallFunc, call agentcore.AgentToolCall, result agentcore.AgentToolResult, isError, guarded bool) *agentcore.ContainedReReview {
	if strings.EqualFold(call.Name, "write_stdin") {
		return reviewBackgroundCompletion(ctx, opts, gate, call, result)
	}
	if ctx.Err() != nil || opts.Mode == nil || opts.Mode.Mode() != permissions.Auto || opts.Enforce || opts.Escalation == nil || gate == nil || !strings.EqualFold(call.Name, "bash") || !escalationRequested(call.Arguments) || call.ID == "" {
		return nil
	}
	auth, ok := agentcore.AuthorizationFromContext(ctx)
	if !ok || auth.Mode != "auto" || !auth.EscapeRequested || auth.EscapeGranted || auth.Reason != "reviewer_contained" {
		return nil
	}
	details, _ := result.Details.(map[string]any)
	if details["code"] == "cleanup_incomplete" || details["code"] == "resource_exceeded" || details["resource"] != nil {
		return nil
	}
	obs, hasObservation := execobserve.FromDetails(details)
	pty, _ := details["ptyUnavailable"].(bool)
	started, hasStarted := details["commandStarted"].(bool)
	intended, _ := details["intendedEnvelope"].(string)
	noStart := pty && hasStarted && !started && intended == "sandbox"
	if noStart {
		var request struct {
			TTY bool `json:"tty"`
		}
		if json.Unmarshal(call.Arguments, &request) != nil || !request.TTY {
			return nil
		}
	}
	diagnosticOnly := hasObservation && observationConsistent(obs, details) && obs.ExitCode == 0 && obs.Diagnostic != "" && !isError
	if noStart && !isError || !noStart && !diagnosticOnly && (!isError || !hasObservation || !observationConsistent(obs, details) || obs.ExitCode <= 0) {
		return nil
	}
	// The tool executor supplies the real, already-redacted result; adding a
	// paired call and result is local review state only, not a tool dispatch.
	messages := append(agentcore.MessageList(nil), agentcore.MessageSnapshotFromContext(ctx)...)
	messages = append(messages,
		agentcore.AssistantMessage{RoleField: agentcore.RoleAssistant, Content: agentcore.ContentList{agentcore.NewToolCallContent(call.ID, "bash", call.Arguments)}},
		agentcore.ToolResultMessage{RoleField: agentcore.RoleToolResult, ToolCallID: call.ID, ToolName: "bash", Content: result.Content, Details: result.Details, IsError: isError})
	ctx = agentcore.WithMessageSnapshot(ctx, messages)
	attempt := latestPriorBashAttempt("bash", call.Arguments, opts.Cwd, messages)
	if !diagnosticOnly && (!attempt.Found || !attempt.Escalated || attempt.CallID != call.ID || !observedEscalationFailure(attempt)) {
		return nil
	}
	fingerprint := escalationFingerprint("bash", call.Arguments, opts.Cwd)
	userKey := escalationUserKey(messages)
	if !opts.Escalation.beginPostReview(fingerprint, userKey, call.ID) {
		return nil
	}
	// If a reviewer or host seam panics, retain a bounded unavailable state;
	// never leave a pending review that a concurrent call could mistake for a
	// grant or keep retrying indefinitely.
	defer opts.Escalation.finishPostReview(fingerprint, userKey, call.ID, Verdict{Failed: true}, false, "")
	if noStart && !guarded {
		// This is the actual gate, not a preliminary grant. The executor may
		// dispatch exactly one retry only if it returns an explicit Direct bit.
		decision := gate(withPostReview(ctx), call)
		if decision != nil && !decision.Block && decision.Direct && !decision.Sandbox && opts.Mode.Mode() == permissions.Auto {
			return &agentcore.ContainedReReview{Note: "[automatic re-review: the first command did not start; one exact outside-sandbox attempt was authorized.]", Retry: decision}
		}
		opts.Escalation.finishPostReview(fingerprint, userKey, call.ID, Verdict{}, true, attempt.Output)
		return &agentcore.ContainedReReview{Note: "[automatic re-review: no outside-sandbox retry was authorized; the command was not started.]"}
	}
	ctx = withEscalationMemo(ctx, opts.Escalation)
	ctx = withExecutionFacts(ctx, resolveExecutionFacts(ctx, call, opts.Cwd))
	verdict := classifyForGate(withEscalationReReview(ctx), opts.Classifier, call)
	if opts.Mode.Mode() != permissions.Auto || ctx.Err() != nil {
		verdict.Failed = true
	}
	state := opts.Escalation.finishPostReview(fingerprint, userKey, call.ID, verdict, false, attempt.Output)
	switch state {
	case "inspect_effects":
		if noStart && guarded {
			return &agentcore.ContainedReReview{Note: "[automatic re-review completed; the command did not start, but resource-reservation cleanup is unconfirmed. No capability was granted and no retry was dispatched.]"}
		}
		return &agentcore.ContainedReReview{Note: "[automatic re-review completed; no capability was granted and no command was replayed. The prior command may have partial effects; inspect them and obtain an explicit new decision before repeating it.]"}
	case "denied":
		return &agentcore.ContainedReReview{Note: "[automatic re-review did not authorize an outside-sandbox retry; no command was replayed.]"}
	case "unavailable":
		return &agentcore.ContainedReReview{Note: "[automatic re-review was unavailable; no capability was granted and no command was replayed.]"}
	default:
		return nil
	}
}
