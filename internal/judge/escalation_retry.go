package judge

// Retry evidence and a small per-session memo for sandbox-escalation requests.
//
// After a sandboxed command fails, the model may request one outside-sandbox
// retry. The outcome is evidence, not proof of the cause or authorization.
// Repeating the request must not turn into an unbounded reviewer loop:
//
//   - the reviewer receives the prior matching sandbox failure excerpt, the
//     request fingerprint, and the last reviewer decision for this request;
//   - an observed matching failure may trigger one bounded automatic re-review;
//   - ordinary refusals stop after the second review, while a concrete security
//     refusal reaches the user through the normal consent dialog.
//
// None of this is an authorization. The memo only remembers decisions and
// evidence; every allowance still passes applyNeeds / an explicit user answer.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/getan/golder/internal/agentcore"
	"github.com/getan/golder/internal/execobserve"
	"github.com/getan/golder/internal/permissions"
)

const (
	// escalationDenyLimit is the number of automatic reviewer decisions for one
	// exact request. The second review gets the prior refusal and failure
	// evidence; a further reviewer loop is useless (security refusals go to the
	// person instead, and ordinary refusals stop here).
	escalationDenyLimit = 2
	escalationOutputMax = 1200
)

// EscalationMemo is session-scoped retry state. It never grants a capability;
// it records what the reviewer already answered for an identical request.
type EscalationMemo struct {
	mu      sync.Mutex
	records map[string]escalationMemoRecord
}

type escalationMemoRecord struct {
	Fingerprint     string
	Denials         int
	Level           Level
	Source          string
	Reason          string
	EvidenceKey     string
	UserKey         string
	FailureOutput   string
	UserDeclined    bool
	SecurityConcern bool
	PostState       string
	PostAttemptID   string
	Updated         time.Time
}

// EscalationState is a read-only view of one remembered request.
type EscalationState struct {
	Fingerprint     string
	Denials         int
	Level           Level
	Source          string
	Reason          string
	EvidenceKey     string
	UserKey         string
	FailureOutput   string
	SameEvidence    bool
	UserDeclined    bool
	SecurityConcern bool
	PostState       string
	PostAttemptID   string
}

// NewEscalationMemo creates empty session-scoped retry state.
func NewEscalationMemo() *EscalationMemo {
	return &EscalationMemo{records: make(map[string]escalationMemoRecord)}
}

