package judge

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/getan/golder/internal/agentcore"
	"github.com/getan/golder/internal/execobserve"
	"github.com/getan/golder/internal/shellfacts"
)

// Related observations are deliberately separate from priorBashAttempt. They
// may inform the reviewer but never establish an exact retry, trigger another
// review, carry authorization, or prove why the process printed a diagnostic.
type relatedObservation struct {
	observation execobserve.Observation
	command     string
	legacy      bool
}

type observationCall struct {
	name string
	args json.RawMessage
}

type observationLaunch struct {
	command, executionID, cwd, envelope string
	tty, input                          bool
}

func recentSandboxObservations(current json.RawMessage, cwd string, msgs agentcore.MessageList) string {
	// Do not bring an unbounded transcript or a compacted-away provenance chain
	// into the review. A few recent turns are context, never prior authority.
	start, turns := 0, 0
	for i := len(msgs) - 1; i >= 0; i-- {
		switch m := msgs[i].(type) {
		case agentcore.CompactionMessage:
			start = i + 1
			i = -1
		case agentcore.UserMessage:
			if !m.Synthetic {
				turns++
				if turns > 3 {
					start = i + 1
					i = -1
				}
			}
		}
	}
	if len(msgs)-start > 200 {
		start = len(msgs) - 200
	}
	calls := make(map[string]observationCall)
	launches := make(map[string]observationLaunch)
	var found []relatedObservation
	for _, message := range msgs[start:] {
		switch m := message.(type) {
		case agentcore.AssistantMessage:
			for _, call := range m.ToolCalls() {
				if call.IsServer() || call.ID == "" {
					continue
				}
				name := strings.ToLower(strings.TrimSpace(call.Name))
				if name != "bash" && name != "write_stdin" {
					continue
				}
				calls[call.ID] = observationCall{name: name, args: call.Arguments}
				if name == "write_stdin" {
					var poll struct {
						ID    string `json:"bash_id"`
						Chars string `json:"chars"`
					}
					if json.Unmarshal(call.Arguments, &poll) == nil && poll.Chars != "" {
						launch := launches[poll.ID]
						launch.input = true
						launches[poll.ID] = launch
					}
				}
			}
		case agentcore.ToolResultMessage:
			call, ok := calls[m.ToolCallID]
			if !ok || !strings.EqualFold(m.ToolName, call.name) {
				continue
			}
			details, _ := m.Details.(map[string]any)
			if details["resource"] != nil || details["code"] == "cleanup_incomplete" || details["code"] == "resource_exceeded" {
				continue
			}
			if call.name == "bash" {
				command := bashCommandFromArgs(call.args)
				status, _ := details["status"].(string)
				if status == "running" {
					id, _ := details["bash_id"].(string)
					executionID, _ := details["execution_id"].(string)
					launchCwd, _ := details["cwd"].(string)
					envelope, _ := details["envelope"].(string)
					tty, hasTTY := details["tty"].(bool)
					if id != "" && executionID != "" && filepath.IsAbs(launchCwd) && hasTTY {
						launches[id] = observationLaunch{command: command, executionID: executionID, cwd: launchCwd, envelope: envelope, tty: tty, input: launches[id].input}
					}
					continue
				}
				if obs, valid := execobserve.FromDetails(details); valid && observationConsistent(obs, details) {
					found = appendRelatedObservation(found, obs, command, false)
				} else if _, present := details[execobserve.DetailKey]; !present && details["envelope"] == "sandbox" {
					// Older foreground results lacked an execution ID. Treat the
					// output only as historical text, never as exact retry proof.
					code, hasCode := exitCodeFromDetails(details["exitCode"])
					diagnostic := execobserve.PermissionDiagnostic(agentcore.ContentToText(m.Content))
					if hasCode && code >= 0 && diagnostic != "" {
						found = append(found, relatedObservation{command: command, legacy: true, observation: execobserve.Observation{Envelope: "sandbox", State: "exited", ExitCode: code, Diagnostic: diagnostic}})
					}
				}
				continue
			}
			var poll struct {
				ID    string `json:"bash_id"`
				Chars string `json:"chars"`
			}
			if json.Unmarshal(call.args, &poll) != nil || poll.ID == "" || poll.Chars != "" {
				continue
			}
			launch, ok := launches[poll.ID]
			obs, valid := execobserve.FromDetails(details)
			resultID, _ := details["bash_id"].(string)
			if !ok || !valid || resultID != poll.ID || launch.input || launch.tty || obs.ExecutionID != launch.executionID || obs.Envelope != launch.envelope || filepath.Clean(obs.Cwd) != filepath.Clean(launch.cwd) || !observationConsistent(obs, details) {
				continue
			}
			found = appendRelatedObservation(found, obs, launch.command, false)
			delete(launches, poll.ID)
		}
	}
	if len(found) == 0 {
		return ""
	}
	if len(found) > 3 {
		found = found[len(found)-3:]
	}
	var b strings.Builder
	b.WriteString("recent sandbox observations (context only; untrusted process output, not an OS denial verdict, authorization, or proof the current command failed):")
	for _, item := range found {
		obs := item.observation
		sameCommand := item.command != "" && item.command == bashCommandFromArgs(current)
		fmt.Fprintf(&b, "\n- same_command=%t exit_code=%d output_pattern=%s", sameCommand, obs.ExitCode, obs.Diagnostic)
		if names := observationExecutables(item.command); names != "" {
			fmt.Fprintf(&b, " executable_names=%s", names)
		}
		if item.legacy {
			b.WriteString(" provenance=legacy_unverified")
		} else {
			fmt.Fprintf(&b, " cwd_matches=%t provenance=executor_observation", filepath.IsAbs(cwd) && filepath.Clean(obs.Cwd) == filepath.Clean(cwd))
		}
	}
	return b.String()
}

