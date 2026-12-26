package judge

import (
	"encoding/json"
	"path/filepath"
	"strings"

	"github.com/getan/golder/internal/agentcore"
	"github.com/getan/golder/internal/permissions"
)

// Yield affects only when output is returned, not what the shell executes.
// Preserve every other execution option when correlating evidence across turns.
func sameBackgroundBashAttempt(previous, current json.RawMessage) bool {
	command := bashCommandFromArgs(previous)
	return command != "" && command == bashCommandFromArgs(current) &&
		canonicalArgsForFingerprint(previous, "justification", "sandbox_permissions", "yield_time_ms") ==
			canonicalArgsForFingerprint(current, "justification", "sandbox_permissions", "yield_time_ms")
}

// crossTurnBackgroundAttempt recovers evidence only when a previously launched
// non-interactive session is observed completing after the latest real user
// message. An opaque execution ID and cwd bind both results to the same launch;
// the evidence never carries permission across turns or authorizes a retry.
func crossTurnBackgroundAttempt(args json.RawMessage, cwd string, msgs agentcore.MessageList, boundary int) priorBashAttempt {
	if cwd == "" || !filepath.IsAbs(cwd) {
		return priorBashAttempt{}
	}
	type indexedResult struct {
		message agentcore.ToolResultMessage
		index   int
	}
	results := make(map[string]indexedResult)
	for i := 0; i < boundary; i++ {
		if r, ok := msgs[i].(agentcore.ToolResultMessage); ok && strings.EqualFold(r.ToolName, "bash") && r.ToolCallID != "" {
			results[r.ToolCallID] = indexedResult{r, i}
		}
	}
	for i := boundary - 1; i >= 0; i-- {
		switch m := msgs[i].(type) {
		case agentcore.CompactionMessage:
			return priorBashAttempt{}
		case agentcore.AssistantMessage:
			calls := m.ToolCalls()
			for j := len(calls) - 1; j >= 0; j-- {
				call := calls[j]
				if call.IsServer() || !strings.EqualFold(call.Name, "bash") ||
					!sameBackgroundBashAttempt(call.Arguments, args) {
					continue
				}
				entry, ok := results[call.ID]
				if !ok || entry.index <= i || entry.message.IsError {
					return priorBashAttempt{}
				}
				details, _ := entry.message.Details.(map[string]any)
				status, _ := details["status"].(string)
				if status != "running" {
					return priorBashAttempt{}
				}
				id, _ := details["bash_id"].(string)
				executionID, _ := details["execution_id"].(string)
				launchCwd, _ := details["cwd"].(string)
				envelope, _ := details["envelope"].(string)
				tty, hasTTY := details["tty"].(bool)
				if id == "" || executionID == "" || !filepath.IsAbs(launchCwd) || permissions.Canonical(launchCwd) != permissions.Canonical(cwd) || !hasTTY {
					return priorBashAttempt{}
				}
				_, isPush := parseSingleGitPush(bashCommandFromArgs(args), cwd)
				return crossTurnBackgroundResult(msgs, entry.index+1, boundary, id, executionID, cwd, envelope,
					tty, escalationRequested(call.Arguments), isPush, agentcore.ContentToText(entry.message.Content))
			}
		}
	}
	return priorBashAttempt{}
}

func crossTurnBackgroundResult(msgs agentcore.MessageList, start, boundary int, id, executionID, cwd, envelope string, launchTTY, escalated, isPush bool, initialOutput string) priorBashAttempt {
	polls := make(map[string]string)
	output := failureOutputExcerpt(initialOutput)
	uncertainInput := false
	for i := start; i < len(msgs); i++ {
		switch m := msgs[i].(type) {
		case agentcore.CompactionMessage:
			return priorBashAttempt{Unknown: true}
		case agentcore.AssistantMessage:
			for _, call := range m.ToolCalls() {
				if call.IsServer() || !strings.EqualFold(call.Name, "write_stdin") || call.ID == "" {
					continue
				}
				var p struct {
					ID    string `json:"bash_id"`
					Chars string `json:"chars"`
				}
				if json.Unmarshal(call.Arguments, &p) == nil && p.ID == id {
					// Even an unpaired input may have reached the process. If it
					// finishes in this turn, that outcome is not retry evidence.
					if p.Chars != "" {
						uncertainInput = true
					}
					polls[call.ID] = p.ID
				}
			}
		case agentcore.ToolResultMessage:
			pollID, ok := polls[m.ToolCallID]
			if !ok || !strings.EqualFold(m.ToolName, "write_stdin") || pollID != id {
				continue
			}
			if m.IsError {
				uncertainInput = true
				continue
			}
			details, _ := m.Details.(map[string]any)
			resultID, _ := details["bash_id"].(string)
			resultExecutionID, _ := details["execution_id"].(string)
			if resultID != id || resultExecutionID != executionID {
				return priorBashAttempt{Unknown: true}
			}
			if chunk := agentcore.ContentToText(m.Content); chunk != "" {
				output = failureOutputExcerpt(output + "\n" + chunk)
			}
			status, _ := details["status"].(string)
			if status != "exited" {
				continue
			}
			// A failure already observed before the new user's message stays stale.
			if i < boundary {
				return priorBashAttempt{}
			}
			resultCwd, _ := details["cwd"].(string)
			resultEnvelope, _ := details["envelope"].(string)
			tty, hasTTY := details["tty"].(bool)
			timedOut, hasTimeout := details["timedOut"].(bool)
			interrupted, hasInterrupted := details["interrupted"].(bool)
			code, hasCode := exitCodeFromDetails(details["exitCode"])
			if uncertainInput || launchTTY || !filepath.IsAbs(resultCwd) || permissions.Canonical(resultCwd) != permissions.Canonical(cwd) || resultEnvelope != envelope ||
				!hasTTY || tty || !hasTimeout || timedOut || !hasInterrupted || interrupted || !hasCode || code < 0 {
				return priorBashAttempt{Unknown: true}
			}
			if code == 0 {
				return priorBashAttempt{}
			}
			if envelope == "bare" {
				return priorBashAttempt{OutsideFailed: true}
			}
			denied, hasDenial := details["sandboxDenied"].(bool)
			if envelope != "sandbox" || !hasDenial || !denied {
				return priorBashAttempt{}
			}
			return priorBashAttempt{
				Found: true, Sandbox: true, Escalated: escalated, CrossTurn: true, GitPush: isPush,
				ExitCode: code, HasExitCode: true, SandboxDenied: true, Output: output,
			}
		}
	}
	return priorBashAttempt{Unknown: true}
}