// Lookup returns the last remembered decision for this request fingerprint.
func (m *EscalationMemo) Lookup(fingerprint string) (EscalationState, bool) {
	if m == nil || fingerprint == "" {
		return EscalationState{}, false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	rec, ok := m.records[fingerprint]
	if !ok {
		return EscalationState{}, false
	}
	return stateFromRecord(rec, "", ""), true
}

// Check returns the remembered state only when it belongs to the same user
// turn. A new human turn starts a fresh decision, as the approval contract
// promises; a synthetic runtime continuation does not reset it.
func (m *EscalationMemo) Check(fingerprint, evidenceKey, userKey string) (EscalationState, bool) {
	if m == nil || fingerprint == "" {
		return EscalationState{}, false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	rec, ok := m.records[fingerprint]
	if !ok || rec.UserKey != userKey {
		return EscalationState{}, false
	}
	return stateFromRecord(rec, evidenceKey, userKey), true
}

func stateFromRecord(rec escalationMemoRecord, evidenceKey, userKey string) EscalationState {
	return EscalationState{
		Fingerprint:     rec.Fingerprint,
		Denials:         rec.Denials,
		Level:           rec.Level,
		Source:          rec.Source,
		Reason:          rec.Reason,
		EvidenceKey:     rec.EvidenceKey,
		UserKey:         rec.UserKey,
		FailureOutput:   rec.FailureOutput,
		SameEvidence:    evidenceKey != "" && rec.EvidenceKey == evidenceKey && rec.UserKey == userKey,
		UserDeclined:    rec.UserDeclined,
		SecurityConcern: rec.SecurityConcern,
		PostState:       rec.PostState,
		PostAttemptID:   rec.PostAttemptID,
	}
}

// RecordDenial remembers one reviewer refusal for a request. A failure to
// produce a new evidence key is still recorded so an identical repeat cannot
// loop; only a changed user turn resets the consecutive count.
func (m *EscalationMemo) RecordDenial(fingerprint, evidenceKey, userKey string, level Level, source, reason, failureOutput string, securityConcern bool) EscalationState {
	if m == nil || fingerprint == "" {
		return EscalationState{}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	rec := m.records[fingerprint]
	if rec.Fingerprint == "" || rec.UserKey != userKey {
		rec = escalationMemoRecord{Fingerprint: fingerprint, UserKey: userKey}
	}
	rec.Denials++
	rec.Level = level
	rec.Source = source
	rec.Reason = strings.TrimSpace(reason)
	rec.EvidenceKey = evidenceKey
	rec.FailureOutput = failureOutput
	rec.UserDeclined = false
	rec.SecurityConcern = securityConcern
	rec.Updated = time.Now()
	m.records[fingerprint] = rec
	return stateFromRecord(rec, evidenceKey, userKey)
}

// RecordApproval clears the refusal memo after an approval or a narrowed grant.
func (m *EscalationMemo) RecordApproval(fingerprint string) {
	if m == nil || fingerprint == "" {
		return
	}
	m.mu.Lock()
	delete(m.records, fingerprint)
	m.mu.Unlock()
}

// RecordUserDecline remembers that the person declined the escalation in this
// turn, so the same prompt is not put to them again by a retry loop.
func (m *EscalationMemo) RecordUserDecline(fingerprint, evidenceKey, userKey string) {
	if m == nil || fingerprint == "" {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	rec := m.records[fingerprint]
	if rec.Fingerprint == "" || rec.UserKey != userKey {
		rec = escalationMemoRecord{Fingerprint: fingerprint, UserKey: userKey, Level: Deny}
	}
	rec.EvidenceKey = evidenceKey
	rec.UserDeclined = true
	rec.SecurityConcern = false
	rec.Updated = time.Now()
	m.records[fingerprint] = rec
}

type escalationMemoKey struct{}
type escalationReReviewKey struct{}

func withEscalationMemo(ctx context.Context, memo *EscalationMemo) context.Context {
	if memo == nil {
		return ctx
	}
	return context.WithValue(ctx, escalationMemoKey{}, memo)
}

func escalationMemoFromContext(ctx context.Context) *EscalationMemo {
	memo, _ := ctx.Value(escalationMemoKey{}).(*EscalationMemo)
	return memo
}

func withEscalationReReview(ctx context.Context) context.Context {
	return context.WithValue(ctx, escalationReReviewKey{}, true)
}

// EscalationReReview reports a gate-initiated second review. It conveys no
// authorization; contextual classifiers can use it to select their full review.
func EscalationReReview(ctx context.Context) bool {
	value, _ := ctx.Value(escalationReReviewKey{}).(bool)
	return value
}

func shortHash(text string) string {
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:8])
}

func canonicalArgsForFingerprint(args json.RawMessage, drop ...string) string {
	var object map[string]json.RawMessage
	if err := json.Unmarshal(args, &object); err != nil {
		return strings.TrimSpace(string(args))
	}
	// Normalize only representations that bash executes identically. Retain all
	// unknown and effectful options without rounding numeric values.
	var escape string
	if json.Unmarshal(object["sandbox_permissions"], &escape) == nil && strings.EqualFold(strings.TrimSpace(escape), "require_escalated") {
		object["sandbox_permissions"] = json.RawMessage(`"require_escalated"`)
	}
	var tty bool
	if json.Unmarshal(object["tty"], &tty) == nil && !tty {
		delete(object, "tty")
	}
	var timeout int64
	if json.Unmarshal(object["timeout_ms"], &timeout) == nil && timeout <= 0 {
		delete(object, "timeout_ms")
	}
	var profile string
	if json.Unmarshal(object["profile"], &profile) == nil && profile == "" {
		delete(object, "profile")
	}
	var network string
	if json.Unmarshal(object["network"], &network) == nil && (network == "" || network == "off") {
		delete(object, "network")
	}
	for _, key := range drop {
		delete(object, key)
	}
	encoded, err := json.Marshal(object)
	if err != nil {
		return strings.TrimSpace(string(args))
	}
	return string(encoded)
}

// escalationFingerprint identifies one exact capability request. The model's
// prose justification and output-polling delay do not change the capability;
// varying either must not reset a denial or bypass the bounded review.
func escalationFingerprint(tool string, args json.RawMessage, cwd string) string {
	payload := strings.ToLower(strings.TrimSpace(tool)) + "\x00" + permissions.Canonical(cwd) +
		"\x00" + canonicalArgsForFingerprint(args, "justification", "yield_time_ms")
	return shortHash(payload)
}

// duplicateEscalationInBatch makes one assistant message describe at most one
// copy of an exact retry. Tool calls in a batch run concurrently, so a memo
// alone cannot prevent two separately approved copies from both executing.
func duplicateEscalationInBatch(call agentcore.AgentToolCall, cwd string, msgs agentcore.MessageList) bool {
	if call.ID == "" {
		return false
	}
	fingerprint := escalationFingerprint(call.Name, call.Arguments, cwd)
	for i := len(msgs) - 1; i >= 0; i-- {
		msg, ok := msgs[i].(agentcore.AssistantMessage)
		if !ok {
			continue
		}
		calls := msg.ToolCalls()
		for j, current := range calls {
			if current.ID != call.ID {
				continue
			}
			for _, earlier := range calls[:j] {
				if !earlier.IsServer() && strings.EqualFold(earlier.Name, call.Name) && escalationRequested(earlier.Arguments) &&
					escalationFingerprint(earlier.Name, earlier.Arguments, cwd) == fingerprint {
					return true
				}
			}
			return false
		}
	}
	return false
}

func commandFingerprint(tool string, args json.RawMessage, cwd string) string {
	payload := strings.ToLower(strings.TrimSpace(tool)) + "\x00" + permissions.Canonical(cwd) +
		"\x00" + canonicalArgsForFingerprint(args, "justification", "sandbox_permissions", "yield_time_ms")
	return shortHash(payload)
}

func bashCommandFromArgs(args json.RawMessage) string {
	var parsed struct {
		Command string `json:"command"`
	}
	if json.Unmarshal(args, &parsed) != nil {
		return ""
	}
	return strings.TrimSpace(parsed.Command)
}

func escalationUserKey(msgs agentcore.MessageList) string {
	for i := len(msgs) - 1; i >= 0; i-- {
		user, ok := msgs[i].(agentcore.UserMessage)
		if !ok || user.Synthetic {
			continue
		}
		return shortHash(strconv.Itoa(i) + "\x00" + agentcore.ContentToText(user.Content))
	}
	return "no-user-turn"
}

type priorBashAttempt struct {
	CallID        string
	ExecutionID   string
	Found         bool
	Unknown       bool
	OutsideFailed bool
	Sandbox       bool
	Escalated     bool
	CrossTurn     bool
	ExitCode      int
	HasExitCode   bool
	SandboxDenied bool
	NotStarted    bool
	GitPush       bool
	Output        string
}

func sameBashAttempt(previous, current json.RawMessage, cwd string) bool {
	prevCommand := bashCommandFromArgs(previous)
	currentCommand := bashCommandFromArgs(current)
	if prevCommand == "" || currentCommand == "" {
		return false
	}
	if prevCommand == currentCommand {
		return true
	}
	return samePushAttempt(prevCommand, currentCommand, cwd)
}

// completedRetryContract requires the same execution shape before a completed
// sandbox failure is advertised as exact retry evidence. The broader command
// match remains useful to stop unknown or already-failed outside executions.
// A literal Git push may add network access or an equivalent benign push flag;
// the separately verified push binding still controls its remote and hook.
func completedRetryContract(previous, current json.RawMessage, cwd string, details map[string]any, push bool) bool {
	if previousCwd, _ := details["cwd"].(string); previousCwd != "" {
		if !filepath.IsAbs(previousCwd) || !filepath.IsAbs(cwd) || permissions.Canonical(previousCwd) != permissions.Canonical(cwd) {
			return false
		}
	}
	if obs, ok := execobserve.FromDetails(details); ok {
		if !filepath.IsAbs(obs.Cwd) || !filepath.IsAbs(cwd) || permissions.Canonical(obs.Cwd) != permissions.Canonical(cwd) {
			return false
		}
	}
	drop := []string{"justification", "sandbox_permissions", "yield_time_ms"}
	if push {
		var before, after struct {
			Network string `json:"network"`
		}
		if json.Unmarshal(previous, &before) != nil || json.Unmarshal(current, &after) != nil {
			return false
		}
		validNetwork := func(value string) bool { return value == "" || value == "off" || value == "on" }
		if !validNetwork(before.Network) || !validNetwork(after.Network) {
			return false
		}
		drop = append(drop, "command", "network")
	}
	return canonicalArgsForFingerprint(previous, drop...) == canonicalArgsForFingerprint(current, drop...)
}

// latestPriorBashAttempt finds a matching result in this user turn, or a
// strictly correlated background completion observed after its start. Neither
// a failure nor a PTY startup failure establishes its cause or authorization.
func latestPriorBashAttempt(tool string, args json.RawMessage, cwd string, msgs agentcore.MessageList) priorBashAttempt {
	if !strings.EqualFold(strings.TrimSpace(tool), "bash") {
		return priorBashAttempt{}
	}
	_, currentIsPush := parseSingleGitPush(bashCommandFromArgs(args), cwd)
	type indexedResult struct {
		message agentcore.ToolResultMessage
		index   int
	}
	results := make(map[string]indexedResult)
	for i, msg := range msgs {
		if result, ok := msg.(agentcore.ToolResultMessage); ok && strings.EqualFold(result.ToolName, "bash") && result.ToolCallID != "" {
			results[result.ToolCallID] = indexedResult{message: result, index: i}
		}
	}
	for i := len(msgs) - 1; i >= 0; i-- {
		switch msg := msgs[i].(type) {
		case agentcore.UserMessage:
			if msg.Synthetic {
				continue
			}
			return crossTurnBackgroundAttempt(args, cwd, msgs, i)
		case agentcore.CompactionMessage:
			return priorBashAttempt{}
		case agentcore.AssistantMessage:
			calls := msg.ToolCalls()
			for callIndex := len(calls) - 1; callIndex >= 0; callIndex-- {
				call := calls[callIndex]
				if !strings.EqualFold(call.Name, "bash") || call.IsServer() || !sameBashAttempt(call.Arguments, args, cwd) {
					continue
				}
				entry, ok := results[call.ID]
				if !ok {
					// The snapshot normally contains the current assistant call,
					// which has not been dispatched and has no result yet.
					continue
				}
				result := entry.message
				details, _ := result.Details.(map[string]any)
				envelope, _ := details["envelope"].(string)
				status, _ := details["status"].(string)
				bashID, _ := details["bash_id"].(string)
				_, previousIsPush := parseSingleGitPush(bashCommandFromArgs(call.Arguments), cwd)
				isPush := currentIsPush && previousIsPush
				contractMatches := completedRetryContract(call.Arguments, args, cwd, details, isPush)
				if status == "running" {
					if bashID == "" {
						return priorBashAttempt{Unknown: true}
					}
					executionID, _ := details["execution_id"].(string)
					completion := completedBackgroundBash(msgs, entry.index+1, bashID, executionID, agentcore.ContentToText(result.Content))
					if !completion.Known || completion.Unsafe || completion.Code < 0 {
						return priorBashAttempt{Unknown: true}
					}
					if completion.Code == 0 {
						return priorBashAttempt{}
					}
					if envelope == "bare" {
						return priorBashAttempt{OutsideFailed: true}
					}
					if envelope != "sandbox" {
						return priorBashAttempt{Unknown: true}
					}
					if !contractMatches {
						return priorBashAttempt{}
					}
					return priorBashAttempt{
						CallID: call.ID, ExecutionID: executionID, Found: true, Sandbox: true, Escalated: escalationRequested(call.Arguments), GitPush: isPush,
						ExitCode: completion.Code, HasExitCode: true, SandboxDenied: completion.SandboxDenied, Output: completion.Output,
					}
				}
				exitCode, hasExitCode := exitCodeFromDetails(details["exitCode"])
				sandboxDenied, _ := details["sandboxDenied"].(bool)
				ptyUnavailable, _ := details["ptyUnavailable"].(bool)
				started, hasStarted := details["commandStarted"].(bool)
				intended, _ := details["intendedEnvelope"].(string)
				notStarted := ptyUnavailable && hasStarted && !started && intended == "sandbox"
				if envelope == "bare" && result.IsError {
					if !hasExitCode || exitCode <= 0 {
						return priorBashAttempt{Unknown: true}
					}
					return priorBashAttempt{OutsideFailed: true}
				}
				if (envelope != "sandbox" && !notStarted) || !result.IsError {
					// The latest matching attempt succeeded, ran bare, or was
					// blocked for a reason other than PTY startup; older failures
					// are not evidence for this retry.
					return priorBashAttempt{}
				}
				if !notStarted && (!hasExitCode || exitCode <= 0) {
					return priorBashAttempt{Unknown: true}
				}
				if !notStarted {
					var previousArgs struct {
						TTY bool `json:"tty"`
					}
					if json.Unmarshal(call.Arguments, &previousArgs) != nil || previousArgs.TTY {
						return priorBashAttempt{Unknown: true}
					}
					obs, valid := execobserve.FromDetails(details)
					if _, present := details[execobserve.DetailKey]; present && (!valid || obs.TTY || obs.TimedOut || obs.Interrupted) {
						return priorBashAttempt{Unknown: true}
					}
				}
				if !contractMatches {
					return priorBashAttempt{}
				}
				executionID := ""
				if obs, valid := execobserve.FromDetails(details); valid {
					executionID = obs.ExecutionID
				}
				return priorBashAttempt{
					CallID: call.ID, ExecutionID: executionID, Found: true, Sandbox: envelope == "sandbox", NotStarted: notStarted, GitPush: isPush,
					Escalated: escalationRequested(call.Arguments),
					ExitCode:  exitCode, HasExitCode: hasExitCode,
					SandboxDenied: sandboxDenied,
					Output:        agentcore.ContentToText(result.Content),
				}
			}
		}
	}
	return priorBashAttempt{}
}

// failureOutputExcerpt retains both ends of a bounded excerpt: useful failures
// often appear at the end of a long build log. It never splits a UTF-8 rune.
func failureOutputExcerpt(text string) string {
	const marker = "\n[... output omitted ...]\n"
	if utf8.RuneCountInString(text) <= escalationOutputMax {
		return text
	}
	half := (escalationOutputMax - utf8.RuneCountInString(marker)) / 2
	head, tail := 0, len(text)
	for range half {
		_, size := utf8.DecodeRuneInString(text[head:])
		head += size
		_, size = utf8.DecodeLastRuneInString(text[:tail])
		tail -= size
	}
	return text[:head] + marker + text[tail:]
}

type backgroundCompletion struct {
	Code          int
	Output        string
	Known         bool
	Unsafe        bool
	SandboxDenied bool
}

// completedBackgroundBash links the original bash call to a later exit. New
// sessions bind the poll to an opaque execution ID and reject interrupted,
// timed-out or interactive outcomes; old transcripts retain legacy behavior.
func completedBackgroundBash(msgs agentcore.MessageList, start int, bashID, executionID, initialOutput string) backgroundCompletion {
	output := failureOutputExcerpt(initialOutput)
	for _, msg := range msgs[start:] {
		switch m := msg.(type) {
		case agentcore.CompactionMessage:
			return backgroundCompletion{}
		case agentcore.UserMessage:
			if !m.Synthetic {
				return backgroundCompletion{}
			}
		case agentcore.ToolResultMessage:
			if !strings.EqualFold(m.ToolName, "write_stdin") {
				continue
			}
			details, _ := m.Details.(map[string]any)
			id, _ := details["bash_id"].(string)
			if id != bashID {
				continue
			}
			if executionID != "" {
				id, _ := details["execution_id"].(string)
				if id != executionID {
					return backgroundCompletion{}
				}
			}
			if chunk := agentcore.ContentToText(m.Content); chunk != "" {
				output = failureOutputExcerpt(output + "\n" + chunk)
			}
			status, _ := details["status"].(string)
			if status == "exited" {
				code, ok := exitCodeFromDetails(details["exitCode"])
				result := backgroundCompletion{Code: code, Output: output, Known: ok}
				result.SandboxDenied, _ = details["sandboxDenied"].(bool)
				if executionID != "" {
					timedOut, hasTimeout := details["timedOut"].(bool)
					interrupted, hasInterrupted := details["interrupted"].(bool)
					tty, hasTTY := details["tty"].(bool)
					result.Unsafe = !hasTimeout || timedOut || !hasInterrupted || interrupted || !hasTTY || tty
				}
				return result
			}
		}
	}
	return backgroundCompletion{}
}

// A completed nonzero sandbox result or a proven PTY startup failure is
// eligible for review. Neither establishes that the sandbox caused the error
// or authorizes a command; unknown and cancelled outcomes cannot be replayed.
func observedEscalationFailure(attempt priorBashAttempt) bool {
	return attempt.Found && (attempt.NotStarted || attempt.Sandbox && attempt.HasExitCode && attempt.ExitCode > 0)
}

func canReReviewEscalation(attempt priorBashAttempt) bool {
	// A completed cross-turn background failure is new evidence for this user's
	// request, not a carried-over approval or an extra same-turn retry.
	return (!attempt.Escalated || attempt.CrossTurn) && observedEscalationFailure(attempt)
}

func exitCodeFromDetails(value any) (int, bool) {
	switch code := value.(type) {
	case int:
		return code, true
	case int64:
		return int(code), true
	case float64:
		if code == float64(int(code)) {
			return int(code), true
		}
	}
	return 0, false
}

func escalationEvidenceKey(tool string, args json.RawMessage, cwd string, msgs agentcore.MessageList) string {
	attempt := latestPriorBashAttempt(tool, args, cwd, msgs)
	parts := []string{escalationUserKey(msgs), commandFingerprint(tool, args, cwd)}
	if attempt.Found {
		parts = append(parts, "sandbox-failure", strconv.Itoa(attempt.ExitCode), strconv.FormatBool(attempt.SandboxDenied), strconv.FormatBool(attempt.NotStarted), strconv.FormatBool(attempt.GitPush), attempt.Output)
	} else {
		parts = append(parts, "no-prior-failure")
	}
	return shortHash(strings.Join(parts, "\x00"))
}

func priorEscalationEvidence(ctx context.Context, tool string, args json.RawMessage, cwd string, msgs agentcore.MessageList) string {
	if !strings.EqualFold(strings.TrimSpace(tool), "bash") || !escalationRequested(args) {
		return ""
	}
	attempt := latestPriorBashAttempt(tool, args, cwd, msgs)
	var b strings.Builder
	b.WriteString("sandbox retry evidence (evidence only; not a grant):")
	fmt.Fprintf(&b, "\nrequest_fingerprint: %s", escalationFingerprint(tool, args, cwd))
	if related := recentSandboxObservations(args, cwd, msgs); related != "" {
		b.WriteString("\n")
		b.WriteString(related)
	}
	if attempt.Found {
		if attempt.CrossTurn {
			b.WriteString("\nbackground_completion: observed after the current user message; prior authorization is not carried forward and partial effects remain possible")
		}
		if attempt.NotStarted {
			b.WriteString("\nprior matching bash call: PTY allocation failed before the command started; a sandbox was intended, but the cause is not established")
		} else {
			b.WriteString("\nprior matching bash call: ran inside the sandbox and failed")
		}
		if attempt.HasExitCode {
			fmt.Fprintf(&b, " (exit_code=%d)", attempt.ExitCode)
		}
		if attempt.SandboxDenied {
			b.WriteString(" sandbox_denied=true")
		}
		if attempt.GitPush && attempt.HasExitCode {
			b.WriteString(" failure_kind=git_push_nonzero; remote refs may have changed despite the nonzero exit")
		}
		if attempt.Escalated {
			b.WriteString(" escape_requested=true")
		}
		if output := strings.TrimSpace(attempt.Output); output != "" {
			fmt.Fprintf(&b, "\nprior_failure_output: %s", failureOutputExcerpt(output))
		}
	} else if attempt.Unknown {
		b.WriteString("\nprior matching bash call: still running or its completed outcome is unknown; do not replay")
	} else if attempt.OutsideFailed {
		b.WriteString("\nprior matching bash call: already failed outside the sandbox in this user turn; do not replay")
	} else {
		b.WriteString("\nprior matching bash call: no failed sandbox run for this command is visible in the transcript")
	}
	if memo := escalationMemoFromContext(ctx); memo != nil {
		fingerprint := escalationFingerprint(tool, args, cwd)
		if state, ok := memo.Check(fingerprint, escalationEvidenceKey(tool, args, cwd, msgs), escalationUserKey(msgs)); ok && state.Denials > 0 {
			fmt.Fprintf(&b, "\nprior reviewer decision for this request: %s (via %s), denials=%d: %s",
				state.Level.String(), state.Source, state.Denials, clampText(state.Reason, 500))
			fmt.Fprintf(&b, "\nretry_round: %d", state.Denials+1)
			switch {
			case attempt.NotStarted:
				b.WriteString("\nconsequence_if_contained: PTY allocation previously failed before this command started; containment may not resolve it")
			case attempt.Found:
				b.WriteString("\nconsequence_if_contained: the same command already failed inside the sandbox; another contain/deny keeps this exact request blocked")
			default:
				b.WriteString("\nconsequence_if_contained: no matching completed sandbox failure is established; do not assume containment caused a failure")
			}
		}
	}
	return b.String()
}

// repeatedEscalationNeeds chooses the narrowest way to unblock a request the
// reviewer repeatedly refused. A path named by the prior sandbox failure wins
// over a whole-command outside-sandbox run.
func repeatedEscalationNeeds(ctx context.Context, opts ConsentOpts, call agentcore.AgentToolCall, state EscalationState) []Need {
	command := bashCommandFromArgs(call.Arguments)
	path := ""
	if strings.TrimSpace(state.FailureOutput) != "" {
		path = PathsFromDenial(state.FailureOutput, opts.Cwd)
	}
	if path == "" {
		path = GrantablePathFromText(riskSummary(call), escalationJustification(call), opts.Cwd)
	}
	var needs []Need
	if path != "" {
		capability := CapReadOutside
		if PathWriteNeed(path, command) {
			capability = CapWriteOutside
		}
		needs = append(needs, Need{Cap: capability, Path: path, Dir: path})
	} else {
		needs = append(needs, Need{Cap: CapUnconfined})
	}
	if NetworkRequired(ctx, call.Name, call.Arguments) && !hasNeed(needs, CapNetwork) {
		need := Need{Cap: CapNetwork, Key: executionNetworkKey(ctx)}
		if key, ok := NetworkKey(call.Name, call.Arguments); ok {
			need.Key = key
		}
		needs = append(needs, need)
	}
	return dedupeNeeds(needs)
}

// securityEscalation reports whether a refusal must go to the person instead
// of receiving the ordinary second automatic review. Deny and an explicit
// security flag are authoritative; a critical-risk containment is also a
// security decision. Ordinary low/medium contain (for example "keep this test
// inside the sandbox") is not.
func securityEscalation(v Verdict) bool {
	if v.Failed {
		return false
	}
	return v.SecurityConcern || v.Level == Deny || strings.EqualFold(strings.TrimSpace(v.Risk), "critical")
}

// blockedRepeatedEscalation stops a non-security request after its automatic
// second review also refused it. It deliberately does not prompt the person:
// only security refusals use the human channel.
func blockedRepeatedEscalation(ctx context.Context, opts ConsentOpts, call agentcore.AgentToolCall, state EscalationState, lang string, notify func(Note)) *agentcore.BeforeToolCallDecision {
	needs := repeatedEscalationNeeds(ctx, opts, call, state)
	v := Verdict{Level: state.Level, Source: "escalation-memo", Reasons: []string{state.Reason}}
	n := noteFor(call, v, NoteDenied, lang)
	n.Needs = needs
	n.DecisionCode = "reviewer_repeat_blocked"
	n.Rationale = localized(lang,
		"同一沙箱提权请求经两次自动审核仍未获准；不再自动重试。",
		"The same sandbox escalation was not approved in two automatic reviews; it will not be retried automatically.")
	notify(n)
	return blockCall(call, v, "the sandbox escalation was not approved in two reviews; the command was not run for this request. Stop and report the limitation; consider a narrow path grant where applicable")
}

func repeatedEscalationDecision(ctx context.Context, opts ConsentOpts, call agentcore.AgentToolCall, state EscalationState, lang string, notify func(Note)) *agentcore.BeforeToolCallDecision {
	needs := repeatedEscalationNeeds(ctx, opts, call, state)
	if state.UserDeclined {
		rationale := localized(lang, "用户已拒绝这次沙箱外申请；本轮不再重复询问", "the user already declined this sandbox escalation in this turn; it is not asked again")
		v := Verdict{Level: Deny, Source: "escalation-memo", Reasons: []string{state.Reason}}
		n := noteFor(call, v, NoteDenied, lang)
		n.Needs, n.Rationale, n.DecisionCode = needs, rationale, "user_declined"
		notify(n)
		return blockCall(call, v, "the same sandbox escalation was already declined by the user; propose a different approach or start a new turn")
	}

	rationale := localized(lang,
		fmt.Sprintf("评审认为这次沙箱提权涉及安全风险，需要你决定（已拒绝 %d 次）；优先选择窄路径授权或本次沙箱外运行。", state.Denials),
		fmt.Sprintf("The reviewer flagged this sandbox escalation as security-sensitive and requires your decision after %d refusal(s); choose a narrow path grant or one outside-sandbox run.", state.Denials))
	req := ConsentRequest{
		Tool: call.Name, Summary: riskSummary(call), Justification: escalationJustification(call),
		Source: "escalation-memo", Needs: needs, Mode: permissions.Auto.String(), Level: state.Level,
		Rationale: rationale, Origin: agentcore.OriginFromContext(ctx), CanContain: true,
	}
	if hasNeed(needs, CapUnconfined) {
		req.RequestedExec = ExecUnconfined
	}
	done := func() {}
	if opts.OnPrompt != nil {
		if d := opts.OnPrompt(approvalQuestion(call.Name, req.Summary)); d != nil {
			done = d
		}
	}
	defer done()

	var ans ConsentAnswer
	if opts.Confirm != nil {
		ans = opts.Confirm(ctx, req)
	} else {
		ans = promptConsent(ctx, opts.In, opts.Out, opts.Mu, req, lang)
	}
	if !ans.Answered || !ans.Allow {
		if ans.Answered && opts.Escalation != nil {
			opts.Escalation.RecordUserDecline(state.Fingerprint, state.EvidenceKey, state.UserKey)
		}
		code := "user_declined"
		deniedReason := localized(lang, "用户拒绝了重复的沙箱外申请；本次未运行", "the user declined the repeated sandbox escalation; it did not run")
		if !ans.Answered {
			code = "approval_unanswered"
			deniedReason = localized(lang, "重复的沙箱外申请需要用户决定，但无人可问；本次未运行", "the repeated sandbox escalation needs a user decision, but nobody could be asked; it did not run")
		}
		v := Verdict{Level: Deny, Source: "escalation-memo", Reasons: []string{state.Reason}}
		n := noteFor(call, v, NoteDenied, lang)
		n.Needs, n.Rationale, n.DecisionCode = needs, deniedReason, code
		notify(n)
		return blockCall(call, v, deniedReason+"; propose a different approach or ask what they would prefer")
	}

	dec := applyNeeds(call, opts, ans.Needs, ans.Scope, lang)
	if dec == nil {
		dec = &agentcore.BeforeToolCallDecision{}
	}
	if dec.Block {
		return dec
	}
	unconfined := ans.Exec == ExecUnconfined && hasNeed(ans.Needs, CapUnconfined)
	if opts.Enforce {
		unconfined = false
	}
	if unconfined {
		dec.Direct = true
		if executionRequiresUnconfined(ctx) {
			dec.ExecutionBinding = executionBinding(ctx)
		}
	} else {
		// A path-scoped answer still has to clear the tool's sandbox route:
		// the original call carries require_escalated, so without Direct the
		// executor needs the explicit containment bit to run contained with
		// the new grant.
		dec.Sandbox = true
	}
	if opts.Escalation != nil {
		opts.Escalation.RecordApproval(state.Fingerprint)
	}
	granted := ans.Needs
	if len(granted) == 0 {
		granted = needs
	}
	kind := NoteApproved
	if unconfined {
		kind = NoteEscaped
	} else if dec.Sandbox {
		kind = NoteSandboxed
	}
	n := Note{
		Tool: call.Name, ToolCallID: call.ID, Kind: kind, Level: Allow, Lang: lang,
		Source: req.Source, Granted: granted, Summary: req.Summary, Rationale: rationale,
		Escalation: true,
	}
	notify(n)
	return dec
}
