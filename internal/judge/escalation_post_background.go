package judge

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"

	"github.com/getan/golder/internal/agentcore"
	"github.com/getan/golder/internal/execobserve"
)

// reviewBackgroundCompletion correlates the poll with its original launch.
// It can request a review only; the original process has run, so it can never
// produce a retry capability or re-execute anything.
func reviewBackgroundCompletion(ctx context.Context, opts ConsentOpts, gate agentcore.BeforeToolCallFunc, poll agentcore.AgentToolCall, result agentcore.AgentToolResult) *agentcore.ContainedReReview {
	var request struct {
		ID    string `json:"bash_id"`
		Chars string `json:"chars"`
	}
	if json.Unmarshal(poll.Arguments, &request) != nil || request.ID == "" || request.Chars != "" || result.IsError {
		return nil
	}
	details, _ := result.Details.(map[string]any)
	obs, ok := execobserve.FromDetails(details)
	resultID, _ := details["bash_id"].(string)
	executionID, _ := details["execution_id"].(string)
	_, hasTTY := details["tty"].(bool)
	_, hasTimeout := details["timedOut"].(bool)
	_, hasInterrupted := details["interrupted"].(bool)
	if !ok || resultID != request.ID || executionID == "" || obs.ExecutionID != executionID || details["status"] != "exited" || !hasTTY || !hasTimeout || !hasInterrupted || details["resource"] != nil || !observationConsistent(obs, details) || (obs.ExitCode == 0 && obs.Diagnostic == "") {
		return nil
	}
	type launch struct {
		call agentcore.AgentToolCall
		auth agentcore.AuthorizationDecision
	}
	calls := make(map[string]agentcore.AgentToolCall)
	var found *launch
	inputSeen := false
	messages := agentcore.MessageSnapshotFromContext(ctx)
	if len(messages) > 200 {
		messages = messages[len(messages)-200:]
	}
	for _, message := range messages {
		switch m := message.(type) {
		case agentcore.CompactionMessage:
			calls = make(map[string]agentcore.AgentToolCall)
			found = nil
			inputSeen = false
		case agentcore.AssistantMessage:
			for _, call := range m.ToolCalls() {
				if call.IsServer() || call.ID == "" {
					continue
				}
				if strings.EqualFold(call.Name, "bash") {
					calls[call.ID] = agentcore.AgentToolCall{ID: call.ID, Name: call.Name, Arguments: call.Arguments}
				}
				if strings.EqualFold(call.Name, "write_stdin") {
					var input struct {
						ID    string `json:"bash_id"`
						Chars string `json:"chars"`
					}
					if json.Unmarshal(call.Arguments, &input) == nil && input.ID == request.ID && input.Chars != "" {
						inputSeen = true
					}
				}
			}
		case agentcore.ToolResultMessage:
			if !strings.EqualFold(m.ToolName, "bash") || m.IsError {
				continue
			}
			call, exists := calls[m.ToolCallID]
			if !exists || !escalationRequested(call.Arguments) {
				continue
			}
			launchDetails, _ := m.Details.(map[string]any)
			id, _ := launchDetails["bash_id"].(string)
			execID, _ := launchDetails["execution_id"].(string)
			cwd, _ := launchDetails["cwd"].(string)
			tty, hasTTY := launchDetails["tty"].(bool)
			if id != request.ID || execID != executionID || launchDetails["status"] != "running" || launchDetails["envelope"] != "sandbox" || !hasTTY || tty || !filepath.IsAbs(cwd) || filepath.Clean(cwd) != filepath.Clean(obs.Cwd) {
				continue
			}
			authData, err := json.Marshal(launchDetails["authorization"])
			var auth agentcore.AuthorizationDecision
			if err != nil || len(authData) > 8192 || json.Unmarshal(authData, &auth) != nil || auth.Mode != "auto" || !auth.EscapeRequested || auth.EscapeGranted || auth.Reason != "reviewer_contained" {
				continue
			}
			found = &launch{call: call, auth: auth}
		}
	}
	if found == nil || inputSeen {
		return nil
	}
	// Preserve the original execution identity and outcome; this synthetic
	// result is consumed only by the review and is never dispatched as a tool.
	synthetic := agentcore.AgentToolResult{Content: result.Content, Details: result.Details, IsError: obs.ExitCode != 0}
	ctx = agentcore.WithAuthorizationDecision(ctx, found.auth)
	review := ReviewContainedOutcome(ctx, opts, gate, found.call, synthetic, synthetic.IsError, true)
	if review != nil {
		review.Retry = nil // a background command already ran; never replay it here
	}
	return review
}