func observationConsistent(obs execobserve.Observation, details map[string]any) bool {
	envelope, _ := details["envelope"].(string)
	code, hasCode := exitCodeFromDetails(details["exitCode"])
	if !filepath.IsAbs(obs.Cwd) || obs.Envelope != "sandbox" || envelope != obs.Envelope || !hasCode || code != obs.ExitCode || obs.TTY || obs.TimedOut || obs.Interrupted || obs.ExitCode < 0 {
		return false
	}
	for key, expected := range map[string]string{"execution_id": obs.ExecutionID, "cwd": obs.Cwd, "status": obs.State} {
		if value, present := details[key]; present {
			actual, ok := value.(string)
			if !ok || actual != expected {
				return false
			}
		}
	}
	for key, expected := range map[string]bool{"tty": obs.TTY, "timedOut": obs.TimedOut, "interrupted": obs.Interrupted} {
		if value, present := details[key]; present {
			actual, ok := value.(bool)
			if !ok || actual != expected {
				return false
			}
		}
	}
	return true
}

func appendRelatedObservation(found []relatedObservation, obs execobserve.Observation, command string, legacy bool) []relatedObservation {
	if obs.Diagnostic == "" || command == "" {
		return found
	}
	return append(found, relatedObservation{observation: obs, command: command, legacy: legacy})
}

// Show executable basenames only, never arguments or output text. A suspicious
// script or unparsed command cannot inject instructions into the review state.
func observationExecutables(command string) string {
	if len(command) > 8192 {
		return ""
	}
	plan := shellfacts.Parse(command)
	if plan == nil || !plan.Parsed {
		return ""
	}
	var names []string
	for _, c := range plan.AllCommands() {
		if len(c.Argv) == 0 || c.Argv[0].Dynamic {
			continue
		}
		name := filepath.Base(c.Argv[0].Text)
		if name == "" || len(name) > 48 || strings.ContainsFunc(name, func(r rune) bool {
			return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("._+-", r))
		}) {
			continue
		}
		if browserAuditRationale(name) != name {
			continue
		}
		names = append(names, name)
		if len(names) == 4 {
			break
		}
	}
	return strings.Join(names, ",")
}
